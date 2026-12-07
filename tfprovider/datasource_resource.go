package tfprovider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/internal/strictjson"
)

var (
	_ datasource.DataSource                   = (*resourceDataSource)(nil)
	_ datasource.DataSourceWithConfigure      = (*resourceDataSource)(nil)
	_ datasource.DataSourceWithValidateConfig = (*resourceDataSource)(nil)
)

type resourceDataSource struct {
	typeName string
	data     *providerData
}

type resourceDataSourceModel struct {
	ID                  types.String `tfsdk:"id"`
	Form                types.String `tfsdk:"form"`
	Name                types.String `tfsdk:"name"`
	ClientReference     types.String `tfsdk:"client_reference"`
	Phase               types.String `tfsdk:"phase"`
	Generation          types.Int64  `tfsdk:"generation"`
	ConfirmedGeneration types.Int64  `tfsdk:"confirmed_generation"`
	SpecJSON            types.String `tfsdk:"spec_json"`
	ObservedJSON        types.String `tfsdk:"observed_json"`
	OutputJSON          types.String `tfsdk:"output_json"`
	LastOperation       types.String `tfsdk:"last_operation"`
	LastErrorCode       types.String `tfsdk:"last_error_code"`
	LastErrorMessage    types.String `tfsdk:"last_error_message"`
}

func (d *resourceDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = d.typeName
}

func (d *resourceDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads an existing Takoform v1 Resource by exact UID (id) or by exact Form URL plus name (form and name).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Validators:  []validator.String{IdentifierValidator{}},
				Description: "Exact Host-issued Resource UID. Mutually exclusive with form and name.",
			},
			"form": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Validators:  []validator.String{ExactFormURLValidator{}},
				Description: "Exact Takoform v1 Form HTTPS URL. Must be set together with name and is mutually exclusive with id.",
			},
			"name": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Validators:  []validator.String{IdentifierValidator{}},
				Description: "Portable Takoform Resource name. Must be set together with form and is mutually exclusive with id.",
			},
			"client_reference": schema.StringAttribute{
				Computed:    true,
				Description: "Caller-supplied correlation identifier recorded on the Resource, or null.",
			},
			"phase": schema.StringAttribute{
				Computed:    true,
				Description: "Current Host lifecycle phase of the Resource.",
			},
			"generation": schema.Int64Attribute{
				Computed:    true,
				Description: "Current desired-state generation counter on the Host.",
			},
			"confirmed_generation": schema.Int64Attribute{
				Computed:    true,
				Description: "Latest Host-confirmed desired-state generation, or null if not yet confirmed.",
			},
			"spec_json": schema.StringAttribute{
				Computed:    true,
				Description: "Strict JSON encoding of the Resource's desired spec object.",
			},
			"observed_json": schema.StringAttribute{
				Computed:    true,
				Description: "Strict JSON encoding of the Resource's observed state object.",
			},
			"output_json": schema.StringAttribute{
				Computed:    true,
				Description: "Strict JSON encoding of the Resource's output object.",
			},
			"last_operation": schema.StringAttribute{
				Computed:    true,
				Description: "Identifier of the most recent Host Operation executed for this Resource.",
			},
			"last_error_code": schema.StringAttribute{
				Computed:    true,
				Description: "Machine-readable error code from lastError, or null when no error is recorded.",
			},
			"last_error_message": schema.StringAttribute{
				Computed:    true,
				Description: "Human-readable error message from lastError, or null when no error is recorded.",
			},
		},
	}
}

func (d *resourceDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok || data == nil || data.client == nil {
		resp.Diagnostics.AddError("Invalid Takoform v1 provider data", "The data source requires a configured Takoform v1 provider.")
		return
	}
	d.data = data
}

func (d *resourceDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var cfg resourceDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	idKnownSet := !cfg.ID.IsNull() && !cfg.ID.IsUnknown()
	formKnownSet := !cfg.Form.IsNull() && !cfg.Form.IsUnknown()
	nameKnownSet := !cfg.Name.IsNull() && !cfg.Name.IsUnknown()

	// Catch clear conflicts even when another attribute is unknown.
	if idKnownSet && (formKnownSet || nameKnownSet) {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Conflicting resource lookup attributes", "Specify either id alone, or form and name together — not both.")
		return
	}
	if cfg.ID.IsUnknown() || cfg.Form.IsUnknown() || cfg.Name.IsUnknown() {
		return
	}
	if !idKnownSet && !formKnownSet && !nameKnownSet {
		resp.Diagnostics.AddError("Missing resource lookup attributes", "Specify either id, or both form and name.")
		return
	}
	if formKnownSet != nameKnownSet {
		resp.Diagnostics.AddError("Incomplete form+name resource lookup", "Both form and name must be specified together when looking up a Resource without id.")
	}
}

func (d *resourceDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.data == nil || d.data.client == nil {
		resp.Diagnostics.AddError("Takoform v1 provider is unavailable", "Configure a Host endpoint before using this data source.")
		return
	}
	var cfg resourceDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	hasID := !cfg.ID.IsNull() && cfg.ID.ValueString() != ""
	hasForm := !cfg.Form.IsNull() && cfg.Form.ValueString() != ""
	hasName := !cfg.Name.IsNull() && cfg.Name.ValueString() != ""

	if hasID && (hasForm || hasName) {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Conflicting resource lookup attributes", "Specify either id alone, or form and name together — not both.")
		return
	}
	if !hasID && !(hasForm && hasName) {
		resp.Diagnostics.AddError("Missing resource lookup attributes", "Specify either id, or both form and name.")
		return
	}

	var (
		record hostv1.Resource
		err    error
	)
	if hasID {
		record, err = d.data.client.GetResource(ctx, cfg.ID.ValueString(), false)
		if err != nil {
			hostError(&resp.Diagnostics, fmt.Sprintf("Cannot read Takoform Resource %q", cfg.ID.ValueString()), err)
			return
		}
	} else {
		formURL := cfg.Form.ValueString()
		name := cfg.Name.ValueString()
		resources, listErr := d.data.client.ListAllResources(ctx, hostv1.ResourceFilters{
			Form: formURL,
			Name: name,
		})
		if listErr != nil {
			hostError(&resp.Diagnostics, fmt.Sprintf("Cannot look up Takoform Resource %q (%s)", name, formURL), listErr)
			return
		}
		var matches []hostv1.Resource
		for _, item := range resources {
			if item.Form == formURL && item.Name == name {
				matches = append(matches, item)
			}
		}
		if len(matches) == 0 {
			resp.Diagnostics.AddError("Takoform Resource not found", fmt.Sprintf("No Resource named %q was found for %s.", name, formURL))
			return
		}
		if len(matches) > 1 {
			resp.Diagnostics.AddError("Ambiguous Takoform Resource lookup", fmt.Sprintf("Multiple Resources named %q matched %s; look up by exact id instead.", name, formURL))
			return
		}
		record = matches[0]
	}

	specMap := record.Spec
	if specMap == nil {
		specMap = map[string]any{}
	}
	specBytes, err := strictjson.Marshal(specMap)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Host Resource spec", err.Error())
		return
	}
	observedMap := record.Observed
	if observedMap == nil {
		observedMap = map[string]any{}
	}
	observedBytes, err := strictjson.Marshal(observedMap)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Host observed state", err.Error())
		return
	}
	outputMap := record.Output
	if outputMap == nil {
		outputMap = map[string]any{}
	}
	outputBytes, err := strictjson.Marshal(outputMap)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Host Resource output", err.Error())
		return
	}

	clientRef := types.StringNull()
	if record.ClientReference != nil {
		clientRef = types.StringValue(*record.ClientReference)
	}
	confirmedGen := types.Int64Null()
	if record.Confirmed != nil {
		confirmedGen = types.Int64Value(record.Confirmed.Generation)
	}
	errCode, errMsg := types.StringNull(), types.StringNull()
	if record.LastError != nil {
		errCode = types.StringValue(record.LastError.Code)
		errMsg = types.StringValue(record.LastError.Message)
	}

	state := resourceDataSourceModel{
		ID:                  types.StringValue(record.UID),
		Form:                types.StringValue(record.Form),
		Name:                types.StringValue(record.Name),
		ClientReference:     clientRef,
		Phase:               types.StringValue(record.Phase),
		Generation:          types.Int64Value(record.Generation),
		ConfirmedGeneration: confirmedGen,
		SpecJSON:            types.StringValue(string(specBytes)),
		ObservedJSON:        types.StringValue(string(observedBytes)),
		OutputJSON:          types.StringValue(string(outputBytes)),
		LastOperation:       types.StringValue(record.LastOperation),
		LastErrorCode:       errCode,
		LastErrorMessage:    errMsg,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
