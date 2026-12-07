package tfprovider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = (*hostDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*hostDataSource)(nil)
)

type hostDataSource struct {
	typeName string
	data     *providerData
}

type hostFormModel struct {
	Form          types.String `tfsdk:"form"`
	Update        types.Bool   `tfsdk:"update"`
	PrivateInputs types.Bool   `tfsdk:"private_inputs"`
	Interfaces    types.List   `tfsdk:"interfaces"`
}

type hostDataSourceModel struct {
	API               types.String    `tfsdk:"api"`
	BaseURL           types.String    `tfsdk:"base_url"`
	Name              types.String    `tfsdk:"name"`
	Documentation     types.String    `tfsdk:"documentation"`
	PublicForms       types.Bool      `tfsdk:"public_forms"`
	Login             types.Bool      `tfsdk:"login"`
	PrivateInputs     types.Bool      `tfsdk:"private_inputs"`
	SettlementEnabled types.Bool      `tfsdk:"settlement_enabled"`
	TermsURL          types.String    `tfsdk:"terms_url"`
	Forms             []hostFormModel `tfsdk:"forms"`
}

func (d *hostDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = d.typeName
}

func (d *hostDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads Takoform v1 Host discovery metadata and the catalog of Forms supported by the configured Host.",
		Attributes: map[string]schema.Attribute{
			"api": schema.StringAttribute{
				Computed:    true,
				Description: "Takoform protocol API identifier advertised by the Host (takoform.com/v1).",
			},
			"base_url": schema.StringAttribute{
				Computed:    true,
				Description: "Exact Host API base URL discovered at /.well-known/takoform.",
			},
			"name": schema.StringAttribute{
				Computed:    true,
				Description: "Optional human-readable Host name advertised in discovery, or null if omitted.",
			},
			"documentation": schema.StringAttribute{
				Computed:    true,
				Description: "Optional Host documentation URL advertised in discovery, or null if omitted.",
			},
			"public_forms": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the Host allows unauthenticated reads of the Form catalog.",
			},
			"login": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the Host advertises Direct Login support.",
			},
			"private_inputs": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the Host supports apply-time privateInputs.",
			},
			"settlement_enabled": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the Host advertises Settlement support.",
			},
			"terms_url": schema.StringAttribute{
				Computed:    true,
				Description: "Settlement terms URL advertised by the Host, or null if Settlement is not enabled.",
			},
			"forms": schema.ListNestedAttribute{
				Computed:    true,
				Description: "Catalog of Takoform v1 Forms supported by this Host.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"form": schema.StringAttribute{
							Computed:    true,
							Description: "Exact Takoform v1 Form HTTPS URL.",
						},
						"update": schema.BoolAttribute{
							Computed:    true,
							Description: "Whether this Form supports in-place PUT updates on this Host.",
						},
						"private_inputs": schema.BoolAttribute{
							Computed:    true,
							Description: "Whether this Form accepts apply-time privateInputs on this Host.",
						},
						"interfaces": schema.ListAttribute{
							Computed:    true,
							ElementType: types.StringType,
							Description: "Sorted list of exact Interface URLs implemented by this Form.",
						},
					},
				},
			},
		},
	}
}

func (d *hostDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *hostDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.data == nil || d.data.client == nil {
		resp.Diagnostics.AddError("Takoform v1 provider is unavailable", "Configure a Host endpoint before using this data source.")
		return
	}
	forms, err := d.data.client.ListAllForms(ctx)
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot list Takoform Host Forms", err)
		return
	}
	disc := d.data.discovery

	nameVal := types.StringNull()
	if disc.Name != "" {
		nameVal = types.StringValue(disc.Name)
	}
	docsVal := types.StringNull()
	if disc.Documentation != "" {
		docsVal = types.StringValue(disc.Documentation)
	}
	termsVal := types.StringNull()
	if disc.Settlement != nil && disc.Settlement.TermsURL != "" {
		termsVal = types.StringValue(disc.Settlement.TermsURL)
	}

	formModels := make([]hostFormModel, 0, len(forms))
	for _, f := range forms {
		ifaces := f.Interfaces
		if ifaces == nil {
			ifaces = []string{}
		}
		ifaceList, diags := types.ListValueFrom(ctx, types.StringType, ifaces)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		formModels = append(formModels, hostFormModel{
			Form:          types.StringValue(f.Form),
			Update:        types.BoolValue(f.Update),
			PrivateInputs: types.BoolValue(f.PrivateInputs),
			Interfaces:    ifaceList,
		})
	}

	state := hostDataSourceModel{
		API:               types.StringValue(disc.API),
		BaseURL:           types.StringValue(disc.BaseURL),
		Name:              nameVal,
		Documentation:     docsVal,
		PublicForms:       types.BoolValue(disc.PublicForms),
		Login:             types.BoolValue(disc.Login),
		PrivateInputs:     types.BoolValue(disc.PrivateInputs),
		SettlementEnabled: types.BoolValue(disc.Settlement != nil),
		TermsURL:          termsVal,
		Forms:             formModels,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
