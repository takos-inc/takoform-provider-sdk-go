package tfprovider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func markMutationOutputsUnknown(ctx context.Context, resp *resource.ModifyPlanResponse, derived []DerivedOutput) {
	for _, field := range []string{"generation", "confirmed_generation"} {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(field), types.Int64Unknown())...)
	}
	for _, field := range []string{"phase", "observed_json", "output_json", "last_operation", "last_error_code", "last_error_message"} {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(field), types.StringUnknown())...)
	}
	for _, d := range derived {
		unknownVal, err := UnknownForType(ctx, d.Attribute.GetType())
		if err != nil {
			resp.Diagnostics.AddError("Cannot mark derived output unknown", err.Error())
			continue
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(d.Name), unknownVal)...)
	}
}

func preserveComputedStateIfNoOp(stateRaw tftypes.Value, resp *resource.ModifyPlanResponse, derived []DerivedOutput) {
	if stateRaw.IsNull() || !stateRaw.IsKnown() || resp.Plan.Raw.IsNull() || !resp.Plan.Raw.IsKnown() {
		return
	}
	var priorFields, planFields map[string]tftypes.Value
	if stateRaw.As(&priorFields) != nil || resp.Plan.Raw.As(&planFields) != nil {
		return
	}
	if forceVal, ok := planFields["force_update"]; ok && forceVal.IsKnown() && !forceVal.IsNull() {
		var force bool
		if forceVal.As(&force) == nil && force {
			return
		}
	}
	inputAttrs := []string{
		"form",
		"name",
		"client_reference",
		"offering_id",
		"offering_revision",
		"allowance_id",
		"force_update",
		attrPrivateInputsWOVersion,
		"spec",
		"spec_json",
	}
	for _, key := range inputAttrs {
		planVal, hasPlan := planFields[key]
		priorVal, hasPrior := priorFields[key]
		if !hasPlan && !hasPrior {
			continue
		}
		if hasPlan != hasPrior || !planVal.IsFullyKnown() || !planVal.Equal(priorVal) {
			return
		}
	}
	computedAttrs := []string{
		"confirmed_generation",
		"generation",
		"phase",
		"observed_json",
		"output_json",
		"last_operation",
		"last_error_code",
		"last_error_message",
	}
	for _, d := range derived {
		computedAttrs = append(computedAttrs, d.Name)
	}
	updated := false
	for _, key := range computedAttrs {
		priorVal, hasPrior := priorFields[key]
		planVal, hasPlan := planFields[key]
		if !hasPrior || !hasPlan || !priorVal.IsFullyKnown() || planVal.Equal(priorVal) {
			continue
		}
		planFields[key] = priorVal
		updated = true
	}
	if updated {
		resp.Plan.Raw = tftypes.NewValue(resp.Plan.Raw.Type(), planFields)
	}
}

func readGeneration(ctx context.Context, state tfsdk.State, diags *diag.Diagnostics) int64 {
	var generation types.Int64
	diags.Append(state.GetAttribute(ctx, path.Root("generation"), &generation)...)
	if !diags.HasError() && generation.ValueInt64() < 1 {
		diags.AddError("Missing Takoform Resource generation", "Refresh the Resource before attempting a generation-fenced mutation.")
	}
	return generation.ValueInt64()
}

func setWriteOnlyNullInState(ctx context.Context, state *tfsdk.State, hasPrivateInputs bool, diags *diag.Diagnostics) {
	if !hasPrivateInputs || state == nil || state.Raw.IsNull() {
		return
	}
	diags.Append(state.SetAttribute(ctx, path.Root(attrPrivateInputsWO), types.MapNull(types.StringType))...)
}
