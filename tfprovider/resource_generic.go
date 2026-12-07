package tfprovider

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

var (
	_ resource.Resource                   = (*genericResource)(nil)
	_ resource.ResourceWithConfigure      = (*genericResource)(nil)
	_ resource.ResourceWithValidateConfig = (*genericResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*genericResource)(nil)
	_ resource.ResourceWithImportState    = (*genericResource)(nil)
)

type genericResource struct {
	typeName string
	data     *providerData
}

func (r *genericResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = r.typeName
}

func (r *genericResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attrs := map[string]schema.Attribute{
		"form": schema.StringAttribute{
			Required:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			Validators:    []validator.String{ExactFormURLValidator{}},
			Description:   "Exact Takoform v1 Form HTTPS URL (for example https://forms.example/forms/Widget/1.0.0/) supported by the configured Host. Changing this forces replacement.",
		},
		"name": schema.StringAttribute{
			Required:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			Validators:    []validator.String{IdentifierValidator{}},
			Description:   "Portable Takoform Resource name (1..128 ASCII letters, digits, '.', '_', or '-', starting with an ASCII letter or digit). Changing this forces replacement.",
		},
		"spec_json": schema.StringAttribute{
			CustomType:    JSONSemanticStringType{},
			Optional:      true,
			Computed:      true,
			Default:       stringdefault.StaticString("{}"),
			PlanModifiers: []planmodifier.String{JSONSemanticPlanModifier{}},
			Validators:    []validator.String{JSONObjectValidator{}},
			Description:   "Strict JSON object encoding the Form's public desired spec (default \"{}\"; compared semantically ignoring key order and whitespace). Never place secrets here; use private_inputs_wo instead.",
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
			Description: "When true, sends force: true on update to request Host reconciliation even without a spec_json change.",
		},
		"id": schema.StringAttribute{
			Computed:      true,
			PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			Description:   "Immutable Host-issued Resource UID. Pass this value to dependent resources and use it for import.",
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
			Description: "Strict JSON encoding of the Host's output object for this Resource. Decode with jsondecode() to pass outputs to other Resources or Providers.",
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
	addPrivateInputsSchemaAttributes(attrs)

	resp.Schema = schema.Schema{
		Version:     schemaVersion,
		Description: "Manages any Takoform v1 (takoform.com/v1) Resource identified by its exact Form URL on the configured Host, supporting third-party Forms, Settlement, Write-Only privateInputs, and native multi-provider composition.",
		Attributes:  attrs,
	}
}

func (r *genericResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *genericResource) configured(diags *diag.Diagnostics) bool {
	if r.data == nil || r.data.client == nil {
		diags.AddError("Takoform v1 provider is unavailable", "Configure a Host endpoint and its bearer credential before using the resource.")
		return false
	}
	return true
}

func (r *genericResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	validatePrivateInputsConfig(ctx, req.Config, &resp.Diagnostics)
}

func (r *genericResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func genericSpecJSONValue(ctx context.Context, reader attributeReader, diags *diag.Diagnostics) JSONSemanticStringValue {
	var value JSONSemanticStringValue
	diags.Append(reader.GetAttribute(ctx, path.Root("spec_json"), &value)...)
	return value
}

func (r *genericResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || !req.Plan.Raw.IsKnown() {
		return
	}
	plannedForm := stringAttrValue(ctx, req.Plan, "form", &resp.Diagnostics)
	plannedName := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics)
	plannedRef := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	plannedSpecJSON := genericSpecJSONValue(ctx, req.Plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plannedForm.IsNull() && !plannedForm.IsUnknown() {
		if err := hostv1.ValidateExactURL(plannedForm.ValueString(), false); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("form"), "Invalid Takoform Form URL", "form must be an exact Takoform v1 HTTPS Form URL with a path and no query, fragment, userinfo, or dot segments.")
			return
		}
	}
	if !plannedName.IsNull() && !plannedName.IsUnknown() && !hostv1.ValidateIdentifier(plannedName.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Invalid Takoform Resource name", "name must be 1..128 ASCII letters, digits, '.', '_', or '-' starting with an ASCII letter or digit.")
		return
	}
	if !plannedRef.IsNull() && !plannedRef.IsUnknown() && !hostv1.ValidateClientReference(plannedRef.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("client_reference"), "Invalid client_reference", "client_reference must be valid UTF-8 of at most 128 Unicode scalar values.")
		return
	}

	var nextSpec map[string]any
	if !plannedSpecJSON.IsNull() && !plannedSpecJSON.IsUnknown() {
		var err error
		nextSpec, err = DecodeJSONObject(plannedSpecJSON.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("spec_json"), "Invalid spec_json", err.Error())
			return
		}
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

	hasState := !req.State.Raw.IsNull() && req.State.Raw.IsKnown()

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
			resp.Diagnostics.AddAttributeError(path.Root(attrPrivateInputsWOVersion), "Invalid private_inputs_wo_version", err.Error())
			return
		}
	}

	hasPrivateInputsIntent := (!planVer.IsNull() && !planVer.IsUnknown()) || (cfgWO.present && !cfgWO.unknownMap)
	if hasPrivateInputsIntent && r.data != nil {
		if !r.data.discovery.PrivateInputs {
			resp.Diagnostics.AddAttributeError(path.Root(attrPrivateInputsWO), "Host does not advertise private inputs", "The configured Host does not support privateInputs.")
			return
		}
		if !plannedForm.IsNull() && !plannedForm.IsUnknown() {
			support, err := r.data.getFormSupport(ctx, plannedForm.ValueString())
			if err != nil {
				hostError(&resp.Diagnostics, "Host does not confirm support for "+plannedForm.ValueString(), err)
				return
			}
			if !support.PrivateInputs {
				resp.Diagnostics.AddAttributeError(path.Root(attrPrivateInputsWO), "Form does not advertise private inputs", "The Host does not advertise privateInputs support for "+plannedForm.ValueString()+".")
				return
			}
		}
	}

	if !hasState {
		return
	}

	versionRotating := !planVer.IsNull() && (planVer.IsUnknown() || (!priorVer.IsUnknown() && !planVer.Equal(priorVer)))
	if versionRotating {
		markMutationOutputsUnknown(ctx, resp, nil)
	}

	priorForm := stringAttrValue(ctx, req.State, "form", &resp.Diagnostics)
	var priorConfirmed types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("confirmed_generation"), &priorConfirmed)...)
	priorPhase := stringAttrValue(ctx, req.State, "phase", &resp.Diagnostics)
	priorSpecJSON := genericSpecJSONValue(ctx, req.State, &resp.Diagnostics)
	var force types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("force_update"), &force)...)
	if resp.Diagnostics.HasError() {
		return
	}

	sameForm := !plannedForm.IsUnknown() && !priorForm.IsUnknown() && plannedForm.Equal(priorForm)
	if sameForm && !priorForm.IsNull() {
		modifyAllowancePlan(ctx, r.data, priorForm.ValueString(), nil, req, resp)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	if priorConfirmed.IsNull() {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("id"))
	} else if !priorPhase.IsNull() && !priorPhase.IsUnknown() && priorPhase.ValueString() == "error" {
		markMutationOutputsUnknown(ctx, resp, nil)
	}

	specUnknown := plannedSpecJSON.IsUnknown()
	specChanged := specUnknown
	if !specUnknown {
		if !plannedSpecJSON.IsNull() && !priorSpecJSON.IsNull() && !priorSpecJSON.IsUnknown() {
			priorSpec, priorErr := DecodeJSONObject(priorSpecJSON.ValueString())
			if priorErr == nil && nextSpec != nil && JSONEqual(priorSpec, nextSpec) {
				specChanged = false
				if !plannedSpecJSON.Equal(priorSpecJSON) {
					resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("spec_json"), priorSpecJSON)...)
				}
			} else {
				specChanged = true
			}
		} else {
			specChanged = !plannedSpecJSON.Equal(priorSpecJSON)
		}
	}
	if specChanged || force.ValueBool() {
		markMutationOutputsUnknown(ctx, resp, nil)
	}

	if sameForm && !priorForm.IsNull() && r.data != nil && (specChanged || versionRotating) {
		if support, err := r.data.getFormSupport(ctx, priorForm.ValueString()); err == nil && !support.Update {
			if specChanged {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("spec_json"))
			}
			if versionRotating {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root(attrPrivateInputsWOVersion))
			}
		}
	}

	if len(resp.RequiresReplace) == 0 && !priorConfirmed.IsNull() && (priorPhase.IsNull() || priorPhase.IsUnknown() || priorPhase.ValueString() != "error") {
		preserveComputedStateIfNoOp(req.State.Raw, resp, nil)
	}
}

func (r *genericResource) resolvePrivateInputsForApply(
	ctx context.Context,
	cfg tfsdk.Config,
	plan tfsdk.Plan,
	formURL string,
	priorVersion string,
	create bool,
	force bool,
	support hostv1.FormSupport,
) (*map[string]string, error) {
	var diags diag.Diagnostics
	planVer := stringAttrValue(ctx, plan, attrPrivateInputsWOVersion, &diags)
	if diags.HasError() {
		return nil, errors.New("cannot read private_inputs_wo_version from plan")
	}
	cfgWO := readPrivateInputsFromConfig(ctx, cfg, &diags)
	if diags.HasError() {
		return nil, errors.New("cannot read private_inputs_wo from configuration")
	}

	hasVersion := !planVer.IsNull() && !planVer.IsUnknown()
	versionChanged := hasVersion && planVer.ValueString() != priorVersion

	shouldSend := false
	if create {
		shouldSend = hasVersion || cfgWO.present
	} else {
		shouldSend = versionChanged || (force && (hasVersion || cfgWO.present))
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
		return nil, fmt.Errorf("Form %s does not advertise private inputs", formURL)
	}
	inputs := maps.Clone(cfgWO.values)
	if inputs == nil {
		inputs = map[string]string{}
	}
	return &inputs, nil
}

func (r *genericResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	id := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics)
	priorForm := stringAttrValue(ctx, req.State, "form", &resp.Diagnostics)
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
		r.writeCheckedResource(ctx, &resp.State, priorForm.ValueString(), record, nil, &resp.Diagnostics)
		setWriteOnlyNullInState(ctx, &resp.State, true, &resp.Diagnostics)
	}
}

func (r *genericResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	secrets := collectSecretsForRedaction(ctx, req.Config)
	defer redactDiagnostics(&resp.Diagnostics, secrets)

	resp.State = tfsdk.State{Schema: req.Plan.Schema}
	resp.State.RemoveResource(ctx)
	if !r.configured(&resp.Diagnostics) {
		return
	}
	formURL := stringAttrValue(ctx, req.Plan, "form", &resp.Diagnostics).ValueString()
	name := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics).ValueString()
	ref := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	specJSON := genericSpecJSONValue(ctx, req.Plan, &resp.Diagnostics)
	selection := readBilling(ctx, req.Plan, &resp.Diagnostics)
	generatedReference := ref.IsNull() || ref.IsUnknown()
	if !req.Config.Raw.IsNull() && req.Config.Raw.IsKnown() {
		configured := stringAttrValue(ctx, req.Config, "client_reference", &resp.Diagnostics)
		generatedReference = generatedReference || configured.IsNull()
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if err := hostv1.ValidateExactURL(formURL, false); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("form"), "Invalid Takoform Form URL", "form must be an exact Takoform v1 HTTPS Form URL.")
		return
	}
	if !hostv1.ValidateIdentifier(name) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Invalid Takoform Resource name", "name must be 1..128 ASCII letters, digits, '.', '_', or '-' starting with an ASCII letter or digit.")
		return
	}
	specRaw := "{}"
	if !specJSON.IsNull() && !specJSON.IsUnknown() {
		specRaw = specJSON.ValueString()
	}
	spec, err := DecodeJSONObject(specRaw)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("spec_json"), "Invalid spec_json", err.Error())
		return
	}
	reference := ref.ValueString()
	if generatedReference {
		reference = uuid.NewString()
	} else if !hostv1.ValidateClientReference(reference) {
		resp.Diagnostics.AddAttributeError(path.Root("client_reference"), "Invalid client_reference", "client_reference must be valid UTF-8 of at most 128 Unicode scalar values.")
		return
	}

	support, err := r.data.getFormSupport(ctx, formURL)
	if err != nil {
		hostError(&resp.Diagnostics, "Host does not confirm support for "+formURL, err)
		return
	}
	settlement, err := r.data.resolveSettlement(ctx, formURL, selection, billingBinding{})
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot select Takoform settlement", err)
		return
	}
	inputs, err := r.resolvePrivateInputsForApply(ctx, req.Config, req.Plan, formURL, "", true, false, support)
	if err != nil {
		resp.Diagnostics.AddError("Invalid apply-time private inputs", err.Error())
		return
	}

	intent := hostv1.CreateResourceRequest{
		IdempotencyKey:  uuid.NewString(),
		Form:            formURL,
		Name:            name,
		ClientReference: &reference,
		Spec:            spec,
		PrivateInputs:   inputs,
		Settlement:      settlement,
	}
	planned := tfsdk.State{Schema: req.Plan.Schema, Raw: req.Plan.Raw}
	setWriteOnlyNullInState(ctx, &planned, true, &resp.Diagnostics)

	op, err := r.data.client.CreateResource(ctx, intent)
	if err != nil {
		if hostv1.IsNameConflict(err) {
			resp.Diagnostics.AddError("Takoform Resource name already exists", fmt.Sprintf("A Resource named %q already exists for %s. To manage it in this state, import its exact Resource UID, or choose a different name.", name, formURL))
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
			resp.Diagnostics.AddError("Takoform Resource name already exists", fmt.Sprintf("A Resource named %q already exists for %s. To manage it in this state, import its exact Resource UID, or choose a different name.", name, formURL))
			return
		}
		hostError(&resp.Diagnostics, "Takoform create did not return an Operation", err)
		return
	}
	r.finishCreate(ctx, planned, intent, op, false, secrets, &resp.State, &resp.Diagnostics)
}

func (r *genericResource) finishCreate(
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
		if record.Form != intent.Form || record.Name != intent.Name || record.ClientReference == nil || *record.ClientReference != reference {
			hostError(diags, "Unexpected Takoform create result", fmt.Errorf("UID %q does not match the planned exact Form, name, and client_reference", record.UID))
			if op.Status == "failed" {
				recordOperationFailure(ctx, nil, op, secrets, diags)
			}
			return
		}
		if recovered {
			if err := verifyGenericRecoveredSpec(record, intent.Spec, intent.Settlement); err != nil {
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
		if op.Status != "succeeded" {
			diags.Append(planned.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), types.StringNull())...)
		}
		setWriteOnlyNullInState(ctx, &planned, true, diags)
		if r.writeCheckedResource(ctx, &planned, intent.Form, record, secrets, diags) {
			*state = planned
		}
	}

	verified := err == nil || !recovered
	keepIdentity := state.Raw.IsNull() && verified
	if keepIdentity {
		fallback := hostv1.Resource{
			UID:             op.ResourceUID,
			Form:            intent.Form,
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
		if op.Status != "succeeded" {
			diags.Append(safe.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), types.StringNull())...)
		}
		setWriteOnlyNullInState(ctx, &safe, true, diags)
		if r.writeCheckedResource(ctx, &safe, intent.Form, fallback, secrets, diags) {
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

func verifyGenericRecoveredSpec(record hostv1.Resource, expectedSpec map[string]any, settlement *hostv1.CreateResourceSettlement) error {
	encoded, err := strictjson.Marshal(record.Spec)
	if err != nil {
		return fmt.Errorf("UID %q has invalid spec; import the UID to reconcile it", record.UID)
	}
	actualSpec, err := DecodeJSONObject(string(encoded))
	if err != nil || !JSONEqual(actualSpec, expectedSpec) {
		return fmt.Errorf("UID %q has different public desired inputs; import the UID to reconcile them", record.UID)
	}
	if bindingFromSettlement(settlement) != bindingFromResource(record) {
		return fmt.Errorf("UID %q has a different settlement binding; import the UID to reconcile it", record.UID)
	}
	return nil
}

func (r *genericResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	secrets := collectSecretsForRedaction(ctx, req.Config)
	defer redactDiagnostics(&resp.Diagnostics, secrets)

	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	uid := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics).ValueString()
	generation := readGeneration(ctx, req.State, &resp.Diagnostics)
	priorForm := stringAttrValue(ctx, req.State, "form", &resp.Diagnostics)
	plannedForm := stringAttrValue(ctx, req.Plan, "form", &resp.Diagnostics)
	priorName := stringAttrValue(ctx, req.State, "name", &resp.Diagnostics)
	plannedName := stringAttrValue(ctx, req.Plan, "name", &resp.Diagnostics)
	priorReference := stringAttrValue(ctx, req.State, "client_reference", &resp.Diagnostics)
	plannedReference := stringAttrValue(ctx, req.Plan, "client_reference", &resp.Diagnostics)
	priorSpecJSON := genericSpecJSONValue(ctx, req.State, &resp.Diagnostics)
	plannedSpecJSON := genericSpecJSONValue(ctx, req.Plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plannedForm.Equal(priorForm) || !plannedName.Equal(priorName) || (!plannedReference.IsNull() && !plannedReference.IsUnknown() && !plannedReference.Equal(priorReference)) {
		resp.Diagnostics.AddError("Resource identity requires replacement", "The Resource form, name, and client reference are immutable.")
		return
	}
	formURL := priorForm.ValueString()

	priorRaw := "{}"
	if !priorSpecJSON.IsNull() && !priorSpecJSON.IsUnknown() {
		priorRaw = priorSpecJSON.ValueString()
	}
	priorSpec, err := DecodeJSONObject(priorRaw)
	if err != nil {
		resp.Diagnostics.AddError("Invalid prior spec_json", err.Error())
		return
	}
	nextRaw := "{}"
	if !plannedSpecJSON.IsNull() && !plannedSpecJSON.IsUnknown() {
		nextRaw = plannedSpecJSON.ValueString()
	}
	nextSpec, err := DecodeJSONObject(nextRaw)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("spec_json"), "Invalid spec_json", err.Error())
		return
	}

	oldBilling := readBilling(ctx, req.State, &resp.Diagnostics)
	newBilling := updateBillingSelection(ctx, req, oldBilling, &resp.Diagnostics)
	var force types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("force_update"), &force)...)
	priorVer := stringAttrValue(ctx, req.State, attrPrivateInputsWOVersion, &resp.Diagnostics)
	plannedVer := stringAttrValue(ctx, req.Plan, attrPrivateInputsWOVersion, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	versionChanged := !plannedVer.IsNull() && !plannedVer.IsUnknown() && plannedVer.ValueString() != priorVer.ValueString()
	versionCleared := plannedVer.IsNull() && !priorVer.IsNull()
	specChanged := !JSONEqual(priorSpec, nextSpec)
	billingChanged := newBilling != oldBilling
	applySpec := specChanged || versionChanged || force.ValueBool() || (!billingChanged && !versionCleared)

	var inputs *map[string]string
	if applySpec {
		support, supportErr := r.data.getFormSupport(ctx, formURL)
		if supportErr != nil {
			hostError(&resp.Diagnostics, "Host does not confirm support for "+formURL, supportErr)
			return
		}
		if (specChanged || versionChanged) && !support.Update {
			resp.Diagnostics.AddError("Form does not support in-place updates", "Re-plan to replace this Resource for "+formURL+".")
			return
		}
		inputs, err = r.resolvePrivateInputsForApply(ctx, req.Config, req.Plan, formURL, priorVer.ValueString(), false, force.ValueBool(), support)
		if err != nil {
			resp.Diagnostics.AddError("Invalid apply-time private inputs", err.Error())
			return
		}
	}

	var settlement *hostv1.CreateResourceSettlement
	if billingChanged {
		settlement, err = r.data.resolveSettlement(ctx, formURL, newBilling, oldBilling)
		if err != nil {
			hostError(&resp.Diagnostics, "Cannot select Takoform settlement", err)
			return
		}
	}

	planned := tfsdk.State{Schema: req.Plan.Schema, Raw: req.Plan.Raw}
	setWriteOnlyNullInState(ctx, &planned, true, &resp.Diagnostics)

	if settlement != nil {
		desired := bindingFromSettlement(settlement)
		var record hostv1.Resource
		if desired != oldBilling {
			billing := hostv1.UpdateResourceBillingRequest{
				IdempotencyKey:     "tf-v1-billing-" + rand.Text(),
				ExpectedGeneration: generation,
				AllowanceID:        settlement.AllowanceID,
			}
			if desired.id != oldBilling.id || desired.revision != oldBilling.revision || settlement.AllowanceID == nil {
				billing.Offering = &settlement.Offering
			}
			record, err = r.data.client.UpdateResourceBilling(ctx, uid, billing)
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
				if !versionCleared {
					resp.Diagnostics.Append(candidate.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), priorVer)...)
				}
			}
			if !r.writeCheckedResource(ctx, &candidate, formURL, record, secrets, &resp.Diagnostics) {
				return
			}
			setWriteOnlyNullInState(ctx, &candidate, true, &resp.Diagnostics)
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
			setWriteOnlyNullInState(ctx, &resp.State, true, &resp.Diagnostics)
		}
		return
	}

	sendForce := force.ValueBool() || (inputs != nil && !specChanged)
	record, op, err := r.data.updateSpec(ctx, uid, generation, nextSpec, inputs, sendForce)
	failed := op != nil && op.Status == "failed"
	if err != nil || failed {
		wrote := record.UID != "" && r.writeCheckedResource(ctx, &resp.State, formURL, record, secrets, &resp.Diagnostics)
		if !wrote && failed {
			recordFailedOperationMetadata(ctx, &resp.State, *op, &resp.Diagnostics)
		}
		if failed {
			recordOperationFailure(ctx, &resp.State, *op, secrets, &resp.Diagnostics)
		}
		if err != nil {
			hostError(&resp.Diagnostics, "Cannot update Takoform Resource", err)
		}
		setWriteOnlyNullInState(ctx, &resp.State, true, &resp.Diagnostics)
		return
	}
	resp.Diagnostics.Append(planned.SetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), plannedVer)...)
	setWriteOnlyNullInState(ctx, &planned, true, &resp.Diagnostics)
	if r.writeCheckedResource(ctx, &planned, formURL, record, secrets, &resp.Diagnostics) {
		resp.State = planned
	}
}

func (r *genericResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.State = req.State
	if !r.configured(&resp.Diagnostics) {
		return
	}
	uid := stringAttrValue(ctx, req.State, "id", &resp.Diagnostics).ValueString()
	formURL := stringAttrValue(ctx, req.State, "form", &resp.Diagnostics).ValueString()
	generation := readGeneration(ctx, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	op, err := r.data.client.DeleteResource(ctx, uid, hostv1.DeleteResourceRequest{
		ExpectedGeneration: generation,
		IdempotencyKey:     "tf-v1-delete-" + rand.Text(),
	})
	if hostv1.IsNotFound(err) {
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
		if hostv1.IsNotFound(readErr) {
			resp.State.RemoveResource(ctx)
			return
		}
		if readErr == nil {
			r.writeCheckedResource(ctx, &resp.State, formURL, record, nil, &resp.Diagnostics)
		}
		hostError(&resp.Diagnostics, "Cannot confirm Takoform deletion", err)
		return
	}
	if op.Status == "failed" {
		record, readErr := r.data.client.GetResource(ctx, uid, false)
		wrote := readErr == nil && r.writeCheckedResource(ctx, &resp.State, formURL, record, nil, &resp.Diagnostics)
		if !wrote {
			recordFailedOperationMetadata(ctx, &resp.State, op, &resp.Diagnostics)
		}
		recordOperationFailure(ctx, &resp.State, op, nil, &resp.Diagnostics)
		return
	}
	resp.State.RemoveResource(ctx)
}

func (r *genericResource) writeCheckedResource(ctx context.Context, state *tfsdk.State, expectedForm string, record hostv1.Resource, secrets map[string]string, diags *diag.Diagnostics) bool {
	if expectedForm != "" && record.Form != expectedForm {
		diags.AddError("Takoform Resource has a different Form", fmt.Sprintf("UID %q uses %q. This resource state expects %q.", record.UID, record.Form, expectedForm))
		return false
	}
	if record.LastError != nil {
		publicError := *record.LastError
		publicError.Message = redactSecretValues(publicError.Message, secrets)
		record.LastError = &publicError
	}
	var projection diag.Diagnostics
	writeGenericResource(ctx, state, record, &projection)
	diags.Append(projection...)
	return !projection.HasError()
}

func writeGenericResource(ctx context.Context, state *tfsdk.State, record hostv1.Resource, diags *diag.Diagnostics) {
	if record.UID == "" || record.Name == "" || hostv1.ValidateExactURL(record.Form, false) != nil {
		diags.AddError("Wrong Host Resource identity", "Host returned an invalid exact Form or incomplete Resource; state was not adopted")
		return
	}
	projected := record.Spec
	if record.Confirmed != nil && (record.Confirmed.Generation < record.Generation || record.Phase == "error" || record.Phase == "pending") {
		projected = record.Confirmed.Spec
	}
	if projected == nil {
		projected = map[string]any{}
	}
	encodedSpec, err := strictjson.Marshal(projected)
	if err != nil {
		diags.AddError("Invalid Host Resource spec", "Host spec cannot be encoded as strict JSON; state was not adopted")
		return
	}
	hostSpecVal, err := DecodeJSONObject(string(encodedSpec))
	if err != nil {
		diags.AddError("Invalid Host Resource spec", "Host spec is not a strict JSON object; state was not adopted")
		return
	}
	specJSON := string(encodedSpec)
	if !state.Raw.IsNull() {
		var current JSONSemanticStringValue
		if getDiags := state.GetAttribute(ctx, path.Root("spec_json"), &current); !getDiags.HasError() && !current.IsNull() && !current.IsUnknown() {
			if currentVal, currentErr := DecodeJSONObject(current.ValueString()); currentErr == nil && JSONEqual(currentVal, hostSpecVal) {
				specJSON = current.ValueString()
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
	setString("form", types.StringValue(record.Form))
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
	writeDiags.Append(candidate.SetAttribute(ctx, path.Root("spec_json"), JSONSemanticStringValue{StringValue: types.StringValue(specJSON)})...)
	writeDiags.Append(candidate.SetAttribute(ctx, path.Root("generation"), types.Int64Value(record.Generation))...)
	writeDiags.Append(candidate.SetAttribute(ctx, path.Root("confirmed_generation"), confirmed)...)
	setWriteOnlyNullInState(ctx, &candidate, true, &writeDiags)
	if writeDiags.HasError() {
		diags.Append(writeDiags...)
		return
	}
	*state = candidate
}
