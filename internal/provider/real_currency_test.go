// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for the currency resources and data
// sources. Same env contract and safety guard as real_api_test.go.
// TestAccReal_currencyDataSources is read-only (settings.currencies.read).
// The write test (TestAccReal_currencyLifecycle) waits on branch
// claude/currencies-real-write for the portal owner's go-ahead. A missing
// scope fails the test (403), it never skips it.
//
// TestAccReal_currencyDataSources also logs the raw Multicurrency API
// answers (currency codes and rates only — portal configuration, no
// personal data) so the unverified API behaviour noted in
// dev-docs/design/resource-model.md can be checked against the real portal.

import (
	"io"
	"net/http"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

var currencyCodePattern = regexp.MustCompile(`^[A-Z]{3}$`)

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
	// The 2026-09 paths HubSpot documents answered an HTML 404 on the real
	// portal (2026-12-08); record which documented prefix is routed.
	for _, prefix := range []string{"/settings/currencies/2026-09", "/settings/currencies/2026-03", "/settings/v3/currencies"} {
		status, _, err := realAPIBody(token, prefix+"/company-currency")
		t.Logf("probe GET %s/company-currency → %d (err %v)", prefix, status, err)
	}
	for _, p := range []string{
		"/settings/v3/currencies/company-currency",
		"/settings/v3/currencies/central-fx-rates/information",
		"/settings/v3/currencies/central-fx-rates/unsupported-currencies",
		"/settings/v3/currencies/exchange-rates/current",
		"/settings/v3/currencies/exchange-rates?limit=100",
	} {
		status, body, err := realAPIBody(token, p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		if status != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s (needs settings.currencies.read)", p, status, body)
		}
		t.Logf("GET %s → %s", p, body)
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
					knownvalue.StringRegexp(currencyCodePattern)),
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("central_exchange_rates_enabled"),
					knownvalue.NotNull()),
				statecheck.ExpectKnownValue("data.hubspot_currencies.all", tfjsonpath.New("currencies"), knownvalue.NotNull()),
			},
		}},
	})
}
