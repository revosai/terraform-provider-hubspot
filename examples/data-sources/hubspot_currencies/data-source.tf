# The portal's company currency and the current rate of every other currency.
data "hubspot_currencies" "all" {}

output "company_currency" {
  value = data.hubspot_currencies.all.company_currency
}

output "usd_rate" {
  value = one([for c in data.hubspot_currencies.all.currencies : c.conversion_rate if c.currency_code == "USD"])
}
