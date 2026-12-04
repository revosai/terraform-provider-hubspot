# Upsert identity needs a property with unique values. Company `domain` is
# not one, so define a unique external ID first.
resource "hubspot_property" "external_id" {
  object_type      = "companies"
  name             = "external_id"
  label            = "External ID"
  type             = "string"
  field_type       = "text"
  group_name       = "companyinformation"
  has_unique_value = true
}

# A reference company every environment needs. id_property makes creation an
# upsert: if a company with this external ID already exists it is adopted and
# updated instead of duplicated.
resource "hubspot_crm_record" "house_account" {
  object_type = "companies"
  id_property = hubspot_property.external_id.name
  properties = {
    external_id = "house-account"
    domain      = "internal.example.com"
    name        = "House Account"
  }
  # Only listed properties are managed: edits to any other property of this
  # company in HubSpot never show up as drift.
}

# A test-fixture contact. Personal data goes in sensitive_properties so it is
# redacted from plan output (it is still stored in state).
resource "hubspot_crm_record" "fixture_contact" {
  object_type = "contacts"
  id_property = "email"
  properties = {
    lifecyclestage = "customer"
  }
  sensitive_properties = {
    email     = "fixture.contact@example.com"
    firstname = "Fixture"
    lastname  = "Contact"
  }

  # Permanently delete (GDPR) instead of archiving on destroy. Contacts only.
  gdpr_delete_on_destroy = true
}

# A row of a custom object, created without upsert identity.
resource "hubspot_crm_record" "plan_gold" {
  object_type = "2-1234567" # see the hubspot_object_schema data source
  properties = {
    plan_name = "Gold"
    seats     = "25"
  }
}
