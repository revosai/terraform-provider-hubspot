# The portal's company currency: deal totals and reports use it, and every
# other currency's rate converts to it. A portal always has one, so creating
# this resource adopts the current setting and changes it if it differs.
resource "hubspot_company_currency" "this" {
  currency_code = "EUR"
}
