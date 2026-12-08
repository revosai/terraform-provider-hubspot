// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ datasource.DataSource              = &currenciesDataSource{}
	_ datasource.DataSourceWithConfigure = &currenciesDataSource{}
	_ datasource.DataSource              = &currencyCodesDataSource{}
	_ datasource.DataSourceWithConfigure = &currencyCodesDataSource{}
)

func configureDataSourceClient(req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) *client.Client {
	if req.ProviderData == nil {
		return nil
	}
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected data source Configure type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a bug in the provider.", req.ProviderData))
	}
	return c
}

// --- hubspot_currencies -------------------------------------------------------

type currenciesDataSource struct {
	client *client.Client
}

// NewCurrenciesDataSource returns the hubspot_currencies data source.
func NewCurrenciesDataSource() datasource.DataSource {
	return &currenciesDataSource{}
}

var currencyObjectType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"currency_code":    types.StringType,
	"to_currency_code": types.StringType,
	"conversion_rate":  types.StringType,
	"exchange_rate_id": types.StringType,
	"effective_at":     types.StringType,
	"visible":          types.BoolType,
}}

type currenciesModel struct {
	CompanyCurrency             types.String `tfsdk:"company_currency"`
	CentralExchangeRatesEnabled types.Bool   `tfsdk:"central_exchange_rates_enabled"`
	Currencies                  types.List   `tfsdk:"currencies"`
}

func (d *currenciesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_currencies"
}

func (d *currenciesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads the portal's currency settings: the company currency, whether automatic exchange " +
			"rate updates are on, and the current exchange rate of every other currency (Multicurrency settings " +
			"API, `/settings/currencies/2026-09`). Requires the `settings.currencies.read` scope.",
		Attributes: map[string]schema.Attribute{
			"company_currency": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Code of the company currency, e.g. `EUR`.",
			},
			"central_exchange_rates_enabled": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether automatic exchange rate updates are turned on.",
			},
			"currencies": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "Every currency other than the company currency, sorted by code, with its current " +
					"rate. Hidden currencies are included when HubSpot lists them, with `visible = false`.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"currency_code":    schema.StringAttribute{Computed: true, MarkdownDescription: "Currency code."},
					"to_currency_code": schema.StringAttribute{Computed: true, MarkdownDescription: "The company currency the rate converts to."},
					"conversion_rate": schema.StringAttribute{Computed: true, MarkdownDescription: "Units of the " +
						"company currency one unit of this currency is worth, as HubSpot returns it."},
					"exchange_rate_id": schema.StringAttribute{Computed: true, MarkdownDescription: "ID of the current exchange rate record."},
					"effective_at":     schema.StringAttribute{Computed: true, MarkdownDescription: "When the rate took effect (RFC 3339)."},
					"visible":          schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the currency is shown in HubSpot."},
				}},
			},
		},
	}
}

func (d *currenciesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSourceClient(req, resp)
}

func (d *currenciesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	var company companyCurrencyWire
	if err := d.client.Get(ctx, currenciesPath+"/company-currency", nil, &company); err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot company currency", currencyErrorDetail("read the company currency", err))
		return
	}
	var info struct {
		Enabled bool `json:"centralExchangeRatesEnabled"`
	}
	if err := d.client.Get(ctx, currenciesPath+"/central-fx-rates/information", nil, &info); err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot automatic exchange rate settings",
			currencyErrorDetail("read the automatic exchange rate settings", err))
		return
	}
	rates, err := currentRates(ctx, d.client)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currencies", currencyErrorDetail("read the current exchange rates", err))
		return
	}
	sort.Slice(rates, func(i, j int) bool { return rates[i].FromCurrencyCode < rates[j].FromCurrencyCode })
	items := make([]attr.Value, 0, len(rates))
	for _, x := range rates {
		obj, diags := types.ObjectValue(currencyObjectType.AttrTypes, map[string]attr.Value{
			"currency_code":    types.StringValue(x.FromCurrencyCode),
			"to_currency_code": types.StringValue(x.ToCurrencyCode),
			"conversion_rate":  types.StringValue(x.ConversionRate.String()),
			"exchange_rate_id": types.StringValue(x.ID),
			"effective_at":     types.StringValue(x.EffectiveAt),
			"visible":          types.BoolValue(x.VisibleInUI),
		})
		resp.Diagnostics.Append(diags...)
		items = append(items, obj)
	}
	list, diags := types.ListValue(currencyObjectType, items)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, currenciesModel{
		CompanyCurrency:             types.StringValue(company.ID),
		CentralExchangeRatesEnabled: types.BoolValue(info.Enabled),
		Currencies:                  list,
	})...)
}

// --- hubspot_currency_codes -------------------------------------------------

type currencyCodesDataSource struct {
	client *client.Client
}

// NewCurrencyCodesDataSource returns the hubspot_currency_codes data source.
func NewCurrencyCodesDataSource() datasource.DataSource {
	return &currencyCodesDataSource{}
}

var currencyCodeObjectType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"code": types.StringType,
	"name": types.StringType,
}}

type currencyCodesModel struct {
	Codes types.List `tfsdk:"codes"`
}

func (d *currencyCodesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_currency_codes"
}

func (d *currencyCodesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Lists every currency HubSpot supports, usable as `hubspot_currency.currency_code` or " +
			"`hubspot_company_currency.currency_code` (`GET /settings/currencies/2026-09/codes`). Requires the " +
			"`settings.currencies.read` scope.",
		Attributes: map[string]schema.Attribute{
			"codes": schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: "Supported currencies, sorted by code.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"code": schema.StringAttribute{Computed: true, MarkdownDescription: "Three-letter currency code."},
					"name": schema.StringAttribute{Computed: true, MarkdownDescription: "Currency name."},
				}},
			},
		},
	}
}

func (d *currencyCodesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSourceClient(req, resp)
}

func (d *currencyCodesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	var out struct {
		Results []struct {
			Code string `json:"currencyCode"`
			Name string `json:"currencyName"`
		} `json:"results"`
	}
	if err := d.client.Get(ctx, currenciesPath+"/codes", nil, &out); err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currency codes", currencyErrorDetail("read the currency codes", err))
		return
	}
	sort.Slice(out.Results, func(i, j int) bool { return out.Results[i].Code < out.Results[j].Code })
	items := make([]attr.Value, 0, len(out.Results))
	for _, c := range out.Results {
		obj, diags := types.ObjectValue(currencyCodeObjectType.AttrTypes, map[string]attr.Value{
			"code": types.StringValue(c.Code),
			"name": types.StringValue(c.Name),
		})
		resp.Diagnostics.Append(diags...)
		items = append(items, obj)
	}
	list, diags := types.ListValue(currencyCodeObjectType, items)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, currencyCodesModel{Codes: list})...)
}
