package tfprovider_test

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
)

func TestBuiltInDataSourcesHostOfferingAndResource(t *testing.T) {
	host := newTestFakeHost(t,
		testkit.WithName("Demo Cloud Host"),
		testkit.WithDocumentation("https://docs.example/takoform"),
		testkit.WithPageSize(2), // exercises multi-page pagination!
		testkit.WithSettlement(&hostv1.SettlementDiscovery{
			PublicOfferings:        true,
			TaxMode:                "exclusive",
			TermsURL:               "https://host.example/terms",
			ReconcileLimitSeconds:  60,
			UsageDelayLimitSeconds: 60,
			PaymentMethods:         []hostv1.PaymentMethodSupport{},
		}),
	)
	host.RegisterOffering(hostv1.Offering{
		ID:               "cache-std",
		Revision:         "rev-1",
		Form:             genericFormURL,
		Pricing:          "metered",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 4,
		Components: []hostv1.TariffComponent{
			{ID: "ops", Kind: "metered", Meter: "https://meters.example/ops/1.0.0", UnitQuantity: "1000", UnitPrice: "0.01"},
		},
		ExitGraceSeconds: 3600,
		AcceptedMethods:  []string{"https://payments.example/card/1.0.0"},
		TermsURL:         "https://host.example/terms",
	})
	host.RegisterOffering(hostv1.Offering{
		ID:               "cache-free",
		Revision:         "rev-1",
		Form:             genericFormURL,
		Pricing:          "free",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 2,
		Components:       []hostv1.TariffComponent{},
		ExitGraceSeconds: 3600,
		AcceptedMethods:  []string{},
		TermsURL:         "https://host.example/terms",
	})
	host.RegisterOffering(hostv1.Offering{
		ID:               "box-only",
		Revision:         "rev-9",
		Form:             emptyFormURL,
		Pricing:          "free",
		Asset:            "EUR",
		TaxMode:          "inclusive",
		BillingPrecision: 2,
		Components:       []hostv1.TariffComponent{},
		ExitGraceSeconds: 1800,
		AcceptedMethods:  []string{},
		TermsURL:         "https://host.example/terms",
	})

	ref := "seed-ref-1"
	host.PutResource(hostv1.Resource{
		UID:             "res-seeded-1",
		Form:            genericFormURL,
		Name:            "seeded-cache",
		ClientReference: &ref,
		Generation:      3,
		Confirmed:       &hostv1.ConfirmedState{Generation: 3, Spec: map[string]any{"size": 4}},
		Phase:           "idle",
		Spec:            map[string]any{"size": 4},
		Observed:        map[string]any{"ready": true},
		Output:          map[string]any{"host": "cache.internal"},
		LastOperation:   "op-seed-3",
	})

	h := newProto6Harness(t, testProviderSpec(), host.HTTPClient(), map[string]tftypes.Value{
		"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
		"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
	})

	// 1. data.demo_host
	hostResp, hostState := h.readDataSource("demo_host", map[string]tftypes.Value{})
	if hasErrorDiag(hostResp.Diagnostics) {
		t.Fatalf("demo_host read failed: %s", formatDiags(hostResp.Diagnostics))
	}
	if stateString(t, hostState, "api") != hostv1.APIVersion ||
		stateString(t, hostState, "base_url") != host.BaseURL() ||
		stateString(t, hostState, "name") != "Demo Cloud Host" ||
		stateString(t, hostState, "documentation") != "https://docs.example/takoform" ||
		stateString(t, hostState, "terms_url") != "https://host.example/terms" {
		t.Fatalf("unexpected demo_host state: %s", hostState)
	}
	var formsList []tftypes.Value
	if err := stateField(t, hostState, "forms").As(&formsList); err != nil {
		t.Fatalf("forms.As: %v", err)
	}
	if len(formsList) != 5 {
		t.Fatalf("demo_host forms count = %d, want 5 (paginated across page size 2)", len(formsList))
	}

	// 2. data.demo_offering — auto-select single offering
	offResp1, offSt1 := h.readDataSource("demo_offering", map[string]tftypes.Value{
		"form": tftypes.NewValue(tftypes.String, emptyFormURL),
	})
	if hasErrorDiag(offResp1.Diagnostics) {
		t.Fatalf("demo_offering single read failed: %s", formatDiags(offResp1.Diagnostics))
	}
	if stateString(t, offSt1, "id") != "box-only" || stateString(t, offSt1, "revision") != "rev-9" ||
		stateString(t, offSt1, "pricing_model") != "free" || stateString(t, offSt1, "currency") != "EUR" {
		t.Fatalf("unexpected auto-selected offering: %s", offSt1)
	}

	// data.demo_offering — explicit offering_id + revision when multiple exist
	offResp2, offSt2 := h.readDataSource("demo_offering", map[string]tftypes.Value{
		"form":        tftypes.NewValue(tftypes.String, genericFormURL),
		"offering_id": tftypes.NewValue(tftypes.String, "cache-std"),
		"revision":    tftypes.NewValue(tftypes.String, "rev-1"),
	})
	if hasErrorDiag(offResp2.Diagnostics) {
		t.Fatalf("demo_offering explicit read failed: %s", formatDiags(offResp2.Diagnostics))
	}
	if stateString(t, offSt2, "id") != "cache-std" || stateString(t, offSt2, "pricing_model") != "metered" ||
		!strings.Contains(stateString(t, offSt2, "prices_json"), `"unitPrice":"0.01"`) ||
		!strings.Contains(stateString(t, offSt2, "offerings_json"), `"cache-free"`) {
		t.Fatalf("unexpected explicit offering: %s", offSt2)
	}

	// data.demo_offering — revision without offering_id fails ValidateConfig
	offBadVal := h.validateDataSourceConfig("demo_offering", map[string]tftypes.Value{
		"form":     tftypes.NewValue(tftypes.String, genericFormURL),
		"revision": tftypes.NewValue(tftypes.String, "rev-1"),
	})
	if !hasErrorDiag(offBadVal.Diagnostics) {
		t.Fatal("expected ValidateConfig error when revision is set without offering_id")
	}

	// 3. data.demo_resource — mutual exclusion validation
	for _, tc := range []struct {
		name string
		cfg  map[string]tftypes.Value
	}{
		{"none set", map[string]tftypes.Value{}},
		{"id and form", map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, "res-seeded-1"), "form": tftypes.NewValue(tftypes.String, genericFormURL)}},
		{"id and name", map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, "res-seeded-1"), "name": tftypes.NewValue(tftypes.String, "seeded-cache")}},
		{"form without name", map[string]tftypes.Value{"form": tftypes.NewValue(tftypes.String, genericFormURL)}},
		{"name without form", map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, "seeded-cache")}},
	} {
		t.Run("validate_"+tc.name, func(t *testing.T) {
			vr := h.validateDataSourceConfig("demo_resource", tc.cfg)
			if !hasErrorDiag(vr.Diagnostics) {
				t.Fatalf("expected ValidateConfig error for %s", tc.name)
			}
		})
	}

	// Lookup by ID
	resByIDResp, resByID := h.readDataSource("demo_resource", map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, "res-seeded-1"),
	})
	if hasErrorDiag(resByIDResp.Diagnostics) {
		t.Fatalf("demo_resource by id failed: %s", formatDiags(resByIDResp.Diagnostics))
	}
	if stateString(t, resByID, "name") != "seeded-cache" ||
		stateString(t, resByID, "form") != genericFormURL ||
		stateInt64(t, resByID, "generation") != 3 ||
		stateInt64(t, resByID, "confirmed_generation") != 3 ||
		stateString(t, resByID, "output_json") != `{"host":"cache.internal"}` {
		t.Fatalf("unexpected demo_resource by id: %s", resByID)
	}

	// Lookup by form + name
	resByNameResp, resByName := h.readDataSource("demo_resource", map[string]tftypes.Value{
		"form": tftypes.NewValue(tftypes.String, genericFormURL),
		"name": tftypes.NewValue(tftypes.String, "seeded-cache"),
	})
	if hasErrorDiag(resByNameResp.Diagnostics) {
		t.Fatalf("demo_resource by form+name failed: %s", formatDiags(resByNameResp.Diagnostics))
	}
	if stateString(t, resByName, "id") != "res-seeded-1" || stateString(t, resByName, "client_reference") != "seed-ref-1" {
		t.Fatalf("unexpected demo_resource by form+name: %s", resByName)
	}
}
