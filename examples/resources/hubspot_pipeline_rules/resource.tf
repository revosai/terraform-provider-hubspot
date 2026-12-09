# Validation rules for a deal pipeline managed with hubspot_pipeline:
# deals cannot move backwards from any stage, cannot skip the "Contract Sent"
# stage, and can only be created in the first stage. Approval rules (Sales Hub
# Enterprise) are left as they are in HubSpot.
resource "hubspot_pipeline_rules" "sales" {
  object_type = "deals"
  pipeline_id = hubspot_pipeline.sales.pipeline_id

  no_backwards_movement = {
    all_stages = true
  }

  no_skipping_stages = {
    stage_ids = [hubspot_pipeline.sales.stages[1].stage_id]
  }

  creation_stage_ids = [hubspot_pipeline.sales.stages[0].stage_id]
}

# Rules on HubSpot's built-in ticket pipeline ("0"): tickets may only be
# created in the first stage. Rules left out are off.
resource "hubspot_pipeline_rules" "support" {
  object_type        = "tickets"
  pipeline_id        = "0"
  creation_stage_ids = ["1"]
}
