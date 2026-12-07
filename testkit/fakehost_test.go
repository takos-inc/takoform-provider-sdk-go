package testkit_test

import (
	"testing"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
)

func TestFakeHostEndToEndClientConformance(t *testing.T) {
	const (
		formURL = "https://forms.example/forms/Widget/1.0.0/"
		token   = "secret-bearer-token"
	)
	host := testkit.NewFakeHost(t,
		testkit.WithToken(token),
		testkit.WithPageSize(1),
		testkit.WithAsyncOperations(1),
		testkit.WithSettlement(&hostv1.SettlementDiscovery{
			PublicOfferings:        true,
			TaxMode:                "exclusive",
			TermsURL:               "https://host.example/terms",
			ReconcileLimitSeconds:  60,
			UsageDelayLimitSeconds: 60,
			PaymentMethods:         []hostv1.PaymentMethodSupport{},
		}),
	)
	host.RegisterForm(hostv1.FormSupport{
		Form:          formURL,
		Update:        true,
		PrivateInputs: true,
		Interfaces:    []string{"https://interfaces.example/Runnable/1.0.0/"},
	})
	host.RegisterOffering(hostv1.Offering{
		ID:               "off-free",
		Revision:         "rev-1",
		Form:             formURL,
		Pricing:          "free",
		Asset:            "USD",
		TaxMode:          "exclusive",
		BillingPrecision: 2,
		Components:       []hostv1.TariffComponent{},
		ExitGraceSeconds: 3600,
		AcceptedMethods:  []string{},
		TermsURL:         "https://host.example/terms",
	})

	client := hostv1.New(host.URL(), token, host.HTTPClient(), hostv1.Options{
		AllowInsecureLoopback: true,
	})
	ctx := t.Context()

	disc, err := client.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if disc.API != hostv1.APIVersion || disc.BaseURL != host.BaseURL() {
		t.Fatalf("unexpected discovery: %+v", disc)
	}

	forms, err := client.ListAllForms(ctx)
	if err != nil || len(forms) != 1 || forms[0].Form != formURL {
		t.Fatalf("ListAllForms = %+v, %v", forms, err)
	}

	offerings, err := client.ListAllOfferings(ctx, formURL)
	if err != nil || len(offerings) != 1 || offerings[0].ID != "off-free" {
		t.Fatalf("ListAllOfferings = %+v, %v", offerings, err)
	}

	secrets := map[string]string{"API_KEY": "shhh"}
	ref := "ref-1"
	op, err := client.CreateResource(ctx, hostv1.CreateResourceRequest{
		IdempotencyKey:  "idem-create-12345678",
		Form:            formURL,
		Name:            "w1",
		ClientReference: &ref,
		Spec:            map[string]any{"size": "small"},
		PrivateInputs:   &secrets,
		Settlement:      &hostv1.CreateResourceSettlement{Offering: hostv1.OfferingRef{ID: "off-free", Revision: "rev-1"}},
	})
	if err != nil {
		t.Fatalf("CreateResource: %v", err)
	}
	if op.Status != "pending" {
		t.Fatalf("op.Status = %q, want pending", op.Status)
	}
	doneOp, err := client.GetOperation(ctx, op.ID)
	if err != nil || doneOp.Status != "succeeded" {
		t.Fatalf("GetOperation = %+v, %v", doneOp, err)
	}

	gotSecrets, ok := host.LastPrivateInputs(op.ResourceUID)
	if !ok || gotSecrets["API_KEY"] != "shhh" {
		t.Fatalf("LastPrivateInputs = %+v (%v)", gotSecrets, ok)
	}

	// No-op PUT returns (nil, false, nil)
	updOp, changed, err := client.UpdateResource(ctx, op.ResourceUID, hostv1.UpdateResourceRequest{
		IdempotencyKey:     "idem-noop-1234567890",
		ExpectedGeneration: 1,
		Spec:               map[string]any{"size": "small"},
	})
	if err != nil || changed || updOp != nil {
		t.Fatalf("expected 204 no-op, got op=%+v changed=%v err=%v", updOp, changed, err)
	}

	// Delete succeeds
	delOp, err := client.DeleteResource(ctx, op.ResourceUID, hostv1.DeleteResourceRequest{
		IdempotencyKey:     "idem-del-12345678901",
		ExpectedGeneration: 1,
	})
	if err != nil || delOp.Status != "succeeded" {
		t.Fatalf("DeleteResource = %+v, %v", delOp, err)
	}
	if len(host.Resources()) != 0 {
		t.Fatalf("expected 0 resources after delete, got %d", len(host.Resources()))
	}
}
