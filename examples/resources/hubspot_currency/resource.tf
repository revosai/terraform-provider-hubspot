# An additional currency with a manually maintained exchange rate: one US
# dollar is worth 0.92 units of the company currency.
resource "hubspot_currency" "usd" {
  currency_code   = "USD"
  conversion_rate = "0.92"

  depends_on = [hubspot_company_currency.this]
}

# A currency whose rate HubSpot keeps up to date. Needs "automatic exchange
# rate updates" turned on in the portal's currency settings.
resource "hubspot_currency" "gbp" {
  currency_code   = "GBP"
  automatic_rates = true

  depends_on = [hubspot_company_currency.this]
}

# HubSpot cannot delete a currency: destroying this resource hides it.
resource "hubspot_currency" "chf" {
  currency_code   = "CHF"
  conversion_rate = "1.05"
  visible         = false # hidden in HubSpot's currency settings
}
