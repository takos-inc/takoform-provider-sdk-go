package tfprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/defaults"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

var (
	_ basetypes.StringTypable                    = JSONSemanticStringType{}
	_ basetypes.StringValuableWithSemanticEquals = JSONSemanticStringValue{}
	_ planmodifier.String                        = JSONSemanticPlanModifier{}
	_ validator.String                           = ExactFormURLValidator{}
	_ validator.String                           = IdentifierValidator{}
	_ validator.String                           = ClientReferenceValidator{}
	_ validator.String                           = JSONObjectValidator{}
)

// StringAttr builds a required or optional schema.StringAttribute.
func StringAttr(required bool, description string) schema.StringAttribute {
	return schema.StringAttribute{Required: required, Optional: !required, Description: description}
}

// IntAttr builds a required or optional schema.Int64Attribute.
func IntAttr(required bool, description string) schema.Int64Attribute {
	return schema.Int64Attribute{Required: required, Optional: !required, Description: description}
}

// BoolAttr builds a required or optional schema.BoolAttribute.
func BoolAttr(required bool, description string) schema.BoolAttribute {
	return schema.BoolAttribute{Required: required, Optional: !required, Description: description}
}

// RefAttr builds a required Takoform v1 Resource reference object ({ resource_uid }).
func RefAttr(description string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Required:    true,
		Description: description,
		Attributes: map[string]schema.Attribute{
			"resource_uid": StringAttr(true, "Exact Host-issued Resource UID of the referenced Resource."),
		},
	}
}

// OptionalRefAttr builds an optional Takoform v1 Resource reference object ({ resource_uid }).
func OptionalRefAttr(description string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:    true,
		Description: description,
		Attributes: map[string]schema.Attribute{
			"resource_uid": StringAttr(true, "Exact Host-issued Resource UID of the referenced Resource."),
		},
	}
}

// ArtifactAttr builds a required immutable HTTPS artifact object ({ url, sha256 }).
func ArtifactAttr(description string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Required:    true,
		Description: description,
		Attributes: map[string]schema.Attribute{
			"url":    StringAttr(true, "Public HTTPS URL of the immutable artifact without credentials, query parameters, or fragment."),
			"sha256": StringAttr(true, "Expected SHA-256 digest of the artifact as 64 lowercase hexadecimal characters."),
		},
	}
}

// SetAttr builds a string SetAttribute, optionally defaulting to an empty set.
func SetAttr(required, defaultEmpty bool, description string) schema.SetAttribute {
	attribute := schema.SetAttribute{
		Required:    required,
		Optional:    !required,
		Computed:    defaultEmpty && !required,
		ElementType: types.StringType,
		Description: description,
	}
	if defaultEmpty {
		attribute.Default = EmptySetDefault(attribute)
	}
	return attribute
}

// BindingSetAttr builds a SetNestedAttribute of { name, resource = { resource_uid } }
// entries defaulting to an empty set.
func BindingSetAttr(description, targetDescription string) schema.SetNestedAttribute {
	attribute := schema.SetNestedAttribute{
		Optional:    true,
		Computed:    true,
		Description: description,
		NestedObject: schema.NestedAttributeObject{
			Attributes: map[string]schema.Attribute{
				"name":     StringAttr(true, "Binding identifier exposed to the workload."),
				"resource": RefAttr(targetDescription),
			},
		},
	}
	attribute.Default = EmptySetDefault(attribute)
	return attribute
}

// EmptySetDefault builds a static empty-set default matching attribute's element type.
func EmptySetDefault(attribute schema.Attribute) defaults.Set {
	setType, ok := attribute.GetType().(basetypes.SetType)
	if !ok {
		panic("tfprovider: EmptySetDefault requires a set attribute")
	}
	return setdefault.StaticValue(types.SetValueMust(setType.ElemType, []attr.Value{}))
}

// JSONObjectAttr builds an Optional+Computed JSON object string attribute
// defaulting to "{}" with semantic JSON equality and validation.
func JSONObjectAttr(description string) schema.StringAttribute {
	return schema.StringAttribute{
		CustomType:    JSONSemanticStringType{},
		Optional:      true,
		Computed:      true,
		Default:       stringdefault.StaticString("{}"),
		PlanModifiers: []planmodifier.String{JSONSemanticPlanModifier{}},
		Validators:    []validator.String{JSONObjectValidator{}},
		Description:   description,
	}
}

// JSONSemanticStringType preserves authored JSON formatting while comparing
// values by strict JSON semantics (ignoring key order and whitespace, with
// lossless exact JSON number equality).
type JSONSemanticStringType struct{ basetypes.StringType }

func (t JSONSemanticStringType) Equal(other attr.Type) bool {
	otherType, ok := other.(JSONSemanticStringType)
	return ok && t.StringType.Equal(otherType.StringType)
}

func (JSONSemanticStringType) String() string { return "tfprovider.JSONSemanticStringType" }

func (t JSONSemanticStringType) ValueFromString(_ context.Context, value basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return JSONSemanticStringValue{StringValue: value}, nil
}

func (t JSONSemanticStringType) ValueFromTerraform(ctx context.Context, value tftypes.Value) (attr.Value, error) {
	base, err := t.StringType.ValueFromTerraform(ctx, value)
	if err != nil {
		return nil, err
	}
	stringValue, ok := base.(basetypes.StringValue)
	if !ok {
		return nil, fmt.Errorf("unexpected Terraform value type %T; want basetypes.StringValue", base)
	}
	converted, diags := t.ValueFromString(ctx, stringValue)
	if diags.HasError() {
		return nil, fmt.Errorf("unexpected error converting StringValue to semantic JSON string: %v", diags)
	}
	return converted, nil
}

func (JSONSemanticStringType) ValueType(context.Context) attr.Value {
	return JSONSemanticStringValue{}
}

// JSONSemanticStringValue is a StringValue implementing StringSemanticEquals
// over strict JSON objects.
type JSONSemanticStringValue struct{ basetypes.StringValue }

// NewJSONSemanticStringValue wraps a plain Go string into a JSONSemanticStringValue.
func NewJSONSemanticStringValue(value string) JSONSemanticStringValue {
	return JSONSemanticStringValue{StringValue: types.StringValue(value)}
}

func (v JSONSemanticStringValue) Equal(other attr.Value) bool {
	otherValue, ok := other.(JSONSemanticStringValue)
	return ok && v.StringValue.Equal(otherValue.StringValue)
}

func (v JSONSemanticStringValue) Type(context.Context) attr.Type {
	return JSONSemanticStringType{}
}

func (v JSONSemanticStringValue) StringSemanticEquals(_ context.Context, other basetypes.StringValuable) (bool, diag.Diagnostics) {
	otherValue, ok := other.(JSONSemanticStringValue)
	if !ok {
		var diags diag.Diagnostics
		diags.AddError("Invalid JSON comparison", "Terraform supplied an unexpected value type for semantic JSON comparison.")
		return false, diags
	}
	if v.IsNull() || v.IsUnknown() || otherValue.IsNull() || otherValue.IsUnknown() {
		return v.IsNull() && otherValue.IsNull() || v.IsUnknown() && otherValue.IsUnknown(), nil
	}
	left, err := DecodeJSONObject(v.ValueString())
	if err != nil {
		var diags diag.Diagnostics
		diags.AddError("Invalid JSON object", err.Error())
		return false, diags
	}
	right, err := DecodeJSONObject(otherValue.ValueString())
	if err != nil {
		var diags diag.Diagnostics
		diags.AddError("Invalid JSON object", err.Error())
		return false, diags
	}
	return JSONEqual(left, right), nil
}

// JSONSemanticPlanModifier preserves the prior state spelling when the planned
// value encodes a semantically equal JSON object.
type JSONSemanticPlanModifier struct{}

func (JSONSemanticPlanModifier) Description(context.Context) string {
	return "Preserve prior state value when planned JSON object is semantically equal."
}

func (m JSONSemanticPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (JSONSemanticPlanModifier) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	left, err := DecodeJSONObject(req.StateValue.ValueString())
	if err != nil {
		return
	}
	right, err := DecodeJSONObject(req.PlanValue.ValueString())
	if err != nil {
		return
	}
	if JSONEqual(left, right) {
		resp.PlanValue = req.StateValue
	}
}

// ExactFormURLValidator validates a Takoform v1 exact HTTPS Form URL.
type ExactFormURLValidator struct{}

func (ExactFormURLValidator) Description(context.Context) string {
	return "must be an exact Takoform v1 Form HTTPS URL with a path and no query, fragment, userinfo, or dot segments"
}

func (v ExactFormURLValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ExactFormURLValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := hostv1.ValidateExactURL(req.ConfigValue.ValueString(), false); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid Takoform Form URL",
			"Must be an exact Takoform v1 HTTPS Form URL with a path and no query, fragment, userinfo, or dot segments (for example https://forms.example/forms/Widget/1.0.0/).",
		)
	}
}

// IdentifierValidator validates a Takoform v1 identifier (1..128 ASCII letters,
// digits, '.', '_', or '-' starting with an ASCII letter or digit).
type IdentifierValidator struct{}

func (IdentifierValidator) Description(context.Context) string {
	return "must be 1..128 ASCII letters, digits, '.', '_', or '-' starting with an ASCII letter or digit"
}

func (v IdentifierValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (IdentifierValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if !hostv1.ValidateIdentifier(req.ConfigValue.ValueString()) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid Takoform identifier",
			"Must be 1..128 ASCII letters, digits, '.', '_', or '-' starting with an ASCII letter or digit.",
		)
	}
}

// ClientReferenceValidator validates a Takoform v1 clientReference (valid UTF-8
// of at most 128 Unicode scalar values).
type ClientReferenceValidator struct{}

func (ClientReferenceValidator) Description(context.Context) string {
	return "must be valid UTF-8 of at most 128 Unicode scalar values"
}

func (v ClientReferenceValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ClientReferenceValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if !hostv1.ValidateClientReference(req.ConfigValue.ValueString()) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid client_reference",
			"client_reference must be valid UTF-8 of at most 128 Unicode scalar values.",
		)
	}
}

// JSONObjectValidator validates that a string is a strict JSON object ({...})
// with valid UTF-8, paired Unicode surrogates, and no duplicate keys.
type JSONObjectValidator struct{}

func (JSONObjectValidator) Description(context.Context) string {
	return "must be a strict JSON object ({...}) with unique keys"
}

func (v JSONObjectValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (JSONObjectValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := DecodeJSONObject(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid JSON object", err.Error())
	}
}

// SnakeToCamel converts an HCL snake_case attribute name into a camelCase JSON key.
func SnakeToCamel(hcl string) string {
	parts := strings.Split(hcl, "_")
	for i := 1; i < len(parts); i++ {
		if len(parts[i]) > 0 {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// CanonicalJSON encodes value as strict, deterministic JSON with sorted object
// keys and without HTML escaping.
func CanonicalJSON(value any) (string, error) {
	data, err := strictjson.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// DecodeJSONObject validates and decodes raw as a strict JSON object ({...}),
// preserving exact numbers as json.Number.
func DecodeJSONObject(raw string) (map[string]any, error) {
	value, err := strictjson.Decode([]byte(raw))
	if err != nil {
		return nil, errors.New("must be strict JSON with valid UTF-8, paired Unicode surrogates, and no duplicate object keys")
	}
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("must be a JSON object ({...})")
	}
	return obj, nil
}

// JSONEqual compares two decoded JSON values semantically, preserving lossless
// exact numeric equality across json.Number, int, int64, uint64, and float64.
func JSONEqual(left, right any) bool {
	if lNum, ok := jsonNumberString(left); ok {
		rNum, ok := jsonNumberString(right)
		return ok && equalJSONNumbers(lNum, rNum)
	}
	switch leftValue := left.(type) {
	case nil:
		return right == nil
	case bool:
		rightValue, ok := right.(bool)
		return ok && leftValue == rightValue
	case string:
		rightValue, ok := right.(string)
		return ok && leftValue == rightValue
	case []any:
		rightValue, ok := right.([]any)
		if !ok || len(leftValue) != len(rightValue) {
			return false
		}
		for i := range leftValue {
			if !JSONEqual(leftValue[i], rightValue[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		rightValue, ok := right.(map[string]any)
		if !ok || len(leftValue) != len(rightValue) {
			return false
		}
		for key, leftItem := range leftValue {
			rightItem, exists := rightValue[key]
			if !exists || !JSONEqual(leftItem, rightItem) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func jsonNumberString(v any) (string, bool) {
	switch n := v.(type) {
	case json.Number:
		return string(n), true
	case int:
		return strconv.Itoa(n), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case uint64:
		return strconv.FormatUint(n, 10), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return "", false
		}
		return strconv.FormatFloat(n, 'g', -1, 64), true
	default:
		return "", false
	}
}

func equalJSONNumbers(left, right string) bool {
	leftCanonical, leftOK := canonicalJSONNumber(left)
	rightCanonical, rightOK := canonicalJSONNumber(right)
	return leftOK && rightOK && leftCanonical == rightCanonical
}

func canonicalJSONNumber(raw string) (string, bool) {
	negative := strings.HasPrefix(raw, "-")
	unsigned := raw
	if negative {
		unsigned = raw[1:]
	}
	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(unsigned), "e")
	exponent := new(big.Int)
	if hasExponent {
		if _, ok := exponent.SetString(exponentText, 10); !ok {
			return "", false
		}
	}
	integerPart, fractionalPart, hasFraction := strings.Cut(mantissa, ".")
	digits := integerPart + fractionalPart
	if hasFraction {
		exponent.Sub(exponent, big.NewInt(int64(len(fractionalPart))))
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0", true
	}
	trimmed := strings.TrimRight(digits, "0")
	exponent.Add(exponent, big.NewInt(int64(len(digits)-len(trimmed))))
	digits = trimmed
	sign := ""
	if negative {
		sign = "-"
	}
	return sign + digits + "e" + exponent.String(), true
}

// CodecOption customizes ObjectToWire, PartialObjectToWire, and WireToObject.
type CodecOption func(*codecConfig)

type codecConfig struct {
	keyMapper       func(string) string
	jsonObjectAttrs map[string]string
}

func applyCodecOptions(opts []CodecOption) codecConfig {
	cfg := codecConfig{
		keyMapper:       SnakeToCamel,
		jsonObjectAttrs: map[string]string{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func (c codecConfig) wireKey(attrName string) string {
	if mapped, ok := c.jsonObjectAttrs[attrName]; ok {
		return mapped
	}
	return c.keyMapper(attrName)
}

// WithKeyMapper overrides the default SnakeToCamel attribute-to-wire key mapping.
func WithKeyMapper(fn func(attrName string) string) CodecOption {
	return func(c *codecConfig) {
		if fn != nil {
			c.keyMapper = fn
		}
	}
}

// WithJSONObjectAttr declares that attrName is a JSON-encoded object string in HCL
// that maps to a JSON object under wireKey on the wire (for example "vars_json" -> "vars").
func WithJSONObjectAttr(attrName, wireKey string) CodecOption {
	return func(c *codecConfig) {
		c.jsonObjectAttrs[attrName] = wireKey
	}
}

// ObjectToWire converts a wholly known types.Object matching attrs into a wire JSON map.
func ObjectToWire(ctx context.Context, value types.Object, attrs map[string]schema.Attribute, opts ...CodecOption) (map[string]any, error) {
	cfg := applyCodecOptions(opts)
	return objectToWire(ctx, value, attrs, cfg, false, nil)
}

// PartialObjectToWire converts a possibly partially unknown types.Object matching
// attrs into a wire map, substituting unknownSentinel wherever Terraform values are unknown.
func PartialObjectToWire(ctx context.Context, value types.Object, attrs map[string]schema.Attribute, unknownSentinel any, opts ...CodecOption) (map[string]any, error) {
	cfg := applyCodecOptions(opts)
	return objectToWire(ctx, value, attrs, cfg, true, unknownSentinel)
}

func objectToWire(ctx context.Context, value types.Object, attrs map[string]schema.Attribute, cfg codecConfig, allowUnknown bool, unknownSentinel any) (map[string]any, error) {
	out := make(map[string]any, len(attrs))
	for key, attribute := range attrs {
		item := value.Attributes()[key]
		if item == nil {
			if allowUnknown {
				continue
			}
			return nil, fmt.Errorf("spec.%s is missing", key)
		}
		if item.IsUnknown() {
			if allowUnknown {
				out[cfg.wireKey(key)] = unknownSentinel
				continue
			}
			return nil, fmt.Errorf("spec.%s must be wholly known", key)
		}
		if item.IsNull() {
			continue
		}
		if wireKey, isJSONAttr := cfg.jsonObjectAttrs[key]; isJSONAttr {
			str, ok := item.(basetypes.StringValuable)
			if !ok {
				return nil, fmt.Errorf("%s must be a string", key)
			}
			stringValue, diags := str.ToStringValue(ctx)
			if diags.HasError() {
				return nil, fmt.Errorf("%s must be a string", key)
			}
			obj, err := DecodeJSONObject(stringValue.ValueString())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			out[wireKey] = obj
			continue
		}
		wire, err := valueToWire(ctx, item, attribute, cfg, allowUnknown, unknownSentinel)
		if err != nil {
			return nil, fmt.Errorf("spec.%s: %w", key, err)
		}
		out[cfg.wireKey(key)] = wire
	}
	return out, nil
}

func valueToWire(ctx context.Context, value attr.Value, attribute schema.Attribute, cfg codecConfig, allowUnknown bool, unknownSentinel any) (any, error) {
	if value.IsUnknown() {
		if allowUnknown {
			return unknownSentinel, nil
		}
		return nil, errors.New("required value is unknown")
	}
	if value.IsNull() {
		return nil, errors.New("required value is null")
	}
	switch v := value.(type) {
	case basetypes.StringValuable:
		stringValue, diags := v.ToStringValue(ctx)
		if diags.HasError() {
			return nil, errors.New("invalid string value")
		}
		return stringValue.ValueString(), nil
	case types.Int64:
		return json.Number(strconv.FormatInt(v.ValueInt64(), 10)), nil
	case types.Bool:
		return v.ValueBool(), nil
	case types.Object:
		nested, ok := attribute.(schema.SingleNestedAttribute)
		if !ok {
			return nil, errors.New("unexpected nested object")
		}
		return objectToWire(ctx, v, nested.Attributes, cfg, allowUnknown, unknownSentinel)
	case types.List:
		return collectionToWire(ctx, v.Elements(), attribute, cfg, false, allowUnknown, unknownSentinel)
	case types.Set:
		return collectionToWire(ctx, v.Elements(), attribute, cfg, true, allowUnknown, unknownSentinel)
	case types.Map:
		out := make(map[string]any, len(v.Elements()))
		for name, elem := range v.Elements() {
			if elem.IsUnknown() {
				if allowUnknown {
					out[name] = unknownSentinel
					continue
				}
				return nil, errors.New("string map values must be wholly known")
			}
			str, ok := elem.(types.String)
			if !ok || str.IsNull() {
				return nil, errors.New("string map values must be non-null strings")
			}
			out[name] = str.ValueString()
		}
		return out, nil
	default:
		return nil, errors.New("unsupported typed spec attribute")
	}
}

func collectionToWire(ctx context.Context, elements []attr.Value, attribute schema.Attribute, cfg codecConfig, unordered, allowUnknown bool, unknownSentinel any) ([]any, error) {
	var itemAttribute schema.Attribute
	switch nested := attribute.(type) {
	case schema.ListNestedAttribute:
		itemAttribute = schema.SingleNestedAttribute{Attributes: nested.NestedObject.Attributes}
	case schema.SetNestedAttribute:
		itemAttribute = schema.SingleNestedAttribute{Attributes: nested.NestedObject.Attributes}
	default:
		itemAttribute = schema.StringAttribute{}
	}
	out := make([]any, 0, len(elements))
	for _, item := range elements {
		converted, err := valueToWire(ctx, item, itemAttribute, cfg, allowUnknown, unknownSentinel)
		if err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	if unordered && !allowUnknown {
		var sortErr error
		sort.Slice(out, func(i, j int) bool {
			left, err := strictjson.Marshal(out[i])
			if err != nil {
				sortErr = err
				return false
			}
			right, err := strictjson.Marshal(out[j])
			if err != nil {
				sortErr = err
				return false
			}
			return string(left) < string(right)
		})
		if sortErr != nil {
			return nil, errors.New("unordered collection cannot be encoded as strict JSON")
		}
	}
	return out, nil
}

// WireToObject converts a Host wire JSON map into a types.Object matching attrs.
// It round-trips wire through strict JSON first so integer numbers are decoded
// losslessly regardless of how wire was constructed in Go.
func WireToObject(ctx context.Context, wire map[string]any, attrs map[string]schema.Attribute, opts ...CodecOption) (types.Object, error) {
	cfg := applyCodecOptions(opts)
	if wire == nil {
		wire = map[string]any{}
	}
	encoded, err := strictjson.Marshal(wire)
	if err != nil {
		return types.Object{}, errors.New("wire spec cannot be encoded as strict JSON")
	}
	decoded, err := strictjson.Decode(encoded)
	if err != nil {
		return types.Object{}, errors.New("wire spec is not strict JSON")
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return types.Object{}, errors.New("wire spec must be a JSON object")
	}
	return wireToObject(ctx, obj, attrs, cfg)
}

func wireToObject(ctx context.Context, wire map[string]any, attrs map[string]schema.Attribute, cfg codecConfig) (types.Object, error) {
	attrTypes := make(map[string]attr.Type, len(attrs))
	values := make(map[string]attr.Value, len(attrs))
	for name, attribute := range attrs {
		attrTypes[name] = attribute.GetType()
		wireKey := cfg.wireKey(name)
		item, exists := wire[wireKey]
		if !exists || item == nil {
			nullVal, err := NullForType(ctx, attribute.GetType())
			if err != nil {
				return types.Object{}, fmt.Errorf("spec.%s: %w", name, err)
			}
			values[name] = nullVal
			continue
		}
		if _, isJSONAttr := cfg.jsonObjectAttrs[name]; isJSONAttr {
			encoded, err := strictjson.Marshal(item)
			if err != nil {
				return types.Object{}, fmt.Errorf("spec.%s: %w", name, err)
			}
			if strAttr, ok := attribute.(schema.StringAttribute); ok && strAttr.CustomType != nil {
				customValue, diags := strAttr.CustomType.ValueFromString(ctx, types.StringValue(string(encoded)))
				if diags.HasError() {
					return types.Object{}, fmt.Errorf("spec.%s cannot enter typed state", name)
				}
				values[name] = customValue
			} else {
				values[name] = types.StringValue(string(encoded))
			}
			continue
		}
		val, err := valueFromWire(ctx, attribute, item, cfg)
		if err != nil {
			return types.Object{}, fmt.Errorf("spec.%s is invalid: %w", name, err)
		}
		values[name] = val
	}
	object, diags := types.ObjectValue(attrTypes, values)
	if diags.HasError() {
		return types.Object{}, errors.New("wire spec cannot enter typed state")
	}
	return object, nil
}

func valueFromWire(ctx context.Context, attribute schema.Attribute, wire any, cfg codecConfig) (attr.Value, error) {
	switch typed := attribute.(type) {
	case schema.StringAttribute:
		value, ok := wire.(string)
		if !ok {
			return nil, errors.New("expected string")
		}
		if typed.CustomType != nil {
			customValue, diags := typed.CustomType.ValueFromString(ctx, types.StringValue(value))
			if diags.HasError() {
				return nil, errors.New("invalid custom string value")
			}
			return customValue, nil
		}
		return types.StringValue(value), nil
	case schema.Int64Attribute:
		number, ok := wire.(json.Number)
		if !ok {
			return nil, errors.New("expected integer")
		}
		value, err := number.Int64()
		if err != nil {
			return nil, err
		}
		return types.Int64Value(value), nil
	case schema.BoolAttribute:
		value, ok := wire.(bool)
		if !ok {
			return nil, errors.New("expected boolean")
		}
		return types.BoolValue(value), nil
	case schema.MapAttribute:
		object, ok := wire.(map[string]any)
		if !ok {
			return nil, errors.New("expected string map")
		}
		values := make(map[string]attr.Value, len(object))
		for name, raw := range object {
			value, ok := raw.(string)
			if !ok {
				return nil, errors.New("expected string map")
			}
			values[name] = types.StringValue(value)
		}
		result, diags := types.MapValue(typed.ElementType, values)
		if diags.HasError() {
			return nil, errors.New("invalid string map")
		}
		return result, nil
	case schema.SingleNestedAttribute:
		object, ok := wire.(map[string]any)
		if !ok {
			return nil, errors.New("expected object")
		}
		return wireToObject(ctx, object, typed.Attributes, cfg)
	case schema.ListAttribute:
		list, ok := wire.([]any)
		if !ok {
			return nil, errors.New("expected list")
		}
		values := make([]attr.Value, 0, len(list))
		for _, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, errors.New("expected string list")
			}
			values = append(values, types.StringValue(value))
		}
		result, diags := types.ListValue(typed.ElementType, values)
		if diags.HasError() {
			return nil, errors.New("invalid list")
		}
		return result, nil
	case schema.SetAttribute:
		list, ok := wire.([]any)
		if !ok {
			return nil, errors.New("expected string set")
		}
		values := make([]attr.Value, 0, len(list))
		for _, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, errors.New("expected string set")
			}
			values = append(values, types.StringValue(value))
		}
		result, diags := types.SetValue(typed.ElementType, values)
		if diags.HasError() {
			return nil, errors.New("invalid set")
		}
		return result, nil
	case schema.ListNestedAttribute:
		list, ok := wire.([]any)
		if !ok {
			return nil, errors.New("expected nested list")
		}
		values := make([]attr.Value, 0, len(list))
		for _, item := range list {
			object, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("expected object in list")
			}
			value, err := wireToObject(ctx, object, typed.NestedObject.Attributes, cfg)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		listType, ok := typed.GetType().(basetypes.ListType)
		if !ok {
			return nil, errors.New("invalid nested list schema")
		}
		result, diags := types.ListValue(listType.ElemType, values)
		if diags.HasError() {
			return nil, errors.New("invalid nested list")
		}
		return result, nil
	case schema.SetNestedAttribute:
		list, ok := wire.([]any)
		if !ok {
			return nil, errors.New("expected nested set")
		}
		values := make([]attr.Value, 0, len(list))
		for _, item := range list {
			object, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("expected object in set")
			}
			value, err := wireToObject(ctx, object, typed.NestedObject.Attributes, cfg)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		setType, ok := typed.GetType().(basetypes.SetType)
		if !ok {
			return nil, errors.New("invalid nested set schema")
		}
		result, diags := types.SetValue(setType.ElemType, values)
		if diags.HasError() {
			return nil, errors.New("invalid nested set")
		}
		return result, nil
	default:
		return nil, errors.New("unsupported typed spec attribute")
	}
}

// NullForType returns a typed null attr.Value for any standard or custom
// StringTypable attribute type.
func NullForType(ctx context.Context, t attr.Type) (attr.Value, error) {
	if custom, ok := t.(basetypes.StringTypable); ok {
		val, diags := custom.ValueFromString(ctx, types.StringNull())
		if diags.HasError() {
			return nil, errors.New("cannot construct null custom string value")
		}
		return val, nil
	}
	switch typed := t.(type) {
	case basetypes.StringType:
		return types.StringNull(), nil
	case basetypes.Int64Type:
		return types.Int64Null(), nil
	case basetypes.Float64Type:
		return types.Float64Null(), nil
	case basetypes.BoolType:
		return types.BoolNull(), nil
	case basetypes.ObjectType:
		return types.ObjectNull(typed.AttrTypes), nil
	case basetypes.ListType:
		return types.ListNull(typed.ElemType), nil
	case basetypes.SetType:
		return types.SetNull(typed.ElemType), nil
	case basetypes.MapType:
		return types.MapNull(typed.ElemType), nil
	default:
		val, err := t.ValueFromTerraform(ctx, tftypes.NewValue(t.TerraformType(ctx), nil))
		if err != nil {
			return nil, fmt.Errorf("unsupported schema type %T: %w", t, err)
		}
		return val, nil
	}
}

// UnknownForType returns a typed unknown attr.Value for any attribute type.
func UnknownForType(ctx context.Context, t attr.Type) (attr.Value, error) {
	if custom, ok := t.(basetypes.StringTypable); ok {
		val, diags := custom.ValueFromString(ctx, types.StringUnknown())
		if diags.HasError() {
			return nil, errors.New("cannot construct unknown custom string value")
		}
		return val, nil
	}
	switch typed := t.(type) {
	case basetypes.StringType:
		return types.StringUnknown(), nil
	case basetypes.Int64Type:
		return types.Int64Unknown(), nil
	case basetypes.Float64Type:
		return types.Float64Unknown(), nil
	case basetypes.BoolType:
		return types.BoolUnknown(), nil
	case basetypes.ObjectType:
		return types.ObjectUnknown(typed.AttrTypes), nil
	case basetypes.ListType:
		return types.ListUnknown(typed.ElemType), nil
	case basetypes.SetType:
		return types.SetUnknown(typed.ElemType), nil
	case basetypes.MapType:
		return types.MapUnknown(typed.ElemType), nil
	default:
		val, err := t.ValueFromTerraform(ctx, tftypes.NewValue(t.TerraformType(ctx), tftypes.UnknownValue))
		if err != nil {
			return nil, fmt.Errorf("unsupported schema type %T: %w", t, err)
		}
		return val, nil
	}
}
