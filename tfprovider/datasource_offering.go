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
	_ datasource.DataSource                   = (*offeringDataSource)(nil)
	_ datasource.DataSourceWithConfigure      = (*offeringDataSource)(nil)
	_ datasource.DataSourceWithValidateConfig = (*offeringDataSource)(nil)
)

type offeringDataSource struct {
	typeName string
	data     *providerData
}

type offeringDataSourceModel struct {
	Form             types.String `tfsdk:"form"`
	OfferingID       types.String `tfsdk:"offering_id"`
	Revision         types.String `tfsdk:"revision"`
	ID               types.String `tfsdk:"id"`
	PricingModel     types.String `tfsdk:"pricing_model"`
	Currency         types.String `tfsdk:"currency"`
	TaxMode          types.String `tfsdk:"tax_mode"`
	BillingPrecision types.Int64  `tfsdk:"billing_precision"`
	ExitGraceSeconds types.Int64  `tfsdk:"exit_grace_seconds"`
	AcceptedMethods  types.List   `tfsdk:"accepted_methods"`
	TermsURL         types.String `tfsdk:"terms_url"`
	PricesJSON       types.String `tfsdk:"prices_json"`
	OfferingsJSON    types.String `tfsdk:"offerings_json"`
}

func (d *offeringDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = d.typeName
}

func (d *offeringDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Resolves Takoform v1 Settlement Offerings advertised by the Host for a given exact Form URL.",
		Attributes: map[string]schema.Attribute{
			"form": schema.StringAttribute{
				Required:    true,
				Validators:  []validator.String{ExactFormURLValidator{}},
				Description: "Exact Takoform v1 Form HTTPS URL to look up Offerings for.",
			},
			"offering_id": schema.StringAttribute{
				Optional:    true,
				Validators:  []validator.String{IdentifierValidator{}},
				Description: "Optional Offering ID to select when multiple Offerings exist for the Form.",
			},
			"revision": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Validators:  []validator.String{IdentifierValidator{}},
				Description: "Optional Offering revision to look up (requires offering_id). Resolves to the selected Offering's revision.",
			},
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Resolved Offering ID.",
			},
			"pricing_model": schema.StringAttribute{
				Computed:    true,
				Description: "Resolved Offering pricing model (free, metered, or included).",
			},
			"currency": schema.StringAttribute{
				Computed:    true,
				Description: "Resolved Offering billing asset or ISO 4217 currency code (Offering.asset).",
			},
			"tax_mode": schema.StringAttribute{
				Computed:    true,
				Description: "Resolved Offering tax mode (exclusive or inclusive).",
			},
			"billing_precision": schema.Int64Attribute{
				Computed:    true,
				Description: "Decimal billing precision (0..8) for the resolved Offering.",
			},
			"exit_grace_seconds": schema.Int64Attribute{
				Computed:    true,
				Description: "Exit grace period in seconds for the resolved Offering.",
			},
			"accepted_methods": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				Description: "Exact Payment Method URLs accepted by the resolved Offering.",
			},
			"terms_url": schema.StringAttribute{
				Computed:    true,
				Description: "Terms URL for the resolved Offering.",
			},
			"prices_json": schema.StringAttribute{
				Computed:    true,
				Description: "Strict JSON array of the resolved Offering's tariff components.",
			},
			"offerings_json": schema.StringAttribute{
				Computed:    true,
				Description: "Strict JSON array of all active Offerings advertised by the Host for this Form.",
			},
		},
	}
}

func (d *offeringDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *offeringDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var cfg offeringDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.Revision.IsNull() && !cfg.Revision.IsUnknown() && cfg.Revision.ValueString() != "" &&
		(cfg.OfferingID.IsNull() || (!cfg.OfferingID.IsUnknown() && cfg.OfferingID.ValueString() == "")) {
		resp.Diagnostics.AddAttributeError(path.Root("revision"), "Missing offering_id", "revision requires offering_id.")
	}
}

func (d *offeringDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.data == nil || d.data.client == nil {
		resp.Diagnostics.AddError("Takoform v1 provider is unavailable", "Configure a Host endpoint before using this data source.")
		return
	}
	if d.data.discovery.Settlement == nil {
		resp.Diagnostics.AddError("Host does not advertise settlement", "The configured Host does not advertise Settlement Offerings.")
		return
	}

	var cfg offeringDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	formURL := cfg.Form.ValueString()
	offeringID := cfg.OfferingID.ValueString()
	revision := cfg.Revision.ValueString()
	if revision != "" && offeringID == "" {
		resp.Diagnostics.AddAttributeError(path.Root("revision"), "Missing offering_id", "revision requires offering_id.")
		return
	}

	allOfferings, err := d.data.client.ListAllOfferings(ctx, formURL)
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot list Takoform Offerings", err)
		return
	}
	matchingForm := make([]hostv1.Offering, 0, len(allOfferings))
	for _, o := range allOfferings {
		if o.Form == formURL {
			matchingForm = append(matchingForm, o)
		}
	}

	selected, err := d.data.selectOffering(ctx, formURL, billingBinding{id: offeringID, revision: revision})
	if err != nil {
		hostError(&resp.Diagnostics, fmt.Sprintf("Cannot resolve Takoform Offering for %s", formURL), err)
		return
	}

	components := selected.Components
	if components == nil {
		components = []hostv1.TariffComponent{}
	}
	pricesBytes, err := strictjson.Marshal(components)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode Offering prices", err.Error())
		return
	}
	offeringsBytes, err := strictjson.Marshal(matchingForm)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode Offerings catalog", err.Error())
		return
	}
	methods := selected.AcceptedMethods
	if methods == nil {
		methods = []string{}
	}
	methodsList, diags := types.ListValueFrom(ctx, types.StringType, methods)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	state := offeringDataSourceModel{
		Form:             types.StringValue(formURL),
		OfferingID:       cfg.OfferingID,
		Revision:         types.StringValue(selected.Revision),
		ID:               types.StringValue(selected.ID),
		PricingModel:     types.StringValue(selected.Pricing),
		Currency:         types.StringValue(selected.Asset),
		TaxMode:          types.StringValue(selected.TaxMode),
		BillingPrecision: types.Int64Value(selected.BillingPrecision),
		ExitGraceSeconds: types.Int64Value(selected.ExitGraceSeconds),
		AcceptedMethods:  methodsList,
		TermsURL:         types.StringValue(selected.TermsURL),
		PricesJSON:       types.StringValue(string(pricesBytes)),
		OfferingsJSON:    types.StringValue(string(offeringsBytes)),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
