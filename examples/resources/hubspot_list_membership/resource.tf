# A MANUAL (static) company list whose membership is managed as code — e.g.
# fixture data for a sandbox, or a small curated account list.
resource "hubspot_list" "vip_accounts" {
  name            = "VIP Accounts"
  object_type_id  = "0-2"
  processing_type = "MANUAL"
}

# The membership is authoritative: the list contains exactly these records.
# Records added to the list in the HubSpot UI show up as drift and are removed
# on the next apply. Record IDs must exist in the portal and belong to the
# list's object type (here companies).
resource "hubspot_list_membership" "vip_accounts" {
  list_id    = hubspot_list.vip_accounts.list_id
  record_ids = ["31337001", "31337002", "31337003"]
}
