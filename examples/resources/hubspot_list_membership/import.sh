# List memberships are imported using the list ID; record_ids becomes the list's
# current membership.
terraform import hubspot_list_membership.vip_accounts '611'

# OpenTofu uses the same ID:
tofu import hubspot_list_membership.vip_accounts '611'
