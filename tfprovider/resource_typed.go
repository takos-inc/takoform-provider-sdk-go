package tfprovider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

var (
	_ resource.Resource                   = (*typedResource)(nil)
	_ resource.ResourceWithConfigure      = (*typedResource)(nil)
	_ resource.ResourceWithValidateConfig = (*typedResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*typedResource)(nil)
	_ resource.ResourceWithImportState    = (*typedResource)(nil)
)

type typedResource struct {
	typeName string
	form     TypedForm
	data     *providerData
}

func (r *typedResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = r.typeName
}

func (r *typedResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attrs := map[string]schema.Attribute{
		"name": schema.StringAttribute{
			Required:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			Validators:    []validator.String{IdentifierValidator{}},
			Description:   "Portable Takoform Resource name (1..128 ASCII letters, digits, '.', '_', or '-', starting with an ASCII letter or digit). Changing this forces replacement.",
		},
		"client_reference": schema.StringAttribute{
			Optional:      true,
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
			Validators:    []validator.String{ClientReferenceValidator{}},
			Description:   "Optional caller-supplied correlation identifier (UTF-8, at most 128 Unicode scalar values). Generated automatically as a UUID when omitted for create crash recovery. Changing a configured value forces replacement.",
		},
		"offering_id": schema.StringAttribute{
			Optional:    true,
			Computed:    true,
			Description: "Optional Settlement Offering ID (settlement.offering.id). Auto-selected when the Host advertises exactly one active Offering for this Form. Updated in place.",
		},
		"offering_revision": schema.StringAttribute{
			Optional:    true,
			Computed:    true,
			Description: "Optional Settlement Offering revision (settlement.offering.revision). Requires offering_id. Updated in place.",
		},
		"allowance_id": schema.StringAttribute{
			Optional:    true,
			Computed:    true,
			Description: "Optional Settlement Allowance ID (settlement.allowanceId). Defaults to provider settlement_allowance_id (TAKOFORM_ALLOWANCE_ID) for paid (metered or included) Offerings. Omit for free Offerings. Updated in place.",
		},
		"force_update": schema.BoolAttribute{
			Optional:    true,
			Description: "When true, sends force: true on update to request Host reconciliation even without a spec change.",
		},
		"id": schema.StringAttribute{
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			Description:   "Immutable Host-issued Resource UID. Pass this value to dependent resources as resource_uid and use it for import.",
		},
		"generation": schema.Int64Attribute{
			Computed:    true,
			Description: "Current desired-state generation counter on the Host, used for generation-fenced updates and deletes.",
		},
		"confirmed_generation": schema.Int64Attribute{
			Computed:    true,
			Description: "Latest Host-confirmed desired-state generation, or null if initial creation has not yet been confirmed.",
		},
		"phase": schema.StringAttribute{
			Computed:    true,
			Description: "Current Host lifecycle phase of the Resource (for example pending, idle, or error).",
		},
		"observed_json": schema.StringAttribute{
			Computed:    true,
			Description: "Strict JSON encoding of the Host's observed state object for this Resource.",
		},
		"output_json": schema.StringAttribute{
			Computed:    true,
			Description: "Strict JSON encoding of the Host's output object for this Resource.",
		},
		"last_operation": schema.StringAttribute{
			Computed:    true,
			Description: "Identifier of the most recent Host Operation executed for this Resource.",
		},
		"last_error_code": schema.StringAttribute{
			Computed:    true,
			Description: "Machine-readable error code from the Host's lastError object, or null when no error is recorded.",
		},
		"last_error_message": schema.StringAttribute{
			Computed:    true,
			Description: "Redacted human-readable error message from the Host's lastError object, or null when no error is recorded.",
		},
	}

	if specAttrs := r.form.SpecAttributes(); len(specAttrs) > 0 {
		attrs["spec"] = schema.SingleNestedAttribute{
			Required:    true,
			Attributes:  specAttrs,
			Description: "Typed public desired input of this exact Form; secret values are never stored here.",
		}
	}
	if r.form.PrivateInputs().Supported {
		addPrivateInputsSchemaAttributes(attrs)
	}
	for _, derived := range r.form.DerivedOutputs() {
		attrs[derived.Name] = derived.Attribute
	}

	description := r.form.Description()
	if description == "" {
		description = "Manages a Takoform v1 Resource for " + r.form.FormURL() + "."
	}
	resp.Schema = schema.Schema{
		Version:     schemaVersion,
		Description: description,
		Attributes:  attrs,
	}
}

func (r *typedResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok || data == nil || data.client == nil {
		resp.Diagnostics.AddError("Invalid Takoform v1 provider data", "The resource requires a configured Takoform v1 provider.")
		return
	}
	r.data = data
}

func (r *typedResource) configured(diags *diag.Diagnostics) bool {
	if r.data == nil || r.data.client == nil {
		diags.AddError("Takoform v1 provider is unavailable", "Configure a Host endpoint and its bearer credential before using the resource.")
		return false
	}
	return true
}

func (r *typedResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if r.form.PrivateInputs().Supported {
		validatePrivateInputsConfig(ctx, req.Config, &resp.Diagnostics)
	}
}

func (r *typedResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func (r *typedResource) hasSpec() bool {
	return len(r.form.SpecAttributes()) > 0
}

func (r *typedResource) specFromReader(ctx context.Context, reader attributeReader) (map[string]any, error) {
	if !r.hasSpec() {
		return map[string]any{}, nil
	}
	var value types.Object
	if diags := reader.GetAttribute(ctx, path.Root("spec"), &value); diags.HasError() {
		return nil, errors.New("typed spec could not be decoded")
	}
	if value.IsNull() || value.IsUnknown() {
		return nil, errors.New("typed spec must be known")
	}
	wire, err := r.form.PlanToWire(ctx, value)
	if err != nil {
		return nil, err
	}
	if wire == nil {
		wire = map[string]any{}
	}
	if _, err := strictjson.Marshal(wire); err != nil {
		return nil, errors.New("typed spec cannot be encoded as strict JSON")
	}
	return wire, nil
}

func (r *typedResource) validatePartialSpec(ctx context.Context, reader attributeReader) error {
	if !r.hasSpec() {
		return nil
	}
	var value types.Object
	if diags := reader.GetAttribute(ctx, path.Root("spec"), &value); diags.HasError() {
		return errors.New("typed spec could not be decoded")
	}
	if value.IsNull() || value.IsUnknown() {
		return nil
	}
	return r.form.ValidatePartial(ctx, value)
}

func (r *typedResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || !req.Plan.Raw.IsKnown() {
		return
	}
	plannedName := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics)
	plannedRef := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plannedName.IsNull() && !plannedName.IsUnknown() && !hostv1.ValidateIdentifier(plannedName.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Invalid Takoform Resource name", "name must be 1..128 ASCII letters, digits, '.', '_', or '-' starting with an ASCII letter or digit.")
		return
	}
	if !plannedRef.IsNull() && !plannedRef.IsUnknown() && !hostv1.ValidateClientReference(plannedRef.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("client_reference"), "Invalid client_reference", "client_reference must be valid UTF-8 of at most 128 Unicode scalar values.")
		return
	}

	offeringSource := attributeReader(req.Plan)
	if !req.Config.Raw.IsNull() && req.Config.Raw.IsKnown() {
		offeringSource = req.Config
	}
	cfgOfferingID := stringAttrValue(ctx, offeringSource, "offering_id", &resp.Diagnostics)
	cfgOfferingRev := stringAttrValue(ctx, offeringSource, "offering_revision", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfgOfferingRev.IsNull() && !cfgOfferingRev.IsUnknown() && cfgOfferingRev.ValueString() != "" &&
		(cfgOfferingID.IsNull() || (!cfgOfferingID.IsUnknown() && cfgOfferingID.ValueString() == "")) {
		resp.Diagnostics.AddAttributeError(path.Root("offering_revision"), "Missing offering_id", "offering_revision requires offering_id.")
		return
	}

	var plannedFields map[string]tftypes.Value
	if err := req.Plan.Raw.As(&plannedFields); err != nil {
		resp.Diagnostics.AddError("Invalid typed Form plan", err.Error())
		return
	}
	plannedSpec := plannedFields["spec"]

	var next map[string]any
	if r.hasSpec() {
		if plannedSpec.IsKnown() && !plannedSpec.IsNull() {
			if plannedSpec.IsFullyKnown() {
				var err error
				next, err = r.specFromReader(ctx, req.Plan)
				if err != nil {
					resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid Form spec", err.Error())
					return
				}
			} else if err := r.validatePartialSpec(ctx, req.Plan); err != nil {
				resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid Form spec", err.Error())
				return
			}
		}
	} else {
		next = map[string]any{}
	}

	hasState := !req.State.Raw.IsNull() && req.State.Raw.IsKnown()

	var prior map[string]any
	var priorFields map[string]tftypes.Value
	var priorSpec tftypes.Value
	if hasState {
		if err := req.State.Raw.As(&priorFields); err != nil {
			resp.Diagnostics.AddError("Invalid prior Form state", err.Error())
			return
		}
		if r.hasSpec() {
			priorSpec = priorFields["spec"]
			if priorSpec.IsFullyKnown() && !priorSpec.IsNull() {
				var err error
				prior, err = r.specFromReader(ctx, req.State)
				if err != nil {
					resp.Diagnostics.AddError("Invalid prior Form spec", err.Error())
					return
				}
			}
		} else {
			prior = map[string]any{}
		}
	}

	derived := r.form.DerivedOutputs()
	if r.form.PrivateInputs().Supported {
		r.modifyPrivateInputsPlan(ctx, req, resp, hasState, prior, next)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	modifyAllowancePlan(ctx, r.data, r.form.FormURL(), derived, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	if !hasState {
		if next != nil {
			if err := r.form.ValidateCreate(next); err != nil {
				resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid Form spec", err.Error())
			}
		}
		return
	}

	var priorConfirmed types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("confirmed_generation"), &priorConfirmed)...)
	priorPhase := stringAttrValue(ctx, req.State, "phase", &resp.Diagnostics)
	var force types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("force_update"), &force)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if priorConfirmed.IsNull() {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("id"))
	} else if !priorPhase.IsNull() && !priorPhase.IsUnknown() && priorPhase.ValueString() == "error" {
		markMutationOutputsUnknown(ctx, resp, derived)
	}
	if force.ValueBool() {
		markMutationOutputsUnknown(ctx, resp, derived)
	}

	if !r.hasSpec() {
		if len(resp.RequiresReplace) == 0 && !priorConfirmed.IsNull() && (priorPhase.IsNull() || priorPhase.IsUnknown() || priorPhase.ValueString() != "error") {
			preserveComputedStateIfNoOp(req.State.Raw, resp, derived)
		}
		return
	}

	specAttrs := r.form.SpecAttributes()
	if !plannedSpec.IsKnown() {
		for _, field := range slices.Sorted(maps.Keys(specAttrs)) {
			if r.form.FieldRequiresReplace(r.form.WireKeyForAttr(field)) {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("spec"))
				break
			}
		}
		if len(resp.RequiresReplace) == 0 {
			markMutationOutputsUnknown(ctx, resp, derived)
		}
		return
	}

	if prior != nil {
		var before, after map[string]tftypes.Value
		if next == nil {
			if err := priorSpec.As(&before); err != nil {
				resp.Diagnostics.AddError("Invalid prior Form spec", err.Error())
				return
			}
			if err := plannedSpec.As(&after); err != nil {
				resp.Diagnostics.AddError("Invalid typed Form plan", err.Error())
				return
			}
		}
		for _, field := range slices.Sorted(maps.Keys(specAttrs)) {
			wireKey := r.form.WireKeyForAttr(field)
			if !r.form.FieldRequiresReplace(wireKey) {
				continue
			}
			var changed bool
			if next != nil {
				changed = !JSONEqual(prior[wireKey], next[wireKey])
			} else if !after[field].IsFullyKnown() {
				changed = true
			} else if after[field].Equal(before[field]) {
				continue
			} else {
				fields := maps.Clone(before)
				fields[field] = after[field]
				candidate := maps.Clone(priorFields)
				candidate["spec"] = tftypes.NewValue(priorSpec.Type(), fields)
				candidatePlan := tfsdk.Plan{Schema: req.Plan.Schema, Raw: tftypes.NewValue(req.Plan.Raw.Type(), candidate)}
				normalized, err := r.specFromReader(ctx, candidatePlan)
				changed = err != nil || !JSONEqual(prior[wireKey], normalized[wireKey])
			}
			if changed {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("spec").AtName(field))
			}
		}

		if len(resp.RequiresReplace) > 0 {
			if next != nil {
				if err := r.form.ValidateCreate(next); err != nil {
					resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid Form spec", err.Error())
					return
				}
			}
		} else if next != nil && !JSONEqual(prior, next) {
			if err := r.form.ValidateUpdate(prior, next); err != nil {
				resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid in-place Form update", err.Error())
				return
			}
			markMutationOutputsUnknown(ctx, resp, derived)
		} else if next == nil {
			markMutationOutputsUnknown(ctx, resp, derived)
		}
	}

	if len(resp.RequiresReplace) == 0 && !priorConfirmed.IsNull() && (priorPhase.IsNull() || priorPhase.IsUnknown() || priorPhase.ValueString() != "error") {
		preserveComputedStateIfNoOp(req.State.Raw, resp, derived)
	}
}

func (r *typedResource) modifyPrivateInputsPlan(
	ctx context.Context,
	req resource.ModifyPlanRequest,
	resp *resource.ModifyPlanResponse,
	hasState bool,
	prior, next map[string]any,
) {
	policy := r.form.PrivateInputs()
	versionPath := path.Root(attrPrivateInputsWOVersion)
	woPath := path.Root(attrPrivateInputsWO)

	cfgWO := readPrivateInputsFromConfig(ctx, req.Config, &resp.Diagnostics)
	planVer := stringAttrValue(ctx, resp.Plan, attrPrivateInputsWOVersion, &resp.Diagnostics)
	priorVer := types.StringNull()
	if hasState {
		priorVer = stringAttrValue(ctx, req.State, attrPrivateInputsWOVersion, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	if !planVer.IsNull() && !planVer.IsUnknown() {
		if err := validatePrivateInputsVersion(planVer.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(versionPath, "Invalid private_inputs_wo_version", err.Error())
			return
		}
	}

	hasConfiguredVersion := !planVer.IsNull() && !planVer.IsUnknown()
	if policy.RequiredKeys != nil && next != nil {
		reqKeys, err := policy.RequiredKeys(next)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("spec"), "Invalid Form private input declaration", err.Error())
			return
		}
		if len(reqKeys) == 0 {
			if hasConfiguredVersion || (cfgWO.present && !cfgWO.unknownMap) {
				resp.Diagnostics.AddAttributeError(versionPath, "Unexpected private_inputs_wo_version", "private_inputs_wo and private_inputs_wo_version cannot be set when spec declares no required private input keys.")
				return
			}
		} else {
			if !hasState && planVer.IsNull() && !cfgWO.unknownMap {
				resp.Diagnostics.AddAttributeError(woPath, "Missing private_inputs_wo", "private_inputs_wo and private_inputs_wo_version are required because spec declares required private input keys.")
				return
			}
			if hasState && prior != nil {
				priorKeys, priorErr := policy.RequiredKeys(prior)
				if priorErr == nil && keySetAdded(priorKeys, reqKeys) && planVer.IsNull() && !cfgWO.unknownMap {
					resp.Diagnostics.AddAttributeError(woPath, "Missing private_inputs_wo", "Adding required private input keys requires configuring private_inputs_wo and private_inputs_wo_version.")
					return
				}
			}
			if cfgWO.present && !cfgWO.unknownMap {
				if err := validateKeySetMatch(cfgWO.keys, reqKeys); err != nil {
					resp.Diagnostics.AddAttributeError(woPath, "Invalid private_inputs_wo keys", err.Error())
					return
				}
			}
		}
	}

	if (hasConfiguredVersion || cfgWO.present) && r.data != nil {
		if !r.data.discovery.PrivateInputs {
			resp.Diagnostics.AddAttributeError(woPath, "Host does not advertise private inputs", "The configured Host does not support privateInputs.")
			return
		}
		if support, err := r.data.getFormSupport(ctx, r.form.FormURL()); err == nil && !support.PrivateInputs {
			resp.Diagnostics.AddAttributeError(woPath, "Form does not advertise private inputs", "The Host does not advertise privateInputs support for "+r.form.FormURL()+".")
			return
		}
	}

	if !hasState {
		return
	}
	versionRotating := !planVer.IsNull() && (planVer.IsUnknown() || (!priorVer.IsUnknown() && !planVer.Equal(priorVer)))
	if versionRotating {
		if policy.ReplaceOnChange {
			resp.RequiresReplace = append(resp.RequiresReplace, versionPath)
			return
		}
		markMutationOutputsUnknown(ctx, resp, r.form.DerivedOutputs())
	}
}

func (r *typedResource) resolvePrivateInputsForApply(
	ctx context.Context,
	cfg tfsdk.Config,
	plan tfsdk.Plan,
	spec, priorSpec map[string]any,
	priorVersion string,
	create bool,
	force bool,
	support hostv1.FormSupport,
) (*map[string]string, error) {
	policy := r.form.PrivateInputs()
	if !policy.Supported {
		return nil, nil
	}

	var diags diag.Diagnostics
	planVer := stringAttrValue(ctx, plan, attrPrivateInputsWOVersion, &diags)
	if diags.HasError() {
		return nil, errors.New("cannot read private_inputs_wo_version from plan")
	}
	cfgWO := readPrivateInputsFromConfig(ctx, cfg, &diags)
	if diags.HasError() {
		return nil, errors.New("cannot read private_inputs_wo from configuration")
	}

	var reqKeys []string
	if policy.RequiredKeys != nil {
		var err error
		reqKeys, err = policy.RequiredKeys(spec)
		if err != nil {
			return nil, err
		}
		if len(reqKeys) == 0 {
			if !planVer.IsNull() || cfgWO.present {
				return nil, errors.New("private_inputs_wo and private_inputs_wo_version cannot be set when spec declares no required private input keys")
			}
			// Per takoform/spec/v1/http.md §8, omitting privateInputs on PUT retains
			// prior secrets while an explicit empty object clears them. When an update
			// shrinks required keys from non-empty to empty, emit "privateInputs": {}.
			if !create && priorSpec != nil {
				priorKeys, err := policy.RequiredKeys(priorSpec)
				if err != nil {
					return nil, err
				}
				if len(priorKeys) > 0 {
					if !r.data.discovery.PrivateInputs {
						return nil, errors.New("the Host does not advertise private input support")
					}
					if !support.PrivateInputs {
						return nil, fmt.Errorf("Form %s does not advertise private inputs", r.form.FormURL())
					}
					empty := map[string]string{}
					if policy.Validate != nil {
						if err := policy.Validate(spec, empty); err != nil {
							return nil, err
						}
					}
					return &empty, nil
				}
			}
			return nil, nil
		}
	}

	hasVersion := !planVer.IsNull() && !planVer.IsUnknown()
	versionChanged := hasVersion && planVer.ValueString() != priorVersion
	keysAdded := false
	if !create && policy.RequiredKeys != nil && priorSpec != nil {
		priorKeys, err := policy.RequiredKeys(priorSpec)
		if err == nil {
			keysAdded = keySetAdded(priorKeys, reqKeys)
		}
	}

	shouldSend := false
	if create {
		shouldSend = hasVersion || cfgWO.present || len(reqKeys) > 0
	} else {
		shouldSend = versionChanged || keysAdded || (force && (hasVersion || cfgWO.present))
	}
	if !shouldSend {
		return nil, nil
	}

	if !hasVersion {
		return nil, errors.New("private_inputs_wo_version must be set when delivering private_inputs_wo")
	}
	if err := validatePrivateInputsVersion(planVer.ValueString()); err != nil {
		return nil, err
	}
	if !cfgWO.present {
		return nil, errors.New("private_inputs_wo must be configured when delivering private inputs")
	}
	if cfgWO.unknownMap || cfgWO.unknownValues {
		return nil, errors.New("private_inputs_wo must be wholly known during apply")
	}
	if !r.data.discovery.PrivateInputs {
		return nil, errors.New("the Host does not advertise private input support")
	}
	if !support.PrivateInputs {
		return nil, fmt.Errorf("Form %s does not advertise private inputs", r.form.FormURL())
	}
	if policy.RequiredKeys != nil {
		if err := validateKeySetMatch(cfgWO.keys, reqKeys); err != nil {
			return nil, err
		}
	}
	inputs := maps.Clone(cfgWO.values)
	if inputs == nil {
		inputs = map[string]string{}
	}
	if policy.Validate != nil {
		if err := policy.Validate(spec, inputs); err != nil {
			return nil, err
		}
	}
	return &inputs, nil
}

func (r *typedResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	id := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	record, err := r.data.client.GetResource(ctx, id.ValueString(), true)
	switch {
	case hostv1.IsNotFound(err):
		resp.State.RemoveResource(ctx)
	case err != nil:
		hostError(&resp.Diagnostics, "Cannot refresh Takoform Resource", err)
	default:
		r.writeCheckedResource(ctx, &resp.State, record, nil, &resp.Diagnostics)
		setWriteOnlyNullInState(ctx, &resp.State, r.form.PrivateInputs().Supported, &resp.Diagnostics)
	}
}

func (r *typedResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	secrets := collectSecretsForRedaction(ctx, req.Config)
	defer redactDiagnostics(&resp.Diagnostics, secrets)

	resp.State = tfsdk.State{Schema: req.Plan.Schema}
	resp.State.RemoveResource(ctx)
	if !r.configured(&resp.Diagnostics) {
		return
	}
	spec, err := r.specFromReader(ctx, req.Plan)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Form spec", err.Error())
		return
	}
	if err := r.form.ValidateCreate(spec); err != nil {
		resp.Diagnostics.AddError("Invalid Form spec", err.Error())
		return
	}
	name := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics).ValueString()
	ref := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	selection := readBilling(ctx, req.Plan, &resp.Diagnostics)
	generatedReference := ref.IsNull() || ref.IsUnknown()
	if !req.Config.Raw.IsNull() && req.Config.Raw.IsKnown() {
		configured := stringAttrValue(ctx, req.Config, "client_reference", &resp.Diagnostics)
		generatedReference = generatedReference || configured.IsNull()
	}
	if resp.Diagnostics.HasError() {
		return
	}
	reference := ref.ValueString()
	if generatedReference {
		reference = uuid.NewString()
	}

	support, err := r.data.getFormSupport(ctx, r.form.FormURL())
	if err != nil {
		hostError(&resp.Diagnostics, "Host does not confirm support for "+r.form.FormURL(), err)
		return
	}
	settlement, err := r.data.resolveSettlement(ctx, r.form.FormURL(), selection, billingBinding{})
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot select Takoform settlement", err)
		return
	}
	inputs, err := r.resolvePrivateInputsForApply(ctx, req.Config, req.Plan, spec, nil, "", true, false, support)
	if err != nil {
		resp.Diagnostics.AddError("Invalid apply-time private inputs", err.Error())
		return
	}

	intent := hostv1.CreateResourceRequest{
		IdempotencyKey:  uuid.NewString(),
		Form:            r.form.FormURL(),
		Name:            name,
		ClientReference: &reference,
		Spec:            spec,
		PrivateInputs:   inputs,
		Settlement:      settlement,
	}
	planned := tfsdk.State{Schema: req.Plan.Schema, Raw: req.Plan.Raw}
	setWriteOnlyNullInState(ctx, &planned, r.form.PrivateInputs().Supported, &resp.Diagnostics)

	op, err := r.data.client.CreateResource(ctx, intent)
	if err != nil {
		if hostv1.IsNameConflict(err) {
			resp.Diagnostics.AddError("Takoform Resource name already exists", fmt.Sprintf("A Resource named %q already exists for %s. To manage it in this state, import its exact Resource UID, or choose a different name.", name, r.form.FormURL()))
			return
		}
		if ctx.Err() == nil && hostv1.IsCreateResourceOutcomeUncertain(err) {
			if replayOp, replayErr := r.data.replayUncertainCreate(ctx, intent, err); replayErr == nil {
				r.finishCreate(ctx, planned, intent, replayOp, false, secrets, &resp.State, &resp.Diagnostics)
				return
			} else if !hostv1.IsCreateResourceOutcomeUncertain(replayErr) && !hostv1.IsNameConflict(replayErr) {
				hostError(&resp.Diagnostics, "Takoform create did not return an Operation", replayErr)
				return
			} else {
				err = replayErr
			}
			if generatedReference && inputs == nil && ctx.Err() == nil {
				recovered, recoveryErr := r.data.findAttemptedCreate(ctx, reference)
				if recoveryErr != nil {
					hostError(&resp.Diagnostics, "Cannot recover Takoform create", recoveryErr)
				} else if recovered != nil {
					r.finishCreate(ctx, planned, intent, *recovered, true, secrets, &resp.State, &resp.Diagnostics)
					return
				}
			}
		}
		if hostv1.IsNameConflict(err) {
			resp.Diagnostics.AddError("Takoform Resource name already exists", fmt.Sprintf("A Resource named %q already exists for %s. To manage it in this state, import its exact Resource UID, or choose a different name.", name, r.form.FormURL()))
			return
		}
		hostError(&resp.Diagnostics, "Takoform create did not return an Operation", err)
		return
	}
	r.finishCreate(ctx, planned, intent, op, false, secrets, &resp.State, &resp.Diagnostics)
}

func (r *typedResource) verifyCreateRecord(record hostv1.Resource, name, reference string) error {
	if record.Form != r.form.FormURL() || record.Name != name || record.ClientReference == nil || *record.ClientReference != reference {
		return fmt.Errorf("UID %q does not match the planned exact Form, name, and client_reference", record.UID)
	}
	return nil
}

func (r *typedResource) verifyRecoveredSpec(ctx context.Context, record hostv1.Resource, spec map[string]any, settlement *hostv1.CreateResourceSettlement) error {
	var hostWire map[string]any
	if !r.hasSpec() {
		hostWire = record.Spec
		if hostWire == nil {
			hostWire = map[string]any{}
		}
	} else {
		hostObj, err := r.form.WireToState(ctx, record.Spec)
		if err != nil {
			return fmt.Errorf("UID %q has invalid spec; import the UID to reconcile it", record.UID)
		}
		hostWire, err = r.form.PlanToWire(ctx, hostObj)
		if err != nil {
			return fmt.Errorf("UID %q has invalid spec; import the UID to reconcile it", record.UID)
		}
	}
	if !JSONEqual(hostWire, spec) {
		return fmt.Errorf("UID %q has different public desired inputs; import the UID to reconcile them", record.UID)
	}
	if bindingFromSettlement(settlement) != bindingFromResource(record) {
		return fmt.Errorf("UID %q has a different settlement binding; import the UID to reconcile it", record.UID)
	}
	return nil
}

func (r *typedResource) finishCreate(
	ctx context.Context,
	planned tfsdk.State,
	intent hostv1.CreateResourceRequest,
	initial hostv1.Operation,
	recovered bool,
	secrets map[string]string,
	state *tfsdk.State,
	diags *diag.Diagnostics,
) {
	reference := *intent.ClientReference
	if initial.Generation != 1 || initial.ClientReference != nil && *initial.ClientReference != reference {
		diags.AddError("Unexpected Takoform create Operation", fmt.Sprintf("Operation %q is unrelated to the planned create identity.", initial.ID))
		return
	}
	op, waitErr := r.data.waitForOperation(ctx, initial)
	if op.ClientReference != nil && *op.ClientReference != reference {
		diags.AddError("Unexpected Takoform create Operation", fmt.Sprintf("Operation %q does not match the attempted client_reference.", op.ID))
		return
	}
	record, err := r.data.client.GetResource(ctx, op.ResourceUID, false)
	if op.Status == "failed" && hostv1.IsNotFound(err) {
		recordOperationFailure(ctx, nil, op, secrets, diags)
		return
	}
	if err == nil {
		if err = r.verifyCreateRecord(record, intent.Name, reference); err != nil {
			hostError(diags, "Unexpected Takoform create result", err)
			if op.Status == "failed" {
				recordOperationFailure(ctx, nil, op, secrets, diags)
			}
			return
		}
		if recovered {
			if err := r.verifyRecoveredSpec(ctx, record, intent.Spec, intent.Settlement); err != nil {
				hostError(diags, "Cannot verify recovered Takoform Resource", err)
				return
			}
		}
	}
	if waitErr != nil {
		summary := "Cannot confirm Takoform create"
		if recovered {
			summary = "Cannot confirm recovered Takoform create"
		}
		hostError(diags, summary, waitErr)
	}
	if err != nil {
		hostError(diags, "Cannot read created Takoform Resource", err)
	} else {
		if r.form.PrivateInputs().Supported && op.Status != "succeeded" {
			diags.Append(planned.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), types.StringNull())...)
		}
		setWriteOnlyNullInState(ctx, &planned, r.form.PrivateInputs().Supported, diags)
		if r.writeCheckedResource(ctx, &planned, record, secrets, diags) {
			*state = planned
		}
	}

	verified := err == nil || !recovered
	keepIdentity := state.Raw.IsNull() && verified
	if keepIdentity {
		fallback := hostv1.Resource{
			UID:             op.ResourceUID,
			Form:            r.form.FormURL(),
			Name:            intent.Name,
			ClientReference: &reference,
			Generation:      op.Generation,
			Phase:           "pending",
			Spec:            intent.Spec,
			Observed:        map[string]any{},
			Output:          map[string]any{},
			LastOperation:   op.ID,
		}
		if op.Status == "failed" {
			fallback.Phase = "error"
		}
		if err == nil {
			fallback.Generation = record.Generation
			fallback.Billing = record.Billing
		}
		if err != nil && intent.Settlement != nil {
			fallback.Billing = &hostv1.ResourceBilling{Offering: intent.Settlement.Offering, AllowanceID: intent.Settlement.AllowanceID}
		}
		safe := planned
		if r.form.PrivateInputs().Supported && op.Status != "succeeded" {
			diags.Append(safe.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), types.StringNull())...)
		}
		setWriteOnlyNullInState(ctx, &safe, r.form.PrivateInputs().Supported, diags)
		if r.writeCheckedResource(ctx, &safe, fallback, secrets, diags) {
			*state = safe
		}
	}
	if op.Status == "failed" {
		if state.Raw.IsNull() {
			recordOperationFailure(ctx, nil, op, secrets, diags)
		} else {
			recordOperationFailure(ctx, state, op, secrets, diags)
		}
	}
}

func (r *typedResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	secrets := collectSecretsForRedaction(ctx, req.Config)
	defer redactDiagnostics(&resp.Diagnostics, secrets)

	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	uid := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics).ValueString()
	generation := readGeneration(ctx, req.State, &resp.Diagnostics)
	priorName := stringAttrValue(ctx, req.State, "name", &resp.Diagnostics)
	plannedName := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics)
	priorReference := stringAttrValue(ctx, req.State, "client_reference", &resp.Diagnostics)
	plannedReference := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plannedName.Equal(priorName) || (!plannedReference.IsNull() && !plannedReference.IsUnknown() && !plannedReference.Equal(priorReference)) {
		resp.Diagnostics.AddError("Resource identity requires replacement", "The Resource name and client reference are immutable.")
		return
	}

	prior, err := r.specFromReader(ctx, req.State)
	if err != nil {
		resp.Diagnostics.AddError("Invalid prior Form spec", err.Error())
		return
	}
	next, err := r.specFromReader(ctx, req.Plan)
	if err == nil {
		err = r.form.ValidateUpdate(prior, next)
	}
	if err != nil {
		resp.Diagnostics.AddError("Invalid in-place Form update", err.Error())
		return
	}

	oldBilling := readBilling(ctx, req.State, &resp.Diagnostics)
	newBilling := updateBillingSelection(ctx, req, oldBilling, &resp.Diagnostics)
	var force types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("force_update"), &force)...)

	policy := r.form.PrivateInputs()
	priorVer := types.StringNull()
	plannedVer := types.StringNull()
	versionChanged := false
	keysAdded := false
	if policy.Supported {
		priorVer = stringAttrValue(ctx, req.State, attrPrivateInputsWOVersion, &resp.Diagnostics)
		plannedVer = stringAttrValue(ctx, req.Plan, attrPrivateInputsWOVersion, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		versionChanged = !plannedVer.IsNull() && !plannedVer.IsUnknown() && plannedVer.ValueString() != priorVer.ValueString()
		if policy.RequiredKeys != nil {
			priorKeys, pErr := policy.RequiredKeys(prior)
			nextKeys, nErr := policy.RequiredKeys(next)
			if pErr == nil && nErr == nil {
				keysAdded = keySetAdded(priorKeys, nextKeys)
			}
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if versionChanged && policy.ReplaceOnChange {
		resp.Diagnostics.AddError("Private input rotation requires replacement", "Re-plan to replace this Resource before rotating private_inputs_wo.")
		return
	}

	specChanged := !JSONEqual(prior, next)
	billingChanged := newBilling != oldBilling
	versionCleared := policy.Supported && plannedVer.IsNull() && !priorVer.IsNull()
	applySpec := specChanged || versionChanged || keysAdded || force.ValueBool() || (!billingChanged && !versionCleared)

	var inputs *map[string]string
	if applySpec && policy.Supported {
		support, supportErr := r.data.getFormSupport(ctx, r.form.FormURL())
		if supportErr != nil {
			hostError(&resp.Diagnostics, "Host does not confirm support for "+r.form.FormURL(), supportErr)
			return
		}
		inputs, err = r.resolvePrivateInputsForApply(ctx, req.Config, req.Plan, next, prior, priorVer.ValueString(), false, force.ValueBool(), support)
		if err != nil {
			resp.Diagnostics.AddError("Invalid apply-time private inputs", err.Error())
			return
		}
	}

	var settlement *hostv1.CreateResourceSettlement
	if billingChanged {
		settlement, err = r.data.resolveSettlement(ctx, r.form.FormURL(), newBilling, oldBilling)
		if err != nil {
			hostError(&resp.Diagnostics, "Cannot select Takoform settlement", err)
			return
		}
	}

	planned := tfsdk.State{Schema: req.Plan.Schema, Raw: req.Plan.Raw}
	setWriteOnlyNullInState(ctx, &planned, policy.Supported, &resp.Diagnostics)

	if settlement != nil {
		desired := bindingFromSettlement(settlement)
		var record hostv1.Resource
		if desired != oldBilling {
			billing := hostv1.UpdateResourceBillingRequest{
				ExpectedGeneration: generation,
				AllowanceID:        settlement.AllowanceID,
			}
			if desired.id != oldBilling.id || desired.revision != oldBilling.revision || settlement.AllowanceID == nil {
				billing.Offering = &settlement.Offering
			}
			record, err = r.data.updateResourceBilling(ctx, uid, billing)
		} else if !applySpec {
			record, err = r.data.client.GetResource(ctx, uid, false)
		}
		if err != nil {
			hostError(&resp.Diagnostics, "Cannot update Takoform Resource billing", err)
			return
		}
		if record.UID != "" {
			actual := bindingFromResource(record)
			candidate := resp.State
			if actual == desired && !applySpec {
				candidate = planned
				if policy.Supported && !versionCleared {
					resp.Diagnostics.Append(candidate.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), priorVer)...)
				}
			}
			if !r.writeCheckedResource(ctx, &candidate, record, secrets, &resp.Diagnostics) {
				return
			}
			setWriteOnlyNullInState(ctx, &candidate, policy.Supported, &resp.Diagnostics)
			resp.State = candidate
			if actual != desired {
				resp.Diagnostics.AddError("Takoform Resource billing does not match the request", fmt.Sprintf("Requested Offering %q revision %q and Allowance %q. The Host returned Offering %q revision %q and Allowance %q at generation %d. Review the current binding and re-plan.", desired.id, desired.revision, desired.allowance, actual.id, actual.revision, actual.allowance, record.Generation))
				return
			}
			generation = record.Generation
		}
	}

	if !applySpec {
		if versionCleared {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), types.StringNull())...)
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("force_update"), force)...)
			setWriteOnlyNullInState(ctx, &resp.State, policy.Supported, &resp.Diagnostics)
		}
		return
	}

	sendForce := force.ValueBool() || (inputs != nil && !specChanged)
	record, op, err := r.data.updateSpec(ctx, uid, generation, next, inputs, sendForce)
	failed := op != nil && op.Status == "failed"
	if err != nil || failed {
		wrote := record.UID != "" && r.writeCheckedResource(ctx, &resp.State, record, secrets, &resp.Diagnostics)
		if !wrote && failed {
			recordFailedOperationMetadata(ctx, &resp.State, *op, &resp.Diagnostics)
		}
		if failed {
			recordOperationFailure(ctx, &resp.State, *op, secrets, &resp.Diagnostics)
		}
		if err != nil {
			hostError(&resp.Diagnostics, "Cannot update Takoform Resource", err)
		}
		setWriteOnlyNullInState(ctx, &resp.State, policy.Supported, &resp.Diagnostics)
		return
	}
	if policy.Supported {
		resp.Diagnostics.Append(planned.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), plannedVer)...)
	}
	setWriteOnlyNullInState(ctx, &planned, policy.Supported, &resp.Diagnostics)
	if r.writeCheckedResource(ctx, &planned, record, secrets, &resp.Diagnostics) {
		resp.State = planned
	}
}

func (r *typedResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	uid := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics).ValueString()
	generation := readGeneration(ctx, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	op, alreadyDeleted, err := r.data.deleteResource(ctx, uid, generation)
	if alreadyDeleted {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot delete Takoform Resource", err)
		return
	}
	op, err = r.data.waitForOperation(ctx, op)
	if err != nil {
		record, readErr := r.data.client.GetResource(ctx, uid, false)
		if isDeleteAlreadyDeleted(readErr, false) {
			resp.State.RemoveResource(ctx)
			return
		}
		if readErr == nil {
			r.writeCheckedResource(ctx, &resp.State, record, nil, &resp.Diagnostics)
		}
		hostError(&resp.Diagnostics, "Cannot confirm Takoform deletion", err)
		return
	}
	if op.Status == "failed" {
		record, readErr := r.data.client.GetResource(ctx, uid, false)
		wrote := readErr == nil && r.writeCheckedResource(ctx, &resp.State, record, nil, &resp.Diagnostics)
		if !wrote {
			recordFailedOperationMetadata(ctx, &resp.State, op, &resp.Diagnostics)
		}
		recordOperationFailure(ctx, &resp.State, op, nil, &resp.Diagnostics)
		return
	}
	resp.State.RemoveResource(ctx)
}

func (r *typedResource) writeCheckedResource(ctx context.Context, state *tfsdk.State, record hostv1.Resource, secrets map[string]string, diags *diag.Diagnostics) bool {
	if record.Form != r.form.FormURL() {
		diags.AddError("Takoform Resource has a different Form", fmt.Sprintf("UID %q uses %q. This resource type requires %q.", record.UID, record.Form, r.form.FormURL()))
		return false
	}
	if record.LastError != nil {
		publicError := *record.LastError
		publicError.Message = redactSecretValues(publicError.Message, secrets)
		record.LastError = &publicError
	}
	var projection diag.Diagnostics
	r.writeResource(ctx, state, record, &projection)
	diags.Append(projection...)
	return !projection.HasError()
}

func (r *typedResource) writeResource(ctx context.Context, state *tfsdk.State, record hostv1.Resource, diags *diag.Diagnostics) {
	if record.UID == "" || record.Form != r.form.FormURL() || record.Name == "" {
		diags.AddError("Wrong Host Resource identity", "Host returned a different exact Form or incomplete Resource; state was not adopted")
		return
	}
	projected := record.Spec
	if record.Confirmed != nil && (record.Confirmed.Generation < record.Generation || record.Phase == "error" || record.Phase == "pending") {
		projected = record.Confirmed.Spec
	}
	if projected == nil {
		projected = map[string]any{}
	}

	var specVal attr.Value
	if r.hasSpec() {
		var err error
		specVal, err = r.form.WireToState(ctx, projected)
		if err != nil {
			diags.AddError("Invalid Host Resource spec", err.Error()+"; state was not adopted")
			return
		}
		if !state.Raw.IsNull() {
			var current types.Object
			if getDiags := state.GetAttribute(ctx, path.Root("spec"), &current); !getDiags.HasError() && !current.IsNull() && !current.IsUnknown() {
				currentWire, curErr := r.form.PlanToWire(ctx, current)
				hostWire, hostErr := r.form.PlanToWire(ctx, specVal)
				if curErr == nil && hostErr == nil && JSONEqual(currentWire, hostWire) {
					specVal = current
				}
			}
		}
	}

	observed, err := strictjson.Marshal(record.Observed)
	if err != nil {
		diags.AddError("Invalid Host observed state", "Host observed state is not strict JSON; state was not adopted")
		return
	}
	output, err := strictjson.Marshal(record.Output)
	if err != nil {
		diags.AddError("Invalid Host Resource output", "Host output is not strict JSON; state was not adopted")
		return
	}

	derivedDefs := r.form.DerivedOutputs()
	derivedVals := make(map[string]attr.Value, len(derivedDefs))
	for _, d := range derivedDefs {
		if d.Validate != nil {
			if err := d.Validate(record); err != nil {
				diags.AddError("Invalid Host derived output", err.Error()+"; state was not adopted")
				return
			}
		}
		if d.Extract != nil {
			derivedVals[d.Name] = d.Extract(record)
		} else {
			nullVal, err := NullForType(ctx, d.Attribute.GetType())
			if err != nil {
				diags.AddError("Invalid Host derived output", err.Error())
				return
			}
			derivedVals[d.Name] = nullVal
		}
	}

	var confirmed types.Int64
	if record.Confirmed == nil {
		confirmed = types.Int64Null()
	} else {
		confirmed = types.Int64Value(record.Confirmed.Generation)
	}
	clientReference := types.StringNull()
	if record.ClientReference != nil {
		clientReference = types.StringValue(*record.ClientReference)
	}
	errorCode, errorMessage := types.StringNull(), types.StringNull()
	if record.LastError != nil {
		errorCode = types.StringValue(record.LastError.Code)
		errorMessage = types.StringValue(record.LastError.Message)
	}
	offeringID, offeringRevision, allowanceID := types.StringNull(), types.StringNull(), types.StringNull()
	if record.Billing != nil {
		offeringID = types.StringValue(record.Billing.Offering.ID)
		offeringRevision = types.StringValue(record.Billing.Offering.Revision)
		if record.Billing.AllowanceID != nil {
			allowanceID = types.StringValue(*record.Billing.AllowanceID)
		}
	}
	if allowanceID.IsNull() && !state.Raw.IsNull() {
		var configured types.String
		if d := state.GetAttribute(ctx, path.Root("allowance_id"), &configured); !d.HasError() && configured.Equal(types.StringValue("")) {
			allowanceID = configured
		}
	}

	candidate := *state
	var writeDiags diag.Diagnostics
	setString := func(name string, value types.String) {
		writeDiags.Append(candidate.SetAttribute(ctx, path.Root(name), value)...)
	}
	setString("id", types.StringValue(record.UID))
	setString("name", types.StringValue(record.Name))
	setString("client_reference", clientReference)
	setString("phase", types.StringValue(record.Phase))
	setString("observed_json", types.StringValue(string(observed)))
	setString("output_json", types.StringValue(string(output)))
	setString("last_operation", types.StringValue(record.LastOperation))
	setString("last_error_code", errorCode)
	setString("last_error_message", errorMessage)
	setString("offering_id", offeringID)
	setString("offering_revision", offeringRevision)
	setString("allowance_id", allowanceID)
	writeDiags.Append(candidate.SetAttribute(ctx, path.Root("generation"), types.Int64Value(record.Generation))...)
	writeDiags.Append(candidate.SetAttribute(ctx, path.Root("confirmed_generation"), confirmed)...)
	if specVal != nil {
		writeDiags.Append(candidate.SetAttribute(ctx, path.Root("spec"), specVal)...)
	}
	for name, val := range derivedVals {
		writeDiags.Append(candidate.SetAttribute(ctx, path.Root(name), val)...)
	}
	setWriteOnlyNullInState(ctx, &candidate, r.form.PrivateInputs().Supported, &writeDiags)
	if writeDiags.HasError() {
		diags.Append(writeDiags...)
		return
	}
	*state = candidate
}
