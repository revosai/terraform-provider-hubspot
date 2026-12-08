// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for the currency resources and data
// sources. Same env contract and safety guard as real_api_test.go.
// TestAccReal_currencyDataSources is read-only (settings.currencies.read).
// TestAccReal_currencyLifecycle writes (settings.currencies.write) — see its
// comment for exactly what it changes; the portal owner approved it
// (2026-12-08). A missing scope fails the tests (403), it never skips them.
//
// TestAccReal_currencyDataSources also logs the raw Multicurrency API
// answers (currency codes and rates only — portal configuration, no
// personal data) so the unverified API behaviour noted in
// dev-docs/design/resource-model.md can be checked against the real portal.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// realAPIBody GETs a path and returns the status and body.
func realAPIBody(token, path string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, realAPIBase+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := realHTTPClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, string(b), err
}

// TestAccReal_currencyDataSources: hubspot_currency_codes lists USD and EUR;
// hubspot_currencies reports a company currency and a list of currencies.
func TestAccReal_currencyDataSources(t *testing.T) {
	requireRealPortal(t)
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	// Raw answers for the record. GET /company-currency answers an HTML 404
	// on a portal that never set up multicurrency (2026-12-08); the provider
	// then falls back to account-info, so 404 is accepted there.
	for _, p := range []string{
		"/settings/currencies/2026-09/company-currency",
		"/settings/currencies/2026-09/central-fx-rates/information",
		"/settings/currencies/2026-09/central-fx-rates/unsupported-currencies",
		"/settings/currencies/2026-09/exchange-rates/current",
		"/settings/currencies/2026-09/exchange-rates?limit=100",
	} {
		status, body, err := realAPIBody(token, p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		if status != http.StatusOK && (status != http.StatusNotFound || !strings.HasSuffix(p, "/company-currency")) {
			t.Fatalf("GET %s returned %d: %s (needs settings.currencies.read)", p, status, body)
		}
		if len(body) > 2000 {
			body = body[:2000]
		}
		t.Logf("GET %s → %d %s", p, status, strings.Join(strings.Fields(body), " "))
	}
	_, details, err := realAPIBody(token, "/account-info/v3/details")
	if err != nil {
		t.Fatalf("GET /account-info/v3/details: %v", err)
	}
	var account struct {
		CompanyCurrency string `json:"companyCurrency"`
	}
	if err := json.Unmarshal([]byte(details), &account); err != nil || account.CompanyCurrency == "" {
		t.Fatalf("account-info has no companyCurrency (err %v)", err)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: realProviderConfig() + `
data "hubspot_currency_codes" "all" {}
data "hubspot_currencies" "all" {}
`,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckTypeSetElemNestedAttrs("data.hubspot_currency_codes.all", "codes.*", map[string]string{"code": "USD"}),
				resource.TestCheckTypeSetElemNestedAttrs("data.hubspot_currency_codes.all", "codes.*", map[string]string{"code": "EUR"}),
			),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("company_currency"),
					knownvalue.StringExact(account.CompanyCurrency)),
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("central_exchange_rates_enabled"),
					knownvalue.NotNull()),
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("currencies"), knownvalue.NotNull()),
			},
		}},
	})
}

// realCurrencyCandidates are the codes TestAccReal_currencyLifecycle may use,
// in order: the first one the portal does not show yet. Each run hides it
// again on destroy (HubSpot cannot delete currencies), so normally the first
// code is re-used every run and only it ever appears, hidden, in the portal.
var realCurrencyCandidates = []string{"ISK", "NOK", "DKK", "PLN"}

// realCurrencyInfo reads the company currency, the automatic-rates setting,
// the codes it does not cover and the currently visible currencies.
func realCurrencyInfo(t *testing.T, token string) (company string, central bool, unsupported, visible map[string]bool) {
	t.Helper()
	get := func(p string, out any) {
		status, body, err := realAPIBody(token, "/settings/currencies/2026-09"+p)
		if err != nil || status != http.StatusOK {
			t.Fatalf("GET %s: status %d, err %v: %s", p, status, err, body)
		}
		if err := json.Unmarshal([]byte(body), out); err != nil {
			t.Fatalf("decoding GET %s: %v", p, err)
		}
	}
	// GET /company-currency answers an HTML 404 until the portal has set up
	// multicurrency; account-info has the company currency either way.
	var cc struct {
		ID string `json:"id"`
	}
	status, body, err := realAPIBody(token, "/settings/currencies/2026-09/company-currency")
	t.Logf("GET /company-currency → %d %s", status, strings.Join(strings.Fields(body), " "))
	switch {
	case err != nil:
		t.Fatalf("GET /company-currency: %v", err)
	case status == http.StatusOK:
		if err := json.Unmarshal([]byte(body), &cc); err != nil {
			t.Fatalf("decoding GET /company-currency: %v", err)
		}
	case status == http.StatusNotFound:
		_, details, err := realAPIBody(token, "/account-info/v3/details")
		var acct struct {
			CompanyCurrency string `json:"companyCurrency"`
		}
		if err != nil || json.Unmarshal([]byte(details), &acct) != nil || acct.CompanyCurrency == "" {
			t.Fatalf("account-info has no companyCurrency (err %v)", err)
		}
		cc.ID = acct.CompanyCurrency
	default:
		t.Fatalf("GET /company-currency returned %d: %s", status, body)
	}
	var info struct {
		Enabled bool `json:"centralExchangeRatesEnabled"`
	}
	get("/central-fx-rates/information", &info)
	var codes struct {
		Results []struct {
			Code string `json:"currencyCode"`
		} `json:"results"`
	}
	get("/central-fx-rates/unsupported-currencies", &codes)
	unsupported = map[string]bool{}
	for _, c := range codes.Results {
		unsupported[c.Code] = true
	}
	_, raw, _ := realAPIBody(token, "/settings/currencies/2026-09/exchange-rates/current")
	t.Logf("GET /exchange-rates/current → %s", strings.Join(strings.Fields(raw), " "))
	var current struct {
		Results []struct {
			From    string `json:"fromCurrencyCode"`
			Visible bool   `json:"visibleInUI"`
		} `json:"results"`
	}
	get("/exchange-rates/current", &current)
	visible = map[string]bool{}
	for _, r := range current.Results {
		if r.Visible {
			visible[r.From] = true
		}
	}
	return cc.ID, info.Enabled, unsupported, visible
}

// TestAccReal_currencyLifecycle — WRITES TO THE PORTAL'S CURRENCY SETTINGS.
// Needs settings.currencies.read + settings.currencies.write.
//
// It adds ONE currency (the first of realCurrencyCandidates the portal does
// not show; normally ISK) with a manual rate, or with automatic rates when
// the portal has them on and covers the code. Manual path: rate 0.0071 →
// 0.0072 (a second, dated rate) → hidden in place → import → destroy hides
// it. CheckDestroy verifies on the real API that it is hidden. The currency
// cannot be deleted, so it stays in the portal, hidden, with its rate
// history. The company currency is never changed: hubspot_company_currency
// adopts the current value, re-plans empty, imports, and its destroy is
// checked to leave HubSpot untouched.
func TestAccReal_currencyLifecycle(t *testing.T) {
	requireRealPortal(t)
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	company, central, unsupported, visible := realCurrencyInfo(t, token)
	code := ""
	for _, c := range realCurrencyCandidates {
		if c != company && !visible[c] {
			code = c
			break
		}
	}
	if code == "" {
		t.Fatalf("every candidate currency %v is already visible in the portal (company currency %s)", realCurrencyCandidates, company)
	}
	automatic := central && !unsupported[code]
	t.Logf("company currency %s, automatic rates %t; test currency %s (automatic: %t)", company, central, code, automatic)

	cfg := func(body string) string {
		return realProviderConfig() + fmt.Sprintf(`
resource "hubspot_company_currency" "this" {
  currency_code = %q
}

resource "hubspot_currency" "test" {
  currency_code = %q
%s
  depends_on = [hubspot_company_currency.this]
}
`, company, code, body)
	}
	addr := "hubspot_currency.test"
	checkHidden := func(*terraform.State) error {
		got, _, _, vis := realCurrencyInfo(t, token)
		if got != company {
			return fmt.Errorf("company currency is %s after destroy, want it unchanged (%s)", got, company)
		}
		if vis[code] {
			return fmt.Errorf("currency %s is still visible after destroy", code)
		}
		return nil
	}

	steps := []resource.TestStep{}
	if automatic {
		steps = append(steps,
			resource.TestStep{
				Config: cfg("  automatic_rates = true"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("conversion_rate"), knownvalue.NotNull()),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("visible"), knownvalue.Bool(true)),
				},
			},
			resource.TestStep{Config: cfg("  automatic_rates = true"), PlanOnly: true},
		)
	} else {
		var firstRateID string
		steps = append(steps,
			resource.TestStep{
				Config: cfg(`  conversion_rate = "0.0071"`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("conversion_rate"), knownvalue.StringExact("0.0071")),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("visible"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("to_currency_code"), knownvalue.StringExact(company)),
					statecheck.ExpectKnownValue("hubspot_company_currency.this", tfjsonpath.New("currency_code"), knownvalue.StringExact(company)),
				},
				Check: func(s *terraform.State) error {
					firstRateID = s.RootModule().Resources[addr].Primary.Attributes["exchange_rate_id"]
					return nil
				},
			},
			resource.TestStep{Config: cfg(`  conversion_rate = "0.0071"`), PlanOnly: true},
			resource.TestStep{
				Config: cfg(`  conversion_rate = "0.0072"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: func(s *terraform.State) error {
					if id := s.RootModule().Resources[addr].Primary.Attributes["exchange_rate_id"]; id == firstRateID {
						return fmt.Errorf("exchange_rate_id unchanged (%s) after a rate change; expected a new dated rate", id)
					}
					return nil
				},
			},
			resource.TestStep{Config: cfg(`  conversion_rate = "0.0072"`), PlanOnly: true},
			resource.TestStep{
				Config: cfg("  conversion_rate = \"0.0072\"\n  visible = false"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("visible"), knownvalue.Bool(false)),
				},
			},
			// A hidden currency must still read back (it may be missing from
			// /exchange-rates/current).
			resource.TestStep{Config: cfg("  conversion_rate = \"0.0072\"\n  visible = false"), PlanOnly: true},
			resource.TestStep{ResourceName: addr, ImportState: true, ImportStateId: code, ImportStateVerify: true},
		)
	}
	steps = append(steps, resource.TestStep{
		ResourceName:      "hubspot_company_currency.this",
		ImportState:       true,
		ImportStateId:     "company_currency",
		ImportStateVerify: true,
	})

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkHidden,
		Steps:                    steps,
	})
}
