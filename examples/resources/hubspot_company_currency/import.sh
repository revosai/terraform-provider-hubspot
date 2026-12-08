# The company currency is a singleton; import it with the fixed ID
# company_currency.
terraform import hubspot_company_currency.this company_currency

# OpenTofu uses the same ID:
tofu import hubspot_company_currency.this company_currency
