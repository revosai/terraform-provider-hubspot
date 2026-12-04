# Records are imported by object type and record ID...
terraform import hubspot_crm_record.house_account 'companies/1234567890'

# ...or by object type, unique property and value (this also sets id_property).
terraform import hubspot_crm_record.house_account 'companies/external_id/house-account'

# OpenTofu uses the same IDs:
tofu import hubspot_crm_record.house_account 'companies/1234567890'
tofu import hubspot_crm_record.house_account 'companies/external_id/house-account'

# An import knows no managed properties yet, so the first plan writes the
# configured values once.
