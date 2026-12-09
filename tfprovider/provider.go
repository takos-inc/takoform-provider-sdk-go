// Package tfprovider implements the shared Terraform/OpenTofu Plugin Framework
// engine for Takoform v1 (takoform.com/v1) providers.
package tfprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

const (
	EnvEndpoint              = "TAKOFORM_ENDPOINT"
	EnvHostAPIRoot           = "TAKOFORM_HOST_API_ROOT"
	EnvToken                 = "TAKOFORM_TOKEN"
	EnvTokenFile             = "TAKOFORM_TOKEN_FILE"
	EnvSettlementAllowanceID = "TAKOFORM_ALLOWANCE_ID"
	EnvAllowInsecureLoopback = "TAKOFORM_ALLOW_INSECURE_LOOPBACK"

	schemaVersion int64 = 1

	defaultResourceAPITimeout        = 12 * time.Minute
	discoveryTimeout                 = 30 * time.Second
	resourceAPIResponseHeaderTimeout = 30 * time.Second
)

var bearerTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// ProviderSpec configures a Takoform v1 Terraform/OpenTofu provider built with
// this SDK.
type ProviderSpec struct {
	// TypeName is the provider's Terraform type prefix (e.g. "takoform" or "edge").
	TypeName string
	// Version is the provider build version reported in Metadata.
	Version string
	// Description is the plain-text provider schema description.
	Description string
	// MarkdownDescription is the optional Markdown provider schema description.
	MarkdownDescription string
	// Forms registers typed resources as "<TypeName>_<form.TypeSuffix()>".
	Forms []TypedForm
	// IncludeGenericResource registers the generic "<TypeName>_resource" resource
	// for managing arbitrary Takoform v1 Form URLs.
	IncludeGenericResource bool
	// IncludeDataSources registers "<TypeName>_host", "<TypeName>_offering",
	// and "<TypeName>_resource" read-only data sources.
	IncludeDataSources bool
}

type sdkProvider struct {
	spec       ProviderSpec
	httpClient *http.Client
}

type providerConfigModel struct {
	Endpoint              types.String `tfsdk:"endpoint"`
	HostAPIRoot           types.String `tfsdk:"host_api_root"`
	Token                 types.String `tfsdk:"token"`
	TokenFile             types.String `tfsdk:"token_file"`
	SettlementAllowanceID types.String `tfsdk:"settlement_allowance_id"`
	AllowInsecureLoopback types.Bool   `tfsdk:"allow_insecure_loopback"`
}

type offeringRevisionKey struct {
	id       string
	revision string
}

type offeringFlight struct {
	done     chan struct{}
	offering hostv1.Offering
	err      error
}

type formSupportFlight struct {
	done    chan struct{}
	support hostv1.FormSupport
	err     error
}

type providerData struct {
	client                *hostv1.Client
	discovery             hostv1.Discovery
	settlementAllowanceID string

	offeringMu      sync.RWMutex
	offeringCache   map[offeringRevisionKey]*hostv1.Offering
	offeringFlights map[offeringRevisionKey]*offeringFlight

	formSupportMu      sync.RWMutex
	formSupportCache   map[string]*hostv1.FormSupport
	formSupportFlights map[string]*formSupportFlight
}

var _ provider.Provider = (*sdkProvider)(nil)

// New returns a Terraform Plugin Framework provider factory for spec using the
// default hardened HTTP client.
func New(spec ProviderSpec) func() provider.Provider {
	return NewWithHTTPClient(spec, newResourceAPIHTTPClient())
}

// NewWithHTTPClient returns a provider factory using the supplied HTTP client.
// The client is passed through hostv1.New, which copies it and disables redirects.
func NewWithHTTPClient(spec ProviderSpec, httpClient *http.Client) func() provider.Provider {
	specCopy := spec
	if len(spec.Forms) > 0 {
		specCopy.Forms = append([]TypedForm(nil), spec.Forms...)
	}
	return func() provider.Provider {
		client := httpClient
		if client == nil {
			client = newResourceAPIHTTPClient()
		}
		return &sdkProvider{spec: specCopy, httpClient: client}
	}
}

func newResourceAPIHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = resourceAPIResponseHeaderTimeout
	return &http.Client{
		Transport: transport,
		Timeout:   defaultResourceAPITimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (p *sdkProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = p.spec.TypeName
	resp.Version = p.spec.Version
}

func (p *sdkProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	desc := p.spec.Description
	if desc == "" {
		desc = "Takoform v1 (takoform.com/v1) Provider."
	}
	mdDesc := p.spec.MarkdownDescription
	if mdDesc == "" {
		mdDesc = desc
	}
	resp.Schema = schema.Schema{
		Description:         desc,
		MarkdownDescription: mdDesc,
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional:            true,
				Description:         "Exact Takoform v1 Host origin (for example https://host.example) with no path, query, fragment, or userinfo. Required via this attribute or " + EnvEndpoint + ".",
				MarkdownDescription: "Exact Takoform v1 Host origin (for example `https://host.example`) with no path, query, fragment, or userinfo. Required via this attribute or `" + EnvEndpoint + "`.",
			},
			"host_api_root": schema.StringAttribute{
				Optional:            true,
				Description:         "Optional exact Host API base URL without a trailing slash, sharing the same origin as endpoint. When set, it must match the Host discovery baseUrl. May also be set via " + EnvHostAPIRoot + ".",
				MarkdownDescription: "Optional exact Host API base URL without a trailing slash, sharing the same origin as `endpoint`. When set, it must match the Host discovery `baseUrl`. May also be set via `" + EnvHostAPIRoot + "`.",
			},
			"token": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				Description:         "Static Bearer token for authenticating with the Host. May also be set via " + EnvToken + "; mutually exclusive with token_file and " + EnvTokenFile + ".",
				MarkdownDescription: "Static Bearer token for authenticating with the Host. May also be set via `" + EnvToken + "`; mutually exclusive with `token_file` and `" + EnvTokenFile + "`.",
			},
			"token_file": schema.StringAttribute{
				Optional:            true,
				Description:         "Path to a private 0600 regular file containing a Bearer token, re-read on every authenticated Host request (POSIX only). May also be set via " + EnvTokenFile + "; mutually exclusive with token and " + EnvToken + ".",
				MarkdownDescription: "Path to a private `0600` regular file containing a Bearer token, re-read on every authenticated Host request (POSIX only). May also be set via `" + EnvTokenFile + "`; mutually exclusive with `token` and `" + EnvToken + "`.",
			},
			"settlement_allowance_id": schema.StringAttribute{
				Optional:            true,
				Description:         "Optional default Settlement Allowance ID used for paid (metered or included) Offerings when a resource omits allowance_id. Never injected for free Offerings. May also be set via " + EnvSettlementAllowanceID + ".",
				MarkdownDescription: "Optional default Settlement Allowance ID used for paid (`metered` or `included`) Offerings when a resource omits `allowance_id`. Never injected for `free` Offerings. May also be set via `" + EnvSettlementAllowanceID + "`.",
			},
			"allow_insecure_loopback": schema.BoolAttribute{
				Optional:            true,
				Description:         "When true, allows plain http:// only for explicit IPv4, IPv6, or localhost loopback endpoints (such as http://127.0.0.1:8787). Non-loopback endpoints always require HTTPS. May also be set via " + EnvAllowInsecureLoopback + ".",
				MarkdownDescription: "When `true`, allows plain `http://` only for explicit IPv4, IPv6, or `localhost` loopback endpoints (such as `http://127.0.0.1:8787`). Non-loopback endpoints always require HTTPS. May also be set via `" + EnvAllowInsecureLoopback + "`.",
			},
		},
	}
}

func (p *sdkProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerConfigModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for name, value := range map[string]types.String{
		"endpoint":                cfg.Endpoint,
		"host_api_root":           cfg.HostAPIRoot,
		"token":                   cfg.Token,
		"token_file":              cfg.TokenFile,
		"settlement_allowance_id": cfg.SettlementAllowanceID,
	} {
		if value.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown Takoform provider configuration", name+" must be known during provider configuration")
		}
	}
	if cfg.AllowInsecureLoopback.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root("allow_insecure_loopback"), "Unknown loopback policy", "allow_insecure_loopback must be known during provider configuration")
	}
	if resp.Diagnostics.HasError() {
		return
	}

	endpoint := firstNonEmpty(cfg.Endpoint.ValueString(), os.Getenv(EnvEndpoint))
	if endpoint == "" {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Missing Takoform endpoint", "Set endpoint or "+EnvEndpoint+".")
		return
	}

	allowLoopback := false
	if !cfg.AllowInsecureLoopback.IsNull() {
		allowLoopback = cfg.AllowInsecureLoopback.ValueBool()
	} else if raw := strings.TrimSpace(os.Getenv(EnvAllowInsecureLoopback)); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("allow_insecure_loopback"), "Invalid "+EnvAllowInsecureLoopback, EnvAllowInsecureLoopback+" must be a boolean value (true/false/1/0).")
			return
		}
		allowLoopback = parsed
	}

	if err := validateEndpoint(endpoint, allowLoopback); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Invalid Takoform endpoint", err.Error())
		return
	}

	root := firstNonEmpty(cfg.HostAPIRoot.ValueString(), os.Getenv(EnvHostAPIRoot))
	if root != "" {
		if err := validateHostAPIRoot(endpoint, root, allowLoopback); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("host_api_root"), "Invalid Host API root", err.Error())
			return
		}
	}

	token := firstNonEmpty(cfg.Token.ValueString(), os.Getenv(EnvToken))
	tokenFile := firstNonEmpty(cfg.TokenFile.ValueString(), os.Getenv(EnvTokenFile))
	if token != "" && tokenFile != "" {
		resp.Diagnostics.AddAttributeError(path.Root("token_file"), "Conflicting token sources", "Configure either token or token_file, not both.")
		return
	}
	var tokenSource func() (string, error)
	if tokenFile != "" {
		var err error
		token, err = readBearerTokenFile(tokenFile)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("token_file"), "Invalid token file", "The configured bearer-token file is unavailable or insecure.")
			return
		}
		pathCopy := tokenFile
		tokenSource = func() (string, error) {
			return readBearerTokenFile(pathCopy)
		}
	}
	if token != "" && !bearerTokenPattern.MatchString(token) {
		resp.Diagnostics.AddAttributeError(path.Root("token"), "Invalid bearer token", "Use a valid Takoform bearer credential.")
		return
	}
	staticToken := token
	if tokenSource != nil {
		staticToken = ""
	}

	client := hostv1.New(endpoint, staticToken, p.httpClient, hostv1.Options{
		AllowInsecureLoopback: allowLoopback,
		TokenSource:           tokenSource,
		MaxRetries:            hostv1.DefaultMaxRetries,
	})
	discoveryCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	var (
		discovery hostv1.Discovery
		err       error
	)
	if root == "" {
		discovery, err = client.Discover(discoveryCtx)
	} else {
		discovery, err = client.DiscoverAtRoot(discoveryCtx, root)
	}
	if err != nil {
		resp.Diagnostics.AddError("Takoform v1 discovery failed", fmt.Sprintf("The configured Host did not provide the expected v1 API: %v", err))
		return
	}
	allowanceID := firstNonEmpty(cfg.SettlementAllowanceID.ValueString(), os.Getenv(EnvSettlementAllowanceID))
	data := &providerData{
		client:                client,
		discovery:             discovery,
		settlementAllowanceID: allowanceID,
		offeringCache:         make(map[offeringRevisionKey]*hostv1.Offering),
		formSupportCache:      make(map[string]*hostv1.FormSupport),
	}
	resp.ResourceData = data
	resp.DataSourceData = data
}

func (p *sdkProvider) Resources(context.Context) []func() resource.Resource {
	count := len(p.spec.Forms)
	if p.spec.IncludeGenericResource {
		count++
	}
	out := make([]func() resource.Resource, 0, count)
	for _, f := range p.spec.Forms {
		form := f
		typeName := p.spec.TypeName + "_" + form.TypeSuffix()
		out = append(out, func() resource.Resource {
			return &typedResource{typeName: typeName, form: form}
		})
	}
	if p.spec.IncludeGenericResource {
		typeName := p.spec.TypeName + "_resource"
		out = append(out, func() resource.Resource {
			return &genericResource{typeName: typeName}
		})
	}
	return out
}

func (p *sdkProvider) DataSources(context.Context) []func() datasource.DataSource {
	if !p.spec.IncludeDataSources {
		return nil
	}
	prefix := p.spec.TypeName
	return []func() datasource.DataSource{
		func() datasource.DataSource { return &hostDataSource{typeName: prefix + "_host"} },
		func() datasource.DataSource { return &offeringDataSource{typeName: prefix + "_offering"} },
		func() datasource.DataSource { return &resourceDataSource{typeName: prefix + "_resource"} },
	}
}

func (d *providerData) getFormSupport(ctx context.Context, formURL string) (hostv1.FormSupport, error) {
	for {
		d.formSupportMu.RLock()
		cached := d.formSupportCache[formURL]
		d.formSupportMu.RUnlock()
		if cached != nil {
			return *cached, nil
		}

		d.formSupportMu.Lock()
		if cached = d.formSupportCache[formURL]; cached != nil {
			d.formSupportMu.Unlock()
			return *cached, nil
		}
		if flight := d.formSupportFlights[formURL]; flight != nil {
			d.formSupportMu.Unlock()
			select {
			case <-flight.done:
				if flight.err == nil {
					return flight.support, nil
				}
				if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
					continue
				}
				return hostv1.FormSupport{}, flight.err
			case <-ctx.Done():
				return hostv1.FormSupport{}, ctx.Err()
			}
		}
		if d.formSupportFlights == nil {
			d.formSupportFlights = make(map[string]*formSupportFlight)
		}
		flight := &formSupportFlight{done: make(chan struct{})}
		d.formSupportFlights[formURL] = flight
		d.formSupportMu.Unlock()

		var (
			support hostv1.FormSupport
			err     error
		)
		func() {
			completed := false
			defer func() {
				d.formSupportMu.Lock()
				delete(d.formSupportFlights, formURL)
				if completed && err == nil {
					if d.formSupportCache == nil {
						d.formSupportCache = make(map[string]*hostv1.FormSupport)
					}
					stored := support
					d.formSupportCache[formURL] = &stored
				}
				flight.support = support
				if completed {
					flight.err = err
				} else {
					flight.err = errors.New("takoform v1: form support lookup aborted unexpectedly")
				}
				close(flight.done)
				d.formSupportMu.Unlock()
			}()
			support, err = d.client.GetFormSupport(ctx, formURL)
			completed = true
		}()
		return support, err
	}
}

func validateEndpoint(endpoint string, allowLoopback bool) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || strings.Contains(endpoint, "#") {
		return fmt.Errorf("endpoint must be an exact origin")
	}
	if err := hostv1.ValidateExactURL(strings.TrimSuffix(endpoint, "/")+"/provider-check", allowLoopback); err != nil {
		return fmt.Errorf("endpoint must be a valid HTTPS origin or an opted-in HTTP loopback origin")
	}
	return nil
}

func validateHostAPIRoot(endpoint, root string, allowLoopback bool) error {
	if strings.HasSuffix(root, "/") || hostv1.ValidateExactURL(root+"/provider-check", allowLoopback) != nil {
		return fmt.Errorf("host_api_root must be an exact API base URL without a trailing slash")
	}
	e, _ := url.Parse(endpoint)
	r, _ := url.Parse(root)
	if e == nil || r == nil || !strings.EqualFold(e.Scheme, r.Scheme) || !strings.EqualFold(e.Host, r.Host) {
		return fmt.Errorf("host_api_root must have the same origin as endpoint")
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func hostError(diags *diag.Diagnostics, summary string, err error) {
	var problem *hostv1.ProblemError
	if errors.As(err, &problem) {
		detail := err.Error()
		if problem.Type != "" {
			detail = fmt.Sprintf("%s (%s)", detail, problem.Type)
		}
		if problem.OperationID != "" {
			detail = fmt.Sprintf("%s [operationId=%s]", detail, problem.OperationID)
		}
		diags.AddError(summary, detail)
		return
	}
	diags.AddError(summary, err.Error())
}
