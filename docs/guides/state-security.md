---
page_title: "Sensitive data in state"
subcategory: ""
description: |-
  Which resources put personal data in Terraform or OpenTofu state, and how to store, redact and erase it.
---

# Sensitive data in state

Terraform and OpenTofu keep a copy of every managed attribute in the state
file. For most of this provider that is portal **configuration** — property
definitions, pipelines, workflow graphs — which is not personal data. A few
resources are different, because what they manage *is* data about people.
Treat a state file that contains them like any other copy of your CRM data.

## What lands in state

| Resource | Data stored in state | Personal data? |
|---|---|---|
| `hubspot_crm_record` | The record ID and **every managed property value**, from `properties` **and** `sensitive_properties` | Yes, for contacts and for any property that holds personal data (names, emails, phone numbers, …) |
| `hubspot_user` | User ID, email address, first and last name, role and team IDs | Yes: employees' names and work emails |
| `hubspot_list_membership` | The record IDs in a list | Indirectly: record IDs identify people in your portal |
| `hubspot_association` | The two record IDs and the label names between them | Indirectly |
| `hubspot_team` | Team name and, when membership is managed, member user IDs | Indirectly |
| `data.hubspot_team` | User IDs of the team's members | Indirectly |
| `data.hubspot_owner` | Owner email and name | Yes |
| everything else | Configuration only | No |

The provider's own `access_token` is marked sensitive and is never written to
state when it comes from the `HUBSPOT_ACCESS_TOKEN` environment variable. A
HubSpot CLI login (`use_hs_cli`) is never written to state either.

## `sensitive_properties` redacts output, not state

`hubspot_crm_record` has two maps with the same behavior. Values in
`sensitive_properties` are marked sensitive, so `plan` and `apply` print
`(sensitive value)` instead of the value — which keeps personal data out of
terminal scrollback and CI logs. **They are still stored in state in plain
text**, as all sensitive values are.

```terraform
resource "hubspot_crm_record" "fixture_contact" {
  object_type = "contacts"
  id_property = "email"
  properties = {
    lifecyclestage = "customer" # not personal: fine in plan output
  }
  sensitive_properties = {
    email     = "fixture.contact@example.com"
    firstname = "Fixture"
  }
}
```

Outputs that reference these values must be marked `sensitive = true`, or
Terraform and OpenTofu refuse to print them.

## Keep personal data out of configuration in the first place

`hubspot_crm_record` and `hubspot_list_membership` exist for **seed data and
test fixtures**, not for managing real customers:

- Use made-up people at reserved domains such as `example.com`, which accept
  no mail.
- Reference records (a "House Account" company, catalog-like custom-object
  rows) usually hold no personal data at all.
- Never import real contacts into Terraform to "manage" them. Every rep edit
  would show up as drift, and the data would live on in every state version.

## Store state securely

- **Use a remote backend with encryption at rest and access control** — for
  example S3 with SSE-KMS and a bucket policy, Google Cloud Storage with a
  customer-managed key, Azure Storage, or HCP Terraform. Restrict who can read
  the state, not just who can run `apply`.
- **OpenTofu** can also encrypt state and plan files client-side before they
  reach the backend (`terraform { encryption { … } }`, OpenTofu 1.7+). With
  it, the backend only ever stores ciphertext.
- **Never commit state or saved plan files** to version control. A saved plan
  (`plan -out`) contains the same values as state.
- **Keep CI logs clean.** Put personal values in `sensitive_properties`, and
  avoid `TF_LOG=DEBUG`/`TRACE` in shared CI: debug logs include API request
  and response bodies.

## Erasure requests (GDPR and similar)

Deleting a person from HubSpot does not delete them from your state history.

1. **In HubSpot:** set `gdpr_delete_on_destroy = true` on the contact's
   `hubspot_crm_record` and destroy it (or remove it from the configuration
   and apply). The provider then calls HubSpot's GDPR delete, which
   permanently removes the contact, instead of archiving it into the recycle
   bin. Without the flag, destroy only archives, and the contact stays
   restorable in HubSpot.
2. **In state:** the latest state no longer contains the record once it is
   destroyed, but **earlier state versions do**. Delete or purge old state
   versions in your backend (S3 object versions, HCP Terraform state
   versions, …) and any state or plan files copied elsewhere, according to
   your retention policy.
3. **In configuration:** remove the values from your configuration and its
   version-control history if they were real personal data.

`hubspot_user` stores employees' work emails and names. Removing a user
(destroy) deletes them from HubSpot; their data in old state versions follows
the same rules.
