# takoform-provider-sdk-go

Shared Go SDK for building **Takoform v1** (`takoform.com/v1`) Terraform and OpenTofu providers (Protocol v6, OpenTofu 1.11+ / Terraform 1.11+ Write-Only attributes).

This SDK is 100% Form-agnostic: it contains the core Takoform v1 HTTP client, Terraform Plugin Framework provider engine, generic Form resource, protocol data sources, and an in-memory Fake Host test kit — without hardcoding any publisher's Form definitions.

## Packages

| Package | Purpose | External Dependencies |
| --- | --- | --- |
| `hostv1` | Pure-Go Takoform v1 HTTP client (`Discover`, `ListForms`/`ListAllForms`, `GetFormSupport`, `ListOfferings`/`ListAllOfferings`, `GetOfferingRevision`, `CreateResource`/`GetResource`/`ListResources`/`ListAllResources`/`UpdateResource`/`DeleteResource`, `UpdateResourceBilling`, `GetOperation`, Direct Login, Allowances, strict RFC 9457 Problem + wire validation) | **Zero** (Go stdlib only) |
| `tfprovider` | Shared Terraform Plugin Framework (`v1.19.0`, Protocol v6) engine: `ProviderSpec`, `New`/`NewWithHTTPClient`, `TypedForm` + `BaseTypedForm`, generic `<prefix>_resource`, built-in `<prefix>_host` / `<prefix>_offering` / `<prefix>_resource` data sources, Write-Only `private_inputs_wo` + `private_inputs_wo_version` with automatic `[REDACTED]` diagnostic redaction, Settlement, Operation polling, and reusable schema/codec helpers | `terraform-plugin-framework`, `terraform-plugin-go`, `google/uuid`, `golang.org/x/sys` |
| `testkit` | Protocol-conforming in-memory `FakeHost` (`NewFakeHost`, `RegisterForm`, `RegisterOffering`, `PutResource`, `LastPrivateInputs`, async operations, idempotency, Settlement) for provider unit and OpenTofu E2E tests | `hostv1` |

## Common Provider Configuration

Every provider built with `tfprovider.New` shares a uniform configuration surface and environment variable convention, allowing multiple Takoform providers (such as `takos-inc/edge`, `takos-inc/takoform`, and third-party Form providers) to compose naturally against the same Host:

| Attribute | Environment Variable | Description |
| --- | --- | --- |
| `endpoint` | `TAKOFORM_ENDPOINT` | Exact Takoform v1 Host origin (e.g. `https://api.takoserver.com`) |
| `host_api_root` | `TAKOFORM_HOST_API_ROOT` | Optional exact API base URL verified against Discovery `baseUrl` |
| `token` | `TAKOFORM_TOKEN` | Static Bearer token (Sensitive, mutually exclusive with `token_file`) |
| `token_file` | `TAKOFORM_TOKEN_FILE` | Private `0600` regular file re-read on every authenticated request (POSIX) |
| `settlement_allowance_id` | `TAKOFORM_ALLOWANCE_ID` | Default Allowance ID for paid (`metered`/`included`) Offerings (never injected for `free`) |
| `allow_insecure_loopback` | `TAKOFORM_ALLOW_INSECURE_LOOPBACK` | Opt-in plain HTTP for loopback endpoints only |

## Minimal Provider Example

```go
package main

import (
	"context"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/takos-inc/takoform-provider-sdk-go/tfprovider"
)

func main() {
	spec := tfprovider.ProviderSpec{
		TypeName:               "myforms",
		Version:                "1.0.0",
		Description:            "Takoform v1 provider for MyForms.",
		Forms:                  []tfprovider.TypedForm{ /* your TypedForm implementations */ },
		IncludeGenericResource: false,
		IncludeDataSources:     false,
	}
	if err := providerserver.Serve(context.Background(), tfprovider.New(spec), providerserver.ServeOpts{
		Address: "registry.opentofu.org/example/myforms",
	}); err != nil {
		log.Fatal(err)
	}
}
```

## Write-Only `privateInputs`

Resources with `PrivateInputsPolicy.Supported = true` and `<prefix>_resource` expose:

- `private_inputs_wo` (`map(string)`, `Optional`, `WriteOnly`, `Sensitive`) — read strictly from configuration at apply time, never written to state, and automatically redacted (`[REDACTED]`) from diagnostics and recorded error messages.
- `private_inputs_wo_version` (`string`, `Optional`, 1..128 non-empty UTF-8 chars) — stored in state to track rotations without leaking secret values and without introducing drift after `import`.

## Development & Verification

```bash
gofmt -l .
go vet ./...
go test -race ./...
```

If `tofu` (OpenTofu 1.11+) is in `PATH`, `go test -race ./...` also executes an end-to-end OpenTofu test verifying zero secret leakage in `terraform.tfstate`, zero drift, replace vs in-place secret rotation, and all three built-in data sources.

## License

MIT — Copyright (c) 2026 Takos Inc.
