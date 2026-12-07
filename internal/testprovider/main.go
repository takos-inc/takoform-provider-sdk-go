// Package main implements an internal test provider binary used by the SDK's
// OpenTofu end-to-end tests.
package main

import (
	"context"
	"errors"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/tfprovider"
)

const (
	ImmutableSecretFormURL = "https://e2e.forms.example/forms/ImmutableSecret/1.0.0/"
	MutableSecretFormURL   = "https://e2e.forms.example/forms/MutableSecret/1.0.0/"
)

var immutableAttrs = map[string]schema.Attribute{
	"tag":                     tfprovider.StringAttr(true, "Immutable release tag."),
	"required_sensitive_vars": tfprovider.SetAttr(false, true, "Required secret keys."),
}

type immutableSecretForm struct{ tfprovider.BaseTypedForm }

func (immutableSecretForm) TypeSuffix() string                          { return "immutable_secret" }
func (immutableSecretForm) FormURL() string                             { return ImmutableSecretFormURL }
func (immutableSecretForm) Description() string                         { return "Immutable secret test form." }
func (immutableSecretForm) SpecAttributes() map[string]schema.Attribute { return immutableAttrs }
func (immutableSecretForm) FieldRequiresReplace(string) bool            { return true }
func (immutableSecretForm) PlanToWire(ctx context.Context, v attr.Value) (map[string]any, error) {
	obj, ok := v.(types.Object)
	if !ok {
		return nil, errors.New("expected spec object")
	}
	return tfprovider.ObjectToWire(ctx, obj, immutableAttrs)
}
func (immutableSecretForm) WireToState(ctx context.Context, wire map[string]any) (attr.Value, error) {
	return tfprovider.WireToObject(ctx, wire, immutableAttrs)
}
func (immutableSecretForm) PrivateInputs() tfprovider.PrivateInputsPolicy {
	return tfprovider.PrivateInputsPolicy{
		Supported:       true,
		ReplaceOnChange: true,
		RequiredKeys:    extractRequiredSensitiveVars,
	}
}

var mutableAttrs = map[string]schema.Attribute{
	"image":                   tfprovider.StringAttr(true, "Mutable container image."),
	"required_sensitive_vars": tfprovider.SetAttr(false, true, "Required secret keys."),
}

type mutableSecretForm struct{ tfprovider.BaseTypedForm }

func (mutableSecretForm) TypeSuffix() string                          { return "mutable_secret" }
func (mutableSecretForm) FormURL() string                             { return MutableSecretFormURL }
func (mutableSecretForm) Description() string                         { return "Mutable secret test form." }
func (mutableSecretForm) SpecAttributes() map[string]schema.Attribute { return mutableAttrs }
func (mutableSecretForm) PlanToWire(ctx context.Context, v attr.Value) (map[string]any, error) {
	obj, ok := v.(types.Object)
	if !ok {
		return nil, errors.New("expected spec object")
	}
	return tfprovider.ObjectToWire(ctx, obj, mutableAttrs)
}
func (mutableSecretForm) WireToState(ctx context.Context, wire map[string]any) (attr.Value, error) {
	return tfprovider.WireToObject(ctx, wire, mutableAttrs)
}
func (mutableSecretForm) PrivateInputs() tfprovider.PrivateInputsPolicy {
	return tfprovider.PrivateInputsPolicy{
		Supported:       true,
		ReplaceOnChange: false,
		RequiredKeys:    extractRequiredSensitiveVars,
	}
}
func (mutableSecretForm) DerivedOutputs() []tfprovider.DerivedOutput {
	return []tfprovider.DerivedOutput{
		{
			Name:      "endpoint_url",
			Attribute: schema.StringAttribute{Computed: true, Description: "Derived endpoint URL."},
			Extract: func(res hostv1.Resource) attr.Value {
				if s, ok := res.Output["endpointUrl"].(string); ok {
					return types.StringValue(s)
				}
				return types.StringNull()
			},
		},
	}
}

func extractRequiredSensitiveVars(spec map[string]any) ([]string, error) {
	raw, ok := spec["requiredSensitiveVars"].([]any)
	if !ok {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func main() {
	spec := tfprovider.ProviderSpec{
		TypeName:               "sdktest",
		Version:                "0.1.0-test",
		Description:            "E2E test provider built with takoform-provider-sdk-go.",
		Forms:                  []tfprovider.TypedForm{immutableSecretForm{}, mutableSecretForm{}},
		IncludeGenericResource: true,
		IncludeDataSources:     true,
	}
	err := providerserver.Serve(context.Background(), tfprovider.New(spec), providerserver.ServeOpts{
		Address: "registry.opentofu.org/takos-inc/sdktest",
	})
	if err != nil {
		log.Fatal(err)
	}
}
