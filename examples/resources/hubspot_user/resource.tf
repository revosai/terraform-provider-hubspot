# Roles are created in the HubSpot UI; look roles and existing teams up by name.
data "hubspot_role" "sales_rep" {
  name = "Sales Rep"
}

data "hubspot_team" "emea" {
  name = "EMEA Sales"
}

data "hubspot_team" "partners" {
  name = "Partner Desk"
}

resource "hubspot_user" "jane" {
  email      = "jane.doe@example.com"
  first_name = "Jane"
  last_name  = "Doe"

  role_id            = data.hubspot_role.sales_rep.id
  primary_team_id    = data.hubspot_team.emea.id
  secondary_team_ids = [data.hubspot_team.partners.id]

  # Create-time only. Defaults to false, so applying never emails anyone
  # unless you ask for it.
  send_welcome_email = true
}

# Attributes left out are not managed: this user's teams stay whatever SCIM or
# the HubSpot UI sets, and only the role is enforced.
resource "hubspot_user" "contractor" {
  email   = "contractor@example.com"
  role_id = data.hubspot_role.sales_rep.id
}
