# Look up a team by name (or set id instead — exactly one).
data "hubspot_team" "emea" {
  name = "EMEA Sales"
}

# Use data.hubspot_team.emea.id as a hubspot_user primary_team_id or in
# secondary_team_ids. user_ids and secondary_user_ids list its members.
output "emea_member_count" {
  value = length(data.hubspot_team.emea.user_ids)
}
