# Pipeline rules are imported as {object_type}/{pipeline_id}.
terraform import hubspot_pipeline_rules.sales 'deals/default'

# OpenTofu uses the same ID:
tofu import hubspot_pipeline_rules.sales 'deals/default'
