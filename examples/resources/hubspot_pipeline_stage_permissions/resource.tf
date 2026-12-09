# Only the deal desk team and Super Admins may edit deals in "Contract Sent";
# one named user may edit "Closed Won". Every other stage of the pipeline is
# open to everyone who can edit deals.
resource "hubspot_pipeline_stage_permissions" "sales" {
  object_type = "deals"
  pipeline_id = hubspot_pipeline.sales.pipeline_id

  restricted_stages = {
    (hubspot_pipeline.sales.stages[1].stage_id) = {
      team_ids    = [hubspot_team.deal_desk.id]
      super_admin = true
    }
    (hubspot_pipeline.sales.stages[2].stage_id) = {
      user_ids = [hubspot_user.finance_lead.id]
    }
  }
}
