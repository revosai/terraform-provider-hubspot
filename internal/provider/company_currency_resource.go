// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                = &companyCurrencyResource{}
	_ resource.ResourceWithConfigure   = &companyCurrencyResource{}
	_ resource.ResourceWithImportState = &companyCurrencyResource{}
	_ resource.ResourceWithModifyPlan  = &companyCurrencyResource{}
)

// companyCurrencyID is the fixed ID of the singleton.
const companyCurrencyID = "company_currency"

// companyCurrencyResource implements hubspot_company_currency: the portal's
// company currency, a singleton that always exists.
type companyCurrencyResource struct {
	client *client.Client
}

// NewCompanyCurrencyResource returns the hubspot_company_currency resource.
func NewCompanyCurrencyResource() resource.Resource {
	return &companyCurrencyResource{}
}

type companyCurrencyModel struct {
	ID           types.String `tfsdk:"id"`
	CurrencyCode types.String `tfsdk:"currency_code"`
}

func (r *companyCurrencyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_company_currency"
}

func (r *companyCurrencyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages the portal's **company currency** (Multicurrency settings API, " +
			"`/settings/currencies/2026-09`): the currency of deal amount totals and reports, and the currency every " +
			"other currency's exchange rate converts to. Requires the `settings.currencies.read` and " +
			"`settings.currencies.write` scopes.\n\n" +
			"A portal always has a company currency, so this resource is a **singleton**: creating it adopts the " +
			"current setting and changes it if it differs (the plan warns when it would). Use it at most once per " +
			"portal. If automatic exchange rate updates are on and the new currency is one they do not support, " +
			"HubSpot turns them off.\n\n" +
			"**Destroying the resource changes nothing in HubSpot**: there is no way to unset the company currency, " +
			"so it is only removed from the state, with a warning.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Always `company_currency`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"currency_code": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Three-letter code of the company currency, e.g. `EUR` (see the " +
					"`hubspot_currency_codes` data source). Changes are made in place.",
				Validators: []validator.String{currencyCodeValidator()},
			},
		},
	}
}

func (r *companyCurrencyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected resource Configure type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	r.client = c
}

func (r *companyCurrencyResource) get(ctx context.Context) (string, error) {
	var c companyCurrencyWire
	if err := r.client.Get(ctx, currenciesPath+"/company-currency", nil, &c); err != nil {
		return "", err
	}
	return c.ID, nil
}

const companyCurrencyChangeDetail = "Deal amount totals and reports use the company currency, and every other " +
	"currency's exchange rate converts to it; review those rates after the change. If automatic exchange rate " +
	"updates are on and the new currency is not supported by them, HubSpot turns them off."

// ModifyPlan warns when the plan changes the company currency.
func (r *companyCurrencyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		if !req.State.Raw.IsNull() {
			resp.Diagnostics.AddWarning("The company currency stays in HubSpot",
				"Destroying hubspot_company_currency only removes it from the state; HubSpot cannot unset the company currency.")
		}
		return
	}
	var plan companyCurrencyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	want, ok := knownString(plan.CurrencyCode)
	if resp.Diagnostics.HasError() || !ok {
		return
	}
	var have string
	if req.State.Raw.IsNull() {
		if r.client == nil {
			return
		}
		cur, err := r.get(ctx)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot company currency", currencyErrorDetail("read the company currency", err))
			return
		}
		have = cur
	} else {
		var state companyCurrencyModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		have = state.CurrencyCode.ValueString()
	}
	if have != "" && have != want {
		resp.Diagnostics.AddAttributeWarning(path.Root("currency_code"), "Changing the HubSpot company currency",
			fmt.Sprintf("This plan changes the portal's company currency from %s to %s. %s", have, want, companyCurrencyChangeDetail))
	}
}

// apply sets the company currency, then stores HubSpot's view of it.
func (r *companyCurrencyResource) apply(ctx context.Context, planIn tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) {
	var plan companyCurrencyModel
	diags.Append(planIn.Get(ctx, &plan)...)
	if diags.HasError() {
		return
	}
	want := plan.CurrencyCode.ValueString()
	if err := r.client.Put(ctx, currenciesPath+"/company-currency", map[string]string{"currencyCode": want}, nil); err != nil {
		diags.AddError("Unable to set HubSpot company currency", currencyErrorDetail("set the company currency to "+want, err))
		return
	}
	got, err := r.get(ctx)
	if err != nil {
		diags.AddError("Unable to read HubSpot company currency", currencyErrorDetail("read the company currency", err))
		return
	}
	diags.Append(state.Set(ctx, companyCurrencyModel{
		ID: types.StringValue(companyCurrencyID), CurrencyCode: types.StringValue(got),
	})...)
	if got != want {
		diags.AddError("HubSpot did not apply the company currency",
			fmt.Sprintf("The company currency is %s in HubSpot, want %s.", got, want))
	}
}

func (r *companyCurrencyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *companyCurrencyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	code, err := r.get(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot company currency", currencyErrorDetail("read the company currency", err))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, companyCurrencyModel{
		ID: types.StringValue(companyCurrencyID), CurrencyCode: types.StringValue(code),
	})...)
}

func (r *companyCurrencyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics)
}

// Delete only forgets the singleton: HubSpot has no way to unset it.
func (r *companyCurrencyResource) Delete(_ context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.Diagnostics.AddWarning("The company currency stays in HubSpot",
		"hubspot_company_currency was removed from the state only; HubSpot cannot unset the company currency, so it "+
			"is unchanged.")
}

// ImportState accepts any ID; the singleton is always company_currency.
func (r *companyCurrencyResource) ImportState(ctx context.Context, _ resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), companyCurrencyID)...)
}
