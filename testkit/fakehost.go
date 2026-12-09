// Package testkit provides an in-memory, protocol-conforming Takoform v1
// (takoform.com/v1) Fake Host for unit, protocol, and OpenTofu E2E tests.
package testkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

// Option configures a FakeHost instance.
type Option func(*fakeHostConfig)

type fakeHostConfig struct {
	basePath           string
	name               string
	documentation      string
	token              string
	publicForms        bool
	privateInputs      bool
	login              bool
	settlement         *hostv1.SettlementDiscovery
	asyncPolls         int
	maxPageSize        int64
	maxRequestBytes    int64
	outputGenerator    OutputGeneratorFunc
	operationErrorHook OperationErrorFunc
}

// OutputGeneratorFunc derives observed and output objects (or a failure error)
// whenever a resource is created or updated.
type OutputGeneratorFunc func(form, name, uid string, spec map[string]any, privateInputs map[string]string) (observed, output map[string]any, opErr *hostv1.OperationError)

// OperationErrorFunc optionally fails a create/update/delete operation with a
// structured OperationError (for testing error handling and secret redaction).
type OperationErrorFunc func(action, form, name string, spec map[string]any, privateInputs map[string]string) *hostv1.OperationError

// WithBasePath sets the Host API base path (default "/api", must not end with "/").
func WithBasePath(p string) Option {
	return func(c *fakeHostConfig) {
		c.basePath = strings.TrimSuffix(p, "/")
	}
}

// WithName sets the Host's advertised Discovery name.
func WithName(name string) Option {
	return func(c *fakeHostConfig) { c.name = name }
}

// WithDocumentation sets the Host's advertised Discovery documentation URL.
func WithDocumentation(docURL string) Option {
	return func(c *fakeHostConfig) { c.documentation = docURL }
}

// WithToken requires an exact Authorization: Bearer <token> header on all
// protected endpoints. When empty, any Bearer token (or none) is accepted.
func WithToken(token string) Option {
	return func(c *fakeHostConfig) { c.token = token }
}

// WithPublicForms controls Discovery.PublicForms (default true).
func WithPublicForms(enabled bool) Option {
	return func(c *fakeHostConfig) { c.publicForms = enabled }
}

// WithPrivateInputs controls Discovery.PrivateInputs (default true).
func WithPrivateInputs(enabled bool) Option {
	return func(c *fakeHostConfig) { c.privateInputs = enabled }
}

// WithLogin controls Discovery.Login (default false).
func WithLogin(enabled bool) Option {
	return func(c *fakeHostConfig) { c.login = enabled }
}

// WithSettlement enables Settlement discovery and enforcement on the FakeHost.
func WithSettlement(s *hostv1.SettlementDiscovery) Option {
	return func(c *fakeHostConfig) { c.settlement = s }
}

// WithAsyncOperations makes resource mutations return HTTP 202 pending and
// complete after pollsBeforeDone GET /operations/{id} calls.
func WithAsyncOperations(pollsBeforeDone int) Option {
	return func(c *fakeHostConfig) { c.asyncPolls = pollsBeforeDone }
}

// WithPageSize sets Discovery.Limits.MaxPageSize and the default page size for
// list endpoints (default 100).
func WithPageSize(maxPageSize int64) Option {
	return func(c *fakeHostConfig) {
		if maxPageSize > 0 {
			c.maxPageSize = maxPageSize
		}
	}
}

// WithOutputGenerator sets a hook that computes observed and output maps on
// resource create and update.
func WithOutputGenerator(fn OutputGeneratorFunc) Option {
	return func(c *fakeHostConfig) { c.outputGenerator = fn }
}

// WithOperationErrorHook sets a hook that can fail create/update/delete operations.
func WithOperationErrorHook(fn OperationErrorFunc) Option {
	return func(c *fakeHostConfig) { c.operationErrorHook = fn }
}

// RecordedRequest records an HTTP request received by FakeHost.
type RecordedRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   string
}

type idempotencyEntry struct {
	fingerprint string
	status      int
	body        []byte
}

type pendingOp struct {
	op             hostv1.Operation
	pollsRemaining int
	finalStatus    string
	finalEffect    string
	finalError     *hostv1.OperationError
}

type injectedCreateFailure struct {
	status        int
	problemType   hostv1.ProblemType
	detail        string
	persistCreate bool
}

// FakeHost is an in-memory Takoform v1 HTTP Host backed by httptest.Server.
type FakeHost struct {
	cfg    fakeHostConfig
	server *httptest.Server

	mu                 sync.Mutex
	nextUID            int
	nextOpID           int
	forms              map[string]hostv1.FormSupport
	formOrder          []string
	offerings          []hostv1.Offering
	resources          map[string]hostv1.Resource
	resourceOrder      []string
	operations         map[string]*pendingOp
	opOrder            []string
	idempotency        map[string]idempotencyEntry
	privateInputs      map[string]map[string]string
	privateInputsHist  map[string][]map[string]string
	requests           []RecordedRequest
	nextCreateFailures []injectedCreateFailure
	nextOpFailure      *hostv1.OperationError
	opErrorHook        OperationErrorFunc
}

// NewFakeHost creates and starts a FakeHost bound to testing.TB's cleanup lifecycle.
func NewFakeHost(t testing.TB, opts ...Option) *FakeHost {
	t.Helper()
	h := NewStandaloneFakeHost(opts...)
	t.Cleanup(h.Close)
	return h
}

// NewStandaloneFakeHost creates and starts a FakeHost without requiring a testing.TB.
// Callers must invoke Close when finished.
func NewStandaloneFakeHost(opts ...Option) *FakeHost {
	cfg := fakeHostConfig{
		basePath:        "/api",
		name:            "Fake Takoform Host",
		publicForms:     true,
		privateInputs:   true,
		maxPageSize:     100,
		maxRequestBytes: 1 << 20,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	h := &FakeHost{
		cfg:               cfg,
		forms:             make(map[string]hostv1.FormSupport),
		resources:         make(map[string]hostv1.Resource),
		operations:        make(map[string]*pendingOp),
		idempotency:       make(map[string]idempotencyEntry),
		privateInputs:     make(map[string]map[string]string),
		privateInputsHist: make(map[string][]map[string]string),
		opErrorHook:       cfg.operationErrorHook,
	}
	h.server = httptest.NewServer(http.HandlerFunc(h.serveHTTP))
	return h
}

// URL returns the FakeHost origin (for example "http://127.0.0.1:12345").
func (h *FakeHost) URL() string { return h.server.URL }

// BaseURL returns the FakeHost API root (origin + basePath).
func (h *FakeHost) BaseURL() string { return h.server.URL + h.cfg.basePath }

// HTTPClient returns the httptest.Server's HTTP client.
func (h *FakeHost) HTTPClient() *http.Client { return h.server.Client() }

// Close shuts down the underlying HTTP server.
func (h *FakeHost) Close() { h.server.Close() }

// RegisterForm adds or updates a FormSupport entry in the Host catalog.
func (h *FakeHost) RegisterForm(support hostv1.FormSupport) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if support.Interfaces == nil {
		support.Interfaces = []string{}
	} else {
		support.Interfaces = slices.Clone(support.Interfaces)
		slices.Sort(support.Interfaces)
		support.Interfaces = slices.Compact(support.Interfaces)
	}
	if _, exists := h.forms[support.Form]; !exists {
		h.formOrder = append(h.formOrder, support.Form)
	}
	h.forms[support.Form] = support
}

// RegisterOffering adds an Offering to the Host catalog.
func (h *FakeHost) RegisterOffering(offering hostv1.Offering) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if offering.Components == nil {
		offering.Components = []hostv1.TariffComponent{}
	}
	if offering.AcceptedMethods == nil {
		offering.AcceptedMethods = []string{}
	}
	h.offerings = append(h.offerings, offering)
}

// PutResource seeds or overwrites a Resource directly in the FakeHost store.
func (h *FakeHost) PutResource(res hostv1.Resource) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if res.Spec == nil {
		res.Spec = map[string]any{}
	}
	if res.Observed == nil {
		res.Observed = map[string]any{}
	}
	if res.Output == nil {
		res.Output = map[string]any{}
	}
	if res.CreatedAt == "" {
		res.CreatedAt = nowTimestamp()
	}
	if res.LastOperation == "" {
		res.LastOperation = "op-seed-" + res.UID
	}
	if _, exists := h.resources[res.UID]; !exists {
		h.resourceOrder = append(h.resourceOrder, res.UID)
	}
	h.resources[res.UID] = cloneResource(res)
}

// Resources returns a snapshot of all stored Resources in creation order.
func (h *FakeHost) Resources() []hostv1.Resource {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]hostv1.Resource, 0, len(h.resources))
	for _, uid := range h.resourceOrder {
		if res, ok := h.resources[uid]; ok {
			out = append(out, cloneResource(res))
		}
	}
	return out
}

// Resource looks up a single Resource by UID.
func (h *FakeHost) Resource(uid string) (hostv1.Resource, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	res, ok := h.resources[uid]
	if !ok {
		return hostv1.Resource{}, false
	}
	return cloneResource(res), true
}

// LastPrivateInputs returns a copy of the most recently delivered privateInputs
// map for uid, if any.
func (h *FakeHost) LastPrivateInputs(uid string) (map[string]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	inputs, ok := h.privateInputs[uid]
	if !ok {
		return nil, false
	}
	return maps.Clone(inputs), true
}

// PrivateInputsHistory returns every privateInputs delivery received for uid in
// chronological order.
func (h *FakeHost) PrivateInputsHistory(uid string) []map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	hist := h.privateInputsHist[uid]
	out := make([]map[string]string, len(hist))
	for i, m := range hist {
		out[i] = maps.Clone(m)
	}
	return out
}

// Requests returns a snapshot of all HTTP requests observed by the FakeHost.
func (h *FakeHost) Requests() []RecordedRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]RecordedRequest, len(h.requests))
	copy(out, h.requests)
	return out
}

// QueueCreateFailure injects a one-shot HTTP error on the next POST /resources
// request. When persistCreate is true, the Host still persists the resource and
// operation before returning the error (simulating a post-commit 500 for testing
// uncertain-create replay and clientReference recovery).
func (h *FakeHost) QueueCreateFailure(status int, problemType hostv1.ProblemType, detail string, persistCreate bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextCreateFailures = append(h.nextCreateFailures, injectedCreateFailure{
		status:        status,
		problemType:   problemType,
		detail:        detail,
		persistCreate: persistCreate,
	})
}

// SetNextOperationFailure forces the next mutation Operation to terminate in
// status "failed" with the given code and message.
func (h *FakeHost) SetNextOperationFailure(code, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextOpFailure = &hostv1.OperationError{Code: code, Message: message}
}

// SetOperationErrorHook installs or clears an OperationErrorFunc dynamically.
func (h *FakeHost) SetOperationErrorHook(fn OperationErrorFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opErrorHook = fn
}

func (h *FakeHost) serveHTTP(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	h.requests = append(h.requests, RecordedRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Header: r.Header.Clone(),
		Body:   string(bodyBytes),
	})
	h.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Path == hostv1.DiscoveryPath {
		h.handleDiscovery(w)
		return
	}
	if !strings.HasPrefix(r.URL.Path, h.cfg.basePath+"/") && r.URL.Path != h.cfg.basePath {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Unknown route")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, h.cfg.basePath)

	switch {
	case r.Method == http.MethodGet && route == "/forms":
		if !h.cfg.publicForms && !h.checkAuth(w, r) {
			return
		}
		h.handleListForms(w, r)
	case r.Method == http.MethodGet && route == "/offerings":
		if (h.cfg.settlement == nil || !h.cfg.settlement.PublicOfferings) && !h.checkAuth(w, r) {
			return
		}
		h.handleListOfferings(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(route, "/offerings/"):
		if (h.cfg.settlement == nil || !h.cfg.settlement.PublicOfferings) && !h.checkAuth(w, r) {
			return
		}
		h.handleGetOfferingRevision(w, route)
	case r.Method == http.MethodGet && route == "/me":
		if !h.checkAuth(w, r) {
			return
		}
		label := "Fake Principal"
		writeJSON(w, http.StatusOK, hostv1.PrincipalInfo{Principal: "principal-fake", Label: &label})
	case route == "/resources" && r.Method == http.MethodPost:
		if !h.checkAuth(w, r) {
			return
		}
		h.handleCreateResource(w, r, bodyBytes)
	case route == "/resources" && r.Method == http.MethodGet:
		if !h.checkAuth(w, r) {
			return
		}
		h.handleListResources(w, r)
	case strings.HasPrefix(route, "/resources/"):
		if !h.checkAuth(w, r) {
			return
		}
		rest := strings.TrimPrefix(route, "/resources/")
		if strings.HasSuffix(rest, "/billing") && r.Method == http.MethodPost {
			uid := strings.TrimSuffix(rest, "/billing")
			h.handleUpdateBilling(w, r, uid, bodyBytes)
			return
		}
		if strings.Contains(rest, "/") {
			writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Unknown resource subroute")
			return
		}
		switch r.Method {
		case http.MethodGet:
			h.handleGetResource(w, rest)
		case http.MethodPut:
			h.handleUpdateResource(w, r, rest, bodyBytes)
		case http.MethodDelete:
			h.handleDeleteResource(w, r, rest)
		default:
			writeProblem(w, http.StatusMethodNotAllowed, hostv1.ProblemInvalidRequest, "Method Not Allowed", "Unsupported method")
		}
	case route == "/operations" && r.Method == http.MethodGet:
		if !h.checkAuth(w, r) {
			return
		}
		h.handleListOperations(w, r)
	case strings.HasPrefix(route, "/operations/") && r.Method == http.MethodGet:
		if !h.checkAuth(w, r) {
			return
		}
		id := strings.TrimPrefix(route, "/operations/")
		h.handleGetOperation(w, id)
	default:
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Unknown endpoint")
	}
}

func (h *FakeHost) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if h.cfg.token == "" {
		return true
	}
	if r.Header.Get("Authorization") != "Bearer "+h.cfg.token {
		writeProblem(w, http.StatusUnauthorized, hostv1.ProblemUnauthenticated, "Unauthenticated", "Missing or invalid bearer token")
		return false
	}
	return true
}

func (h *FakeHost) handleDiscovery(w http.ResponseWriter) {
	disc := hostv1.Discovery{
		API:           hostv1.APIVersion,
		BaseURL:       h.BaseURL(),
		Name:          h.cfg.name,
		Documentation: h.cfg.documentation,
		Authentication: hostv1.Authentication{
			Schemes: []string{"Bearer"},
		},
		PublicForms:   h.cfg.publicForms,
		Login:         h.cfg.login,
		PrivateInputs: h.cfg.privateInputs,
		Extensions:    map[string]json.RawMessage{},
		Limits: hostv1.Limits{
			MaxRequestBytes:     h.cfg.maxRequestBytes,
			MaxPageSize:         h.cfg.maxPageSize,
			ReplayWindowSeconds: 300,
		},
		Settlement: h.cfg.settlement,
	}
	writeJSON(w, http.StatusOK, disc)
}

func (h *FakeHost) handleListForms(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	filterForm := r.URL.Query().Get("form")
	items := make([]hostv1.FormSupport, 0, len(h.formOrder))
	for _, url := range h.formOrder {
		if filterForm != "" && url != filterForm {
			continue
		}
		items = append(items, h.forms[url])
	}
	page := paginate(items, r, h.cfg.maxPageSize)
	writeJSON(w, http.StatusOK, page)
}

func (h *FakeHost) handleListOfferings(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.settlement == nil {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Settlement disabled")
		return
	}
	filterForm := r.URL.Query().Get("form")
	items := make([]hostv1.Offering, 0, len(h.offerings))
	for _, o := range h.offerings {
		if filterForm != "" && o.Form != filterForm {
			continue
		}
		items = append(items, o)
	}
	page := paginate(items, r, h.cfg.maxPageSize)
	writeJSON(w, http.StatusOK, page)
}

func (h *FakeHost) handleGetOfferingRevision(w http.ResponseWriter, route string) {
	// Expected: /offerings/{id}/revisions/{rev}
	parts := strings.Split(strings.TrimPrefix(route, "/offerings/"), "/")
	if len(parts) != 3 || parts[1] != "revisions" {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Invalid offering revision path")
		return
	}
	id, rev := parts[0], parts[2]
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, o := range h.offerings {
		if o.ID == id && o.Revision == rev {
			writeJSON(w, http.StatusOK, o)
			return
		}
	}
	writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Offering revision not found")
}

func (h *FakeHost) handleCreateResource(w http.ResponseWriter, r *http.Request, body []byte) {
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Missing Idempotency-Key", "Idempotency-Key header is required")
		return
	}

	var req struct {
		Form            string                           `json:"form"`
		Name            string                           `json:"name"`
		ClientReference *string                          `json:"clientReference"`
		Spec            map[string]any                   `json:"spec"`
		PrivateInputs   *map[string]string               `json:"privateInputs"`
		Settlement      *hostv1.CreateResourceSettlement `json:"settlement"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || req.Spec == nil {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid request", "Invalid JSON create body")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	var injected *injectedCreateFailure
	if len(h.nextCreateFailures) > 0 {
		f := h.nextCreateFailures[0]
		h.nextCreateFailures = h.nextCreateFailures[1:]
		injected = &f
	}
	if injected != nil && !injected.persistCreate {
		writeProblem(w, injected.status, injected.problemType, "Injected failure", injected.detail)
		return
	}

	idemSlot := "POST:/resources:" + idemKey
	if prev, exists := h.idempotency[idemSlot]; exists {
		if prev.fingerprint != string(body) {
			writeProblem(w, http.StatusConflict, hostv1.ProblemIdempotencyConflict, "Idempotency Conflict", "Idempotency-Key reused with different payload")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(prev.status)
		_, _ = w.Write(prev.body)
		return
	}

	support, ok := h.forms[req.Form]
	if !ok {
		writeProblem(w, http.StatusUnprocessableEntity, hostv1.ProblemInvalidSpec, "Unsupported Form", "Form is not supported by this Host")
		return
	}
	if req.PrivateInputs != nil && (!h.cfg.privateInputs || !support.PrivateInputs) {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Private Inputs Unsupported", "Host or Form does not support privateInputs")
		return
	}
	for _, existing := range h.resources {
		if existing.Form == req.Form && existing.Name == req.Name {
			writeProblem(w, http.StatusConflict, hostv1.ProblemNameConflict, "Name Conflict", "A resource with this form and name already exists")
			return
		}
	}

	var billing *hostv1.ResourceBilling
	if h.cfg.settlement != nil {
		if req.Settlement == nil {
			writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Missing Settlement", "Settlement offering is required")
			return
		}
		offering, found := h.findOfferingLocked(req.Settlement.Offering.ID, req.Settlement.Offering.Revision)
		if !found || offering.Form != req.Form {
			writeProblem(w, http.StatusConflict, hostv1.ProblemOfferingChanged, "Invalid Offering", "Offering not found for form")
			return
		}
		if offering.Pricing == "free" && req.Settlement.AllowanceID != nil {
			writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid Allowance", "Free offering does not accept an allowanceId")
			return
		}
		if (offering.Pricing == "metered" || offering.Pricing == "included") && (req.Settlement.AllowanceID == nil || *req.Settlement.AllowanceID == "") {
			writeProblem(w, http.StatusPaymentRequired, hostv1.ProblemPaymentRequired, "Payment Required", "Paid offering requires an allowanceId")
			return
		}
		var allowanceCopy *string
		if req.Settlement.AllowanceID != nil {
			v := *req.Settlement.AllowanceID
			allowanceCopy = &v
		}
		billing = &hostv1.ResourceBilling{
			Offering:         req.Settlement.Offering,
			AllowanceID:      allowanceCopy,
			ExitGraceSeconds: offering.ExitGraceSeconds,
		}
	} else if req.Settlement != nil {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Settlement Unsupported", "Host does not advertise settlement")
		return
	}

	h.nextUID++
	uid := fmt.Sprintf("res-%d", h.nextUID)
	h.nextOpID++
	opID := fmt.Sprintf("op-%d", h.nextOpID)
	ts := nowTimestamp()

	var inputsCopy map[string]string
	if req.PrivateInputs != nil {
		inputsCopy = maps.Clone(*req.PrivateInputs)
		h.privateInputs[uid] = inputsCopy
		h.privateInputsHist[uid] = append(h.privateInputsHist[uid], maps.Clone(inputsCopy))
	}

	observed := map[string]any{}
	output := map[string]any{}
	var opErr *hostv1.OperationError
	if h.nextOpFailure != nil {
		opErr = h.nextOpFailure
		h.nextOpFailure = nil
	} else if h.opErrorHook != nil {
		opErr = h.opErrorHook("create", req.Form, req.Name, req.Spec, inputsCopy)
	}
	if opErr == nil && h.cfg.outputGenerator != nil {
		obs, out, genErr := h.cfg.outputGenerator(req.Form, req.Name, uid, req.Spec, inputsCopy)
		if genErr != nil {
			opErr = genErr
		} else {
			if obs != nil {
				observed = obs
			}
			if out != nil {
				output = out
			}
		}
	}

	var refCopy *string
	if req.ClientReference != nil {
		v := *req.ClientReference
		refCopy = &v
	}

	res := hostv1.Resource{
		UID:             uid,
		Form:            req.Form,
		Name:            req.Name,
		ClientReference: refCopy,
		Generation:      1,
		ObservedAt:      &ts,
		Spec:            cloneMap(req.Spec),
		Observed:        observed,
		Output:          output,
		LastOperation:   opID,
		CreatedAt:       ts,
		Billing:         billing,
	}

	op := hostv1.Operation{
		ID:              opID,
		ResourceUID:     uid,
		ClientReference: refCopy,
		Action:          "create",
		Generation:      1,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}

	status := http.StatusOK
	if h.cfg.asyncPolls > 0 {
		status = http.StatusAccepted
		op.Status = "pending"
		op.Reconciling = true
		op.Effect = "unknown"
		res.Phase = "pending"
		finalStatus, finalEffect := "succeeded", "complete"
		if opErr != nil {
			finalStatus, finalEffect = "failed", "none"
		}
		h.operations[opID] = &pendingOp{
			op:             op,
			pollsRemaining: h.cfg.asyncPolls,
			finalStatus:    finalStatus,
			finalEffect:    finalEffect,
			finalError:     opErr,
		}
	} else if opErr != nil {
		op.Status = "failed"
		op.Effect = "none"
		op.Error = opErr
		res.Phase = "error"
		res.LastError = &hostv1.ResourceError{
			Code:    opErr.Code,
			Message: opErr.Message,
			Action:  "create",
			Effect:  "none",
			At:      ts,
		}
		h.operations[opID] = &pendingOp{op: op}
	} else {
		op.Status = "succeeded"
		op.Effect = "complete"
		res.Phase = "idle"
		res.Confirmed = &hostv1.ConfirmedState{Generation: 1, Spec: cloneMap(req.Spec)}
		h.operations[opID] = &pendingOp{op: op}
	}
	h.opOrder = append(h.opOrder, opID)
	h.resources[uid] = res
	h.resourceOrder = append(h.resourceOrder, uid)

	encoded, _ := strictjson.Marshal(op)
	h.idempotency[idemSlot] = idempotencyEntry{fingerprint: string(body), status: status, body: encoded}

	if injected != nil && injected.persistCreate {
		writeProblem(w, injected.status, injected.problemType, "Injected post-commit failure", injected.detail)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func (h *FakeHost) handleListResources(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := r.URL.Query()
	filterForm := q.Get("form")
	filterName := q.Get("name")
	filterPhase := q.Get("phase")
	filterRef := q.Get("clientReference")
	hasRef := q.Has("clientReference")

	items := make([]hostv1.Resource, 0, len(h.resources))
	for _, uid := range h.resourceOrder {
		res, ok := h.resources[uid]
		if !ok {
			continue
		}
		if filterForm != "" && res.Form != filterForm {
			continue
		}
		if filterName != "" && res.Name != filterName {
			continue
		}
		if filterPhase != "" && res.Phase != filterPhase {
			continue
		}
		if hasRef && (res.ClientReference == nil || *res.ClientReference != filterRef) {
			continue
		}
		items = append(items, cloneResource(res))
	}
	page := paginate(items, r, h.cfg.maxPageSize)
	writeJSON(w, http.StatusOK, page)
}

func (h *FakeHost) handleGetResource(w http.ResponseWriter, uid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	res, ok := h.resources[uid]
	if !ok {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Resource not found")
		return
	}
	writeJSON(w, http.StatusOK, cloneResource(res))
}

func (h *FakeHost) handleUpdateResource(w http.ResponseWriter, r *http.Request, uid string, body []byte) {
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Missing Idempotency-Key", "Idempotency-Key header is required")
		return
	}
	expGenHeader := r.Header.Get("Expected-Generation")
	expGen, err := strconv.ParseInt(expGenHeader, 10, 64)
	if err != nil || expGen < 1 {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid Expected-Generation", "Expected-Generation header is required")
		return
	}

	var req struct {
		Spec          map[string]any     `json:"spec"`
		PrivateInputs *map[string]string `json:"privateInputs"`
		Force         *bool              `json:"force"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || req.Spec == nil {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid request", "Invalid JSON update body")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	idemSlot := "PUT:/resources/" + uid + ":" + idemKey
	fingerprint := expGenHeader + ":" + string(body)
	res, ok := h.resources[uid]
	if !ok {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Resource not found")
		return
	}
	if prev, exists := h.idempotency[idemSlot]; exists {
		if prev.fingerprint != fingerprint {
			writeProblem(w, http.StatusConflict, hostv1.ProblemIdempotencyConflict, "Idempotency Conflict", "Idempotency-Key reused with different payload")
			return
		}
		if prev.status == http.StatusNoContent {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(prev.status)
		_, _ = w.Write(prev.body)
		return
	}
	if res.Generation != expGen {
		writeProblem(w, http.StatusPreconditionFailed, hostv1.ProblemGenerationMismatch, "Generation Mismatch", "Expected-Generation does not match current generation")
		return
	}
	support := h.forms[res.Form]
	if !support.Update {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Update Unsupported", "Form does not support in-place update")
		return
	}
	if req.PrivateInputs != nil && (!h.cfg.privateInputs || !support.PrivateInputs) {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Private Inputs Unsupported", "Host or Form does not support privateInputs")
		return
	}

	force := req.Force != nil && *req.Force
	oldSpecBytes, _ := strictjson.Marshal(res.Spec)
	newSpecBytes, _ := strictjson.Marshal(req.Spec)
	specEqual := bytes.Equal(oldSpecBytes, newSpecBytes)
	if specEqual && req.PrivateInputs == nil && !force {
		h.idempotency[idemSlot] = idempotencyEntry{fingerprint: fingerprint, status: http.StatusNoContent}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var deliveredInputs map[string]string
	if req.PrivateInputs != nil {
		deliveredInputs = maps.Clone(*req.PrivateInputs)
		h.privateInputs[uid] = deliveredInputs
		h.privateInputsHist[uid] = append(h.privateInputsHist[uid], maps.Clone(deliveredInputs))
	} else if existing, ok := h.privateInputs[uid]; ok {
		deliveredInputs = existing
	}

	var opErr *hostv1.OperationError
	if h.nextOpFailure != nil {
		opErr = h.nextOpFailure
		h.nextOpFailure = nil
	} else if h.opErrorHook != nil {
		opErr = h.opErrorHook("update", res.Form, res.Name, req.Spec, deliveredInputs)
	}

	observed := res.Observed
	output := res.Output
	if opErr == nil && h.cfg.outputGenerator != nil {
		obs, out, genErr := h.cfg.outputGenerator(res.Form, res.Name, uid, req.Spec, deliveredInputs)
		if genErr != nil {
			opErr = genErr
		} else {
			if obs != nil {
				observed = obs
			}
			if out != nil {
				output = out
			}
		}
	}

	h.nextOpID++
	opID := fmt.Sprintf("op-%d", h.nextOpID)
	ts := nowTimestamp()
	nextGen := res.Generation + 1
	res.Generation = nextGen
	res.Spec = cloneMap(req.Spec)
	res.ObservedAt = &ts
	res.LastOperation = opID

	op := hostv1.Operation{
		ID:              opID,
		ResourceUID:     uid,
		ClientReference: res.ClientReference,
		Action:          "update",
		Generation:      nextGen,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}

	status := http.StatusOK
	if h.cfg.asyncPolls > 0 {
		status = http.StatusAccepted
		op.Status = "pending"
		op.Reconciling = true
		op.Effect = "unknown"
		res.Phase = "pending"
		res.Observed = observed
		res.Output = output
		finalStatus, finalEffect := "succeeded", "complete"
		if opErr != nil {
			finalStatus, finalEffect = "failed", "none"
		}
		h.operations[opID] = &pendingOp{
			op:             op,
			pollsRemaining: h.cfg.asyncPolls,
			finalStatus:    finalStatus,
			finalEffect:    finalEffect,
			finalError:     opErr,
		}
	} else if opErr != nil {
		op.Status = "failed"
		op.Effect = "none"
		op.Error = opErr
		res.Phase = "error"
		res.LastError = &hostv1.ResourceError{
			Code:    opErr.Code,
			Message: opErr.Message,
			Action:  "update",
			Effect:  "none",
			At:      ts,
		}
		h.operations[opID] = &pendingOp{op: op}
	} else {
		op.Status = "succeeded"
		op.Effect = "complete"
		res.Phase = "idle"
		res.LastError = nil
		res.Observed = observed
		res.Output = output
		res.Confirmed = &hostv1.ConfirmedState{Generation: nextGen, Spec: cloneMap(req.Spec)}
		h.operations[opID] = &pendingOp{op: op}
	}
	h.opOrder = append(h.opOrder, opID)
	h.resources[uid] = res

	encoded, _ := strictjson.Marshal(op)
	h.idempotency[idemSlot] = idempotencyEntry{fingerprint: fingerprint, status: status, body: encoded}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func (h *FakeHost) handleUpdateBilling(w http.ResponseWriter, r *http.Request, uid string, body []byte) {
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Missing Idempotency-Key", "Idempotency-Key header is required")
		return
	}
	expGenHeader := r.Header.Get("Expected-Generation")
	expGen, err := strconv.ParseInt(expGenHeader, 10, 64)
	if err != nil || expGen < 1 {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid Expected-Generation", "Expected-Generation header is required")
		return
	}
	var req struct {
		AllowanceID *string             `json:"allowanceId"`
		Offering    *hostv1.OfferingRef `json:"offering"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid request", "Invalid JSON billing body")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.cfg.settlement == nil {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Settlement disabled")
		return
	}
	res, ok := h.resources[uid]
	if !ok {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Resource not found")
		return
	}
	idemSlot := "POST:/resources/" + uid + "/billing:" + idemKey
	fingerprint := expGenHeader + ":" + string(body)
	if prev, exists := h.idempotency[idemSlot]; exists {
		if prev.fingerprint != fingerprint {
			writeProblem(w, http.StatusConflict, hostv1.ProblemIdempotencyConflict, "Idempotency Conflict", "Idempotency-Key reused with different payload")
			return
		}
		writeJSON(w, http.StatusOK, cloneResource(res))
		return
	}
	if res.Generation != expGen {
		writeProblem(w, http.StatusPreconditionFailed, hostv1.ProblemGenerationMismatch, "Generation Mismatch", "Expected-Generation mismatch")
		return
	}
	offeringRef := hostv1.OfferingRef{}
	if res.Billing != nil {
		offeringRef = res.Billing.Offering
	}
	if req.Offering != nil {
		offeringRef = *req.Offering
	}
	offering, found := h.findOfferingLocked(offeringRef.ID, offeringRef.Revision)
	if !found || offering.Form != res.Form {
		writeProblem(w, http.StatusConflict, hostv1.ProblemOfferingChanged, "Invalid Offering", "Offering not found for form")
		return
	}
	if offering.Pricing == "free" && req.AllowanceID != nil {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid Allowance", "Free offering does not accept an allowanceId")
		return
	}
	if (offering.Pricing == "metered" || offering.Pricing == "included") && (req.AllowanceID == nil || *req.AllowanceID == "") {
		writeProblem(w, http.StatusPaymentRequired, hostv1.ProblemPaymentRequired, "Payment Required", "Paid offering requires an allowanceId")
		return
	}
	var allowanceCopy *string
	if req.AllowanceID != nil {
		v := *req.AllowanceID
		allowanceCopy = &v
	}
	res.Generation++
	if res.Confirmed != nil {
		res.Confirmed.Generation = res.Generation
	}
	res.Billing = &hostv1.ResourceBilling{
		Offering:         offeringRef,
		AllowanceID:      allowanceCopy,
		ExitGraceSeconds: offering.ExitGraceSeconds,
	}
	h.resources[uid] = res
	h.idempotency[idemSlot] = idempotencyEntry{fingerprint: fingerprint, status: http.StatusOK}
	writeJSON(w, http.StatusOK, cloneResource(res))
}

func (h *FakeHost) handleDeleteResource(w http.ResponseWriter, r *http.Request, uid string) {
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Missing Idempotency-Key", "Idempotency-Key header is required")
		return
	}
	expGenHeader := r.Header.Get("Expected-Generation")
	expGen, err := strconv.ParseInt(expGenHeader, 10, 64)
	if err != nil || expGen < 1 {
		writeProblem(w, http.StatusBadRequest, hostv1.ProblemInvalidRequest, "Invalid Expected-Generation", "Expected-Generation header is required")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	idemSlot := "DELETE:/resources/" + uid + ":" + idemKey
	if prev, exists := h.idempotency[idemSlot]; exists {
		if prev.fingerprint != expGenHeader {
			writeProblem(w, http.StatusConflict, hostv1.ProblemIdempotencyConflict, "Idempotency Conflict", "Idempotency-Key reused with different Expected-Generation")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(prev.status)
		_, _ = w.Write(prev.body)
		return
	}

	res, ok := h.resources[uid]
	if !ok {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Resource not found")
		return
	}
	if res.Generation != expGen {
		writeProblem(w, http.StatusPreconditionFailed, hostv1.ProblemGenerationMismatch, "Generation Mismatch", "Expected-Generation mismatch")
		return
	}

	h.nextOpID++
	opID := fmt.Sprintf("op-%d", h.nextOpID)
	ts := nowTimestamp()
	nextGen := res.Generation + 1
	op := hostv1.Operation{
		ID:              opID,
		ResourceUID:     uid,
		ClientReference: res.ClientReference,
		Action:          "delete",
		Generation:      nextGen,
		Status:          "succeeded",
		Effect:          "complete",
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}
	delete(h.resources, uid)
	h.operations[opID] = &pendingOp{op: op}
	h.opOrder = append(h.opOrder, opID)
	encoded, _ := strictjson.Marshal(op)
	h.idempotency[idemSlot] = idempotencyEntry{fingerprint: expGenHeader, status: http.StatusOK, body: encoded}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (h *FakeHost) handleListOperations(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := r.URL.Query()
	filterUID := q.Get("resourceUid")
	filterStatus := q.Get("status")
	filterRef := q.Get("clientReference")
	hasRef := q.Has("clientReference")

	items := make([]hostv1.Operation, 0, len(h.opOrder))
	for _, id := range h.opOrder {
		entry := h.operations[id]
		if entry == nil {
			continue
		}
		op := entry.op
		if filterUID != "" && op.ResourceUID != filterUID {
			continue
		}
		if filterStatus != "" && op.Status != filterStatus {
			continue
		}
		if hasRef && (op.ClientReference == nil || *op.ClientReference != filterRef) {
			continue
		}
		items = append(items, op)
	}
	page := paginate(items, r, h.cfg.maxPageSize)
	writeJSON(w, http.StatusOK, page)
}

func (h *FakeHost) handleGetOperation(w http.ResponseWriter, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.operations[id]
	if !ok {
		writeProblem(w, http.StatusNotFound, hostv1.ProblemNotFound, "Not Found", "Operation not found")
		return
	}
	if entry.op.Status == "pending" {
		if entry.pollsRemaining > 0 {
			entry.pollsRemaining--
		}
		if entry.pollsRemaining == 0 {
			ts := nowTimestamp()
			entry.op.Status = entry.finalStatus
			entry.op.Reconciling = false
			entry.op.Effect = entry.finalEffect
			entry.op.Error = entry.finalError
			entry.op.UpdatedAt = ts
			if res, exists := h.resources[entry.op.ResourceUID]; exists {
				if entry.finalStatus == "succeeded" {
					res.Phase = "idle"
					res.LastError = nil
					res.Confirmed = &hostv1.ConfirmedState{
						Generation: entry.op.Generation,
						Spec:       cloneMap(res.Spec),
					}
				} else if entry.finalError != nil {
					res.Phase = "error"
					res.LastError = &hostv1.ResourceError{
						Code:    entry.finalError.Code,
						Message: entry.finalError.Message,
						Action:  entry.op.Action,
						Effect:  entry.finalEffect,
						At:      ts,
					}
				}
				h.resources[entry.op.ResourceUID] = res
			}
		}
	}
	writeJSON(w, http.StatusOK, entry.op)
}

func (h *FakeHost) findOfferingLocked(id, rev string) (hostv1.Offering, bool) {
	for _, o := range h.offerings {
		if o.ID == id && o.Revision == rev {
			return o, true
		}
	}
	return hostv1.Offering{}, false
}

func paginate[T any](items []T, r *http.Request, maxPageSize int64) hostv1.Page[T] {
	limit := int(maxPageSize)
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 && int64(n) <= maxPageSize {
			limit = n
		}
	}
	offset := 0
	if rawCursor := r.URL.Query().Get("cursor"); rawCursor != "" {
		if n, err := strconv.Atoi(rawCursor); err == nil && n >= 0 {
			offset = n
		}
	}
	if offset >= len(items) {
		return hostv1.Page[T]{Items: []T{}, NextCursor: nil}
	}
	end := min(offset+limit, len(items))
	var next *string
	if end < len(items) {
		c := strconv.Itoa(end)
		next = &c
	}
	return hostv1.Page[T]{Items: items[offset:end], NextCursor: next}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := strictjson.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeProblem(w http.ResponseWriter, status int, kind hostv1.ProblemType, title, detail string) {
	doc := map[string]any{
		"type":   string(kind),
		"title":  title,
		"status": status,
		"detail": detail,
	}
	data, _ := strictjson.Marshal(doc)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func nowTimestamp() string {
	return time.Now().UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	data, err := strictjson.Marshal(in)
	if err != nil {
		return maps.Clone(in)
	}
	decoded, err := strictjson.Decode(data)
	if err != nil {
		return maps.Clone(in)
	}
	out, ok := decoded.(map[string]any)
	if !ok {
		return maps.Clone(in)
	}
	return out
}

func cloneResource(r hostv1.Resource) hostv1.Resource {
	r.Spec = cloneMap(r.Spec)
	r.Observed = cloneMap(r.Observed)
	r.Output = cloneMap(r.Output)
	if r.Confirmed != nil {
		c := *r.Confirmed
		c.Spec = cloneMap(c.Spec)
		r.Confirmed = &c
	}
	if r.ClientReference != nil {
		v := *r.ClientReference
		r.ClientReference = &v
	}
	if r.ObservedAt != nil {
		v := *r.ObservedAt
		r.ObservedAt = &v
	}
	if r.LastError != nil {
		e := *r.LastError
		r.LastError = &e
	}
	if r.Billing != nil {
		b := *r.Billing
		if b.AllowanceID != nil {
			v := *b.AllowanceID
			b.AllowanceID = &v
		}
		if b.ExitDeadline != nil {
			v := *b.ExitDeadline
			b.ExitDeadline = &v
		}
		r.Billing = &b
	}
	return r
}
