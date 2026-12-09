---
page_title: "Destroy and archive behavior"
subcategory: ""
description: |-
  What terraform destroy does for each resource — HubSpot usually archives rather than deletes.
---

# Destroy and archive behavior

`terraform destroy` (and removing a resource from configuration) does whatever
the HubSpot API does — which is often **archive**, not hard delete. The
provider never fakes a successful delete of something HubSpot won't remove; it
returns an actionable error instead.

## Per-resource behavior

| Resource | On destroy | Notes |
|---|---|---|
| `hubspot_property_group` | **Deletes** the group | Fails if the group still contains properties. |
| `hubspot_property` | **Archives** the property | The internal name is reserved for ~90 days ("name purgatory"); recreating it too soon returns an actionable error. |
| `hubspot_pipeline` | **Deletes** the pipeline | Guarded against orphaning records (`validateReferencesBeforeDelete=true`). HubSpot's built-in **default** pipeline cannot be deleted — adopt it via `terraform import`; destroy returns guidance to `terraform state rm`. |
| `hubspot_object_schema` | **Deletes** the object type and **all its records** | Destructive — gated behind `force_delete = true`; performed as a two-phase archive-then-purge. |
| `hubspot_association_label` | **Deletes** the label | Removes the label from **every record association** that uses it — a potentially wide blast radius. HubSpot-defined labels cannot be deleted. |
| `hubspot_list` | **Archives** the list | Restorable within 90 days. Only the list definition is affected; records are never deleted. |
| `hubspot_list_membership` | **Removes** the records in `record_ids` from the list | The list and the records themselves are untouched; members added outside Terraform after the last refresh stay. |
| `hubspot_dashboard` | **Archives** the dashboard | Restorable in HubSpot. The reports on it are not affected. |
| `hubspot_report` | **Archives** the report | Restorable in HubSpot — imported reports too; use a `removed` block with `destroy = false` to stop managing one without archiving it. |
| `hubspot_workflow` | **Deletes** the workflow (moves it to HubSpot's deleted state) | Enrolled objects are unenrolled. Restorable in the HubSpot UI within 90 days. |
| `hubspot_association` | **Removes every association** between the two records, then confirms it is gone | The records themselves are untouched. The resource owns the record pair, so labels or associations added to the pair in HubSpot are removed too. |
| `hubspot_crm_record` | **Archives** the record (HubSpot's recycle bin, restorable), then confirms it is no longer served | With `gdpr_delete_on_destroy = true` (contacts only) the contact is **permanently deleted** instead. A record adopted through an `id_property` upsert is archived too, although Terraform did not create it. Changing the `id_property` value replaces the record. |
| `hubspot_company_currency` | **Nothing in HubSpot** — removes it from state, with a warning | A portal always has a company currency and HubSpot has no way to unset it; it stays whatever it was. |
| `hubspot_currency` | **Hides** the currency (`visibleInUI = false`), then confirms it is hidden | HubSpot has no delete endpoint for currencies. Records keep their amounts and the rate history stays. Creating the resource again for the hidden currency adds a new rate and shows it again. |
| `hubspot_pipeline_rules` | **Turns the validation rules off** (no backwards-movement, no stage-skipping, creation in any stage), then confirms | The pipeline, its stages and its approval rules are untouched — the provider never sends `DELETE`, which would also remove approval rules. |
| `hubspot_pipeline_stage_permissions` | **Opens every stage** of the pipeline again, then confirms | Teams, users and the pipeline are untouched. |
| `hubspot_team` | **Deletes** the team, then confirms HubSpot no longer serves it | Its members lose the team; the users themselves are untouched. Terraform deletes a sub-team before its parent. |
| `hubspot_user` | **Removes** the user from the account, then confirms HubSpot no longer serves it | HubSpot unassigns the user's records. A **Super Admin** cannot be removed through the API: destroy fails at plan time with a hint to use `terraform state rm` (or a `removed` block). Changing `email` replaces the user (remove + provision) and the plan warns about it. |

## Common patterns

- **Stop managing without deleting.** `terraform state rm <address>` drops the
  object from state and leaves it untouched in HubSpot. Use this for
  HubSpot-defined defaults you imported but no longer want to manage.
- **Name purgatory.** Because archived property (and object-schema) names stay
  reserved for ~90 days, destroying and immediately recreating with the same
  name fails. Either wait out the window or choose a new name.
- **Data-destroying replaces.** Changing an immutable attribute plans a
  `RequiresReplace`. Where the replacement destroys data (e.g. an object
  schema), the resource documentation calls it out — review the plan before
  applying.
