// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func currencyConfig(baseURL, code, body string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_currency" "test" {
  currency_code = %q
%s
}
`, code, body)
}

// expectCurrency asserts the fake's view of a currency.
func expectCurrency(f *fakeHubSpot, code string, rate float64, visible bool, history int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		c := f.currencyOf(code)
		if c == nil {
			return fmt.Errorf("currency %s does not exist in the fake", code)
		}
		if c.Rate != rate || c.Visible != visible || (history > 0 && c.History != history) {
			return fmt.Errorf("currency %s = %+v, want rate %v visible %v history %d", code, *c, rate, visible, history)
		}
		return nil
	}
}

// checkCurrenciesHidden: destroy hides currencies (there is no delete API).
func checkCurrenciesHidden(f *fakeHubSpot) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for addr, rs := range s.RootModule().Resources {
			if rs.Type != "hubspot_currency" || strings.HasPrefix(addr, "data.") {
				continue
			}
			c := f.currencyOf(rs.Primary.Attributes["currency_code"])
			if c == nil {
				return fmt.Errorf("currency %s vanished from the fake (it can only be hidden)", rs.Primary.ID)
			}
			if c.Visible {
				return fmt.Errorf("currency %s is still visible after destroy", rs.Primary.ID)
			}
		}
		return nil
	}
}

// expectRateWrites asserts how many rates were created (POST
// /exchange-rates) and patched so far: rate changes must add a dated rate,
// never edit an existing one.
func expectRateWrites(f *fakeHubSpot, posts, patches int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		p := countCurrencyRequests(f, http.MethodPost, "/currencies/2026-09/exchange-rates")
		q := countCurrencyRequests(f, http.MethodPatch, "")
		if p != posts || q != patches {
			return fmt.Errorf("rate writes: %d POST / %d PATCH, want %d / %d", p, q, posts, patches)
		}
		return nil
	}
}

func countCurrencyRequests(f *fakeHubSpot, method, suffix string) int {
	n := 0
	for _, r := range f.currencyRequests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

// TestAccCurrency_lifecycle: add USD → empty re-plan → a rate change adds a
// new rate (history is kept, nothing is edited) → an equivalent spelling
// writes nothing → hide in place → import → destroy hides it.
func TestAccCurrency_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	addr := "hubspot_currency.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkCurrenciesHidden(f),
		Steps: []resource.TestStep{
			{
				Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
				Check:  expectCurrency(f, "USD", 0.92, true, 1),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact("USD")),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("conversion_rate"), knownvalue.StringExact("0.92")),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("visible"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("automatic_rates"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("to_currency_code"), knownvalue.StringExact("EUR")),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("exchange_rate_id"), knownvalue.NotNull()),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("effective_at"), knownvalue.NotNull()),
				},
			},
			{
				Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.925"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeTestCheckFunc(
					expectCurrency(f, "USD", 0.925, true, 2),
					expectRateWrites(f, 2, 0),
				),
			},
			{
				// Numerically equal: only the spelling in state changes, no
				// API write.
				Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.9250000"`),
				Check:  expectRateWrites(f, 2, 0),
			},
			{
				Config: currencyConfig(srv.URL, "USD", "conversion_rate = \"0.925\"\nvisible = false"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: expectCurrency(f, "USD", 0.925, false, 2),
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "USD",
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccCurrency_rounding: HubSpot rounds to 6 decimals; the configured
// spelling stays in state and the re-plan is empty.
func TestAccCurrency_rounding(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: currencyConfig(srv.URL, "JPY", `conversion_rate = "0.0061234567"`),
			Check:  expectCurrency(f, "JPY", 0.006123, true, 1),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("hubspot_currency.test", tfjsonpath.New("conversion_rate"),
					knownvalue.StringExact("0.0061234567")),
			},
		}},
	})
}

// TestAccCurrency_existingRequiresImport: a visible currency that already
// exists is never adopted (decision #7).
func TestAccCurrency_existingRequiresImport(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedCurrency("USD", 0.9, true)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
			ExpectError: regexp.MustCompile(`(?s)already.*import`),
		}},
	})
	if c := f.currencyOf("USD"); c.Rate != 0.9 || c.History != 1 {
		t.Errorf("existing currency was modified: %+v", *c)
	}
}

// TestAccCurrency_readdsHidden: a currency that an earlier destroy hid is
// added again: new rate, visible again.
func TestAccCurrency_readdsHidden(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedCurrency("USD", 0.9, false)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkCurrenciesHidden(f),
		Steps: []resource.TestStep{{
			Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
			Check:  expectCurrency(f, "USD", 0.92, true, 2),
		}},
	})
}

// TestAccCurrency_hiddenNotInCurrent: if HubSpot's /current leaves hidden
// currencies out, reads fall back to the rate by ID — a hidden currency is
// still managed, and destroy still works.
func TestAccCurrency_hiddenNotInCurrent(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setCurrentOmitsHidden(true)
	cfg := currencyConfig(srv.URL, "SEK", "conversion_rate = \"0.087\"\nvisible = false")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkCurrenciesHidden(f),
		Steps: []resource.TestStep{
			{Config: cfg, Check: expectCurrency(f, "SEK", 0.087, false, 1)},
			{Config: cfg, PlanOnly: true},
			{
				Config: currencyConfig(srv.URL, "SEK", "conversion_rate = \"0.09\"\nvisible = false"),
				Check:  expectCurrency(f, "SEK", 0.09, false, 2),
			},
		},
	})
}

// TestAccCurrency_drift: out-of-band rate and visibility changes plan an
// in-place update that restores them.
func TestAccCurrency_drift(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	addr := "hubspot_currency.test"
	cfg := currencyConfig(srv.URL, "CHF", `conversion_rate = "1.05"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					f.setRateOOB("CHF", 1.1)
					f.setCurrencyHiddenOOB("CHF", true)
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: expectCurrency(f, "CHF", 1.05, true, 2),
			},
		},
	})
}

// TestAccCurrency_automaticRates: with automatic rates on, a supported
// currency is added via add-currency and its rate is HubSpot's; a manual rate
// for a supported currency fails at plan time; an unsupported one may have a
// manual rate.
func TestAccCurrency_automaticRates(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setAutomaticRates(true)
	addr := "hubspot_currency.test"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkCurrenciesHidden(f),
		Steps: []resource.TestStep{
			{
				Config:      currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)automatic.*automatic_rates = true`),
			},
			{
				Config: currencyConfig(srv.URL, "GBP", `automatic_rates = true`),
				Check: resource.ComposeTestCheckFunc(
					func(*terraform.State) error {
						if n := countCurrencyRequests(f, http.MethodPost, "/central-fx-rates/add-currency"); n != 1 {
							return fmt.Errorf("add-currency requests = %d, want 1", n)
						}
						if n := countCurrencyRequests(f, http.MethodPost, "/currencies/2026-09/exchange-rates"); n != 0 {
							return fmt.Errorf("manual rate creations = %d, want 0", n)
						}
						return nil
					},
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("conversion_rate"), knownvalue.NotNull()),
				},
			},
			{
				// HubSpot moves the rate: a refresh takes it, no diff.
				PreConfig: func() { f.setRateOOB("GBP", 1.17) },
				Config:    currencyConfig(srv.URL, "GBP", `automatic_rates = true`),
				PlanOnly:  true,
			},
		},
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: currencyConfig(srv.URL, "BTN", `conversion_rate = "0.011"`),
			Check:  expectCurrency(f, "BTN", 0.011, true, 1),
		}},
	})
}

// TestAccCurrency_automaticRatesUnavailable: automatic_rates needs the
// portal setting on and a supported currency — both checked at plan time.
func TestAccCurrency_automaticRatesUnavailable(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      currencyConfig(srv.URL, "GBP", `automatic_rates = true`),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)automatic exchange rate updates.*off`),
		}},
	})
	f.setAutomaticRates(true)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      currencyConfig(srv.URL, "BTN", `automatic_rates = true`),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)BTN.*not supported`),
		}},
	})
}

// TestAccCurrency_validation: plan-time configuration errors.
func TestAccCurrency_validation(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	cases := map[string]struct{ code, body, want string }{
		"both":       {"USD", "conversion_rate = \"1\"\nautomatic_rates = true", `Conflicting currency rate settings`},
		"neither":    {"USD", "", `Missing currency rate`},
		"not number": {"USD", `conversion_rate = "abc"`, `positive decimal`},
		"zero":       {"USD", `conversion_rate = "0"`, `positive decimal`},
		"bad code":   {"usd", `conversion_rate = "1"`, `three-letter upper-case currency code`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      currencyConfig(srv.URL, tc.code, tc.body),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`(?s)` + tc.want),
				}},
			})
		})
	}
}

// TestAccCurrency_companyCurrency: the company currency's self-rate is fixed.
func TestAccCurrency_companyCurrency(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      currencyConfig(srv.URL, "EUR", `conversion_rate = "1"`),
			ExpectError: regexp.MustCompile(`(?s)EUR.*company currency`),
		}},
	})
}

// TestAccCurrency_dailyLimit: the 1,000/day creation limit is reported, not
// retried.
func TestAccCurrency_dailyLimit(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setRateCreatesLeft(0)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
			ExpectError: regexp.MustCompile(`(?s)daily limit`),
		}},
	})
}

func companyCurrencyConfig(baseURL, code string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_company_currency" "this" {
  currency_code = %q
}
`, code)
}

// TestAccCompanyCurrency_lifecycle: create adopts and changes the singleton →
// change in place → drift is corrected → import → destroy leaves HubSpot
// untouched.
func TestAccCompanyCurrency_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	addr := "hubspot_company_currency.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if c := f.companyCurrency(); c != "GBP" {
				return fmt.Errorf("company currency after destroy = %s, want GBP (destroy must not change it)", c)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: companyCurrencyConfig(srv.URL, "USD"),
				Check: func(*terraform.State) error {
					if c := f.companyCurrency(); c != "USD" {
						return fmt.Errorf("company currency = %s, want USD", c)
					}
					return nil
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact("company_currency")),
				},
			},
			{
				Config: companyCurrencyConfig(srv.URL, "GBP"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
			},
			{
				PreConfig: func() { f.setCompanyCurrencyOOB("SEK") },
				Config:    companyCurrencyConfig(srv.URL, "GBP"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if c := f.companyCurrency(); c != "GBP" {
						return fmt.Errorf("company currency = %s, want GBP", c)
					}
					return nil
				},
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "company_currency",
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccCompanyCurrency_turnsOffAutomaticRates: HubSpot turns automatic
// rates off when the company currency becomes an unsupported one (fake rule,
// documented by HubSpot); the provider still applies the change.
func TestAccCompanyCurrency_turnsOffAutomaticRates(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setAutomaticRates(true)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: companyCurrencyConfig(srv.URL, "BTN"),
			Check: func(*terraform.State) error {
				if f.automaticRates() {
					return fmt.Errorf("automatic rates still on after switching to an unsupported company currency")
				}
				return nil
			},
		}},
	})
}

// TestAccCurrenciesDataSource: company currency, the automatic-rates flag and
// every other currency's current rate (self-rate excluded), sorted by code.
func TestAccCurrenciesDataSource(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedCurrency("USD", 0.92, true)
	f.seedCurrency("CHF", 1.05, false)
	ds := "data.hubspot_currencies.all"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `data "hubspot_currencies" "all" {}`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(ds, tfjsonpath.New("company_currency"), knownvalue.StringExact("EUR")),
				statecheck.ExpectKnownValue(ds, tfjsonpath.New("central_exchange_rates_enabled"), knownvalue.Bool(false)),
				statecheck.ExpectKnownValue(ds, tfjsonpath.New("currencies"), knownvalue.ListExact([]knownvalue.Check{
					knownvalue.ObjectPartial(map[string]knownvalue.Check{
						"currency_code":    knownvalue.StringExact("CHF"),
						"to_currency_code": knownvalue.StringExact("EUR"),
						"conversion_rate":  knownvalue.StringExact("1.05"),
						"visible":          knownvalue.Bool(false),
						"exchange_rate_id": knownvalue.NotNull(),
						"effective_at":     knownvalue.NotNull(),
					}),
					knownvalue.ObjectPartial(map[string]knownvalue.Check{
						"currency_code":   knownvalue.StringExact("USD"),
						"conversion_rate": knownvalue.StringExact("0.92"),
						"visible":         knownvalue.Bool(true),
					}),
				})),
			},
		}},
	})
}

// TestAccCurrencyCodesDataSource: every supported code with its name.
func TestAccCurrencyCodesDataSource(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	ds := "data.hubspot_currency_codes.all"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `data "hubspot_currency_codes" "all" {}`,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(ds, "codes.#", "8"),
				resource.TestCheckTypeSetElemNestedAttrs(ds, "codes.*", map[string]string{"code": "USD", "name": "US Dollar"}),
			),
		}},
	})
}

// TestAccCurrencies_noCompanyCurrencyRecord: on a portal that never set up
// multicurrency, GET /company-currency answers an HTML 404 (real portal,
// 2026-12-08) and account-info has the company currency. Everything must
// work from that.
func TestAccCurrencies_noCompanyCurrencyRecord(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setCompanyRecordMissing(true)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `data "hubspot_currencies" "all" {}`,
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("company_currency"), knownvalue.StringExact("EUR")),
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("currencies"), knownvalue.ListExact(nil)),
			},
		}},
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      currencyConfig(srv.URL, "EUR", `conversion_rate = "1"`),
				ExpectError: regexp.MustCompile(`(?s)EUR.*company currency`),
			},
			{
				Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`),
				Check:  expectCurrency(f, "USD", 0.92, true, 1),
			},
		},
	})
	f.setCompanyRecordMissing(true)
	addr := "hubspot_company_currency.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: companyCurrencyConfig(srv.URL, "EUR"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("currency_code"), knownvalue.StringExact("EUR")),
				},
			},
			{
				PreConfig: func() { f.setCompanyRecordMissing(true) },
				Config:    companyCurrencyConfig(srv.URL, "EUR"),
				PlanOnly:  true,
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "company_currency",
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccCurrency_replace: changing currency_code replaces the resource —
// the old currency is hidden (no delete API), the new one added.
func TestAccCurrency_replace(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkCurrenciesHidden(f),
		Steps: []resource.TestStep{
			{Config: currencyConfig(srv.URL, "USD", `conversion_rate = "0.92"`)},
			{
				Config: currencyConfig(srv.URL, "GBP", `conversion_rate = "1.17"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("hubspot_currency.test", plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					expectCurrency(f, "USD", 0.92, false, 1),
					expectCurrency(f, "GBP", 1.17, true, 1),
				),
			},
		},
	})
}
