package tfprovider_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
	"github.com/takos-inc/takoform-provider-sdk-go/tfprovider"
)

func TestOpenTofuEndToEndWriteOnlyRotationZeroDriftAndDataSources(t *testing.T) {
	tofuBin, err := exec.LookPath("tofu")
	if err != nil {
		t.Skip("tofu binary not found in PATH; skipping real OpenTofu E2E test")
	}

	const (
		immFormURL  = "https://e2e.forms.example/forms/ImmutableSecret/1.0.0/"
		mutFormURL  = "https://e2e.forms.example/forms/MutableSecret/1.0.0/"
		genFormURL  = "https://e2e.forms.example/forms/GenericWidget/1.0.0/"
		bearerToken = "e2e-fakehost-bearer-token"

		secretImmV1 = "SECRET_IMMUTABLE_V1_DO_NOT_LEAK"
		secretImmV2 = "SECRET_IMMUTABLE_V2_DO_NOT_LEAK"
		secretMutV1 = "SECRET_MUTABLE_V1_DO_NOT_LEAK"
		secretMutV2 = "SECRET_MUTABLE_V2_DO_NOT_LEAK"
		secretGenV1 = "SECRET_GENERIC_V1_DO_NOT_LEAK"
	)

	// 1. Build the test provider binary into a temp directory.
	binDir := t.TempDir()
	providerBin := filepath.Join(binDir, "terraform-provider-sdktest")
	buildCmd := exec.Command("go", "build", "-o", providerBin, "../internal/testprovider")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build testprovider failed: %v\n%s", err, out)
	}

	// 2. Start FakeHost with Settlement, Offerings, Forms, and a seeded Resource.
	host := testkit.NewFakeHost(t,
		testkit.WithToken(bearerToken),
		testkit.WithName("OpenTofu E2E FakeHost"),
		testkit.WithDocumentation("https://docs.example/e2e"),
		testkit.WithSettlement(&hostv1.SettlementDiscovery{
			PublicOfferings:        true,
			TaxMode:                "exclusive",
			TermsURL:               "https://host.example/terms",
			ReconcileLimitSeconds:  60,
			UsageDelayLimitSeconds: 60,
			PaymentMethods:         []hostv1.PaymentMethodSupport{},
		}),
		testkit.WithOutputGenerator(func(form, name, uid string, _ map[string]any, _ map[string]string) (map[string]any, map[string]any, *hostv1.OperationError) {
			if form == mutFormURL {
				return map[string]any{"status": "running"}, map[string]any{"endpointUrl": "https://" + name + ".e2e.example/"}, nil
			}
			return map[string]any{"ok": true}, map[string]any{"uid": uid}, nil
		}),
	)
	host.RegisterForm(hostv1.FormSupport{Form: immFormURL, Update: false, PrivateInputs: true})
	host.RegisterForm(hostv1.FormSupport{Form: mutFormURL, Update: true, PrivateInputs: true, Interfaces: []string{"https://interfaces.example/WebApp/1.0.0/"}})
	host.RegisterForm(hostv1.FormSupport{Form: genFormURL, Update: true, PrivateInputs: true})

	host.RegisterOffering(hostv1.Offering{
		ID: "imm-free", Revision: "rev-1", Form: immFormURL,
		Pricing: "free", Asset: "USD", TaxMode: "exclusive", BillingPrecision: 2,
		ExitGraceSeconds: 3600, TermsURL: "https://host.example/terms",
	})
	host.RegisterOffering(hostv1.Offering{
		ID: "mut-paid", Revision: "rev-2", Form: mutFormURL,
		Pricing: "metered", Asset: "USD", TaxMode: "exclusive", BillingPrecision: 4,
		Components: []hostv1.TariffComponent{
			{ID: "cpu", Kind: "metered", Meter: "https://meters.example/cpu/1.0.0", UnitQuantity: "1000", UnitPrice: "0.02"},
		},
		ExitGraceSeconds: 3600, TermsURL: "https://host.example/terms",
	})
	host.RegisterOffering(hostv1.Offering{
		ID: "gen-free", Revision: "rev-1", Form: genFormURL,
		Pricing: "free", Asset: "USD", TaxMode: "exclusive", BillingPrecision: 2,
		ExitGraceSeconds: 3600, TermsURL: "https://host.example/terms",
	})

	seedRef := "seed-e2e-ref"
	host.PutResource(hostv1.Resource{
		UID:             "res-preexisting",
		Form:            genFormURL,
		Name:            "preexisting",
		ClientReference: &seedRef,
		Generation:      1,
		Confirmed:       &hostv1.ConfirmedState{Generation: 1, Spec: map[string]any{"mode": "readonly"}},
		Phase:           "idle",
		Spec:            map[string]any{"mode": "readonly"},
		Observed:        map[string]any{"healthy": true},
		Output:          map[string]any{"note": "seeded"},
		LastOperation:   "op-seed",
	})

	// 3. Configure OpenTofu dev_overrides + working directory.
	workDir := t.TempDir()
	cliCfgPath := filepath.Join(workDir, "dev.tfrc")
	cliCfg := fmt.Sprintf(`provider_installation {
  dev_overrides {
    "takos-inc/sdktest" = %q
  }
  direct {}
}
`, binDir)
	if err := os.WriteFile(cliCfgPath, []byte(cliCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"TF_CLI_CONFIG_FILE="+cliCfgPath,
		tfprovider.EnvEndpoint+"="+host.URL(),
		tfprovider.EnvToken+"="+bearerToken,
		tfprovider.EnvAllowInsecureLoopback+"=true",
		tfprovider.EnvSettlementAllowanceID+"=allow-e2e-1",
	)

	runTofu := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(tofuBin, args...)
		cmd.Dir = workDir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), exitErr.ExitCode()
		}
		t.Fatalf("tofu %v exec error: %v\n%s", args, err, out)
		return "", -1
	}

	renderHCL := func(immVer, immSecret, mutVer, mutSecret string) string {
		return fmt.Sprintf(`terraform {
  required_providers {
    sdktest = {
      source = "takos-inc/sdktest"
    }
  }
}

provider "sdktest" {}

data "sdktest_host" "this" {}

data "sdktest_offering" "mut" {
  form = %q
}

data "sdktest_resource" "by_id" {
  id = "res-preexisting"
}

data "sdktest_resource" "by_name" {
  form = %q
  name = "preexisting"
}

resource "sdktest_immutable_secret" "imm" {
  name = "imm-app"
  spec = {
    tag                     = "release-1"
    required_sensitive_vars = ["IMM_TOKEN"]
  }
  private_inputs_wo = {
    IMM_TOKEN = %q
  }
  private_inputs_wo_version = %q
}

resource "sdktest_mutable_secret" "mut" {
  name = "mut-app"
  spec = {
    image                   = "ghcr.io/example/app@sha256:1111"
    required_sensitive_vars = ["MUT_TOKEN"]
  }
  private_inputs_wo = {
    MUT_TOKEN = %q
  }
  private_inputs_wo_version = %q
}

resource "sdktest_resource" "gen" {
  form      = %q
  name      = "gen-widget"
  spec_json = jsonencode({ tier = "gold", replicas = 2 })
  private_inputs_wo = {
    GEN_SECRET = %q
  }
  private_inputs_wo_version = "1"
}

output "host_api"          { value = data.sdktest_host.this.api }
output "host_name"         { value = data.sdktest_host.this.name }
output "host_forms_count"  { value = length(data.sdktest_host.this.forms) }
output "offering_id"       { value = data.sdktest_offering.mut.id }
output "offering_pricing"  { value = data.sdktest_offering.mut.pricing_model }
output "offering_currency" { value = data.sdktest_offering.mut.currency }
output "res_by_id_name"    { value = data.sdktest_resource.by_id.name }
output "res_by_name_id"    { value = data.sdktest_resource.by_name.id }
output "imm_id"            { value = sdktest_immutable_secret.imm.id }
output "mut_id"            { value = sdktest_mutable_secret.mut.id }
output "mut_generation"    { value = sdktest_mutable_secret.mut.generation }
output "mut_endpoint"      { value = sdktest_mutable_secret.mut.endpoint_url }
output "gen_id"            { value = sdktest_resource.gen.id }
`, mutFormURL, genFormURL, immSecret, immVer, mutSecret, mutVer, genFormURL, secretGenV1)
	}

	mainTF := filepath.Join(workDir, "main.tf")
	if err := os.WriteFile(mainTF, []byte(renderHCL("1", secretImmV1, "1", secretMutV1)), 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. First apply (note: with dev_overrides, tofu init is skipped per OpenTofu docs).
	if out, code := runTofu("apply", "-auto-approve", "-no-color"); code != 0 {
		t.Fatalf("initial tofu apply failed (exit %d):\n%s", code, out)
	}

	// Verify outputs resolved real values from Data Sources and Resources.
	outJSON, code := runTofu("output", "-json")
	if code != 0 {
		t.Fatalf("tofu output -json failed (exit %d):\n%s", code, outJSON)
	}
	var outputs map[string]struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal([]byte(outJSON), &outputs); err != nil {
		t.Fatalf("parse tofu output: %v\n%s", err, outJSON)
	}
	if outputs["host_api"].Value != hostv1.APIVersion ||
		outputs["host_name"].Value != "OpenTofu E2E FakeHost" ||
		outputs["host_forms_count"].Value != float64(3) ||
		outputs["offering_id"].Value != "mut-paid" ||
		outputs["offering_pricing"].Value != "metered" ||
		outputs["offering_currency"].Value != "USD" ||
		outputs["res_by_id_name"].Value != "preexisting" ||
		outputs["res_by_name_id"].Value != "res-preexisting" ||
		outputs["mut_endpoint"].Value != "https://mut-app.e2e.example/" {
		t.Fatalf("unexpected outputs after initial apply: %s", outJSON)
	}

	immIDv1 := outputs["imm_id"].Value.(string)
	mutIDv1 := outputs["mut_id"].Value.(string)
	genIDv1 := outputs["gen_id"].Value.(string)

	// Verify FakeHost actually received all 3 v1 secrets.
	if got, ok := host.LastPrivateInputs(immIDv1); !ok || got["IMM_TOKEN"] != secretImmV1 {
		t.Fatalf("FakeHost immutable v1 secrets = %+v (%v)", got, ok)
	}
	if got, ok := host.LastPrivateInputs(mutIDv1); !ok || got["MUT_TOKEN"] != secretMutV1 {
		t.Fatalf("FakeHost mutable v1 secrets = %+v (%v)", got, ok)
	}
	if got, ok := host.LastPrivateInputs(genIDv1); !ok || got["GEN_SECRET"] != secretGenV1 {
		t.Fatalf("FakeHost generic v1 secrets = %+v (%v)", got, ok)
	}

	// Verify terraform.tfstate NEVER contains any secret value and private_inputs_wo is null!
	assertCleanState := func(label string, secrets ...string) {
		t.Helper()
		stateBytes, err := os.ReadFile(filepath.Join(workDir, "terraform.tfstate"))
		if err != nil {
			t.Fatalf("%s: read terraform.tfstate: %v", label, err)
		}
		stateStr := string(stateBytes)
		for _, secret := range secrets {
			if strings.Contains(stateStr, secret) {
				t.Fatalf("%s: SECURITY VIOLATION: secret %q found in terraform.tfstate!", label, secret)
			}
		}
		var doc struct {
			Resources []struct {
				Mode      string `json:"mode"`
				Type      string `json:"type"`
				Name      string `json:"name"`
				Instances []struct {
					Attributes map[string]any `json:"attributes"`
				} `json:"instances"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(stateBytes, &doc); err != nil {
			t.Fatalf("%s: parse terraform.tfstate: %v", label, err)
		}
		for _, res := range doc.Resources {
			if res.Mode != "managed" {
				continue
			}
			for _, inst := range res.Instances {
				if val, exists := inst.Attributes["private_inputs_wo"]; exists && val != nil {
					t.Fatalf("%s: %s.%s has non-null private_inputs_wo in state: %#v", label, res.Type, res.Name, val)
				}
			}
		}
	}
	assertCleanState("after initial apply", secretImmV1, secretMutV1, secretGenV1)

	// 5. Verify zero drift with `tofu plan -detailed-exitcode`.
	if out, code := runTofu("plan", "-detailed-exitcode", "-no-color"); code != 0 {
		t.Fatalf("expected zero drift (exit code 0), got exit %d:\n%s", code, out)
	}

	// 6. Rotate private_inputs_wo_version ("1" -> "2") on BOTH immutable and mutable resources!
	if err := os.WriteFile(mainTF, []byte(renderHCL("2", secretImmV2, "2", secretMutV2)), 0o600); err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(workDir, "rotate.tfplan")
	if out, code := runTofu("plan", "-detailed-exitcode", "-out="+planFile, "-no-color"); code != 2 {
		t.Fatalf("expected changes (exit code 2) on rotation plan, got exit %d:\n%s", code, out)
	}

	planShowJSON, code := runTofu("show", "-json", planFile)
	if code != 0 {
		t.Fatalf("tofu show -json failed (exit %d):\n%s", code, planShowJSON)
	}
	var planDoc struct {
		ResourceChanges []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal([]byte(planShowJSON), &planDoc); err != nil {
		t.Fatalf("parse plan json: %v", err)
	}
	actionsByAddr := map[string][]string{}
	for _, rc := range planDoc.ResourceChanges {
		actionsByAddr[rc.Address] = rc.Change.Actions
	}
	immActions := actionsByAddr["sdktest_immutable_secret.imm"]
	if !slices.Equal(immActions, []string{"delete", "create"}) && !slices.Equal(immActions, []string{"create", "delete"}) {
		t.Fatalf("expected replace actions for immutable secret rotation, got %v", immActions)
	}
	mutActions := actionsByAddr["sdktest_mutable_secret.mut"]
	if !slices.Equal(mutActions, []string{"update"}) {
		t.Fatalf("expected in-place [update] action for mutable secret rotation, got %v", mutActions)
	}
	genActions := actionsByAddr["sdktest_resource.gen"]
	if !slices.Equal(genActions, []string{"no-op"}) {
		t.Fatalf("expected [no-op] for unchanged generic resource, got %v", genActions)
	}

	// Apply rotation plan!
	if out, code := runTofu("apply", "-auto-approve", "-no-color", planFile); code != 0 {
		t.Fatalf("rotation tofu apply failed (exit %d):\n%s", code, out)
	}

	outJSON2, code := runTofu("output", "-json")
	if code != 0 {
		t.Fatalf("tofu output -json after rotation failed (exit %d):\n%s", code, outJSON2)
	}
	var outputs2 map[string]struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal([]byte(outJSON2), &outputs2); err != nil {
		t.Fatalf("parse outputs2: %v", err)
	}
	immIDv2 := outputs2["imm_id"].Value.(string)
	mutIDv2 := outputs2["mut_id"].Value.(string)
	mutGen2 := outputs2["mut_generation"].Value.(float64)

	if immIDv2 == immIDv1 {
		t.Fatalf("immutable resource was not replaced: id stayed %q", immIDv2)
	}
	if mutIDv2 != mutIDv1 || mutGen2 != 2 {
		t.Fatalf("mutable resource was not updated in place: id=%q (want %q) gen=%v (want 2)", mutIDv2, mutIDv1, mutGen2)
	}
	if got, ok := host.LastPrivateInputs(immIDv2); !ok || got["IMM_TOKEN"] != secretImmV2 {
		t.Fatalf("FakeHost immutable v2 secrets = %+v (%v)", got, ok)
	}
	if got, ok := host.LastPrivateInputs(mutIDv2); !ok || got["MUT_TOKEN"] != secretMutV2 {
		t.Fatalf("FakeHost mutable v2 secrets = %+v (%v)", got, ok)
	}

	// Re-check terraform.tfstate has ZERO secrets and private_inputs_wo == null!
	assertCleanState("after rotation", secretImmV1, secretImmV2, secretMutV1, secretMutV2, secretGenV1)

	// 7. Verify zero drift again after rotation!
	if out, code := runTofu("plan", "-detailed-exitcode", "-no-color"); code != 0 {
		t.Fatalf("expected zero drift after rotation (exit code 0), got exit %d:\n%s", code, out)
	}

	// 8. Destroy cleanly.
	if out, code := runTofu("destroy", "-auto-approve", "-no-color"); code != 0 {
		t.Fatalf("tofu destroy failed (exit %d):\n%s", code, out)
	}
	remaining := host.Resources()
	if len(remaining) != 1 || remaining[0].UID != "res-preexisting" {
		t.Fatalf("expected only seeded resource after destroy, got %+v", remaining)
	}
}
