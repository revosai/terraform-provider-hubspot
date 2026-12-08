# Every currency code HubSpot supports, with its name.
data "hubspot_currency_codes" "all" {}

output "supported_codes" {
  value = [for c in data.hubspot_currency_codes.all.codes : c.code]
}
