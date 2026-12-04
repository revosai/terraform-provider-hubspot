resource "hubspot_crm_record" "acme" {
  object_type = "companies"
  properties = {
    name = "Acme (fixture)"
  }
}

resource "hubspot_crm_record" "jane" {
  object_type = "contacts"
  id_property = "email"
  sensitive_properties = {
    email = "jane.fixture@example.com"
  }
}

# Jane's primary company is Acme, and she is its decision maker. Labels are
# names in the from → to direction; the provider resolves them to the
# portal's association type IDs, so the same configuration works in every
# portal.
resource "hubspot_association" "jane_acme" {
  from_object_type = "contacts"
  from_id          = hubspot_crm_record.jane.id
  to_object_type   = "companies"
  to_id            = hubspot_crm_record.acme.id
  labels           = ["Primary", "Decision maker"]
}

# Without labels: the plain (unlabeled) association.
resource "hubspot_association" "deal_acme" {
  from_object_type = "deals"
  from_id          = "1234567890"
  to_object_type   = "companies"
  to_id            = hubspot_crm_record.acme.id
}
