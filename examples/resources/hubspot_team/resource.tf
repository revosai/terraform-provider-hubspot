resource "hubspot_team" "sales" {
  name = "Sales"
}

# A sub-team. Membership is not managed here: it is left to HubSpot, SCIM or
# hubspot_user (primary_team_id / secondary_team_ids).
resource "hubspot_team" "emea" {
  name           = "EMEA Sales"
  parent_team_id = hubspot_team.sales.id
}

# A team whose membership Terraform owns: exactly these primary and
# secondary members. Manage a membership from one side only — here, or on
# hubspot_user — never both.
resource "hubspot_team" "partner_desk" {
  name               = "Partner Desk"
  parent_team_id     = hubspot_team.sales.id
  primary_user_ids   = [hubspot_user.jane.id]
  secondary_user_ids = ["12345678"]
}

resource "hubspot_user" "jane" {
  email = "jane.doe@example.com"
}
