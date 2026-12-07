package tfprovider_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	resourceschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
	"github.com/takos-inc/takoform-provider-sdk-go/tfprovider"
)

const (
	emptyFormURL     = "https://forms.example/forms/EmptyBox/1.0.0/"
	mutableFormURL   = "https://forms.example/forms/AppService/1.0.0/"
	immutableFormURL = "https://forms.example/forms/ImmutableRelease/1.0.0/"
	genericFormURL   = "https://vendor.example/forms/ManagedCache/1.0.0/"
	immutableGenURL  = "https://vendor.example/forms/FrozenSnapshot/1.0.0/"
)

// emptyBoxForm exercises BaseTypedForm with zero spec attributes.
type emptyBoxForm struct {
	tfprovider.BaseTypedForm
}

func (emptyBoxForm) TypeSuffix() string  { return "empty_box" }
func (emptyBoxForm) FormURL() string     { return emptyFormURL }
func (emptyBoxForm) Description() string { return "Empty box test form." }

// appServiceForm exercises mutable TypedForm, RequiredKeys, DerivedOutputs,
// partial-unknown planning, and FieldRequiresReplace.
type appServiceForm struct {
	tfprovider.BaseTypedForm
}

var appServiceAttrs = map[string]resourceschema.Attribute{
	"parent":                  tfprovider.OptionalRefAttr("Immutable parent reference."),
	"image":                   tfprovider.StringAttr(true, "Mutable container image."),
	"enabled":                 resourceschema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true)},
	"vars_json":               tfprovider.JSONObjectAttr("Public variables."),
	"required_sensitive_vars": tfprovider.SetAttr(false, true, "Declared secret keys."),
}

var appServiceCodecOpts = []tfprovider.CodecOption{
	tfprovider.WithJSONObjectAttr("vars_json", "vars"),
}

func (appServiceForm) TypeSuffix() string  { return "app_service" }
func (appServiceForm) FormURL() string     { return mutableFormURL }
func (appServiceForm) Description() string { return "Mutable service form." }
func (appServiceForm) SpecAttributes() map[string]resourceschema.Attribute {
	return appServiceAttrs
}
func (appServiceForm) WireKeyForAttr(attrName string) string {
	if attrName == "vars_json" {
		return "vars"
	}
	return tfprovider.SnakeToCamel(attrName)
}
func (appServiceForm) PlanToWire(ctx context.Context, specVal attr.Value) (map[string]any, error) {
	obj, ok := specVal.(types.Object)
	if !ok {
		return nil, errors.New("expected spec object")
	}
	return tfprovider.ObjectToWire(ctx, obj, appServiceAttrs, appServiceCodecOpts...)
}
func (appServiceForm) ValidatePartial(ctx context.Context, specVal attr.Value) error {
	obj, ok := specVal.(types.Object)
	if !ok {
		return errors.New("expected spec object")
	}
	wire, err := tfprovider.PartialObjectToWire(ctx, obj, appServiceAttrs, "<unknown>", appServiceCodecOpts...)
	if err != nil {
		return err
	}
	if img, ok := wire["image"].(string); ok && img != "<unknown>" && strings.TrimSpace(img) == "" {
		return errors.New("image must not be empty")
	}
	return nil
}
func (appServiceForm) WireToState(ctx context.Context, wireSpec map[string]any) (attr.Value, error) {
	return tfprovider.WireToObject(ctx, wireSpec, appServiceAttrs, appServiceCodecOpts...)
}
func (appServiceForm) ValidateCreate(spec map[string]any) error {
	img, _ := spec["image"].(string)
	if strings.TrimSpace(img) == "" {
		return errors.New("image must not be empty")
	}
	return nil
}
func (appServiceForm) ValidateUpdate(prior, next map[string]any) error {
	if !tfprovider.JSONEqual(prior["parent"], next["parent"]) {
		return errors.New("parent is immutable")
	}
	return appServiceForm{}.ValidateCreate(next)
}
func (appServiceForm) FieldRequiresReplace(wireKey string) bool {
	return wireKey == "parent"
}
func (appServiceForm) PrivateInputs() tfprovider.PrivateInputsPolicy {
	return tfprovider.PrivateInputsPolicy{
		Supported:       true,
		ReplaceOnChange: false,
		RequiredKeys: func(spec map[string]any) ([]string, error) {
			raw, ok := spec["requiredSensitiveVars"].([]any)
			if !ok {
				return nil, nil
			}
			keys := make([]string, 0, len(raw))
			for _, item := range raw {
				if s, ok := item.(string); ok {
					keys = append(keys, s)
				}
			}
			return keys, nil
		},
	}
}
func (appServiceForm) DerivedOutputs() []tfprovider.DerivedOutput {
	return []tfprovider.DerivedOutput{
		{
			Name:      "endpoint_url",
			Attribute: resourceschema.StringAttribute{Computed: true, Description: "Derived endpoint URL."},
			Validate: func(res hostv1.Resource) error {
				raw, ok := res.Output["endpointUrl"]
				if !ok {
					return nil
				}
				s, ok := raw.(string)
				if !ok || !strings.HasPrefix(s, "https://") {
					return errors.New("output.endpointUrl must be an https:// URL")
				}
				return nil
			},
			Extract: func(res hostv1.Resource) attr.Value {
				if s, ok := res.Output["endpointUrl"].(string); ok {
					return types.StringValue(s)
				}
				return types.StringNull()
			},
		},
	}
}

// immutableReleaseForm exercises ReplaceOnChange = true for Write-Only secrets.
type immutableReleaseForm struct {
	tfprovider.BaseTypedForm
}

var immutableReleaseAttrs = map[string]resourceschema.Attribute{
	"artifact":                tfprovider.ArtifactAttr("Release artifact."),
	"required_sensitive_vars": tfprovider.SetAttr(false, true, "Declared secret keys."),
}

func (immutableReleaseForm) TypeSuffix() string  { return "immutable_release" }
func (immutableReleaseForm) FormURL() string     { return immutableFormURL }
func (immutableReleaseForm) Description() string { return "Immutable release form." }
func (immutableReleaseForm) SpecAttributes() map[string]resourceschema.Attribute {
	return immutableReleaseAttrs
}
func (immutableReleaseForm) PlanToWire(ctx context.Context, specVal attr.Value) (map[string]any, error) {
	obj, ok := specVal.(types.Object)
	if !ok {
		return nil, errors.New("expected spec object")
	}
	return tfprovider.ObjectToWire(ctx, obj, immutableReleaseAttrs)
}
func (immutableReleaseForm) WireToState(ctx context.Context, wireSpec map[string]any) (attr.Value, error) {
	return tfprovider.WireToObject(ctx, wireSpec, immutableReleaseAttrs)
}
func (immutableReleaseForm) FieldRequiresReplace(string) bool { return true }
func (immutableReleaseForm) PrivateInputs() tfprovider.PrivateInputsPolicy {
	return tfprovider.PrivateInputsPolicy{
		Supported:       true,
		ReplaceOnChange: true,
		RequiredKeys: func(spec map[string]any) ([]string, error) {
			raw, ok := spec["requiredSensitiveVars"].([]any)
			if !ok {
				return nil, nil
			}
			keys := make([]string, 0, len(raw))
			for _, item := range raw {
				if s, ok := item.(string); ok {
					keys = append(keys, s)
				}
			}
			return keys, nil
		},
	}
}

func testProviderSpec() tfprovider.ProviderSpec {
	return tfprovider.ProviderSpec{
		TypeName:               "demo",
		Version:                "test",
		Description:            "Demo SDK provider",
		Forms:                  []tfprovider.TypedForm{emptyBoxForm{}, appServiceForm{}, immutableReleaseForm{}},
		IncludeGenericResource: true,
		IncludeDataSources:     true,
	}
}

// Protocol v6 test harness helpers.

type proto6Harness struct {
	t      *testing.T
	p      provider.Provider
	server tfprotov6.ProviderServer
	schema *tfprotov6.GetProviderSchemaResponse
}

func newProto6Harness(t *testing.T, spec tfprovider.ProviderSpec, httpClient *http.Client, cfg map[string]tftypes.Value) *proto6Harness {
	t.Helper()
	p := tfprovider.NewWithHTTPClient(spec, httpClient)()
	srv := providerserver.NewProtocol6(p)()
	schemaResp, err := srv.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	h := &proto6Harness{t: t, p: p, server: srv, schema: schemaResp}
	if cfg != nil {
		resp := h.configure(cfg)
		if hasErrorDiag(resp.Diagnostics) {
			t.Fatalf("ConfigureProvider failed: %s", formatDiags(resp.Diagnostics))
		}
	}
	return h
}

func (h *proto6Harness) configure(values map[string]tftypes.Value) *tfprotov6.ConfigureProviderResponse {
	h.t.Helper()
	var s provider.SchemaResponse
	h.p.Schema(h.t.Context(), provider.SchemaRequest{}, &s)
	raw := objectFromValues(h.t, s.Schema.Type().TerraformType(h.t.Context()).(tftypes.Object), values)
	resp, err := h.server.ConfigureProvider(h.t.Context(), &tfprotov6.ConfigureProviderRequest{
		Config: mustDynamic(h.t, raw),
	})
	if err != nil {
		h.t.Fatalf("ConfigureProvider RPC error: %v", err)
	}
	return resp
}

func (h *proto6Harness) resourceType(typeName string) tftypes.Object {
	h.t.Helper()
	for _, factory := range h.p.Resources(h.t.Context()) {
		r := factory()
		var meta resource.MetadataResponse
		r.Metadata(h.t.Context(), resource.MetadataRequest{}, &meta)
		if meta.TypeName == typeName {
			var s resource.SchemaResponse
			r.Schema(h.t.Context(), resource.SchemaRequest{}, &s)
			return s.Schema.Type().TerraformType(h.t.Context()).(tftypes.Object)
		}
	}
	h.t.Fatalf("resource type %q not registered", typeName)
	return tftypes.Object{}
}

func (h *proto6Harness) dataSourceType(typeName string) tftypes.Object {
	h.t.Helper()
	for _, factory := range h.p.DataSources(h.t.Context()) {
		d := factory()
		var meta datasource.MetadataResponse
		d.Metadata(h.t.Context(), datasource.MetadataRequest{}, &meta)
		if meta.TypeName == typeName {
			var s datasource.SchemaResponse
			d.Schema(h.t.Context(), datasource.SchemaRequest{}, &s)
			return s.Schema.Type().TerraformType(h.t.Context()).(tftypes.Object)
		}
	}
	h.t.Fatalf("data source type %q not registered", typeName)
	return tftypes.Object{}
}

func (h *proto6Harness) validateResourceConfig(typeName string, cfg map[string]tftypes.Value) *tfprotov6.ValidateResourceConfigResponse {
	h.t.Helper()
	objType := h.resourceType(typeName)
	raw := objectFromValues(h.t, objType, cfg)
	resp, err := h.server.ValidateResourceConfig(h.t.Context(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: typeName,
		Config:   mustDynamic(h.t, raw),
	})
	if err != nil {
		h.t.Fatalf("ValidateResourceConfig RPC error: %v", err)
	}
	return resp
}

func (h *proto6Harness) planResource(typeName string, prior tftypes.Value, cfg map[string]tftypes.Value) (*tfprotov6.PlanResourceChangeResponse, tftypes.Value) {
	h.t.Helper()
	objType := h.resourceType(typeName)
	if prior.Type() == nil {
		prior = tftypes.NewValue(objType, nil)
	}
	cfgVal := objectFromValues(h.t, objType, cfg)
	proposed := buildProposedState(h.t, objType, prior, cfgVal)
	resp, err := h.server.PlanResourceChange(h.t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         typeName,
		PriorState:       mustDynamic(h.t, prior),
		ProposedNewState: mustDynamic(h.t, proposed),
		Config:           mustDynamic(h.t, cfgVal),
	})
	if err != nil {
		h.t.Fatalf("PlanResourceChange RPC error: %v", err)
	}
	var planned tftypes.Value
	if resp.PlannedState != nil {
		v, err := resp.PlannedState.Unmarshal(objType)
		if err != nil {
			h.t.Fatalf("unmarshal planned state: %v", err)
		}
		planned = v
	}
	return resp, planned
}

func (h *proto6Harness) applyResource(typeName string, prior, planned tftypes.Value, cfg map[string]tftypes.Value) (*tfprotov6.ApplyResourceChangeResponse, tftypes.Value) {
	h.t.Helper()
	objType := h.resourceType(typeName)
	if prior.Type() == nil {
		prior = tftypes.NewValue(objType, nil)
	}
	var cfgVal tftypes.Value
	if cfg == nil {
		cfgVal = tftypes.NewValue(objType, nil)
	} else {
		cfgVal = objectFromValues(h.t, objType, cfg)
	}
	if planned.Type() == nil {
		planned = tftypes.NewValue(objType, nil)
	}
	resp, err := h.server.ApplyResourceChange(h.t.Context(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     typeName,
		PriorState:   mustDynamic(h.t, prior),
		PlannedState: mustDynamic(h.t, planned),
		Config:       mustDynamic(h.t, cfgVal),
	})
	if err != nil {
		h.t.Fatalf("ApplyResourceChange RPC error: %v", err)
	}
	var state tftypes.Value
	if resp.NewState != nil {
		v, err := resp.NewState.Unmarshal(objType)
		if err != nil {
			h.t.Fatalf("unmarshal new state: %v", err)
		}
		state = v
	}
	return resp, state
}

func (h *proto6Harness) readResource(typeName string, current tftypes.Value) (*tfprotov6.ReadResourceResponse, tftypes.Value) {
	h.t.Helper()
	objType := h.resourceType(typeName)
	resp, err := h.server.ReadResource(h.t.Context(), &tfprotov6.ReadResourceRequest{
		TypeName:     typeName,
		CurrentState: mustDynamic(h.t, current),
	})
	if err != nil {
		h.t.Fatalf("ReadResource RPC error: %v", err)
	}
	var state tftypes.Value
	if resp.NewState != nil {
		v, err := resp.NewState.Unmarshal(objType)
		if err != nil {
			h.t.Fatalf("unmarshal read state: %v", err)
		}
		state = v
	}
	return resp, state
}

func (h *proto6Harness) importResource(typeName, id string) (*tfprotov6.ImportResourceStateResponse, tftypes.Value) {
	h.t.Helper()
	objType := h.resourceType(typeName)
	resp, err := h.server.ImportResourceState(h.t.Context(), &tfprotov6.ImportResourceStateRequest{
		TypeName: typeName,
		ID:       id,
	})
	if err != nil {
		h.t.Fatalf("ImportResourceState RPC error: %v", err)
	}
	if len(resp.ImportedResources) == 0 {
		return resp, tftypes.NewValue(objType, nil)
	}
	v, err := resp.ImportedResources[0].State.Unmarshal(objType)
	if err != nil {
		h.t.Fatalf("unmarshal imported state: %v", err)
	}
	return resp, v
}

func (h *proto6Harness) validateDataSourceConfig(typeName string, cfg map[string]tftypes.Value) *tfprotov6.ValidateDataResourceConfigResponse {
	h.t.Helper()
	objType := h.dataSourceType(typeName)
	raw := objectFromValues(h.t, objType, cfg)
	resp, err := h.server.ValidateDataResourceConfig(h.t.Context(), &tfprotov6.ValidateDataResourceConfigRequest{
		TypeName: typeName,
		Config:   mustDynamic(h.t, raw),
	})
	if err != nil {
		h.t.Fatalf("ValidateDataResourceConfig RPC error: %v", err)
	}
	return resp
}

func (h *proto6Harness) readDataSource(typeName string, cfg map[string]tftypes.Value) (*tfprotov6.ReadDataSourceResponse, tftypes.Value) {
	h.t.Helper()
	objType := h.dataSourceType(typeName)
	raw := objectFromValues(h.t, objType, cfg)
	resp, err := h.server.ReadDataSource(h.t.Context(), &tfprotov6.ReadDataSourceRequest{
		TypeName: typeName,
		Config:   mustDynamic(h.t, raw),
	})
	if err != nil {
		h.t.Fatalf("ReadDataSource RPC error: %v", err)
	}
	var state tftypes.Value
	if resp.State != nil {
		v, err := resp.State.Unmarshal(objType)
		if err != nil {
			h.t.Fatalf("unmarshal data source state: %v", err)
		}
		state = v
	}
	return resp, state
}

func objectFromValues(t *testing.T, objType tftypes.Object, overrides map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for k, typ := range objType.AttributeTypes {
		if v, ok := overrides[k]; ok {
			vals[k] = v
		} else {
			vals[k] = tftypes.NewValue(typ, nil)
		}
	}
	return tftypes.NewValue(objType, vals)
}

func buildProposedState(t *testing.T, objType tftypes.Object, prior, cfg tftypes.Value) tftypes.Value {
	t.Helper()
	var cfgMap map[string]tftypes.Value
	if err := cfg.As(&cfgMap); err != nil {
		t.Fatalf("cfg.As: %v", err)
	}
	if prior.IsNull() {
		return cfg
	}
	var priorMap map[string]tftypes.Value
	if err := prior.As(&priorMap); err != nil {
		t.Fatalf("prior.As: %v", err)
	}
	merged := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	// Mimic Terraform Core: Computed-only attributes carry prior state in
	// ProposedNewState unless config specifies a value.
	computedOnly := map[string]bool{
		"id": true, "generation": true, "confirmed_generation": true, "phase": true,
		"observed_json": true, "output_json": true, "last_operation": true,
		"last_error_code": true, "last_error_message": true, "endpoint_url": true,
		"client_reference": true, "offering_id": true, "offering_revision": true, "allowance_id": true,
	}
	for k := range objType.AttributeTypes {
		if !cfgMap[k].IsNull() {
			merged[k] = cfgMap[k]
		} else if computedOnly[k] {
			merged[k] = priorMap[k]
		} else {
			merged[k] = cfgMap[k]
		}
	}
	return tftypes.NewValue(objType, merged)
}

func mustDynamic(t *testing.T, val tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()
	dv, err := tfprotov6.NewDynamicValue(val.Type(), val)
	if err != nil {
		t.Fatalf("NewDynamicValue: %v", err)
	}
	return &dv
}

func hasErrorDiag(diags []*tfprotov6.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			return true
		}
	}
	return false
}

func formatDiags(diags []*tfprotov6.Diagnostic) string {
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		parts = append(parts, fmt.Sprintf("[%v] %s: %s", d.Severity, d.Summary, d.Detail))
	}
	return strings.Join(parts, "; ")
}

func stateField(t *testing.T, obj tftypes.Value, name string) tftypes.Value {
	t.Helper()
	var fields map[string]tftypes.Value
	if err := obj.As(&fields); err != nil {
		t.Fatalf("state.As: %v", err)
	}
	v, ok := fields[name]
	if !ok {
		t.Fatalf("missing attribute %q", name)
	}
	return v
}

func stateString(t *testing.T, obj tftypes.Value, name string) string {
	t.Helper()
	v := stateField(t, obj, name)
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	var s string
	if err := v.As(&s); err != nil {
		t.Fatalf("attribute %q as string: %v", name, err)
	}
	return s
}

func stateInt64(t *testing.T, obj tftypes.Value, name string) int64 {
	t.Helper()
	v := stateField(t, obj, name)
	if v.IsNull() || !v.IsKnown() {
		return 0
	}
	f := new(big.Float)
	if err := v.As(&f); err != nil {
		t.Fatalf("attribute %q as number: %v", name, err)
	}
	n, _ := f.Int64()
	return n
}

func hasReplacePath(paths []*tftypes.AttributePath, wantRoot string) bool {
	for _, p := range paths {
		if len(p.Steps()) > 0 {
			if step, ok := p.Steps()[0].(tftypes.AttributeName); ok && string(step) == wantRoot {
				return true
			}
		}
	}
	return false
}

func TestProviderSchemaRegistrationAndEnvFallbacks(t *testing.T) {
	spec := testProviderSpec()
	p := tfprovider.New(spec)()

	var meta provider.MetadataResponse
	p.Metadata(t.Context(), provider.MetadataRequest{}, &meta)
	if meta.TypeName != "demo" || meta.Version != "test" {
		t.Fatalf("Metadata = %+v", meta)
	}

	var pSchema provider.SchemaResponse
	p.Schema(t.Context(), provider.SchemaRequest{}, &pSchema)
	for _, want := range []string{"endpoint", "host_api_root", "token", "token_file", "settlement_allowance_id", "allow_insecure_loopback"} {
		if _, ok := pSchema.Schema.Attributes[want]; !ok {
			t.Errorf("missing provider attribute %q", want)
		}
	}
	for _, forbidden := range []string{"runtime_inputs", "runtime_input_nonce", "space"} {
		if _, ok := pSchema.Schema.Attributes[forbidden]; ok {
			t.Errorf("legacy attribute %q must not exist on SDK provider schema", forbidden)
		}
	}

	var resNames []string
	for _, factory := range p.Resources(t.Context()) {
		r := factory()
		var rm resource.MetadataResponse
		r.Metadata(t.Context(), resource.MetadataRequest{}, &rm)
		resNames = append(resNames, rm.TypeName)
	}
	slices.Sort(resNames)
	wantRes := []string{"demo_app_service", "demo_empty_box", "demo_immutable_release", "demo_resource"}
	if !slices.Equal(resNames, wantRes) {
		t.Fatalf("resources = %v, want %v", resNames, wantRes)
	}

	var dsNames []string
	for _, factory := range p.DataSources(t.Context()) {
		d := factory()
		var dm datasource.MetadataResponse
		d.Metadata(t.Context(), datasource.MetadataRequest{}, &dm)
		dsNames = append(dsNames, dm.TypeName)
	}
	slices.Sort(dsNames)
	wantDS := []string{"demo_host", "demo_offering", "demo_resource"}
	if !slices.Equal(dsNames, wantDS) {
		t.Fatalf("data sources = %v, want %v", dsNames, wantDS)
	}

	// Verify env var fallback for endpoint, host_api_root, token, settlement_allowance_id, allow_insecure_loopback.
	host := testkit.NewFakeHost(t, testkit.WithToken("env-token-1"))
	t.Setenv(tfprovider.EnvEndpoint, host.URL())
	t.Setenv(tfprovider.EnvHostAPIRoot, host.BaseURL())
	t.Setenv(tfprovider.EnvToken, "env-token-1")
	t.Setenv(tfprovider.EnvSettlementAllowanceID, "allow-1")
	t.Setenv(tfprovider.EnvAllowInsecureLoopback, "true")

	h := newProto6Harness(t, spec, host.HTTPClient(), map[string]tftypes.Value{})
	// Also test token_file rotation & conflict rejection.
	t.Setenv(tfprovider.EnvToken, "")
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "tok")
	if err := os.WriteFile(tokenFile, []byte("file-tok-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Conflict when both token and token_file set.
	bad := h.configure(map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"token":                   tftypes.NewValue(tftypes.String, "static-tok"),
		"token_file":              tftypes.NewValue(tftypes.String, tokenFile),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})
	if !hasErrorDiag(bad.Diagnostics) {
		t.Fatal("expected error when both token and token_file are configured")
	}

	// Root mismatch fails discovery.
	badRoot := h.configure(map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"host_api_root":           tftypes.NewValue(tftypes.String, host.URL()+"/wrong"),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})
	if !hasErrorDiag(badRoot.Diagnostics) {
		t.Fatal("expected error on host_api_root mismatch")
	}
}
