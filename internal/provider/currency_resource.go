// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                   = &currencyResource{}
	_ resource.ResourceWithConfigure      = &currencyResource{}
	_ resource.ResourceWithImportState    = &currencyResource{}
	_ resource.ResourceWithValidateConfig = &currencyResource{}
	_ resource.ResourceWithModifyPlan     = &currencyResource{}
)

const currenciesPath = "/settings/currencies/2026-09"

var (
	currencyCodeRegexp = regexp.MustCompile(`^[A-Z]{3}$`)
	decimalRegexp      = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

// exchangeRateWire is HubSpot's ExchangeRate. conversionRate stays a
// json.Number so HubSpot's spelling survives into state.
type exchangeRateWire struct {
	ID               string      `json:"id"`
	FromCurrencyCode string      `json:"fromCurrencyCode"`
	ToCurrencyCode   string      `json:"toCurrencyCode"`
	ConversionRate   json.Number `json:"conversionRate"`
	EffectiveAt      string      `json:"effectiveAt"`
	VisibleInUI      bool        `json:"visibleInUI"`
}

type companyCurrencyWire struct {
	ID string `json:"id"` // the currency code
}

type currencyResource struct {
	client *client.Client
}

// NewCurrencyResource returns the hubspot_currency resource.
func NewCurrencyResource() resource.Resource {
	return &currencyResource{}
}

type currencyResourceModel struct {
	ID             types.String `tfsdk:"id"`
	CurrencyCode   types.String `tfsdk:"currency_code"`
	ConversionRate types.String `tfsdk:"conversion_rate"`
	AutomaticRates types.Bool   `tfsdk:"automatic_rates"`
	Visible        types.Bool   `tfsdk:"visible"`
	ExchangeRateID types.String `tfsdk:"exchange_rate_id"`
	EffectiveAt    types.String `tfsdk:"effective_at"`
	ToCurrencyCode types.String `tfsdk:"to_currency_code"`
}

func (r *currencyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_currency"
}

// currencyCodeValidator checks the shape of an ISO 4217 code; HubSpot's
// /codes list is the authority on which codes it supports.
func currencyCodeValidator() validator.String {
	return stringvalidator.RegexMatches(currencyCodeRegexp, "must be a three-letter upper-case currency code, e.g. USD")
}

// positiveDecimal validates a conversion rate string.
type positiveDecimal struct{}

func (positiveDecimal) Description(context.Context) string {
	return "must be a positive decimal number"
}
func (v positiveDecimal) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (positiveDecimal) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	if f, err := strconv.ParseFloat(s, 64); !decimalRegexp.MatchString(s) || err != nil || f <= 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid conversion rate",
			fmt.Sprintf("%q is not a positive decimal number such as \"1.08\".", s))
	}
}

func (r *currencyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages an additional currency of the portal and its exchange rate to the company " +
			"currency (Multicurrency settings API, `/settings/currencies/2026-09`). Requires the " +
			"`settings.currencies.read` and `settings.currencies.write` scopes; how many currencies a portal may " +
			"have depends on its subscription.\n\n" +
			"Either set `conversion_rate` to maintain the rate yourself, or `automatic_rates = true` to let HubSpot " +
			"keep it up to date (needs *automatic exchange rate updates* turned on in the portal's currency " +
			"settings). While automatic updates are on, HubSpot rejects manual rates for every currency it " +
			"supports; the provider checks this at plan time.\n\n" +
			"**HubSpot cannot delete a currency.** Destroying this resource **hides** it (as `visible = false` " +
			"does); records keep their amounts in it. Creating the resource again for a hidden currency adds a " +
			"new rate and shows it again. A currency that is already visible in HubSpot must be imported, not " +
			"created. Changing `currency_code` replaces the resource: the old currency is hidden and the new one " +
			"added.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The currency code.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"currency_code": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Three-letter code of the currency, e.g. `USD` (see the `hubspot_currency_codes` data " +
					"source). It must not be the company currency, whose rate is fixed at 1. Changing it **forces a " +
					"new resource**: the old currency is hidden, the new one added.",
				Validators:    []validator.String{currencyCodeValidator()},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"conversion_rate": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "How many units of the company currency one unit of this currency is worth, as a " +
					"decimal string, e.g. `\"0.92\"`. HubSpot rounds to 6 decimals; values are compared numerically " +
					"after that rounding, so `\"0.920\"` and `\"0.92\"` are the same rate. A change adds a new " +
					"rate effective immediately; earlier rates stay in HubSpot's rate history. Exactly one of `conversion_rate` and `automatic_rates = true` must be " +
					"set; with automatic rates this attribute shows HubSpot's current rate.",
				Validators: []validator.String{positiveDecimal{}},
			},
			"automatic_rates": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Let HubSpot maintain the rate (automatic exchange rate updates). The portal " +
					"setting must be on and the currency supported; both are checked at plan time. Changing it only " +
					"decides whether Terraform manages the rate. Defaults to `false`.",
			},
			"visible": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
				MarkdownDescription: "Whether the currency is shown in HubSpot's currency settings and can be picked on " +
					"records. `false` hides it, in place. Defaults to `true`.",
			},
			"exchange_rate_id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "ID of the currency's current exchange rate record.",
			},
			"effective_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "When the current exchange rate took effect (RFC 3339).",
			},
			"to_currency_code": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The company currency the rate converts to.",
			},
		},
	}
}

func (r *currencyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ValidateConfig requires exactly one of conversion_rate and
// automatic_rates = true.
func (r *currencyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg currencyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.AutomaticRates.IsUnknown() {
		return
	}
	auto := cfg.AutomaticRates.ValueBool()
	switch {
	case auto && !cfg.ConversionRate.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("conversion_rate"), "Conflicting currency rate settings",
			"Set either conversion_rate (a manual rate) or automatic_rates = true (HubSpot maintains the rate), not both.")
	case !auto && cfg.ConversionRate.IsNull():
		resp.Diagnostics.AddAttributeError(path.Root("conversion_rate"), "Missing currency rate",
			"Set conversion_rate (a manual rate), or automatic_rates = true to let HubSpot maintain the rate.")
	}
}

// automaticRatesInfo reports whether automatic rate updates are on and which
// currencies they do not cover.
func (r *currencyResource) automaticRatesInfo(ctx context.Context) (bool, map[string]bool, error) {
	var info struct {
		Enabled bool `json:"centralExchangeRatesEnabled"`
	}
	if err := r.client.Get(ctx, currenciesPath+"/central-fx-rates/information", nil, &info); err != nil {
		return false, nil, err
	}
	if !info.Enabled {
		return false, nil, nil
	}
	var list struct {
		Results []struct {
			Code string `json:"currencyCode"`
		} `json:"results"`
	}
	if err := r.client.Get(ctx, currenciesPath+"/central-fx-rates/unsupported-currencies", nil, &list); err != nil {
		return true, nil, err
	}
	unsupported := map[string]bool{}
	for _, c := range list.Results {
		unsupported[c.Code] = true
	}
	return true, unsupported, nil
}

// ModifyPlan checks the automatic-rates rules at plan time, when the currency
// is created or its rate settings change.
func (r *currencyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var plan, cfg currencyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	code, ok := knownString(plan.CurrencyCode)
	if !ok || plan.AutomaticRates.IsUnknown() {
		return
	}
	auto := plan.AutomaticRates.ValueBool()
	manual := !cfg.ConversionRate.IsNull()
	if !auto && !manual {
		return // ValidateConfig reports it.
	}
	if !req.State.Raw.IsNull() {
		var state currencyResourceModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
		changed := state.AutomaticRates.ValueBool() != auto ||
			(manual && !cfg.ConversionRate.IsUnknown() && !ratesEquivalent(cfg.ConversionRate.ValueString(), state.ConversionRate.ValueString()))
		if !changed {
			return
		}
	}
	enabled, unsupported, err := r.automaticRatesInfo(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot automatic exchange rate settings",
			currencyErrorDetail("read the automatic exchange rate settings", err))
		return
	}
	switch {
	case manual && enabled && !unsupported[code]:
		resp.Diagnostics.AddAttributeError(path.Root("conversion_rate"), "Exchange rate is maintained automatically",
			fmt.Sprintf("Automatic exchange rate updates are on in this portal and cover %s, so HubSpot rejects a "+
				"manual rate for it. Remove conversion_rate and set automatic_rates = true, or turn automatic "+
				"updates off in HubSpot's currency settings.", code))
	case auto && !enabled:
		resp.Diagnostics.AddAttributeError(path.Root("automatic_rates"), "Automatic exchange rates unavailable",
			"automatic_rates = true needs automatic exchange rate updates, which are turned off in this portal. Turn "+
				"them on in HubSpot's currency settings, or set a manual conversion_rate.")
	case auto && unsupported[code]:
		resp.Diagnostics.AddAttributeError(path.Root("automatic_rates"), "Currency not covered by automatic rates",
			fmt.Sprintf("%s is not supported by HubSpot's automatic exchange rate updates; set a manual "+
				"conversion_rate instead.", code))
	}
}

func currencyErrorDetail(action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.StatusCode == http.StatusForbidden:
			msg += "\n\nA 403 from the Multicurrency API usually means the token is missing a scope: " +
				"settings.currencies.read to read currencies, settings.currencies.write to change them."
		case apiErr.PolicyName == "DAILY":
			msg += "\n\nHubSpot allows at most 1,000 exchange rate creations per day (single and batch). The " +
				"daily limit is reached; try again tomorrow."
		}
	}
	return msg
}

// rateMicros rounds a decimal string to HubSpot's 6-decimal precision.
func rateMicros(s string) (int64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return int64(math.Round(f * 1e6)), true
}

// ratesEquivalent compares two rates the way HubSpot stores them.
func ratesEquivalent(a, b string) bool {
	x, okA := rateMicros(a)
	y, okB := rateMicros(b)
	return okA && okB && x == y
}

// readCompanyCurrency returns the company currency. On a portal that never
// set up multicurrency, GET /company-currency answers an HTML 404 (real
// portal, 2026-12-08) while account-info still reports the company
// currency, so a 404 falls back to account-info.
func readCompanyCurrency(ctx context.Context, c *client.Client) (string, error) {
	var cc companyCurrencyWire
	err := c.Get(ctx, currenciesPath+"/company-currency", nil, &cc)
	if err == nil {
		return cc.ID, nil
	}
	if !client.IsNotFound(err) {
		return "", err
	}
	var info struct {
		CompanyCurrency string `json:"companyCurrency"`
	}
	if err := c.Get(ctx, "/account-info/v3/details", nil, &info); err != nil {
		return "", err
	}
	if info.CompanyCurrency == "" {
		return "", errors.New("HubSpot reports no company currency (company-currency answered 404 and account-info has none)")
	}
	return info.CompanyCurrency, nil
}

// currentRates returns the current rate of every currency except the company
// currency's self-rate.
func currentRates(ctx context.Context, c *client.Client) ([]exchangeRateWire, error) {
	var out struct {
		Results []exchangeRateWire `json:"results"`
	}
	if err := c.Get(ctx, currenciesPath+"/exchange-rates/current", nil, &out); err != nil {
		return nil, err
	}
	rates := make([]exchangeRateWire, 0, len(out.Results))
	for _, x := range out.Results {
		if x.FromCurrencyCode != x.ToCurrencyCode {
			rates = append(rates, x)
		}
	}
	return rates, nil
}

// readCurrency finds a currency's current rate. Hidden currencies may be
// missing from /current (unverified), so it falls back to the last known rate
// by ID. (nil, nil) means the currency is gone.
func (r *currencyResource) readCurrency(ctx context.Context, code, rateID string) (*exchangeRateWire, error) {
	rates, err := currentRates(ctx, r.client)
	if err != nil {
		return nil, err
	}
	for i := range rates {
		if rates[i].FromCurrencyCode == code {
			return &rates[i], nil
		}
	}
	if rateID == "" {
		return nil, nil
	}
	var x exchangeRateWire
	if err := r.client.Get(ctx, currenciesPath+"/exchange-rates/"+rateID, nil, &x); err != nil {
		if client.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if x.FromCurrencyCode != code {
		return nil, nil
	}
	return &x, nil
}

func (r *currencyResource) setVisibility(ctx context.Context, x *exchangeRateWire, visible bool) error {
	return r.client.Post(ctx, currenciesPath+"/exchange-rates/update-visibility", map[string]any{
		"fromCurrencyCode": x.FromCurrencyCode,
		"toCurrencyCode":   x.ToCurrencyCode,
		"visibleInUI":      visible,
	}, nil)
}

// fromAPI fills the model from HubSpot, keeping the prior rate spelling when
// HubSpot's value is equivalent.
func (m *currencyResourceModel) fromAPI(x *exchangeRateWire) {
	m.ID = types.StringValue(x.FromCurrencyCode)
	m.CurrencyCode = types.StringValue(x.FromCurrencyCode)
	rate := x.ConversionRate.String()
	if m.ConversionRate.IsNull() || m.ConversionRate.IsUnknown() || !ratesEquivalent(m.ConversionRate.ValueString(), rate) {
		m.ConversionRate = types.StringValue(rate)
	}
	if m.AutomaticRates.IsNull() || m.AutomaticRates.IsUnknown() {
		m.AutomaticRates = types.BoolValue(false)
	}
	m.Visible = types.BoolValue(x.VisibleInUI)
	m.ExchangeRateID = types.StringValue(x.ID)
	m.EffectiveAt = types.StringValue(x.EffectiveAt)
	m.ToCurrencyCode = types.StringValue(x.ToCurrencyCode)
}

// mismatch describes what HubSpot did not apply, or "".
func (m currencyResourceModel) mismatch(x *exchangeRateWire) string {
	if !m.AutomaticRates.ValueBool() && !ratesEquivalent(m.ConversionRate.ValueString(), x.ConversionRate.String()) {
		return fmt.Sprintf("conversion_rate is %s in HubSpot, want %s", x.ConversionRate, m.ConversionRate.ValueString())
	}
	if m.Visible.ValueBool() != x.VisibleInUI {
		return fmt.Sprintf("visible is %t in HubSpot, want %t", x.VisibleInUI, m.Visible.ValueBool())
	}
	return ""
}

func (r *currencyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan currencyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	code := plan.CurrencyCode.ValueString()

	company, err := readCompanyCurrency(ctx, r.client)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot company currency", currencyErrorDetail("read the company currency", err))
		return
	}
	if company == code {
		resp.Diagnostics.AddAttributeError(path.Root("currency_code"), "Currency is the company currency",
			fmt.Sprintf("%s is the portal's company currency; its rate is fixed at 1 and cannot be managed as a "+
				"hubspot_currency. Use hubspot_company_currency to change the company currency.", code))
		return
	}
	existing, err := r.readCurrency(ctx, code, "")
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currencies", currencyErrorDetail("read the current exchange rates", err))
		return
	}
	if existing != nil && existing.VisibleInUI {
		resp.Diagnostics.AddAttributeError(path.Root("currency_code"), "HubSpot currency already exists",
			fmt.Sprintf("%s is already a currency of this portal (rate %s). Import it instead of creating it: "+
				"terraform import hubspot_currency.<name> %s (or tofu import).", code, existing.ConversionRate, code))
		return
	}

	var created exchangeRateWire
	if plan.AutomaticRates.ValueBool() {
		err = r.client.Post(ctx, currenciesPath+"/central-fx-rates/add-currency", map[string]any{"currencyCode": code}, &created)
	} else {
		err = r.client.Post(ctx, currenciesPath+"/exchange-rates", map[string]any{
			"fromCurrencyCode": code,
			"conversionRate":   json.Number(plan.ConversionRate.ValueString()),
		}, &created)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to add HubSpot currency", currencyErrorDetail("add currency "+code, err))
		return
	}
	if created.VisibleInUI != plan.Visible.ValueBool() {
		// Re-adding a currency a destroy hid, or adding a hidden one.
		if err := r.setVisibility(ctx, &created, plan.Visible.ValueBool()); err != nil {
			state := plan
			state.fromAPI(&created)
			resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
			resp.Diagnostics.AddError("Unable to change HubSpot currency visibility",
				currencyErrorDetail("change the visibility of "+code, err))
			return
		}
	}
	got, err := r.readCurrency(ctx, code, created.ID)
	if err == nil && got == nil {
		err = fmt.Errorf("currency %s is missing right after it was added", code)
	}
	if err != nil {
		state := plan
		state.fromAPI(&created)
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
		resp.Diagnostics.AddError("Unable to read HubSpot currency", currencyErrorDetail("read currency "+code, err))
		return
	}
	state := plan
	state.fromAPI(got)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
	if msg := plan.mismatch(got); msg != "" {
		resp.Diagnostics.AddError("HubSpot did not apply the currency settings", msg)
	}
}

func (r *currencyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state currencyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	code := state.CurrencyCode.ValueString()
	x, err := r.readCurrency(ctx, code, state.ExchangeRateID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currency", currencyErrorDetail("read currency "+code, err))
		return
	}
	if x == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.fromAPI(x)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *currencyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state currencyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	code := plan.CurrencyCode.ValueString()
	cur, err := r.readCurrency(ctx, code, state.ExchangeRateID.ValueString())
	if err == nil && cur == nil {
		err = fmt.Errorf("currency %s no longer exists", code)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currency", currencyErrorDetail("read currency "+code, err))
		return
	}
	if !plan.AutomaticRates.ValueBool() && !ratesEquivalent(plan.ConversionRate.ValueString(), cur.ConversionRate.String()) {
		// A new rate effective now (HubSpot keeps dated rates): the
		// old rate stays in the history for the period it covered.
		var added exchangeRateWire
		if err := r.client.Post(ctx, currenciesPath+"/exchange-rates", map[string]any{
			"fromCurrencyCode": code,
			"conversionRate":   json.Number(plan.ConversionRate.ValueString()),
		}, &added); err != nil {
			resp.Diagnostics.AddError("Unable to update HubSpot exchange rate",
				currencyErrorDetail("add a new exchange rate for "+code, err))
			return
		}
		cur = &added
	}
	if cur.VisibleInUI != plan.Visible.ValueBool() {
		if err := r.setVisibility(ctx, cur, plan.Visible.ValueBool()); err != nil {
			r.storeAfterError(ctx, plan, cur.ID, resp)
			resp.Diagnostics.AddError("Unable to change HubSpot currency visibility",
				currencyErrorDetail("change the visibility of "+code, err))
			return
		}
	}
	got, err := r.readCurrency(ctx, code, cur.ID)
	if err == nil && got == nil {
		err = fmt.Errorf("currency %s is missing after the update", code)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot currency", currencyErrorDetail("read currency "+code, err))
		return
	}
	newState := plan
	newState.fromAPI(got)
	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
	if msg := plan.mismatch(got); msg != "" {
		resp.Diagnostics.AddError("HubSpot did not apply the currency settings", msg)
	}
}

// storeAfterError persists HubSpot's view after a partially applied update
// (decision #9), best effort.
func (r *currencyResource) storeAfterError(ctx context.Context, plan currencyResourceModel, rateID string, resp *resource.UpdateResponse) {
	got, err := r.readCurrency(ctx, plan.CurrencyCode.ValueString(), rateID)
	if err != nil || got == nil {
		return
	}
	s := plan
	s.fromAPI(got)
	resp.Diagnostics.Append(resp.State.Set(ctx, s)...)
}

// Delete hides the currency: the API has no delete.
func (r *currencyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state currencyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	code := state.CurrencyCode.ValueString()
	rateID := state.ExchangeRateID.ValueString()
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		x, err := r.readCurrency(ctx, code, rateID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot currency", currencyErrorDetail("read currency "+code, err))
			return
		}
		if x == nil || !x.VisibleInUI {
			return
		}
		if attempt == 0 {
			if err := r.setVisibility(ctx, x, false); err != nil {
				resp.Diagnostics.AddError("Unable to hide HubSpot currency", currencyErrorDetail("hide currency "+code, err))
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot currency was hidden", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot currency still visible",
		fmt.Sprintf("HubSpot accepted hiding currency %s but still shows it. Check the currency settings in HubSpot; "+
			"if it is hidden there, run the destroy again.", code))
}

func (r *currencyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !currencyCodeRegexp.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a three-letter upper-case currency code such as USD, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("currency_code"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("automatic_rates"), false)...)
}
