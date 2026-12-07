package tfprovider_test

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
)

func TestGenericResourceSemanticSpecDynamicUpdateWriteOnlyAndImport(t *testing.T) {
	host := newTestFakeHost(t)
	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	// 1. Create generic resource with arbitrary third-party Form URL + Write-Only secrets.
	cfgV1 := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, genericFormURL),
		"name":                      tftypes.NewValue(tftypes.String, "cache-1"),
		"spec_json":                 tftypes.NewValue(tftypes.String, `{"size": 1.0, "tier": "standard"}`),
		"private_inputs_wo":         stringMapValue(map[string]any{"CACHE_PASS": "gen-secret-1"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v1"),
	}
	p1, plan1 := h.planResource("demo_resource", tftypes.Value{}, cfgV1)
	if hasErrorDiag(p1.Diagnostics) {
		t.Fatalf("generic create plan failed: %s", formatDiags(p1.Diagnostics))
	}
	a1, st1 := h.applyResource("demo_resource", tftypes.Value{}, plan1, cfgV1)
	if hasErrorDiag(a1.Diagnostics) {
		t.Fatalf("generic create apply failed: %s", formatDiags(a1.Diagnostics))
	}
	uid := stateString(t, st1, "id")
	if !stateField(t, st1, "private_inputs_wo").IsNull() {
		t.Fatal("generic resource private_inputs_wo must be null in state")
	}
	gotSec, ok := host.LastPrivateInputs(uid)
	if !ok || gotSec["CACHE_PASS"] != "gen-secret-1" {
		t.Fatalf("generic Host LastPrivateInputs = %+v (%v)", gotSec, ok)
	}

	// 2. Semantically equal spec_json (reordered keys, different spacing, 1 vs 1.0) -> ZERO diff!
	cfgSemEqual := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, genericFormURL),
		"name":                      tftypes.NewValue(tftypes.String, "cache-1"),
		"spec_json":                 tftypes.NewValue(tftypes.String, `{"tier":"standard","size":1}`),
		"private_inputs_wo":         stringMapValue(map[string]any{"CACHE_PASS": "gen-secret-1"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v1"),
	}
	pEq, planEq := h.planResource("demo_resource", st1, cfgSemEqual)
	if hasErrorDiag(pEq.Diagnostics) || len(pEq.RequiresReplace) != 0 {
		t.Fatalf("semantic equal plan failed: %s", formatDiags(pEq.Diagnostics))
	}
	if !planEq.Equal(st1) {
		t.Fatalf("semantically equal spec_json drifted:\nprior:   %s\nplanned: %s", st1, planEq)
	}

	// 3. Mutable FormSupport (update: true) rotates Write-Only secrets in place!
	cfgRot := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, genericFormURL),
		"name":                      tftypes.NewValue(tftypes.String, "cache-1"),
		"spec_json":                 tftypes.NewValue(tftypes.String, `{"size": 1.0, "tier": "standard"}`),
		"private_inputs_wo":         stringMapValue(map[string]any{"CACHE_PASS": "gen-secret-2"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v2"),
	}
	pRot, planRot := h.planResource("demo_resource", st1, cfgRot)
	if hasErrorDiag(pRot.Diagnostics) || len(pRot.RequiresReplace) != 0 {
		t.Fatalf("generic mutable secret rotation plan failed: diags=%s replace=%v", formatDiags(pRot.Diagnostics), pRot.RequiresReplace)
	}
	aRot, st2 := h.applyResource("demo_resource", st1, planRot, cfgRot)
	if hasErrorDiag(aRot.Diagnostics) {
		t.Fatalf("generic mutable secret rotation apply failed: %s", formatDiags(aRot.Diagnostics))
	}
	if stateString(t, st2, "id") != uid || stateInt64(t, st2, "generation") != 2 {
		t.Fatalf("generic rotation unexpected state: id=%q gen=%d", stateString(t, st2, "id"), stateInt64(t, st2, "generation"))
	}
	gotSec, _ = host.LastPrivateInputs(uid)
	if gotSec["CACHE_PASS"] != "gen-secret-2" {
		t.Fatalf("Host did not receive rotated generic secret: %+v", gotSec)
	}

	// 4. Immutable FormSupport (update: false) forces RequiresReplace on spec_json OR private_inputs_wo_version change!
	immCfgV1 := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, immutableGenURL),
		"name":                      tftypes.NewValue(tftypes.String, "snap-1"),
		"spec_json":                 tftypes.NewValue(tftypes.String, `{"tag":"v1"}`),
		"private_inputs_wo":         stringMapValue(map[string]any{"TOKEN": "tok-1"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	_, immPlan1 := h.planResource("demo_resource", tftypes.Value{}, immCfgV1)
	_, immSt1 := h.applyResource("demo_resource", tftypes.Value{}, immPlan1, immCfgV1)

	immCfgSpecChg := map[string]tftypes.Value{
		"form":                      immCfgV1["form"],
		"name":                      immCfgV1["name"],
		"spec_json":                 tftypes.NewValue(tftypes.String, `{"tag":"v2"}`),
		"private_inputs_wo":         immCfgV1["private_inputs_wo"],
		"private_inputs_wo_version": immCfgV1["private_inputs_wo_version"],
	}
	pImmSpec, _ := h.planResource("demo_resource", immSt1, immCfgSpecChg)
	if !hasReplacePath(pImmSpec.RequiresReplace, "spec_json") {
		t.Fatalf("expected RequiresReplace on spec_json when FormSupport.Update==false, got %v", pImmSpec.RequiresReplace)
	}

	immCfgSecChg := map[string]tftypes.Value{
		"form":                      immCfgV1["form"],
		"name":                      immCfgV1["name"],
		"spec_json":                 immCfgV1["spec_json"],
		"private_inputs_wo":         stringMapValue(map[string]any{"TOKEN": "tok-2"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "2"),
	}
	pImmSec, _ := h.planResource("demo_resource", immSt1, immCfgSecChg)
	if !hasReplacePath(pImmSec.RequiresReplace, "private_inputs_wo_version") {
		t.Fatalf("expected RequiresReplace on private_inputs_wo_version when FormSupport.Update==false, got %v", pImmSec.RequiresReplace)
	}

	// 5. Fail closed at Plan if Form does not advertise privateInputs support!
	noPrivateCfg := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, emptyFormURL),
		"name":                      tftypes.NewValue(tftypes.String, "box-nosec"),
		"private_inputs_wo":         stringMapValue(map[string]any{"K": "V"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	pNoPriv, _ := h.planResource("demo_resource", tftypes.Value{}, noPrivateCfg)
	if !hasErrorDiag(pNoPriv.Diagnostics) {
		t.Fatal("expected Plan to fail closed when Form does not support privateInputs")
	}

	// 6. Fail closed at Plan if Host discovery.PrivateInputs == false!
	noPrivHost := testkit.NewFakeHost(t, testkit.WithPrivateInputs(false))
	noPrivHost.RegisterForm(hostv1.FormSupport{Form: genericFormURL, Update: true, PrivateInputs: false})
	hNoPriv := newProto6Harness(t, testProviderSpec(), noPrivHost.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, noPrivHost.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})
	pHostNoPriv, _ := hNoPriv.planResource("demo_resource", tftypes.Value{}, cfgV1)
	if !hasErrorDiag(pHostNoPriv.Diagnostics) {
		t.Fatal("expected Plan to fail closed when Host does not support privateInputs")
	}

	// 7. Pure-UID Import -> Read -> Plan zero-drift.
	_, impRaw := h.importResource("demo_resource", uid)
	_, impSt := h.readResource("demo_resource", impRaw)
	impCfg := map[string]tftypes.Value{
		"form":      tftypes.NewValue(tftypes.String, genericFormURL),
		"name":      tftypes.NewValue(tftypes.String, "cache-1"),
		"spec_json": tftypes.NewValue(tftypes.String, `{"size":1,"tier":"standard"}`),
	}
	pImp, planImp := h.planResource("demo_resource", impSt, impCfg)
	if hasErrorDiag(pImp.Diagnostics) || len(pImp.RequiresReplace) != 0 {
		t.Fatalf("generic import plan failed: %s", formatDiags(pImp.Diagnostics))
	}
	if !planImp.Equal(impSt) {
		t.Fatalf("generic import had drift:\nstate:   %s\nplanned: %s", impSt, planImp)
	}

	// 8. Diagnostic redaction on generic resource failure.
	host.SetOperationErrorHook(func(action, form, name string, _ map[string]any, inputs map[string]string) *hostv1.OperationError {
		if name == "cache-fail" {
			return &hostv1.OperationError{Code: "bad_secret", Message: "secret=" + inputs["PASS"]}
		}
		return nil
	})
	failCfg := map[string]tftypes.Value{
		"form":                      tftypes.NewValue(tftypes.String, genericFormURL),
		"name":                      tftypes.NewValue(tftypes.String, "cache-fail"),
		"private_inputs_wo":         stringMapValue(map[string]any{"PASS": "TOP_SECRET_GENERIC_99"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	_, failPlan := h.planResource("demo_resource", tftypes.Value{}, failCfg)
	failResp, failSt := h.applyResource("demo_resource", tftypes.Value{}, failPlan, failCfg)
	if !hasErrorDiag(failResp.Diagnostics) {
		t.Fatal("expected failure diagnostic")
	}
	if strings.Contains(formatDiags(failResp.Diagnostics), "TOP_SECRET_GENERIC_99") || !strings.Contains(formatDiags(failResp.Diagnostics), "[REDACTED]") {
		t.Fatalf("generic diagnostics not redacted: %s", formatDiags(failResp.Diagnostics))
	}
	if strings.Contains(stateString(t, failSt, "last_error_message"), "TOP_SECRET_GENERIC_99") {
		t.Fatalf("generic state leaked secret: %q", stateString(t, failSt, "last_error_message"))
	}
}
