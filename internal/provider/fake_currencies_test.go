// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the Multicurrency settings API (/settings/v3/currencies)
// for hubspot_company_currency, hubspot_currency and the hubspot_currencies /
// hubspot_currency_codes data sources, modeled on HubSpot's 2026-09 spec and
// guide (same shapes; the real API does not route the dated 2026-09 path). It emulates:
//   - GET/PUT /company-currency (`id` is the currency code; PUT validates the
//     code and turns automatic rates off for an unsupported currency),
//   - GET /codes,
//   - exchange rates with IDs and history: POST /exchange-rates adds a
//     currency or a new rate (rate > 0, rounded to 6 decimals, 1,000/day
//     limit as a knob → 429 policyName DAILY), GET /current (latest effective
//     rate per currency plus the company currency's self-rate 1.0 once another
//     currency exists), GET/PATCH /{id}, GET history,
//   - POST /update-visibility (204; no delete endpoint exists),
//   - automatic rates: GET /central-fx-rates/information, /unsupported-
//     currencies, POST /add-currency; manual rate writes for a supported
//     currency are rejected (400) while automatic rates are on.
//
// Verified on a real portal (2026-12-08, a DEVELOPER_TEST portal with no
// additional currencies): every documented prefix (/settings/currencies/
// 2026-09, /2026-03, /settings/v3/currencies) is routed, but GET
// /company-currency answers an HTML 404 while account-info reports the
// company currency — modeled by companyRecordMissing, which a PUT clears
// (verified: a PUT of the current value created the record). Adding a rate
// is assumed not to clear it.
//
// Also verified: /current lists hidden currencies with visibleInUI=false
// (the default here; currentOmitsHidden keeps the provider's fallback
// tested). Unverified: that POSTing a rate for a hidden currency keeps it
// hidden (modeled so).

import (
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"
)

type fakeRate struct {
	ID          string
	From, To    string
	Rate        float64
	EffectiveAt time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type fakeCurrencyRequest struct {
	Method string
	Path   string
	Body   map[string]any
}

type fakeCurrencies struct {
	company     string
	codes       map[string]string // code -> name
	rates       []*fakeRate
	hidden      map[string]bool // from-currency -> hidden
	central     bool
	unsupported map[string]bool // codes automatic rates do not cover
	counter     int
	createsLeft int // remaining rate creations "today"
	requests    []fakeCurrencyRequest

	// companyRecordMissing makes GET /company-currency answer an HTML 404,
	// as on a real portal that never set up multicurrency.
	companyRecordMissing bool

	// currentOmitsHidden makes GET /exchange-rates/current leave hidden
	// currencies out (unverified real behaviour; see the file comment).
	currentOmitsHidden bool
}

func (f *fakeHubSpot) currencyStore() *fakeCurrencies {
	if f.currencies == nil {
		f.currencies = &fakeCurrencies{
			company: "EUR",
			codes: map[string]string{
				"AED": "UAE Dirham", "BTN": "Bhutanese Ngultrum", "CHF": "Swiss Franc", "EUR": "Euro",
				"GBP": "British Pound", "JPY": "Japanese Yen", "SEK": "Swedish Krona", "USD": "US Dollar",
			},
			hidden:      map[string]bool{},
			unsupported: map[string]bool{"BTN": true},
			counter:     1000,
			createsLeft: 1000,
		}
	}
	return f.currencies
}

// --- test helpers -----------------------------------------------------------

func (f *fakeHubSpot) companyCurrency() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.currencyStore().company
}

func (f *fakeHubSpot) setCompanyCurrencyOOB(code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().company = code
}

// fakeCurrencyView is a currency's current state in the fake.
type fakeCurrencyView struct {
	Rate    float64
	RateID  string
	Visible bool
	History int // number of rate records for the currency
}

// currencyOf returns a currency's current state, or nil when it was never
// added.
func (f *fakeHubSpot) currencyOf(code string) *fakeCurrencyView {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.currencyStore()
	cur := s.current(code)
	if cur == nil {
		return nil
	}
	n := 0
	for _, r := range s.rates {
		if r.From == code {
			n++
		}
	}
	return &fakeCurrencyView{Rate: cur.Rate, RateID: cur.ID, Visible: !s.hidden[code], History: n}
}

// seedCurrency adds a currency out of band.
func (f *fakeHubSpot) seedCurrency(code string, rate float64, visible bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.currencyStore()
	s.addRate(code, rate, time.Time{})
	s.hidden[code] = !visible
}

// setRateOOB changes a currency's current rate out of band.
func (f *fakeHubSpot) setRateOOB(code string, rate float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.currencyStore().current(code); r != nil {
		r.Rate = rate
	}
}

func (f *fakeHubSpot) setCurrencyHiddenOOB(code string, hidden bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().hidden[code] = hidden
}

func (f *fakeHubSpot) setAutomaticRates(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().central = on
}

func (f *fakeHubSpot) automaticRates() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.currencyStore().central
}

func (f *fakeHubSpot) setCurrentOmitsHidden(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().currentOmitsHidden = v
}

func (f *fakeHubSpot) setRateCreatesLeft(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().createsLeft = n
}

// currencyRequests returns every Multicurrency API write received so far.
func (f *fakeHubSpot) currencyRequests() []fakeCurrencyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.currencyStore().requests)
}

func (f *fakeHubSpot) setCompanyRecordMissing(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currencyStore().companyRecordMissing = v
}

// accountCompanyCurrency is account-info's companyCurrency: the currencies
// fake's company currency once it exists, else USD. Called with f.mu held.
func (f *fakeHubSpot) accountCompanyCurrency() string {
	if f.currencies == nil {
		return "USD"
	}
	return f.currencies.company
}

// --- store logic ------------------------------------------------------------

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

func (s *fakeCurrencies) addRate(code string, rate float64, effective time.Time) *fakeRate {
	now := time.Now().UTC()
	if effective.IsZero() {
		effective = now
	}
	s.counter++
	r := &fakeRate{
		ID: strconv.Itoa(s.counter), From: code, To: s.company, Rate: round6(rate),
		EffectiveAt: effective, CreatedAt: now, UpdatedAt: now,
	}
	s.rates = append(s.rates, r)
	return r
}

// current returns the latest effective rate of a currency (not the self-rate).
func (s *fakeCurrencies) current(code string) *fakeRate {
	now := time.Now().UTC()
	var best *fakeRate
	for _, r := range s.rates {
		if r.From != code || r.EffectiveAt.After(now) {
			continue
		}
		if best == nil || !r.EffectiveAt.Before(best.EffectiveAt) {
			best = r
		}
	}
	return best
}

func (s *fakeCurrencies) rate(id string) *fakeRate {
	for _, r := range s.rates {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (s *fakeCurrencies) rateJSON(r *fakeRate) map[string]any {
	return map[string]any{
		"id":               r.ID,
		"fromCurrencyCode": r.From,
		"toCurrencyCode":   r.To,
		"conversionRate":   r.Rate,
		"effectiveAt":      r.EffectiveAt.Format(time.RFC3339Nano),
		"createdAt":        r.CreatedAt.Format(time.RFC3339Nano),
		"updatedAt":        r.UpdatedAt.Format(time.RFC3339Nano),
		"visibleInUI":      !s.hidden[r.From],
	}
}

// fromCodes returns the codes of every added currency except the company
// currency, sorted.
func (s *fakeCurrencies) fromCodes() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range s.rates {
		if r.From != s.company && !seen[r.From] {
			seen[r.From] = true
			out = append(out, r.From)
		}
	}
	sort.Strings(out)
	return out
}

// manualRateRejected reports the automatic-rates rule: while automatic rates
// are on, only unsupported currencies take manual rates.
func (s *fakeCurrencies) manualRateRejected(code string) bool {
	return s.central && !s.unsupported[code]
}

func parseRate(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, n > 0
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil && f > 0
	}
	return 0, false
}

// --- routing ----------------------------------------------------------------

func (f *fakeHubSpot) currenciesRoute(w http.ResponseWriter, r *http.Request, rest []string) {
	s := f.currencyStore()
	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		var ok bool
		if body, ok = decodeBody(w, r); !ok {
			return
		}
		s.requests = append(s.requests, fakeCurrencyRequest{Method: r.Method, Path: r.URL.Path, Body: body})
	}
	route := ""
	if len(rest) > 0 {
		route = rest[0]
	}
	switch {
	case route == "company-currency" && len(rest) == 1:
		f.companyCurrencyRoute(w, r, s, body)
	case route == "codes" && len(rest) == 1 && r.Method == http.MethodGet:
		results := []map[string]any{}
		for _, c := range slices.Sorted(maps.Keys(s.codes)) {
			results = append(results, map[string]any{"currencyCode": c, "currencyName": s.codes[c]})
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	case route == "exchange-rates":
		f.exchangeRatesRoute(w, r, s, rest[1:], body)
	case route == "central-fx-rates" && len(rest) == 2:
		f.centralRatesRoute(w, r, s, rest[1], body)
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no route "+r.Method+" "+r.URL.Path)
	}
}

func (f *fakeHubSpot) companyCurrencyRoute(w http.ResponseWriter, r *http.Request, s *fakeCurrencies, body map[string]any) {
	switch r.Method {
	case http.MethodGet:
		if s.companyRecordMissing {
			w.Header().Set("Content-Type", "text/html;charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html><body><h2>HTTP ERROR 404</h2><p>Resource not found</p></body></html>"))
			return
		}
	case http.MethodPut:
		code, _ := body["currencyCode"].(string)
		if _, ok := s.codes[code]; !ok {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Unsupported currency code: %q", code))
			return
		}
		s.company = code
		s.companyRecordMissing = false
		if s.unsupported[code] {
			s.central = false
		}
	default:
		writeHubSpotError(w, http.StatusMethodNotAllowed, "VALIDATION_ERROR", "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": s.company, "createdAt": "2024-01-01T00:00:00Z"})
}

func (f *fakeHubSpot) exchangeRatesRoute(w http.ResponseWriter, r *http.Request, s *fakeCurrencies, rest []string, body map[string]any) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodPost:
		code, _ := body["fromCurrencyCode"].(string)
		if _, ok := s.codes[code]; !ok {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Unsupported currency code: %q", code))
			return
		}
		if code == s.company {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Cannot create an exchange rate for the company currency")
			return
		}
		rate, ok := parseRate(body["conversionRate"])
		if !ok {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "conversionRate must be greater than 0")
			return
		}
		if s.manualRateRejected(code) {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
				code+" is updated automatically by central exchange rates; manual rates are not allowed")
			return
		}
		if s.createsLeft <= 0 {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"status": "error", "message": "You have reached your daily limit of exchange rate creations.",
				"category": "RATE_LIMITS", "policyName": "DAILY", "correlationId": "fake-correlation-id",
			})
			return
		}
		s.createsLeft--
		var eff time.Time
		if e, _ := body["effectiveAt"].(string); e != "" {
			eff, _ = time.Parse(time.RFC3339, e)
		}
		writeJSON(w, http.StatusOK, s.rateJSON(s.addRate(code, rate, eff)))
	case len(rest) == 0 && r.Method == http.MethodGet:
		items := []map[string]any{}
		from, to := r.URL.Query().Get("fromCurrencyCode"), r.URL.Query().Get("toCurrencyCode")
		for _, x := range s.rates {
			if (from == "" || x.From == from) && (to == "" || x.To == to) {
				items = append(items, s.rateJSON(x))
			}
		}
		writePaged(w, r, items, 100)
	case len(rest) == 1 && rest[0] == "current" && r.Method == http.MethodGet:
		results := []map[string]any{}
		codes := s.fromCodes()
		for _, c := range codes {
			if s.currentOmitsHidden && s.hidden[c] {
				continue
			}
			results = append(results, s.rateJSON(s.current(c)))
		}
		if len(codes) > 0 {
			results = append(results, map[string]any{
				"id": "self-" + s.company, "fromCurrencyCode": s.company, "toCurrencyCode": s.company,
				"conversionRate": 1.0, "effectiveAt": "2024-01-01T00:00:00Z", "createdAt": "2024-01-01T00:00:00Z",
				"updatedAt": "2024-01-01T00:00:00Z", "visibleInUI": true,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	case len(rest) == 1 && rest[0] == "update-visibility" && r.Method == http.MethodPost:
		from, _ := body["fromCurrencyCode"].(string)
		to, _ := body["toCurrencyCode"].(string)
		vis, okVis := body["visibleInUI"].(bool)
		if !okVis || to != s.company || s.current(from) == nil {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
				fmt.Sprintf("No currency pair %s/%s (or visibleInUI missing)", from, to))
			return
		}
		s.hidden[from] = !vis
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 1 && (r.Method == http.MethodGet || r.Method == http.MethodPatch):
		x := s.rate(rest[0])
		if x == nil {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "Exchange rate "+rest[0]+" not found")
			return
		}
		if r.Method == http.MethodPatch {
			rate, ok := parseRate(body["conversionRate"])
			if !ok {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "conversionRate must be greater than 0")
				return
			}
			if s.manualRateRejected(x.From) {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
					x.From+" is updated automatically by central exchange rates; manual rates are not allowed")
				return
			}
			x.Rate = round6(rate)
			x.UpdatedAt = time.Now().UTC()
		}
		writeJSON(w, http.StatusOK, s.rateJSON(x))
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no route "+r.Method+" "+r.URL.Path)
	}
}

func (f *fakeHubSpot) centralRatesRoute(w http.ResponseWriter, r *http.Request, s *fakeCurrencies, op string, body map[string]any) {
	switch {
	case op == "information" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"centralExchangeRatesEnabled": s.central})
	case op == "unsupported-currencies" && r.Method == http.MethodGet:
		results := []map[string]any{}
		for _, c := range slices.Sorted(maps.Keys(s.unsupported)) {
			results = append(results, map[string]any{"currencyCode": c, "currencyName": s.codes[c]})
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	case op == "add-currency" && r.Method == http.MethodPost:
		code, _ := body["currencyCode"].(string)
		if _, ok := s.codes[code]; !ok || code == s.company {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Invalid currency code: %q", code))
			return
		}
		if !s.central || s.unsupported[code] {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
				code+" cannot be added with central exchange rates (setting off or currency unsupported)")
			return
		}
		// HubSpot supplies the rate; the fake uses a fixed one per code.
		rate := 1.0 + float64(len(code)+int(code[0]-'A'))/100
		writeJSON(w, http.StatusOK, s.rateJSON(s.addRate(code, rate, time.Time{})))
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no route "+r.Method+" "+r.URL.Path)
	}
}
