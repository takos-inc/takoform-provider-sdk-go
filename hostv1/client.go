package hostv1

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	randv2 "math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

const (
	// DefaultMaxRetries is the recommended retry count for Takoform v1 reads
	// and idempotency-keyed mutations.
	DefaultMaxRetries = 5

	maxResponseBytes      = 8 << 20
	defaultMaxRetryAfter  = 30 * time.Second
	defaultInitialBackoff = 250 * time.Millisecond
	defaultMaxBackoff     = 8 * time.Second
)

var (
	ErrDiscoveryRequired     = errors.New("takoform v1: successful discovery is required")
	ErrDiscoveryRootMismatch = errors.New("takoform v1: discovered API root differs from the configured root")
)

// Client negotiates one Host's API root and is safe for concurrent use. When
// Options.MaxRetries > 0, reads (GET/HEAD) and idempotency-keyed mutations are
// retried on HTTP 429/502/503/504 and retryable transport errors reusing the
// exact Idempotency-Key and Expected-Generation. Mutations without an
// Idempotency-Key are never retried.
type Client struct {
	endpoint   string
	token      string
	httpClient *http.Client
	options    Options

	mu        sync.RWMutex
	discovery *discoveredHost
}

type discoveredHost struct {
	base            string
	maxRequestBytes int64
	maxPageSize     int64
	bearer          bool
	publicForms     bool
	publicOfferings bool
}

// New constructs a client with an optional loopback policy. The supplied HTTP
// client is copied so redirects are disabled without changing its other users.
// Authentication on the copied client uses only the configured Bearer token.
func New(endpoint, token string, httpClient *http.Client, options ...Options) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	clientCopy := *httpClient
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	clientCopy.Jar = nil
	c := &Client{endpoint: endpoint, token: token, httpClient: &clientCopy}
	for _, option := range options {
		c.options = option
	}
	return c
}

// Discover reads public discovery at the endpoint's origin. API requests use
// the latest successfully validated root.
func (c *Client) Discover(ctx context.Context) (Discovery, error) {
	return c.discover(ctx, "")
}

// DiscoverAtRoot checks the discovered root against the caller's exact root
// before enabling API requests, including when both roots share an origin.
func (c *Client) DiscoverAtRoot(ctx context.Context, expectedRoot string) (Discovery, error) {
	if expectedRoot == "" {
		return Discovery{}, ErrDiscoveryRootMismatch
	}
	return c.discover(ctx, expectedRoot)
}

func (c *Client) discover(ctx context.Context, expectedRoot string) (Discovery, error) {
	if err := ctx.Err(); err != nil {
		return Discovery{}, err
	}

	origin, err := parseExactURL(c.endpoint, c.options.AllowInsecureLoopback, false)
	if err != nil {
		return Discovery{}, err
	}
	r, err := c.doWithRetry(ctx, request{method: http.MethodGet, access: public}, origin.Scheme+"://"+origin.Host+DiscoveryPath, false)
	if err != nil {
		return Discovery{}, err
	}
	if r.status != http.StatusOK {
		err := error(r.problem())
		if r.retriesExhausted {
			err = &retriesExhaustedError{cause: err}
		}
		return Discovery{}, err
	}
	var d Discovery
	if err := r.decode(&d); err != nil {
		return Discovery{}, err
	}
	if err := validateDiscoveryExtensions(d.Extensions); err != nil {
		return Discovery{}, err
	}

	base, err := parseExactURL(d.BaseURL, c.options.AllowInsecureLoopback, false)
	if err != nil || strings.HasSuffix(d.BaseURL, "/") || !sameOrigin(origin, base) {
		return Discovery{}, errors.New("takoform v1: invalid discovery baseUrl")
	}
	if d.API != APIVersion {
		return Discovery{}, errors.New("takoform v1: unexpected discovery api")
	}
	bearer := slices.ContainsFunc(d.Authentication.Schemes, func(scheme string) bool {
		return strings.EqualFold(scheme, "Bearer")
	})
	if d.Login && !slices.Contains(d.Authentication.Schemes, "Bearer") {
		return Discovery{}, errors.New("takoform v1: direct login requires an advertised Bearer scheme")
	}
	if expectedRoot != "" && d.BaseURL != expectedRoot {
		return Discovery{}, ErrDiscoveryRootMismatch
	}
	validated := &discoveredHost{
		base: d.BaseURL, bearer: bearer, maxRequestBytes: d.Limits.MaxRequestBytes,
		maxPageSize: d.Limits.MaxPageSize, publicForms: d.PublicForms,
		publicOfferings: d.Settlement != nil && d.Settlement.PublicOfferings,
	}
	c.mu.Lock()
	c.discovery = validated
	c.mu.Unlock()
	return d, nil
}

type access uint8

const (
	protected access = iota
	public
	formsCatalog
	offeringsCatalog
)

type request struct {
	method, path            string
	query                   url.Values
	access                  access
	input                   any
	key                     string
	generation              *int64
	paymentCredential       string
	body                    []byte
	bearer                  string
	mutation                bool
	idempotencyOptional     bool
	trackAmbiguousTransport bool
}

type response struct {
	status           int
	header           http.Header
	body             []byte
	target           *url.URL
	retriesExhausted bool
}

func (r response) decode(out any) error {
	media, params, err := mime.ParseMediaType(r.header.Get("Content-Type"))
	if err != nil || media != "application/json" ||
		params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
		return errors.New("takoform v1: expected application/json response")
	}
	if err := decodeWire(r.body, out, r.target.Scheme == "http"); err != nil {
		return fmt.Errorf("takoform v1: malformed response: %w", err)
	}
	return nil
}

func (c *Client) api(ctx context.Context, req request, out any, statuses ...int) (response, error) {
	c.mu.RLock()
	host := c.discovery
	c.mu.RUnlock()
	if host == nil {
		return response{}, ErrDiscoveryRequired
	}

	req.mutation = !isReadMethod(req.method)
	if req.mutation && req.access != public && !req.idempotencyOptional && !idempotencyPattern.MatchString(req.key) {
		return response{}, errors.New("takoform v1: invalid Idempotency-Key")
	}
	if req.generation != nil && !validGeneration(*req.generation) {
		return response{}, errors.New("takoform v1: invalid Expected-Generation")
	}
	if req.paymentCredential != "" && !validHeaderValue(req.paymentCredential) {
		return response{}, errors.New("takoform v1: invalid Payment-Credential")
	}
	isPublic := req.access == public || req.access == formsCatalog && host.publicForms ||
		req.access == offeringsCatalog && host.publicOfferings
	needAuth := !isPublic && host.bearer
	if req.input != nil {
		var err error
		req.body, err = strictjson.Marshal(req.input)
		if err != nil {
			return response{}, errors.New("takoform v1: request is not valid JSON")
		}
		if int64(len(req.body)) > host.maxRequestBytes {
			return response{}, errors.New("takoform v1: request exceeds advertised maxRequestBytes")
		}
	}
	if limit := req.query.Get("limit"); limit != "" {
		n, _ := strconv.ParseInt(limit, 10, 64) // validated by pageQuery
		if n > host.maxPageSize {
			return response{}, errors.New("takoform v1: limit exceeds advertised maxPageSize")
		}
	}
	target := host.base + req.path
	if query := req.query.Encode(); query != "" {
		target += "?" + query
	}

	r, err := c.doWithRetry(ctx, req, target, needAuth)
	if err != nil {
		return response{}, err
	}
	if !slices.Contains(statuses, r.status) {
		err := error(r.problem())
		if r.retriesExhausted {
			err = &retriesExhaustedError{cause: err}
		}
		return response{}, err
	}
	if r.status == http.StatusNoContent && len(r.body) != 0 {
		return response{}, errors.New("takoform v1: unexpected body on HTTP 204")
	}
	if out != nil && r.status != http.StatusNoContent {
		if err := r.decode(out); err != nil {
			return response{}, err
		}
	}
	return r, nil
}

func (c *Client) resolveBearerToken() (string, error) {
	token := c.token
	if c.options.TokenSource != nil {
		var err error
		token, err = c.options.TokenSource()
		if err != nil {
			return "", fmt.Errorf("takoform v1: bearer token source failed: %w", err)
		}
	}
	if token != "" && !bearerPattern.MatchString(token) {
		return "", errors.New("takoform v1: invalid Bearer token")
	}
	return token, nil
}

func isReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func isRetryableRequest(req request) bool {
	if isReadMethod(req.method) {
		return true
	}
	// STRICT RED LINE: never retry mutations without a valid Idempotency-Key.
	return req.key != "" && idempotencyPattern.MatchString(req.key)
}

func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, // 429
		http.StatusBadGateway,         // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout:     // 504
		return true
	default:
		return false
	}
}

// IsTLSOrCertError reports TLS handshake or X.509 certificate verification
// errors that should not be retried or replayed.
func IsTLSOrCertError(err error) bool {
	if err == nil {
		return false
	}
	var (
		certVerify  *tls.CertificateVerificationError
		recordHdr   tls.RecordHeaderError
		alertErr    tls.AlertError
		unknownAuth x509.UnknownAuthorityError
		hostErr     x509.HostnameError
		certInvalid x509.CertificateInvalidError
		sysRoots    x509.SystemRootsError
		constraint  x509.ConstraintViolationError
		insecureAlg x509.InsecureAlgorithmError
		unhandled   x509.UnhandledCriticalExtension
	)
	return errors.As(err, &certVerify) ||
		errors.As(err, &recordHdr) ||
		errors.As(err, &alertErr) ||
		errors.As(err, &unknownAuth) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &sysRoots) ||
		errors.As(err, &constraint) ||
		errors.As(err, &insecureAlg) ||
		errors.As(err, &unhandled)
}

// IsRetryableTransportError reports whether err is a transient network/transport
// error safe to retry for reads and idempotency-keyed mutations. It always
// returns false on context cancellation/deadline, TLS/X.509 verification errors,
// and non-transport errors.
func IsRetryableTransportError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if !IsTransportError(err) || IsTLSOrCertError(err) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return true
		}
		if tempErr, ok := any(netErr).(interface{ Temporary() bool }); ok && tempErr.Temporary() {
			return true
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() || opErr.Temporary() {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, substr := range []string{
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"server closed idle connection",
		"use of closed network connection",
		"http2: client connection lost",
		"http2: server sent goaway",
		"stream error:",
	} {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

// MaxRetryAfter returns the effective upper bound on Retry-After waits
// enforced by this client (Options.MaxRetryAfter, or 30s by default).
func (c *Client) MaxRetryAfter() time.Duration {
	return c.maxRetryAfter()
}

func (c *Client) maxRetryAfter() time.Duration {
	if c.options.MaxRetryAfter > 0 {
		return c.options.MaxRetryAfter
	}
	return defaultMaxRetryAfter
}

func (c *Client) backoffCeiling(attempt int) time.Duration {
	base := c.options.InitialBackoff
	if base <= 0 {
		base = defaultInitialBackoff
	}
	maxCap := c.options.MaxBackoff
	if maxCap <= 0 {
		maxCap = defaultMaxBackoff
	}
	if maxRetryAfter := c.maxRetryAfter(); maxCap > maxRetryAfter {
		maxCap = maxRetryAfter
	}
	if maxCap <= 0 {
		return 0
	}
	capDelay := base
	shift := min(max(attempt, 0), 6)
	for range shift {
		if capDelay >= maxCap/2 {
			capDelay = maxCap
			break
		}
		capDelay *= 2
	}
	if capDelay > maxCap {
		capDelay = maxCap
	}
	return capDelay
}

func (c *Client) backoffDelay(attempt int) time.Duration {
	capDelay := c.backoffCeiling(attempt)
	if capDelay <= 0 {
		return 0
	}
	// Full jitter: uniform in [0, capDelay], guarding against int64 overflow.
	if capDelay == time.Duration(math.MaxInt64) {
		return time.Duration(randv2.Int64N(math.MaxInt64))
	}
	return time.Duration(randv2.Int64N(int64(capDelay) + 1))
}

func (c *Client) retryDelay(problem *ProblemError, attempt int) (time.Duration, bool) {
	if problem == nil {
		return 0, false
	}
	maxDelay := c.maxRetryAfter()
	if problem.HasRetryAfter {
		if problem.RetryAfter > maxDelay {
			return 0, false
		}
		return max(0, problem.RetryAfter), true
	}
	return c.backoffDelay(attempt), true
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (c *Client) doWithRetry(ctx context.Context, req request, target string, needAuth bool) (response, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return response{}, err
		}
		if needAuth {
			token, err := c.resolveBearerToken()
			if err != nil {
				return response{}, err
			}
			req.bearer = token
		} else {
			req.bearer = ""
		}
		r, err := c.do(ctx, req, target)
		if err != nil {
			if c.options.MaxRetries > 0 && isRetryableRequest(req) && IsRetryableTransportError(ctx, err) {
				if attempt >= c.options.MaxRetries {
					return response{}, &retriesExhaustedError{cause: err}
				}
				if waitErr := sleepWithContext(ctx, c.backoffDelay(attempt)); waitErr != nil {
					return response{}, waitErr
				}
				continue
			}
			return response{}, err
		}
		if c.options.MaxRetries > 0 && isRetryableRequest(req) && isRetryableStatus(r.status) {
			if attempt >= c.options.MaxRetries {
				r.retriesExhausted = true
				return r, nil
			}
			delay, ok := c.retryDelay(r.problem(), attempt)
			if !ok {
				return r, nil
			}
			if waitErr := sleepWithContext(ctx, delay); waitErr != nil {
				return response{}, waitErr
			}
			continue
		}
		return r, nil
	}
}

func (c *Client) do(ctx context.Context, req request, target string) (response, error) {
	var body io.Reader
	if req.body != nil {
		body = bytes.NewReader(req.body)
	} else if req.mutation {
		// A non-rewindable body also prevents transport replay of empty
		// mutations. Decoded content still has zero octets.
		body = emptyReader{}
	}
	r, err := http.NewRequestWithContext(ctx, req.method, target, body)
	if err != nil {
		return response{}, errors.New("takoform v1: invalid request target")
	}
	r.GetBody = nil
	r.Header.Set("Accept", "application/json")
	if req.body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if req.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+req.bearer)
	}
	if req.key != "" {
		r.Header.Set("Idempotency-Key", req.key)
	}
	if req.generation != nil {
		r.Header.Set("Expected-Generation", strconv.FormatInt(*req.generation, 10))
	}
	if req.paymentCredential != "" {
		r.Header.Set("Payment-Credential", req.paymentCredential)
	}
	res, err := c.httpClient.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return response{}, ctx.Err()
		}
		return response{}, wrapTransportError(req, fmt.Errorf("takoform v1: HTTP request failed: %w", err), true)
	}
	defer res.Body.Close()
	if res.ContentLength > maxResponseBytes {
		return response{}, wrapTransportError(req, errors.New("takoform v1: response exceeds 8 MiB"), false)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return response{}, ctx.Err()
		}
		return response{}, wrapTransportError(req, fmt.Errorf("takoform v1: failed to read response: %w", err), true)
	}
	if len(data) > maxResponseBytes {
		return response{}, wrapTransportError(req, errors.New("takoform v1: response exceeds 8 MiB"), false)
	}
	return response{status: res.StatusCode, header: res.Header, body: data, target: r.URL}, nil
}

type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, io.EOF }

func validHeaderValue(value string) bool {
	if strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r < ' ' || r > '~' {
			return false
		}
	}
	return true
}

type queryFilter struct {
	name, value, rule string
}

func pageQuery(page PageOptions, filters ...queryFilter) (url.Values, error) {
	query := make(url.Values, 2+len(filters))
	if page.Limit != 0 {
		if !validPositiveInteger(page.Limit) {
			return nil, errors.New("takoform v1: invalid page limit")
		}
		query.Set("limit", strconv.FormatInt(page.Limit, 10))
	}
	if page.Cursor != nil {
		if !utf8.ValidString(*page.Cursor) {
			return nil, errors.New("takoform v1: invalid page cursor")
		}
		query.Set("cursor", *page.Cursor)
	}
	for _, filter := range filters {
		if filter.value == "" {
			continue
		}
		if !validString(filter.rule, filter.value, false) {
			return nil, fmt.Errorf("takoform v1: invalid %s filter", filter.name)
		}
		query.Set(filter.name, filter.value)
	}
	return query, nil
}

func listPage[T any](ctx context.Context, c *Client, path string, access access, page PageOptions, ref *string, filters ...queryFilter) (Page[T], error) {
	query, err := pageQuery(page, filters...)
	if err != nil {
		return Page[T]{}, err
	}
	if ref != nil {
		if !validString("reference", *ref, false) {
			return Page[T]{}, errors.New("takoform v1: invalid clientReference filter")
		}
		query.Set("clientReference", *ref)
	}
	var result Page[T]
	_, err = c.api(ctx, request{method: http.MethodGet, path: path, access: access, query: query}, &result, http.StatusOK)
	if err != nil {
		return Page[T]{}, err
	}
	return result, nil
}

func (c *Client) Me(ctx context.Context) (PrincipalInfo, error) {
	var result PrincipalInfo
	_, err := c.api(ctx, request{method: http.MethodGet, path: "/me"}, &result, http.StatusOK)
	return result, err
}

func (c *Client) ListForms(ctx context.Context, page PageOptions) (Page[FormSupport], error) {
	return listPage[FormSupport](ctx, c, "/forms", formsCatalog, page, nil)
}

// ListAllForms traverses the catalog until the Host returns a null cursor.
func (c *Client) ListAllForms(ctx context.Context) ([]FormSupport, error) {
	return c.collectForms(ctx, "")
}

// GetFormSupport looks up one exact Form identity in the catalog.
func (c *Client) GetFormSupport(ctx context.Context, formURL string) (FormSupport, error) {
	if err := ValidateExactURL(formURL, false); err != nil {
		return FormSupport{}, err
	}
	forms, err := c.collectForms(ctx, formURL)
	if err != nil {
		return FormSupport{}, err
	}
	if len(forms) == 0 {
		return FormSupport{}, &ProblemError{StatusCode: http.StatusNotFound, Type: ProblemNotFound}
	}
	return forms[0], nil
}

func collectPages[T any](ctx context.Context, fetch func(PageOptions) (Page[T], error)) ([]T, error) {
	items := []T{}
	seen := make(map[string]bool)
	var page PageOptions
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := fetch(page)
		if err != nil {
			return nil, err
		}
		items = append(items, result.Items...)
		if result.NextCursor == nil {
			return items, nil
		}
		if seen[*result.NextCursor] {
			return nil, errors.New("takoform v1: repeated pagination cursor")
		}
		seen[*result.NextCursor] = true
		page.Cursor = result.NextCursor
	}
}

func (c *Client) collectForms(ctx context.Context, formURL string) ([]FormSupport, error) {
	forms := []FormSupport{}
	seen := make(map[string]bool)
	var page PageOptions
	for {
		result, err := listPage[FormSupport](ctx, c, "/forms", formsCatalog, page, nil, queryFilter{"form", formURL, "exact"})
		if err != nil {
			return nil, err
		}
		if formURL == "" {
			forms = append(forms, result.Items...)
		} else {
			for _, item := range result.Items {
				if item.Form == formURL {
					return []FormSupport{item}, nil
				}
			}
		}
		if result.NextCursor == nil {
			return forms, nil
		}
		if seen[*result.NextCursor] {
			return nil, errors.New("takoform v1: repeated forms cursor")
		}
		page.Cursor = result.NextCursor
		seen[*page.Cursor] = true
	}
}
