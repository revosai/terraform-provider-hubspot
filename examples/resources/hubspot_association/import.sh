# Associations are imported by {from_object_type}/{from_id}/{to_object_type}/{to_id};
# labels becomes the pair's current labels.
terraform import hubspot_association.jane_acme 'contacts/51/companies/9001'

# OpenTofu uses the same ID:
tofu import hubspot_association.jane_acme 'contacts/51/companies/9001'
