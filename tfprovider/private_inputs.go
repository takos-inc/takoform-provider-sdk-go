package tfprovider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	attrPrivateInputsWO        = "private_inputs_wo"
	attrPrivateInputsWOVersion = "private_inputs_wo_version"
	redactedPlaceholder        = "[REDACTED]"
)

func addPrivateInputsSchemaAttributes(attrs map[string]schema.Attribute) {
	attrs[attrPrivateInputsWO] = schema.MapAttribute{
		ElementType: types.StringType,
		Optional:    true,
		WriteOnly:   true,
		Sensitive:   true,
		Description: "Write-only map of secret key/value pairs delivered to the Host as privateInputs on apply. Never written to Terraform/OpenTofu state and redacted from all diagnostics. Must be paired with private_inputs_wo_version.",
	}
	attrs[attrPrivateInputsWOVersion] = schema.StringAttribute{
		Optional:    true,
		Description: "Non-empty version tag (1..128 UTF-8 characters) paired with private_inputs_wo. Stored in state to track rotations without storing secret values. Changing this value triggers secret delivery or replacement.",
	}
}

// validatePrivateInputsVersion checks that version is 1..128 valid UTF-8 runes
// and contains at least one non-whitespace character.
func validatePrivateInputsVersion(version string) error {
	if !utf8.ValidString(version) {
		return errors.New("private_inputs_wo_version must be valid UTF-8")
	}
	count := utf8.RuneCountInString(version)
	if count < 1 || count > 128 || strings.TrimSpace(version) == "" {
		return errors.New("private_inputs_wo_version must be 1..128 non-empty UTF-8 characters")
	}
	return nil
}

// validatePrivateInputsConfig validates config-only Write-Only privateInputs
// invariants during ValidateConfig.
func validatePrivateInputsConfig(ctx context.Context, cfg tfsdk.Config, diags *diag.Diagnostics) {
	if cfg.Raw.IsNull() || !cfg.Raw.IsKnown() {
		return
	}
	var woMap types.Map
	var woVersion types.String
	diags.Append(cfg.GetAttribute(ctx, path.Root(attrPrivateInputsWO), &woMap)...)
	diags.Append(cfg.GetAttribute(ctx, path.Root(attrPrivateInputsWOVersion), &woVersion)...)
	if diags.HasError() {
		return
	}

	if !woVersion.IsNull() && !woVersion.IsUnknown() {
		if err := validatePrivateInputsVersion(woVersion.ValueString()); err != nil {
			diags.AddAttributeError(path.Root(attrPrivateInputsWOVersion), "Invalid private_inputs_wo_version", err.Error())
			return
		}
	}

	if !woMap.IsNull() && !woMap.IsUnknown() {
		for key, elem := range woMap.Elements() {
			if key == "" || !utf8.ValidString(key) {
				diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Invalid private_inputs_wo key", "private_inputs_wo keys must be non-empty valid UTF-8 strings.")
				return
			}
			strVal, ok := elem.(types.String)
			if !ok {
				diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Invalid private_inputs_wo value", "private_inputs_wo values must be strings.")
				return
			}
			if strVal.IsNull() {
				diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Null private_inputs_wo value", fmt.Sprintf("private_inputs_wo entry %q must not be null.", key))
				return
			}
			if !strVal.IsUnknown() && !utf8.ValidString(strVal.ValueString()) {
				diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Invalid private_inputs_wo value", fmt.Sprintf("private_inputs_wo entry %q must be valid UTF-8.", key))
				return
			}
		}
	}

	// Pair check: setting one requires setting the other (skip when either side is unknown).
	if woMap.IsUnknown() || woVersion.IsUnknown() {
		return
	}
	hasMap := !woMap.IsNull()
	hasVersion := !woVersion.IsNull()
	if hasMap && !hasVersion {
		diags.AddAttributeError(
			path.Root(attrPrivateInputsWOVersion),
			"Missing private_inputs_wo_version",
			"private_inputs_wo_version must be set whenever private_inputs_wo is configured, so rotations are explicitly tracked.",
		)
	}
	if hasVersion && !hasMap {
		diags.AddAttributeError(
			path.Root(attrPrivateInputsWO),
			"Missing private_inputs_wo",
			"private_inputs_wo must be set whenever private_inputs_wo_version is configured.",
		)
	}
}

type configPrivateInputs struct {
	present       bool
	unknownMap    bool
	unknownValues bool
	keys          []string
	values        map[string]string
}

// readPrivateInputsFromConfig reads private_inputs_wo strictly from req.Config
// (never from req.Plan or req.State).
func readPrivateInputsFromConfig(ctx context.Context, cfg tfsdk.Config, diags *diag.Diagnostics) configPrivateInputs {
	var out configPrivateInputs
	if cfg.Raw.IsNull() || !cfg.Raw.IsKnown() {
		return out
	}
	var woMap types.Map
	diags.Append(cfg.GetAttribute(ctx, path.Root(attrPrivateInputsWO), &woMap)...)
	if diags.HasError() {
		return out
	}
	if woMap.IsUnknown() {
		out.present = true
		out.unknownMap = true
		return out
	}
	if woMap.IsNull() {
		return out
	}
	out.present = true
	elems := woMap.Elements()
	out.keys = make([]string, 0, len(elems))
	out.values = make(map[string]string, len(elems))
	for k, raw := range elems {
		out.keys = append(out.keys, k)
		strVal, ok := raw.(types.String)
		if !ok {
			diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Invalid private_inputs_wo value", "private_inputs_wo values must be strings.")
			return out
		}
		if strVal.IsUnknown() {
			out.unknownValues = true
			continue
		}
		if strVal.IsNull() {
			diags.AddAttributeError(path.Root(attrPrivateInputsWO), "Null private_inputs_wo value", fmt.Sprintf("private_inputs_wo entry %q must not be null.", k))
			return out
		}
		out.values[k] = strVal.ValueString()
	}
	slices.Sort(out.keys)
	return out
}

// collectSecretsForRedaction reads any known non-empty string values from
// req.Config's private_inputs_wo for diagnostic redaction without mutating diagnostics.
func collectSecretsForRedaction(ctx context.Context, cfg tfsdk.Config) map[string]string {
	if cfg.Raw.IsNull() || !cfg.Raw.IsKnown() {
		return nil
	}
	var woMap types.Map
	if d := cfg.GetAttribute(ctx, path.Root(attrPrivateInputsWO), &woMap); d.HasError() || woMap.IsNull() || woMap.IsUnknown() {
		return nil
	}
	secrets := make(map[string]string, len(woMap.Elements()))
	for k, raw := range woMap.Elements() {
		if strVal, ok := raw.(types.String); ok && !strVal.IsNull() && !strVal.IsUnknown() {
			if val := strVal.ValueString(); val != "" {
				secrets[k] = val
			}
		}
	}
	return secrets
}

// validateKeySetMatch verifies that suppliedKeys exactly equals requiredKeys (as sets).
func validateKeySetMatch(suppliedKeys, requiredKeys []string) error {
	reqSet := make(map[string]bool, len(requiredKeys))
	for _, k := range requiredKeys {
		reqSet[k] = true
	}
	supSet := make(map[string]bool, len(suppliedKeys))
	for _, k := range suppliedKeys {
		supSet[k] = true
	}
	var missing, extra []string
	for k := range reqSet {
		if !supSet[k] {
			missing = append(missing, k)
		}
	}
	for k := range supSet {
		if !reqSet[k] {
			extra = append(extra, k)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	slices.Sort(missing)
	slices.Sort(extra)
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "missing keys: "+strings.Join(missing, ", "))
	}
	if len(extra) > 0 {
		parts = append(parts, "unexpected keys: "+strings.Join(extra, ", "))
	}
	return fmt.Errorf("private_inputs_wo keys must exactly match required keys (%s)", strings.Join(parts, "; "))
}

// keySetAdded reports whether nextKeys contains at least one key not present in priorKeys.
func keySetAdded(priorKeys, nextKeys []string) bool {
	if len(nextKeys) == 0 {
		return false
	}
	prior := make(map[string]bool, len(priorKeys))
	for _, k := range priorKeys {
		prior[k] = true
	}
	for _, k := range nextKeys {
		if !prior[k] {
			return true
		}
	}
	return false
}

// redactSecretValues replaces every non-empty secret value in text with [REDACTED],
// replacing longer values before shorter substrings.
func redactSecretValues(text string, secrets map[string]string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	values := make([]string, 0, len(secrets))
	for _, value := range secrets {
		if value != "" {
			values = append(values, value)
		}
	}
	if len(values) == 0 {
		return text
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, value := range values {
		text = strings.ReplaceAll(text, value, redactedPlaceholder)
	}
	return text
}

// redactDiagnostics rewrites every diagnostic in diags so that no non-empty
// value from secrets can leak in any Summary or Detail.
func redactDiagnostics(diags *diag.Diagnostics, secrets map[string]string) {
	if diags == nil || len(*diags) == 0 || len(secrets) == 0 {
		return
	}
	out := make(diag.Diagnostics, 0, len(*diags))
	for _, d := range *diags {
		summary := redactSecretValues(d.Summary(), secrets)
		detail := redactSecretValues(d.Detail(), secrets)
		if summary == d.Summary() && detail == d.Detail() {
			out.Append(d)
			continue
		}
		if withPath, ok := d.(diag.DiagnosticWithPath); ok {
			switch d.Severity() {
			case diag.SeverityError:
				out.AddAttributeError(withPath.Path(), summary, detail)
			case diag.SeverityWarning:
				out.AddAttributeWarning(withPath.Path(), summary, detail)
			default:
				out.AddAttributeError(withPath.Path(), summary, detail)
			}
			continue
		}
		switch d.Severity() {
		case diag.SeverityError:
			out.AddError(summary, detail)
		case diag.SeverityWarning:
			out.AddWarning(summary, detail)
		default:
			out.AddError(summary, detail)
		}
	}
	*diags = out
}
