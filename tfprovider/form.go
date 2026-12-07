package tfprovider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

// PrivateInputsPolicy configures Write-Only privateInputs support for a TypedForm.
type PrivateInputsPolicy struct {
	// Supported enables private_inputs_wo and private_inputs_wo_version attributes
	// on the typed resource schema.
	Supported bool
	// ReplaceOnChange forces resource replacement when private_inputs_wo_version
	// changes (for immutable Forms). When false, rotating private_inputs_wo_version
	// performs an in-place PUT update.
	ReplaceOnChange bool
	// RequiredKeys, when non-nil, derives the exact set of privateInputs keys
	// declared by the Form's public wire spec. Returning an empty slice rejects
	// setting private_inputs_wo / private_inputs_wo_version.
	RequiredKeys func(spec map[string]any) ([]string, error)
	// Validate, when non-nil, performs Form-specific validation on the complete
	// privateInputs map before sending it to the Host.
	Validate func(spec map[string]any, inputs map[string]string) error
}

// DerivedOutput declares a typed Computed attribute extracted from a Host Resource
// (typically from Resource.Output or Resource.Observed).
type DerivedOutput struct {
	// Name is the Terraform attribute name added to the resource schema.
	Name string
	// Attribute is the Terraform schema definition (must be Computed: true).
	Attribute schema.Attribute
	// Extract projects the typed attribute value from a Host Resource.
	Extract func(res hostv1.Resource) attr.Value
	// Validate, when non-nil, validates the Host Resource before adopting the
	// derived output into state.
	Validate func(res hostv1.Resource) error
}

// TypedForm defines a single exact Takoform v1 Form exposed as a typed
// Terraform/OpenTofu resource (<ProviderSpec.TypeName>_<TypeSuffix>).
type TypedForm interface {
	// TypeSuffix is appended to ProviderSpec.TypeName as "<TypeName>_<TypeSuffix>".
	TypeSuffix() string
	// FormURL is the exact Takoform v1 Form HTTPS URL.
	FormURL() string
	// Description is the human-readable resource schema description.
	Description() string

	// SpecAttributes returns the schema attributes inside the resource's "spec"
	// SingleNestedAttribute, or nil/empty if the Form has an empty "{}" spec.
	SpecAttributes() map[string]schema.Attribute
	// PlanToWire converts a wholly known planned/state spec attr.Value into the
	// canonical Takoform v1 wire spec map.
	PlanToWire(ctx context.Context, specVal attr.Value) (map[string]any, error)
	// ValidatePartial validates a partially unknown planned spec attr.Value during
	// planning (for example when referenced upstream resource UIDs are unknown).
	ValidatePartial(ctx context.Context, specVal attr.Value) error
	// WireToState converts a wire spec map returned by the Host into the typed
	// spec attr.Value stored in Terraform state.
	WireToState(ctx context.Context, wireSpec map[string]any) (attr.Value, error)
	// ValidateCreate validates a complete wire spec before Create (or Replace).
	ValidateCreate(spec map[string]any) error
	// ValidateUpdate validates an in-place wire spec transition from prior to next.
	ValidateUpdate(prior, next map[string]any) error
	// FieldRequiresReplace reports whether changes to wireKey force replacement.
	FieldRequiresReplace(wireKey string) bool
	// WireKeyForAttr maps an HCL snake_case spec attribute name to its wire JSON key.
	WireKeyForAttr(attrName string) string

	// PrivateInputs returns the Write-Only privateInputs policy for this Form.
	PrivateInputs() PrivateInputsPolicy
	// DerivedOutputs returns optional typed Computed outputs derived from the Host Resource.
	DerivedOutputs() []DerivedOutput
}

// BaseTypedForm provides sensible zero-boilerplate defaults for TypedForm
// implementations. Embed it in custom Form types and override only what differs.
type BaseTypedForm struct{}

func (BaseTypedForm) SpecAttributes() map[string]schema.Attribute { return nil }
func (BaseTypedForm) PlanToWire(context.Context, attr.Value) (map[string]any, error) {
	return map[string]any{}, nil
}
func (BaseTypedForm) ValidatePartial(context.Context, attr.Value) error { return nil }
func (BaseTypedForm) WireToState(context.Context, map[string]any) (attr.Value, error) {
	return nil, nil
}
func (BaseTypedForm) ValidateCreate(map[string]any) error                 { return nil }
func (BaseTypedForm) ValidateUpdate(map[string]any, map[string]any) error { return nil }
func (BaseTypedForm) FieldRequiresReplace(string) bool                    { return false }
func (BaseTypedForm) WireKeyForAttr(attrName string) string               { return SnakeToCamel(attrName) }
func (BaseTypedForm) PrivateInputs() PrivateInputsPolicy                  { return PrivateInputsPolicy{} }
func (BaseTypedForm) DerivedOutputs() []DerivedOutput                     { return nil }
