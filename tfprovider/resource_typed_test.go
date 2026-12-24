package tfprovider_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
)

func newTestFakeHost(t *testing.T, opts ...testkit.Option) *testkit.FakeHost {
	t.Helper()
	baseOpts := []testkit.Option{
		testkit.WithOutputGenerator(func(form, name, uid string, spec map[string]any, _ map[string]string) (map[string]any, map[string]any, *hostv1.OperationError) {
			if form == mutableFormURL {
				return map[string]any{"ready": true}, map[string]any{"endpointUrl": "https://" + name + ".apps.example/"}, nil
			}
			return map[string]any{"uid": uid}, map[string]any{"name": name}, nil
		}),
	}
	host := testkit.NewFakeHost(t, append(baseOpts, opts...)...)
	host.RegisterForm(hostv1.FormSupport{Form: emptyFormURL, Update: false, PrivateInputs: false})
	host.RegisterForm(hostv1.FormSupport{Form: mutableFormURL, Update: true, PrivateInputs: true, Interfaces: []string{"https://interfaces.example/HttpService/1.0.0/"}})
	host.RegisterForm(hostv1.FormSupport{Form: immutableFormURL, Update: false, PrivateInputs: true})
	host.RegisterForm(hostv1.FormSupport{Form: genericFormURL, Update: true, PrivateInputs: true})
	host.RegisterForm(hostv1.FormSupport{Form: immutableGenURL, Update: false, PrivateInputs: true})
	return host
}

func appServiceSpecValue(t *testing.T, h *proto6Harness, overrides map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	specType := h.resourceType("demo_app_service").AttributeTypes["spec"].(tftypes.Object)
	return objectFromValues(t, specType, overrides)
}

func refValue(t *testing.T, uid any) tftypes.Value {
	t.Helper()
	refType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"resource_uid": tftypes.String}}
	return tftypes.NewValue(refType, map[string]tftypes.Value{
		"resource_uid": tftypes.NewValue(tftypes.String, uid),
	})
}

func artifactValue(t *testing.T, url, sha string) tftypes.Value {
	t.Helper()
	artType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"url": tftypes.String, "sha256": tftypes.String}}
	return tftypes.NewValue(artType, map[string]tftypes.Value{
		"url":    tftypes.NewValue(tftypes.String, url),
		"sha256": tftypes.NewValue(tftypes.String, sha),
	})
}

func stringSetValue(items ...string) tftypes.Value {
	vals := make([]tftypes.Value, len(items))
	for i, s := range items {
		vals[i] = tftypes.NewValue(tftypes.String, s)
	}
	return tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, vals)
}

func stringMapValue(entries map[string]any) tftypes.Value {
	vals := make(map[string]tftypes.Value, len(entries))
	for k, v := range entries {
		vals[k] = tftypes.NewValue(tftypes.String, v)
	}
	return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, vals)
}

func TestTypedFormCRUDDerivedOutputsPartialUnknownNoOpAndImport(t *testing.T) {
	host := newTestFakeHost(t, testkit.WithAsyncOperations(1))
	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	// 1. Create empty-spec resource (BaseTypedForm).
	emptyCfg := map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, "box-1")}
	planResp, planned := h.planResource("demo_empty_box", tftypes.Value{}, emptyCfg)
	if hasErrorDiag(planResp.Diagnostics) {
		t.Fatalf("empty_box plan failed: %s", formatDiags(planResp.Diagnostics))
	}
	applyResp, boxState := h.applyResource("demo_empty_box", tftypes.Value{}, planned, emptyCfg)
	if hasErrorDiag(applyResp.Diagnostics) {
		t.Fatalf("empty_box create failed: %s", formatDiags(applyResp.Diagnostics))
	}
	boxUID := stateString(t, boxState, "id")
	if boxUID == "" || stateInt64(t, boxState, "generation") != 1 {
		t.Fatalf("unexpected empty_box state: uid=%q gen=%d", boxUID, stateInt64(t, boxState, "generation"))
	}

	// 2. Partial-unknown plan on demo_app_service rejects invalid known field even while parent is unknown.
	badPartialCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-1"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"parent": refValue(t, tftypes.UnknownValue),
			"image":  tftypes.NewValue(tftypes.String, "   "),
		}),
	}
	badPartialPlan, _ := h.planResource("demo_app_service", tftypes.Value{}, badPartialCfg)
	if !hasErrorDiag(badPartialPlan.Diagnostics) {
		t.Fatal("expected partial-unknown validation to reject blank image")
	}

	// Valid partial-unknown plan succeeds.
	validPartialCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-1"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"parent": refValue(t, tftypes.UnknownValue),
			"image":  tftypes.NewValue(tftypes.String, "ghcr.io/example/app@sha256:1111"),
		}),
	}
	okPartialPlan, _ := h.planResource("demo_app_service", tftypes.Value{}, validPartialCfg)
	if hasErrorDiag(okPartialPlan.Diagnostics) {
		t.Fatalf("valid partial-unknown plan failed: %s", formatDiags(okPartialPlan.Diagnostics))
	}

	// 3. Create demo_app_service with known parent ref and verify DerivedOutput + no-op plan preservation.
	svcCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-1"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"parent":    refValue(t, boxUID),
			"image":     tftypes.NewValue(tftypes.String, "ghcr.io/example/app@sha256:1111"),
			"vars_json": tftypes.NewValue(tftypes.String, `{"b": 2, "a": 1}`),
		}),
	}
	pResp, svcPlan := h.planResource("demo_app_service", tftypes.Value{}, svcCfg)
	if hasErrorDiag(pResp.Diagnostics) {
		t.Fatalf("app_service plan failed: %s", formatDiags(pResp.Diagnostics))
	}
	aResp, svcState := h.applyResource("demo_app_service", tftypes.Value{}, svcPlan, svcCfg)
	if hasErrorDiag(aResp.Diagnostics) {
		t.Fatalf("app_service create failed: %s", formatDiags(aResp.Diagnostics))
	}
	svcUID := stateString(t, svcState, "id")
	if got := stateString(t, svcState, "endpoint_url"); got != "https://svc-1.apps.example/" {
		t.Fatalf("derived endpoint_url = %q, want https://svc-1.apps.example/", got)
	}

	// No-op plan preserves computed AND derived outputs (zero unknown diff!).
	noopPlanResp, noopPlanned := h.planResource("demo_app_service", svcState, svcCfg)
	if hasErrorDiag(noopPlanResp.Diagnostics) {
		t.Fatalf("no-op plan failed: %s", formatDiags(noopPlanResp.Diagnostics))
	}
	if len(noopPlanResp.RequiresReplace) != 0 {
		t.Fatalf("no-op plan unexpectedly requested replace: %v", noopPlanResp.RequiresReplace)
	}
	if !noopPlanned.Equal(svcState) {
		t.Fatalf("no-op plan drifted from prior state:\nprior:   %s\nplanned: %s", svcState, noopPlanned)
	}

	// 4. In-place Update on mutable field (image) does NOT require replace and increments generation.
	svcCfgV2 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-1"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"parent":    refValue(t, boxUID),
			"image":     tftypes.NewValue(tftypes.String, "ghcr.io/example/app@sha256:2222"),
			"vars_json": tftypes.NewValue(tftypes.String, `{"a":1,"b":2}`),
		}),
	}
	updPlanResp, updPlan := h.planResource("demo_app_service", svcState, svcCfgV2)
	if hasErrorDiag(updPlanResp.Diagnostics) || len(updPlanResp.RequiresReplace) != 0 {
		t.Fatalf("mutable update plan failed or required replace: diags=%s replace=%v", formatDiags(updPlanResp.Diagnostics), updPlanResp.RequiresReplace)
	}
	updResp, svcStateV2 := h.applyResource("demo_app_service", svcState, updPlan, svcCfgV2)
	if hasErrorDiag(updResp.Diagnostics) {
		t.Fatalf("mutable update apply failed: %s", formatDiags(updResp.Diagnostics))
	}
	if stateString(t, svcStateV2, "id") != svcUID || stateInt64(t, svcStateV2, "generation") != 2 {
		t.Fatalf("unexpected updated state: id=%q gen=%d", stateString(t, svcStateV2, "id"), stateInt64(t, svcStateV2, "generation"))
	}

	// 5. Immutable field (parent) becoming unknown OR changing triggers RequiresReplace!
	unknownParentCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-1"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"parent": refValue(t, tftypes.UnknownValue),
			"image":  tftypes.NewValue(tftypes.String, "ghcr.io/example/app@sha256:2222"),
		}),
	}
	repPlan, _ := h.planResource("demo_app_service", svcStateV2, unknownParentCfg)
	if hasErrorDiag(repPlan.Diagnostics) || !hasReplacePath(repPlan.RequiresReplace, "spec") {
		t.Fatalf("expected RequiresReplace on unknown immutable parent, got diags=%s replace=%v", formatDiags(repPlan.Diagnostics), repPlan.RequiresReplace)
	}

	// 6. Pure-UID Import -> Read -> Plan zero drift!
	impResp, impState := h.importResource("demo_app_service", svcUID)
	if hasErrorDiag(impResp.Diagnostics) {
		t.Fatalf("import failed: %s", formatDiags(impResp.Diagnostics))
	}
	readResp, refreshed := h.readResource("demo_app_service", impState)
	if hasErrorDiag(readResp.Diagnostics) {
		t.Fatalf("read after import failed: %s", formatDiags(readResp.Diagnostics))
	}
	if stateString(t, refreshed, "endpoint_url") != "https://svc-1.apps.example/" {
		t.Fatalf("imported endpoint_url = %q", stateString(t, refreshed, "endpoint_url"))
	}
	impPlanResp, impPlanned := h.planResource("demo_app_service", refreshed, svcCfgV2)
	if hasErrorDiag(impPlanResp.Diagnostics) || len(impPlanResp.RequiresReplace) != 0 {
		t.Fatalf("plan after import failed: diags=%s replace=%v", formatDiags(impPlanResp.Diagnostics), impPlanResp.RequiresReplace)
	}
	if !impPlanned.Equal(refreshed) {
		t.Fatalf("plan after import had drift:\nrefreshed: %s\nplanned:   %s", refreshed, impPlanned)
	}

	// 7. Delete removes resource from Host.
	delResp, _ := h.applyResource("demo_app_service", svcStateV2, tftypes.Value{}, nil)
	if hasErrorDiag(delResp.Diagnostics) {
		t.Fatalf("delete failed: %s", formatDiags(delResp.Diagnostics))
	}
	if _, exists := host.Resource(svcUID); exists {
		t.Fatalf("resource %q still exists after delete", svcUID)
	}
}

func TestWriteOnlyPrivateInputsLifecycleRotationAndRedaction(t *testing.T) {
	const (
		secretV1 = "super-sensitive-value-v1-XYZ"
		secretV2 = "super-sensitive-value-v2-ABC"
		secretB  = "second-secret-value-999"
	)
	host := newTestFakeHost(t)
	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	// 1. ValidateConfig pair checks & version constraints.
	for _, tc := range []struct {
		name string
		cfg  map[string]tftypes.Value
	}{
		{
			name: "wo without version",
			cfg: map[string]tftypes.Value{
				"name":              tftypes.NewValue(tftypes.String, "svc"),
				"spec":              appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img")}),
				"private_inputs_wo": stringMapValue(map[string]any{"API_KEY": secretV1}),
			},
		},
		{
			name: "version without wo",
			cfg: map[string]tftypes.Value{
				"name":                      tftypes.NewValue(tftypes.String, "svc"),
				"spec":                      appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img")}),
				"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
			},
		},
		{
			name: "whitespace version",
			cfg: map[string]tftypes.Value{
				"name":                      tftypes.NewValue(tftypes.String, "svc"),
				"spec":                      appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img")}),
				"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV1}),
				"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "   "),
			},
		},
		{
			name: "too long version",
			cfg: map[string]tftypes.Value{
				"name":                      tftypes.NewValue(tftypes.String, "svc"),
				"spec":                      appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img")}),
				"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV1}),
				"private_inputs_wo_version": tftypes.NewValue(tftypes.String, strings.Repeat("v", 129)),
			},
		},
		{
			name: "null element inside wo map",
			cfg: map[string]tftypes.Value{
				"name":                      tftypes.NewValue(tftypes.String, "svc"),
				"spec":                      appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img")}),
				"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": nil}),
				"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vResp := h.validateResourceConfig("demo_app_service", tc.cfg)
			if !hasErrorDiag(vResp.Diagnostics) {
				t.Fatalf("expected ValidateConfig error for %s", tc.name)
			}
		})
	}

	// 2. Plan rejects private_inputs_wo_version when RequiredKeys is empty.
	emptyKeysCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "img"),
			"required_sensitive_vars": stringSetValue(),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV1}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	emptyKeysPlan, _ := h.planResource("demo_app_service", tftypes.Value{}, emptyKeysCfg)
	if !hasErrorDiag(emptyKeysPlan.Diagnostics) {
		t.Fatal("expected Plan error when private_inputs_wo_version set with empty required_sensitive_vars")
	}

	// 3. Mutable Form: Create with Write-Only secrets -> null in state, delivered to Host.
	mutCfgV1 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:1"),
			"required_sensitive_vars": stringSetValue("API_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV1}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	p1, plan1 := h.planResource("demo_app_service", tftypes.Value{}, mutCfgV1)
	if hasErrorDiag(p1.Diagnostics) {
		t.Fatalf("mutable create plan failed: %s", formatDiags(p1.Diagnostics))
	}
	if !stateField(t, plan1, "private_inputs_wo").IsNull() {
		t.Fatal("private_inputs_wo must be null in PlannedState")
	}
	a1, st1 := h.applyResource("demo_app_service", tftypes.Value{}, plan1, mutCfgV1)
	if hasErrorDiag(a1.Diagnostics) {
		t.Fatalf("mutable create apply failed: %s", formatDiags(a1.Diagnostics))
	}
	if !stateField(t, st1, "private_inputs_wo").IsNull() {
		t.Fatal("private_inputs_wo must be null in State")
	}
	if stateString(t, st1, "private_inputs_wo_version") != "1" {
		t.Fatalf("private_inputs_wo_version = %q, want 1", stateString(t, st1, "private_inputs_wo_version"))
	}
	uid := stateString(t, st1, "id")
	gotSecrets, ok := host.LastPrivateInputs(uid)
	if !ok || gotSecrets["API_KEY"] != secretV1 {
		t.Fatalf("Host LastPrivateInputs = %+v (%v), want %q", gotSecrets, ok, secretV1)
	}

	// 4. Unrelated spec update does NOT re-send privateInputs (preserves Host secrets).
	mutCfgImgV2 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("API_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV1}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "1"),
	}
	pImg, planImg := h.planResource("demo_app_service", st1, mutCfgImgV2)
	if hasErrorDiag(pImg.Diagnostics) || len(pImg.RequiresReplace) != 0 {
		t.Fatalf("image update plan failed: diags=%s replace=%v", formatDiags(pImg.Diagnostics), pImg.RequiresReplace)
	}
	aImg, st2 := h.applyResource("demo_app_service", st1, planImg, mutCfgImgV2)
	if hasErrorDiag(aImg.Diagnostics) {
		t.Fatalf("image update apply failed: %s", formatDiags(aImg.Diagnostics))
	}
	if len(host.PrivateInputsHistory(uid)) != 1 {
		t.Fatalf("expected 1 privateInputs delivery (preserved across unrelated spec update), got %d", len(host.PrivateInputsHistory(uid)))
	}

	// 5. Rotate private_inputs_wo_version without spec change -> in-place PUT with Force: true!
	mutCfgRotV2 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("API_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV2}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "2"),
	}
	pRot, planRot := h.planResource("demo_app_service", st2, mutCfgRotV2)
	if hasErrorDiag(pRot.Diagnostics) || len(pRot.RequiresReplace) != 0 {
		t.Fatalf("mutable secret rotation plan failed: diags=%s replace=%v", formatDiags(pRot.Diagnostics), pRot.RequiresReplace)
	}
	aRot, st3 := h.applyResource("demo_app_service", st2, planRot, mutCfgRotV2)
	if hasErrorDiag(aRot.Diagnostics) {
		t.Fatalf("mutable secret rotation apply failed: %s", formatDiags(aRot.Diagnostics))
	}
	if stateString(t, st3, "id") != uid || stateString(t, st3, "private_inputs_wo_version") != "2" {
		t.Fatalf("rotation did not update in place: id=%q ver=%q", stateString(t, st3, "id"), stateString(t, st3, "private_inputs_wo_version"))
	}
	if !stateField(t, st3, "private_inputs_wo").IsNull() {
		t.Fatal("private_inputs_wo must remain null in state after rotation")
	}
	gotSecrets, _ = host.LastPrivateInputs(uid)
	if gotSecrets["API_KEY"] != secretV2 || len(host.PrivateInputsHistory(uid)) != 2 {
		t.Fatalf("Host did not receive rotated secret: last=%+v histLen=%d", gotSecrets, len(host.PrivateInputsHistory(uid)))
	}

	// 6. Adding a new RequiredKey delivers privateInputs even without bumping version.
	mutCfgAddKey := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("API_KEY", "SECOND_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": secretV2, "SECOND_KEY": secretB}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "2"),
	}
	pAdd, planAdd := h.planResource("demo_app_service", st3, mutCfgAddKey)
	if hasErrorDiag(pAdd.Diagnostics) {
		t.Fatalf("add key plan failed: %s", formatDiags(pAdd.Diagnostics))
	}
	aAdd, st4 := h.applyResource("demo_app_service", st3, planAdd, mutCfgAddKey)
	if hasErrorDiag(aAdd.Diagnostics) {
		t.Fatalf("add key apply failed: %s", formatDiags(aAdd.Diagnostics))
	}
	gotSecrets, _ = host.LastPrivateInputs(uid)
	if gotSecrets["SECOND_KEY"] != secretB || len(host.PrivateInputsHistory(uid)) != 3 {
		t.Fatalf("Host did not receive new key on RequiredKeys expansion: last=%+v histLen=%d", gotSecrets, len(host.PrivateInputsHistory(uid)))
	}

	// 7. Import zero-drift when config omits private_inputs_wo and private_inputs_wo_version.
	_, impRaw := h.importResource("demo_app_service", uid)
	_, impState := h.readResource("demo_app_service", impRaw)
	if !stateField(t, impState, "private_inputs_wo").IsNull() || !stateField(t, impState, "private_inputs_wo_version").IsNull() {
		t.Fatal("imported state must have null private_inputs_wo and private_inputs_wo_version")
	}
	impCfgNoSecrets := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("API_KEY", "SECOND_KEY"),
		}),
	}
	impPlanResp, impPlanned := h.planResource("demo_app_service", impState, impCfgNoSecrets)
	if hasErrorDiag(impPlanResp.Diagnostics) || len(impPlanResp.RequiresReplace) != 0 {
		t.Fatalf("import plan failed: diags=%s replace=%v", formatDiags(impPlanResp.Diagnostics), impPlanResp.RequiresReplace)
	}
	if !impPlanned.Equal(impState) {
		t.Fatalf("imported secret-bearing resource drifted when config omitted private_inputs_wo:\nstate:   %s\nplanned: %s", impState, impPlanned)
	}

	// 8. Immutable Form (ReplaceOnChange: true): rotating private_inputs_wo_version forces Replace!
	immSpecType := h.resourceType("demo_immutable_release").AttributeTypes["spec"].(tftypes.Object)
	immCfgV1 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "rel-1"),
		"spec": objectFromValues(t, immSpecType, map[string]tftypes.Value{
			"artifact":                artifactValue(t, "https://cdn.example/rel.tgz", strings.Repeat("a", 64)),
			"required_sensitive_vars": stringSetValue("SIGNING_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"SIGNING_KEY": secretV1}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v1"),
	}
	ip1, iplan1 := h.planResource("demo_immutable_release", tftypes.Value{}, immCfgV1)
	if hasErrorDiag(ip1.Diagnostics) {
		t.Fatalf("immutable create plan failed: %s", formatDiags(ip1.Diagnostics))
	}
	ia1, ist1 := h.applyResource("demo_immutable_release", tftypes.Value{}, iplan1, immCfgV1)
	if hasErrorDiag(ia1.Diagnostics) {
		t.Fatalf("immutable create apply failed: %s", formatDiags(ia1.Diagnostics))
	}
	immCfgV2 := map[string]tftypes.Value{
		"name":                      immCfgV1["name"],
		"spec":                      immCfgV1["spec"],
		"private_inputs_wo":         stringMapValue(map[string]any{"SIGNING_KEY": secretV2}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v2"),
	}
	ip2, _ := h.planResource("demo_immutable_release", ist1, immCfgV2)
	if hasErrorDiag(ip2.Diagnostics) {
		t.Fatalf("immutable rotation plan failed: %s", formatDiags(ip2.Diagnostics))
	}
	if !hasReplacePath(ip2.RequiresReplace, "private_inputs_wo_version") {
		t.Fatalf("expected RequiresReplace on private_inputs_wo_version for immutable Form, got %v", ip2.RequiresReplace)
	}

	// 9. Diagnostic redaction: Host error echoing secret value is redacted to [REDACTED] in BOTH diags and state!
	host.SetOperationErrorHook(func(action, form, name string, _ map[string]any, inputs map[string]string) *hostv1.OperationError {
		if action == "update" && name == "svc-sec" {
			return &hostv1.OperationError{
				Code:    "secret_rejected",
				Message: "upstream rejected value " + inputs["API_KEY"] + " for API_KEY",
			}
		}
		return nil
	})
	rotFailCfg := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-sec"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("API_KEY", "SECOND_KEY"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"API_KEY": "LEAK_TEST_SECRET_42", "SECOND_KEY": secretB}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "3"),
	}
	_, rotFailPlan := h.planResource("demo_app_service", st4, rotFailCfg)
	failResp, failState := h.applyResource("demo_app_service", st4, rotFailPlan, rotFailCfg)
	if !hasErrorDiag(failResp.Diagnostics) {
		t.Fatal("expected error diagnostic when Host fails operation")
	}
	diagText := formatDiags(failResp.Diagnostics)
	if strings.Contains(diagText, "LEAK_TEST_SECRET_42") {
		t.Fatalf("secret leaked into diagnostics: %s", diagText)
	}
	if !strings.Contains(diagText, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in diagnostics: %s", diagText)
	}
	errMsgInState := stateString(t, failState, "last_error_message")
	if strings.Contains(errMsgInState, "LEAK_TEST_SECRET_42") || !strings.Contains(errMsgInState, "[REDACTED]") {
		t.Fatalf("last_error_message in state was not redacted: %q", errMsgInState)
	}
	if stateString(t, failState, "private_inputs_wo_version") != "2" {
		t.Fatalf("failed rotation should keep prior private_inputs_wo_version \"2\", got %q", stateString(t, failState, "private_inputs_wo_version"))
	}
}

func TestUncertainCreateReplayAndClientReferenceRecovery(t *testing.T) {
	// Case A: Post-commit 500 -> idempotent replay succeeds on exact Idempotency-Key.
	t.Run("idempotent replay after post-commit 500", func(t *testing.T) {
		host := newTestFakeHost(t)
		host.QueueCreateFailure(http.StatusInternalServerError, "", "transient crash after commit", true)
		h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
			"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
			"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
		})
		cfg := map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, "box-replay")}
		_, planned := h.planResource("demo_empty_box", tftypes.Value{}, cfg)
		resp, st := h.applyResource("demo_empty_box", tftypes.Value{}, planned, cfg)
		if hasErrorDiag(resp.Diagnostics) {
			t.Fatalf("uncertain-create replay failed: %s", formatDiags(resp.Diagnostics))
		}
		if stateString(t, st, "id") == "" || len(host.Resources()) != 1 {
			t.Fatalf("expected 1 recovered resource, got id=%q count=%d", stateString(t, st, "id"), len(host.Resources()))
		}
	})

	// Case B: Both initial POST and replay POST return 500 after commit -> clientReference lookup recovers!
	t.Run("clientReference recovery when replay also returns 500", func(t *testing.T) {
		host := newTestFakeHost(t)
		host.QueueCreateFailure(http.StatusInternalServerError, "", "crash 1", true)
		host.QueueCreateFailure(http.StatusInternalServerError, "", "crash 2", false)
		h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
			"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
			"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
		})
		cfg := map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, "box-recover")}
		_, planned := h.planResource("demo_empty_box", tftypes.Value{}, cfg)
		resp, st := h.applyResource("demo_empty_box", tftypes.Value{}, planned, cfg)
		if hasErrorDiag(resp.Diagnostics) {
			t.Fatalf("clientReference recovery failed: %s", formatDiags(resp.Diagnostics))
		}
		if stateString(t, st, "id") == "" || len(host.Resources()) != 1 {
			t.Fatalf("expected 1 recovered resource, got id=%q count=%d", stateString(t, st, "id"), len(host.Resources()))
		}
	})
}

func TestSettlementFreeVsPaidOfferingsAndBillingUpdate(t *testing.T) {
	host := newTestFakeHost(t, testkit.WithSettlement(&hostv1.SettlementDiscovery{
		PublicOfferings:        true,
		TaxMode:                "exclusive",
		TermsURL:               "https://host.example/terms",
		ReconcileLimitSeconds:  60,
		UsageDelayLimitSeconds: 60,
		PaymentMethods:         []hostv1.PaymentMethodSupport{},
	}))
	// Single free offering for emptyFormURL -> must NEVER inject settlement_allowance_id!
	host.RegisterOffering(hostv1.Offering{
		ID:               "free-box",
		Revision:         "rev-1",
		Form:             emptyFormURL,
		Pricing:          "free",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 2,
		ExitGraceSeconds: 3600,
		TermsURL:         "https://host.example/terms",
	})
	// Free and paid offerings for mutableFormURL.
	host.RegisterOffering(hostv1.Offering{
		ID:               "app-free",
		Revision:         "rev-1",
		Form:             mutableFormURL,
		Pricing:          "free",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 2,
		ExitGraceSeconds: 3600,
		TermsURL:         "https://host.example/terms",
	})
	host.RegisterOffering(hostv1.Offering{
		ID:               "app-pro",
		Revision:         "rev-2",
		Form:             mutableFormURL,
		Pricing:          "metered",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 4,
		Components: []hostv1.TariffComponent{
			{ID: "req", Kind: "metered", Meter: "https://meters.example/requests/1.0.0", UnitQuantity: "1000000", UnitPrice: "0.50"},
		},
		ExitGraceSeconds: 3600,
		TermsURL:         "https://host.example/terms",
	})

	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"settlement_allowance_id": tftypes.NewValue(tftypes.String, "allow-default"),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	// 1. Free offering auto-selected, default allowance NOT injected.
	boxCfg := map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, "free-box-1")}
	_, boxPlan := h.planResource("demo_empty_box", tftypes.Value{}, boxCfg)
	boxResp, boxSt := h.applyResource("demo_empty_box", tftypes.Value{}, boxPlan, boxCfg)
	if hasErrorDiag(boxResp.Diagnostics) {
		t.Fatalf("free offering create failed: %s", formatDiags(boxResp.Diagnostics))
	}
	if stateString(t, boxSt, "offering_id") != "free-box" || !stateField(t, boxSt, "allowance_id").IsNull() {
		t.Fatalf("free offering state unexpected: offering=%q allowance=%v", stateString(t, boxSt, "offering_id"), stateField(t, boxSt, "allowance_id"))
	}

	// 2. Paid offering gets default settlement_allowance_id automatically.
	paidCfg := map[string]tftypes.Value{
		"name":        tftypes.NewValue(tftypes.String, "paid-svc"),
		"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
		"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:1")}),
	}
	_, paidPlan := h.planResource("demo_app_service", tftypes.Value{}, paidCfg)
	paidResp, paidSt := h.applyResource("demo_app_service", tftypes.Value{}, paidPlan, paidCfg)
	if hasErrorDiag(paidResp.Diagnostics) {
		t.Fatalf("paid offering create failed: %s", formatDiags(paidResp.Diagnostics))
	}
	if stateString(t, paidSt, "offering_id") != "app-pro" || stateString(t, paidSt, "offering_revision") != "rev-2" || stateString(t, paidSt, "allowance_id") != "allow-default" {
		t.Fatalf("unexpected paid billing state: offering=%q rev=%q allowance=%q", stateString(t, paidSt, "offering_id"), stateString(t, paidSt, "offering_revision"), stateString(t, paidSt, "allowance_id"))
	}

	// 3. In-place billing update to a new allowance_id updates generation without replacing resource!
	paidCfgV2 := map[string]tftypes.Value{
		"name":         tftypes.NewValue(tftypes.String, "paid-svc"),
		"offering_id":  tftypes.NewValue(tftypes.String, "app-pro"),
		"allowance_id": tftypes.NewValue(tftypes.String, "allow-custom-2"),
		"spec":         appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:1")}),
	}
	bpResp, bPlan := h.planResource("demo_app_service", paidSt, paidCfgV2)
	if hasErrorDiag(bpResp.Diagnostics) || len(bpResp.RequiresReplace) != 0 {
		t.Fatalf("billing update plan failed: diags=%s replace=%v", formatDiags(bpResp.Diagnostics), bpResp.RequiresReplace)
	}
	baResp, paidSt2 := h.applyResource("demo_app_service", paidSt, bPlan, paidCfgV2)
	if hasErrorDiag(baResp.Diagnostics) {
		t.Fatalf("billing update apply failed: %s", formatDiags(baResp.Diagnostics))
	}
	if stateString(t, paidSt2, "id") != stateString(t, paidSt, "id") || stateString(t, paidSt2, "allowance_id") != "allow-custom-2" || stateInt64(t, paidSt2, "generation") != 2 {
		t.Fatalf("billing update did not apply in place: id=%q allowance=%q gen=%d", stateString(t, paidSt2, "id"), stateString(t, paidSt2, "allowance_id"), stateInt64(t, paidSt2, "generation"))
	}
}

func TestTypedResourceEmptyPrivateInputsClearOnShrink(t *testing.T) {
	host := newTestFakeHost(t)
	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	lastMutationBody := func(method, path string) map[string]json.RawMessage {
		t.Helper()
		reqs := host.Requests()
		for i := len(reqs) - 1; i >= 0; i-- {
			if reqs[i].Method == method && reqs[i].Path == "/api"+path {
				var body map[string]json.RawMessage
				if err := json.Unmarshal([]byte(reqs[i].Body), &body); err != nil {
					t.Fatalf("unmarshal %s %s body: %v", method, path, err)
				}
				return body
			}
		}
		t.Fatalf("no %s %s request recorded", method, path)
		return nil
	}

	// 1. Create with 0 required keys -> POST must omit privateInputs.
	cfgZero1 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image": tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:1"),
		}),
	}
	p0, plan0 := h.planResource("demo_app_service", tftypes.Value{}, cfgZero1)
	if hasErrorDiag(p0.Diagnostics) {
		t.Fatalf("create 0-key plan failed: %s", formatDiags(p0.Diagnostics))
	}
	a0, st0 := h.applyResource("demo_app_service", tftypes.Value{}, plan0, cfgZero1)
	if hasErrorDiag(a0.Diagnostics) {
		t.Fatalf("create 0-key apply failed: %s", formatDiags(a0.Diagnostics))
	}
	uid := stateString(t, st0, "id")
	if _, hasPI := lastMutationBody(http.MethodPost, "/resources")["privateInputs"]; hasPI {
		t.Fatal("POST /resources must omit privateInputs when creating with 0 required keys")
	}
	if len(host.PrivateInputsHistory(uid)) != 0 {
		t.Fatalf("expected 0 privateInputs deliveries after 0-key create, got %d", len(host.PrivateInputsHistory(uid)))
	}

	// 2. Update 0 -> 0 required keys -> PUT must omit privateInputs.
	cfgZero2 := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image": tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
		}),
	}
	p00, plan00 := h.planResource("demo_app_service", st0, cfgZero2)
	if hasErrorDiag(p00.Diagnostics) {
		t.Fatalf("update 0->0 plan failed: %s", formatDiags(p00.Diagnostics))
	}
	a00, st1 := h.applyResource("demo_app_service", st0, plan00, cfgZero2)
	if hasErrorDiag(a00.Diagnostics) {
		t.Fatalf("update 0->0 apply failed: %s", formatDiags(a00.Diagnostics))
	}
	if _, hasPI := lastMutationBody(http.MethodPut, "/resources/"+uid)["privateInputs"]; hasPI {
		t.Fatal("PUT must omit privateInputs on 0->0 required keys update")
	}
	if len(host.PrivateInputsHistory(uid)) != 0 {
		t.Fatalf("expected 0 privateInputs deliveries after 0->0 update, got %d", len(host.PrivateInputsHistory(uid)))
	}

	// 3. Update 0 -> ["A"] -> PUT delivers {"A": "val-a"}.
	cfgWithA := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image":                   tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
			"required_sensitive_vars": stringSetValue("A"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{"A": "secret-val-a"}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v1"),
	}
	pAdd, planAdd := h.planResource("demo_app_service", st1, cfgWithA)
	if hasErrorDiag(pAdd.Diagnostics) {
		t.Fatalf("update 0->[A] plan failed: %s", formatDiags(pAdd.Diagnostics))
	}
	aAdd, st2 := h.applyResource("demo_app_service", st1, planAdd, cfgWithA)
	if hasErrorDiag(aAdd.Diagnostics) {
		t.Fatalf("update 0->[A] apply failed: %s", formatDiags(aAdd.Diagnostics))
	}
	got, ok := host.LastPrivateInputs(uid)
	if !ok || got["A"] != "secret-val-a" || len(host.PrivateInputsHistory(uid)) != 1 {
		t.Fatalf("expected privateInputs {A: secret-val-a}, got %+v (ok=%v hist=%d)", got, ok, len(host.PrivateInputsHistory(uid)))
	}

	// 4. Shrinking ["A"] -> [] while keeping private_inputs_wo / version set MUST still fail closed.
	cfgShrinkBad := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image": tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
		}),
		"private_inputs_wo":         stringMapValue(map[string]any{}),
		"private_inputs_wo_version": tftypes.NewValue(tftypes.String, "v2"),
	}
	pBad, _ := h.planResource("demo_app_service", st2, cfgShrinkBad)
	if !hasErrorDiag(pBad.Diagnostics) {
		t.Fatal("expected Plan error when shrinking to 0 keys with non-null private_inputs_wo / version")
	}

	// 5. Shrinking ["A"] -> [] with null private_inputs_wo / version -> PUT MUST send explicit "privateInputs": {}!
	cfgShrinkOK := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image": tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:2"),
		}),
	}
	pShrink, planShrink := h.planResource("demo_app_service", st2, cfgShrinkOK)
	if hasErrorDiag(pShrink.Diagnostics) || len(pShrink.RequiresReplace) != 0 {
		t.Fatalf("update [A]->[] plan failed: diags=%s replace=%v", formatDiags(pShrink.Diagnostics), pShrink.RequiresReplace)
	}
	aShrink, st3 := h.applyResource("demo_app_service", st2, planShrink, cfgShrinkOK)
	if hasErrorDiag(aShrink.Diagnostics) {
		t.Fatalf("update [A]->[] apply failed: %s", formatDiags(aShrink.Diagnostics))
	}
	putBody := lastMutationBody(http.MethodPut, "/resources/"+uid)
	rawPI, hasPI := putBody["privateInputs"]
	if !hasPI || string(rawPI) != "{}" {
		t.Fatalf("PUT on [A]->[] shrink must serialize explicit \"privateInputs\":{}, got present=%v raw=%q", hasPI, string(rawPI))
	}
	cleared, ok := host.LastPrivateInputs(uid)
	if !ok || len(cleared) != 0 || len(host.PrivateInputsHistory(uid)) != 2 {
		t.Fatalf("Host did not receive empty privateInputs clear: last=%+v ok=%v hist=%d", cleared, ok, len(host.PrivateInputsHistory(uid)))
	}
	if !stateField(t, st3, "private_inputs_wo_version").IsNull() {
		t.Fatalf("expected private_inputs_wo_version to be null after shrink, got %v", stateField(t, st3, "private_inputs_wo_version"))
	}

	// 6. Subsequent 0 -> 0 update after clearing -> PUT omits privateInputs again.
	cfgAfterClear := map[string]tftypes.Value{
		"name": tftypes.NewValue(tftypes.String, "svc-clear"),
		"spec": appServiceSpecValue(t, h, map[string]tftypes.Value{
			"image": tftypes.NewValue(tftypes.String, "ghcr.io/example/api@sha256:3"),
		}),
	}
	pPost, planPost := h.planResource("demo_app_service", st3, cfgAfterClear)
	if hasErrorDiag(pPost.Diagnostics) {
		t.Fatalf("post-clear 0->0 plan failed: %s", formatDiags(pPost.Diagnostics))
	}
	aPost, _ := h.applyResource("demo_app_service", st3, planPost, cfgAfterClear)
	if hasErrorDiag(aPost.Diagnostics) {
		t.Fatalf("post-clear 0->0 apply failed: %s", formatDiags(aPost.Diagnostics))
	}
	if _, hasPI := lastMutationBody(http.MethodPut, "/resources/"+uid)["privateInputs"]; hasPI {
		t.Fatal("PUT after already-cleared 0->0 update must omit privateInputs")
	}
	if len(host.PrivateInputsHistory(uid)) != 2 {
		t.Fatalf("expected 2 total privateInputs deliveries, got %d", len(host.PrivateInputsHistory(uid)))
	}
}
