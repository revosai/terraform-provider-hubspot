# Teams are imported by team ID. Membership stays unmanaged until
# primary_user_ids / secondary_user_ids are configured.
terraform import hubspot_team.sales '1001'

# OpenTofu uses the same ID:
tofu import hubspot_team.sales '1001'
