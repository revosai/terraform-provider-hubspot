# Only the deal desk team may edit deals in "Contract Sent", and only Super
# Admins may edit "Closed Won" (super_admin cannot be combined with teams or
# users). Every other stage of the pipeline is open to everyone who can edit
# deals.
resource "hubspot_pipeline_stage_permissions" "sales" {
  object_type = "deals"
  pipeline_id = hubspot_pipeline.sales.pipeline_id

  restricted_stages = {
    (hubspot_pipeline.sales.stages[1].stage_id) = {
      team_ids = [hubspot_team.deal_desk.id]
    }
    (hubspot_pipeline.sales.stages[2].stage_id) = {
      super_admin = true
    }
  }
}
