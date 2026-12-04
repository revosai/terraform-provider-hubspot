# Users are imported by their HubSpot user ID or by their email address.
terraform import hubspot_user.jane '12345678'
terraform import hubspot_user.jane 'jane.doe@example.com'

# OpenTofu uses the same IDs:
tofu import hubspot_user.jane '12345678'
tofu import hubspot_user.jane 'jane.doe@example.com'
