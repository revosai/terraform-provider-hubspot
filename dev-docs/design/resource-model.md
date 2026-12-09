# Resource Model Design

Target: Go, terraform-plugin-framework (protocol v6). Auth: HubSpot `pat-` token (service key or private app); an opt-in, unofficial HubSpot CLI login for local runs (§4); optional developer-account key for public-app webhook resources.

## 0. Design principles

1. **Two planes.** HubSpot splits into a **schema/config plane** (object schemas, properties, pipelines, association definitions, lists, users — low cardinality, changed deliberately, versioned poorly by HubSpot) and a **data plane** (contacts, companies, deals — high cardinality, mutated continuously by reps/workflows/integrations). The provider is excellent at the first and deliberately minimal at the second. This matches every analogous provider (Datadog, Zendesk, Salesforce — see `docs/research/03-prior-art.md`).
2. **HubSpot archives, it rarely deletes.** `terraform destroy` archives; per-resource or provider-level flags opt into hard purge where the API supports it. Destroy behavior is documented per resource (§6).
3. **Server-assigned IDs, immutable names.** Lean on `RequiresReplace` plan modifiers and composite natural-key import IDs (`{objectType}/{name}`); most HubSpot IDs are only unique within a parent scope and differ across portals.
4. **Never auto-adopt.** A 409 on create is an error, not an adoption; users adopt existing/HubSpot-defined objects via explicit `terraform import`.
5. **Least privilege.** The config plane never requests CRM record scopes (only `hubspot_crm_record` users need them) — advertise this.

## 1. Tiered roadmap

### Tier 1 — config-as-code (core)

| Resource | HubSpot API | Why |
|---|---|---|
| `hubspot_property` | `crm/v3/properties/{objectType}` | #1 source of cross-environment drift |
| `hubspot_property_group` | `.../groups` | trivial CRUD, dependency of properties |
| `hubspot_object_schema` | `crm/v3/schemas` | custom object definitions are pure schema |
| `hubspot_pipeline` (stages inline) | `crm/v3/pipelines/{objectType}` | whole-pipeline PUT matches declarative semantics |
| `hubspot_association_label` | `crm/v4/associations/{from}/{to}/labels` | association definitions are schema, not data |
| `hubspot_list` | `crm/v3/lists` | dynamic-list filter definitions are declarative config |
| `hubspot_webhook_settings` / `hubspot_webhook_subscription` | `webhooks/v3/{appId}/…` | classic infra config; **requires developer API key** (second auth domain) |

### Tier 2 — defensible, second wave

- `hubspot_user` (`settings/v3/users`): create/deprovision, `role_id`, `primary_team_id`, `secondary_team_ids`. Roles **cannot be created via API** → `hubspot_role` is a data source only. Teams *were* read-only when this was written; HubSpot has since shipped a Teams write API (`/settings/teams/2026-09`, GA), so there is now a `hubspot_team` resource next to the `hubspot_team` data source (spec in §2 → "People" → `hubspot_team` (resource)). Must tolerate SCIM-managed users. Spec in §2 → "People" (shipped in Phase 5; team changes are in-place, never a replace — see there).
- `hubspot_form` (Forms v3, new-editor `formType: hubspot` only) and `hubspot_currency` / FX rates — full APIs, low effort. Currencies: spec in §2 → "Currencies" (v0.8).
- Property validation rules — folded into `hubspot_property` as a `validation` block (dedicated `/crm/v3/property-validations/...` API; a differentiator, almost nobody knows it exists).
- `hubspot_workflow` — **raw-JSON resource, planned Phase 4 (pre-1.0).** Automation v4 has full CRUD and PUT-full-replace + `revisionId` optimistic locking that fits Terraform; the API is **beta**, which is acceptable per the roadmap's API stability policy (beta APIs are in scope with guardrails). Ship as `flow_json` (jsonencode) with semantic-equality diffing and GET-then-PUT revisionId handling, documented as beta-backed; typed action blocks only if/when the API stabilizes. Workflow backup/rollback/promotion is the loudest admin pain (see use-case research).
- `hubspot_owner` — data source only (read-only API; owner `id`, not `userId`, goes into `hubspot_owner_id` record properties).

### Tier 3 — record management (deliberate escape hatch, not the product)

Typed record resources (`hubspot_contact`, `hubspot_deal`) are an anti-pattern: drift explosion (every rep edit diffs), PII in Terraform state (GDPR liability — state backups aren't erasable), O(records) refresh cost, and merge/dedupe breaking state identity. Prior art unanimously excludes them.

Legitimate niche: seed/reference records ("House Account" company, catalog-like custom-object rows), CI test fixtures, demo portals. Serve it with **one generic resource**:

```hcl
resource "hubspot_crm_record" "house_account" {
  object_type = "companies"      # or "2-12345"
  id_property = "domain"         # unique property for upsert identity; null → hs_object_id
  properties = {
    domain = "internal.example.com"
    name   = "House Account"
  }
  # Only listed properties are managed; server-side changes to OTHER properties never diff.
}
```

- Create via `batch/upsert` (single item) when `id_property` set — idempotent adoption; Read fetches only managed property keys (bounds drift by construction); Delete archives, optional `gdpr_delete_on_destroy` (contacts) for GDPR delete. Full spec in §2 → "Records".
- Companion `hubspot_association` (record-to-record edge) for fixtures. Spec in §2 → "Records" → `hubspot_association`.
- Documented loudly: not for bulk data; PII lands in state.

## 2. Tier 1 resource specs (key semantics)

### `hubspot_property`
- `name`, `object_type`, `has_unique_value` → `RequiresReplace` (replace **destroys record data** — emit plan-time warning). `type` → RequiresReplace; `field_type` transitions within a type family are PATCHable.
- Delete = archive; ~90-day name purgatory — catch the recreate-same-name failure and suggest restore-via-UI or a new name.
- `option` = list block, position = order: provider computes `displayOrder = index` on write, sorts read-back by server displayOrder, ignores raw values. Option identity = `value`; changing a value warns about orphaned record values.
- Computed: `hubspot_defined`, `calculated`, modification-metadata booleans. Use `modificationMetadata` in ModifyPlan to fail fast on read-only definitions.
- `calculation_formula` supported (API-created calc properties are API-editable only — clean exclusive ownership).
- Import: `{objectType}/{name}`.

### `hubspot_property_group`
- `object_type`, `name` → RequiresReplace; `label`, `display_order` mutable. HubSpot-defined groups can't be deleted — clear error. Import: `{objectType}/{groupName}`.

### `hubspot_object_schema`
- `name` → RequiresReplace, and replacing destroys all records → require explicit `force_delete = true` or fail with guidance. Delete is two-phase (soft-delete; hard delete via `?archived=true` only when 0 records) — surface "records still exist" 4xx actionably.
- Inline `properties[]` are create-time bootstrap only (never diffed post-create); steer lifecycle to `hubspot_property`.
- Computed: `object_type_id` (`2-XXXX`, portal-specific), `fully_qualified_name` (`p{portalId}_{name}`). Import: objectTypeId (accept fullyQualifiedName, normalize).

### `hubspot_pipeline` (stages inline)
- Stages never exist apart from their pipeline and `displayOrder` is pipeline-global → inline nested list, not a separate stage resource. Match config↔state stages by `stage_id` (computed if not pinned), never by list index — reordering must plan as `display_order` change, not delete+create.
- Update via whole-pipeline PUT with `validateReferencesBeforeDelete=true` (+`validateDealStageUsagesBeforeDelete`) so HubSpot rejects deleting in-use stages instead of stranding records; surface with remediation text.
- Deal stages: `metadata.probability` as **string** ("0.2") to avoid float round-trip diffs. Tickets: `metadata.ticketState`.
- `default` pipeline: not deletable — support adopt-via-import; Delete errors with "remove from config or terraform state rm".
- Import: `{objectType}/{pipelineId}`.

### `hubspot_association_label`
- `from_object_type`, `to_object_type`, `name` → RequiresReplace. `inverse_label` set ⇒ PAIRED (two directional typeIds — store both); null↔non-null flip ⇒ RequiresReplace (API can't convert); text edits are in-place PUT.
- Computed: `type_id`, `inverse_type_id`, `category`. `HUBSPOT_DEFINED` labels are not manageable — error at import. Deleting a label removes it from all record associations — document blast radius.
- Import: `{from}/{to}/{typeId}`.

### `hubspot_list`
- `object_type_id`, `processing_type` (DYNAMIC|MANUAL|SNAPSHOT) → RequiresReplace; SNAPSHOT filters are create-time-only (conditional RequiresReplace on `filter_branch`).
- `filter_branch` = JSON passthrough with **semantic equality** custom type (HubSpot normalizes/reorders/injects defaults — the hardest normalization problem in the provider; budget for it). Typed filter blocks rejected for v1 (huge, evolving grammar).
- Update: `update-list-name` / `update-list-filters` (replaces whole tree — matches Terraform). Delete restorable 90 days.
- **A deleted list is still served** (verified on a real portal): `GET /crm/v3/lists/{id}` returns 200 with `deletedAt` set while the list is restorable, not 404. Read treats `deletedAt` as gone (remove from state); Delete does a confirming read that accepts a 404 or `deletedAt` (decision #5).
- Never track DYNAMIC membership. `hubspot_list_membership` (separate resource, fixtures only) validates MANUAL/SNAPSHOT at plan time; read back membership after write.

### `hubspot_list_membership`
Static membership of a `MANUAL` or `SNAPSHOT` list, for fixtures and small curated lists (it puts record IDs in state — not for large or PII-heavy lists, decision #4).
- `list_id` (req, RequiresReplace), `record_ids` (req set of numeric strings; may be empty). **Authoritative:** the resource owns the list's entire membership — members not in `record_ids` are removed on apply, and out-of-band additions show as drift. One `hubspot_list_membership` per list.
- Plan-time: when `list_id` is known on create (or changes), `GET /crm/v3/lists/{id}` and error on a `DYNAMIC` list (membership is filter-computed) or a missing list. An unknown `list_id` (list created in the same apply) is checked at apply time instead.
- Create/Update: read current membership (`GET …/memberships`, `limit=250`, `after` cursor), then one `PUT …/memberships/add-and-remove {recordIdsToAdd, recordIdsToRemove}` per chunk of the diff against the **server's** membership (not prior state). The response's `recordIdsMissing` (records that do not exist) is an error naming the IDs; state is read back and persisted first (decision #9). Note the API's response field is spelled `recordsIdsAdded`.
- Read: GET the list first — a deleted list still serves its memberships, so a 404 **or** `deletedAt` on the list ⇒ remove from state (and the plan-time check treats `deletedAt` as missing); then page all memberships.
- Destroy: `PUT …/memberships/remove` of the IDs in state (never `DELETE …/memberships`, which would also drop members added after the last refresh); a missing list is already gone.
- Import: `{listId}`; `record_ids` becomes the current membership.
- Scopes: `crm.lists.read` + `crm.lists.write`.

### `hubspot_webhook_settings` + `hubspot_webhook_subscription`
- Settings is a per-app singleton (Create=Update=PUT; Delete clears targetUrl with a warning — no true delete). Subscription: only `active` is mutable; everything else RequiresReplace (cheap, non-destructive).
- Requires `developer_api_key` provider attr; error cleanly if absent. v3-shaped now; keep the door open for a future journal-based (v4) resource rather than overloading this one.
- Import: `{appId}` / `{appId}/{subscriptionId}`.

### Reporting: `hubspot_dashboard`, `hubspot_report` (+ data sources)

Backed by the **Analytics Reporting API, public beta** (`/analytics/reporting/2027-03-beta/…`, shipped 2026-09-15; per-portal opt-in via a product update). Beta-backed per the API stability policy. Source of truth for the wire shapes: HubSpot's OpenAPI spec `PublicApiSpecs/Analytics/Reporting/Rollouts/327896/2027-03-beta/reporting.json` in `HubSpot/HubSpot-public-api-spec-collection` (proprietary — **never vendor it into this repo**; the contract test fetches it at run time).

**What the API can and cannot do (drives the whole design):**

| Capability | API | Provider surface |
|---|---|---|
| Dashboard create / clone / PATCH metadata / archive / restore | ✅ | `hubspot_dashboard` resource |
| Dashboard widgets: add/remove a report (`PUT`/`DELETE …/widgets/{reportId}`) | ✅ | `report_ids` (set) on `hubspot_dashboard` |
| Widget **layout** (x, y, width, height) | read-only | computed `widgets[]` |
| Report create **from scratch** | ❌ (no public report-configuration format) | — (plan-time error) |
| Report **clone** + PATCH metadata / archive / restore | ✅ | `hubspot_report` resource (create = clone of `source_report_id`) |
| Report configuration (query, visualization) | ❌ not even readable | not capturable — documented gap |
| Tags | read-only | computed `tags[]` |
| Search / get (incl. archived) | ✅ | 4 data sources + `raw_json` snapshots |
| Export (CSV/PDF/… emailed to users) | side-effecting action on record data | **out of scope** (decision #4) |

Scopes: `reporting.full.read` (read/search), `reporting.full.write` (create, clone, archive, restore, batch, widgets), `reporting.full.edit` (PATCH metadata + widgets, no create/clone; HubSpot's guide says it excludes create/delete, yet the spec allows the archiving `PATCH {archived}` under it — unverified on a real portal), `reporting.full.admin` (everything). The provider documents `read` + `write` as the requirement for the resources. A 403 (or 404 on every reporting route) usually means the portal has not opted into the beta or the token lacks the scope — translate into an actionable diagnostic (`reportingErrorDetail`).

**Shared `permissions` block** (both resources; single nested attribute, required — the API requires it on create):

```hcl
permissions = {
  type = "SPECIFIC"                      # PRIVATE | EVERYONE_VIEW | EVERYONE_EDIT | SPECIFIC
  view = [{ type = "TEAM", id = "42" }]  # set of grants (USER|TEAM); only with SPECIFIC
  edit = [{ type = "USER", id = "7" }]
}
```

Wire mapping: dashboards carry `specificPermissions` as an **array** of `{permissionType: VIEW|EDIT, grants}`; reports carry a **single** `{permissionType, grants}` object — so a report allows only one of `view`/`edit` (plan-time validation). `SPECIFIC` requires ≥1 grant; non-`SPECIFIC` forbids grants. Empty grant sets are stored as null.

#### `hubspot_dashboard`
- `name` (req), `description` (opt; null clears via PATCH `null`), `business_unit_id` (opt+computed), `owner_user_id` (opt+computed; set by PATCH after create — create has no owner field), `permissions` (req).
- `report_ids` (opt set): when set, the provider owns widget membership exactly (adds via PUT, removes via DELETE, diff by report ID); when **null**, widgets are unmanaged (UI-arranged dashboards stay untouched). Create passes `reportIdsToAdd` (documented best-effort) and then reconciles + verifies.
- `clone_from_dashboard_id` / `clone_reports` (opt): create via `POST …/{id}/clone`. Create-time only — `RequiresReplace` only when the prior state value is non-null (`requiresReplaceIfPriorNotNull`), so imported dashboards never plan a replacement.
- Computed: `id`, `widgets[] {report_id, x, y, width, height}`, `tags[] {id, name}`, `created_at`, `created_by_user_id`, `updated_at`, `updated_by_user_id`.
- Read: `GET …/dashboards/{id}?properties=permissions,tags,widgets`; 404 or `archived=true` ⇒ remove from state.
- Destroy = **archive** (`PATCH {archived: true}`, which cannot be combined with other fields) + confirming read (`GET ?archived=true`). Restorable.
- Import: `{dashboardId}`.

#### `hubspot_report`
- Create = `POST …/reports/{source_report_id}/clone {name, permissions}` then PATCH for `description` / `business_unit_id` / `owner_user_id`. `source_report_id` null on create ⇒ **plan-time** error explaining that HubSpot has no public report-configuration format (build the template in the UI, then clone or import it). `requiresReplaceIfPriorNotNull` on `source_report_id`.
- Same metadata attributes as the dashboard (`name`, `description`, `business_unit_id`, `owner_user_id`, `permissions`) + computed `tags`, timestamps.
- Destroy = archive + confirming read (same as dashboard). An **imported** report is archived on destroy too — document `removed { lifecycle { destroy = false } }` (Terraform ≥ 1.7, OpenTofu ≥ 1.7) for releasing management without archiving.
- Import: `{reportId}`.

#### Data sources (the read-only / sync-to-repo surface)
- `hubspot_dashboard` (by `id` xor exact `name`; not-found and multiple-matches diagnostics), `hubspot_dashboards` (filters `query`, `owner_user_ids`, `tag_ids`, `business_unit_ids`, `archived`, `include_widgets`), `hubspot_report` (by `id` xor exact `name`), `hubspot_reports` (filters `query`, `dashboard_id`, `on_dashboard`, `owner_user_ids`, `tag_ids`, `business_unit_ids`, `archived`). All paginate fully (`limit=100`, `after` cursor).
- Every item exposes all typed fields **plus `raw_json`**: the API object canonicalized (sorted keys, 2-space indent, trailing newline) with volatile view-tracking fields (`lastViewedAt`, `lastViewedByUserId`) stripped — so `local_file` snapshots committed to git diff only on real changes, and fields HubSpot adds later (e.g. a future report configuration) are captured without a provider release.
- Sync-to-repo workflow (guide `reporting-as-code`): `import` blocks + `plan -generate-config-out` (Terraform and OpenTofu) to adopt existing dashboards/reports; `local_file` + `raw_json` for full-fidelity snapshots; `check` blocks for drift alerts. Terraform-only list resources (`terraform query`) are a possible later addition, never the documented primary path (decision #11).

### People: `hubspot_user` (+ `hubspot_team` / `hubspot_role` data sources)

Backed by the User Provisioning API (`/settings/v3/users`, stable; the date-versioned twin is `/settings/users/2026-03` with identical shapes). Free on every tier. Scopes: `settings.users.read` (user and role reads), `settings.users.write` (create, update, delete), `settings.users.teams.read` (teams). Assigning or removing a role that carries a **paid seat** (`requiresBillingWrite: true` on the role) also needs `billing-write`; a 403 on such a write is translated into that hint.

**Wire shapes (from HubSpot's OpenAPI spec, 2026-03):**
- Create `POST /settings/v3/users` `{email (req), sendWelcomeEmail (req), firstName, lastName, roleId, primaryTeamId, secondaryTeamIds[]}` → 201 `PublicUser`.
- Read `GET /settings/v3/users/{userId}` (`?idProperty=EMAIL` to address by email) → `{id, email, firstName, lastName, roleId, roleIds[], primaryTeamId, secondaryTeamIds[], superAdmin, sendWelcomeEmail}`. `sendWelcomeEmail` is only populated on the provisioning response; later reads return `false`.
- Update `PUT /settings/v3/users/{userId}` `{firstName, lastName, roleId, primaryTeamId, secondaryTeamIds[]}` — **email cannot be changed**. HubSpot does not document what an omitted field means on this PUT (the competitor provider refuses to send a name-only PUT for that reason).
- Delete `DELETE /settings/v3/users/{userId}` → 204 ("Removes a user").
- Roles `GET /settings/v3/users/roles` → `{results: [{id, name, requiresBillingWrite}]}`. Teams `GET /settings/v3/users/teams` → `{results: [{id, name, userIds[], secondaryUserIds[]}]}`. Neither paginates; neither can be written through these endpoints (teams can through the newer Teams API, `/settings/teams/2026-09` — the `hubspot_team` resource).

#### `hubspot_user`
- `email` (req) → `RequiresReplace`. Replacing deprovisions the user and provisions a new one: HubSpot unassigns the old user's records and the new user gets a fresh invitation, so the plan carries a **warning** (decision #6).
- `first_name`, `last_name`, `role_id`, `primary_team_id` (opt+computed strings), `secondary_team_ids` (opt+computed set). **Null = unmanaged:** an attribute left out of the configuration takes HubSpot's value and is never written, and removing an attribute from the configuration stops managing it without clearing it in HubSpot. This is the "manage only what is listed" rule of `hubspot_crm_record` applied to users. It makes adoption of SCIM- or UI-managed users safe (manage the role, leave the teams to SCIM) and side-steps the undocumented PUT-omission semantics: the PUT only ever carries configured fields, plus the current server value of every other role/team field so that nothing is cleared by omission. **Exception, learned on a real portal (2026-12-07):** `firstName`/`lastName` are sent only when they change, because HubSpot rejects *any* name in the PUT for a user who has not accepted the invitation yet (`400 Unable to update name: … USER_NOT_ON_ANY_HUBS`) — re-sending unchanged names blocked role and team changes for invited users. Renaming a pending user is impossible; the provider reports it as such (nothing changed). The API exposes no "pending" flag, so this cannot be checked at plan time.
- **Real-portal finding (2026-12-08):** HubSpot's user `PUT` never removes a secondary team — only additions take effect (wanted `[413]`, kept `[412 413]`). Removals therefore go through the Teams API: `DELETE /settings/teams/2026-09/{team}/members/{user}?type=EXTRA` after the PUT, which needs `settings.users.teams.write`. Original note follows.
- Team changes are **in-place**. The design note above used to say "no selective team-removal API → replace semantics", but the 2026-03 spec's PUT carries the full `secondaryTeamIds` array, and replacing a user is far more destructive (record ownership, invitation, seat) than a failed removal. The PUT sends the full desired set; the confirming read compares it to the plan, and if HubSpot did not drop a team the apply fails with the observed state persisted (decision #9) instead of an "inconsistent result" crash. `primary_team_id` must not also appear in `secondary_team_ids` (plan-time validation when both are known).
- `send_welcome_email` (opt, default `false`): create-time only. Later edits are ignored — no diff, no API call, no replace (re-inviting is not worth deprovisioning); the same convention as the `keepState*` plan modifiers. Defaulting to `false` keeps a `terraform apply` from emailing anyone unless asked.
- Computed: `id` (numeric user ID), `super_admin`, `role_ids` (list — HubSpot can attach more than one permission set; `role_id` is the primary one).
- Create: `POST`. On failure, a `GET ?idProperty=EMAIL` decides the message: if a user with that email already exists the error says to import it (decision #7: never auto-adopt). Then a confirming read by ID, which becomes state.
- Read: `GET …/{id}`; 404 ⇒ remove from state.
- Destroy: a **Super Admin** cannot be removed through the API — the provider refuses before calling HubSpot and suggests `terraform state rm` (decision #5: never fake success). Otherwise `DELETE …/{id}`, then a confirming read polled until the user is gone (404). Verified on a real portal (2026-12-07): after `DELETE`, `GET` by ID and by email answer 404 (unlike deleted lists).
- Import: `{userId}` or the user's email (anything containing `@` is looked up with `idProperty=EMAIL`). Import never sets `send_welcome_email` (it stays `false`).
- Real-portal note: creating a user may send an invitation and can consume a seat. The real-portal test uses `send_welcome_email = false`, no role (so no paid seat), and a `tf_acc_test_` email the sweeper recognizes; it needs the owner's explicit go-ahead before it is ever run.

#### `hubspot_team` (resource)
Backed by the Teams API (`/settings/teams/2026-09`, GA since the 2026-09 release). Scopes `settings.users.teams.read` + `settings.users.teams.write`. The `hubspot_team` data source stays, for teams managed elsewhere.

**Wire facts (2026-09 spec + guide):**
- Create `POST /settings/teams/2026-09 {name (req), members (req, may be []), parentTeamId?}` → 201 `{id, name, parentTeamId}`; `members[] = {userId, type: DEFAULT|EXTRA}` (DEFAULT = primary member, EXTRA = secondary).
- Read `GET …/{teamId}` → `{id, name, parentTeamId}`; list `GET …?limit&after`.
- Update `PATCH …/{teamId} {name, parentTeamId}`; `parentTeamId: null` removes the parent.
- Delete `DELETE …/{teamId}` → 204 ("removes the team and its associated data").
- Members: `GET …/{teamId}/members?limit&after` → `{results[{userId, type}], paging}`; add `POST …/members {userId, type}` or `…/members/batch {inputs[]}`; remove `DELETE …/members/{userId}?type=DEFAULT|EXTRA` (default `DEFAULT`).
- Membership is the same data as `hubspot_user.primary_team_id` / `secondary_team_ids` (a user has one primary team).

**Schema:**
- `name` (req, in place), `parent_team_id` (opt, in place; removing it sends `parentTeamId: null`), computed `id`.
- `primary_user_ids`, `secondary_user_ids` (opt sets of numeric user IDs), **each managed on its own**. **Null = unmanaged** (like `hubspot_dashboard.report_ids`): that membership type is left to HubSpot, SCIM or `hubspot_user` — setting only `primary_user_ids` never touches secondary members. **Set = authoritative:** the team has exactly those members of that type; others are removed. A user may not be in both sets (plan-time). Manage a given membership from **one side only** — either `hubspot_user` team attributes or `hubspot_team` member sets — or the two resources undo each other's changes; the docs say so on both resources.
- Writes: diff against HubSpot's current members (not prior state): `DELETE` each unwanted `(user, type)`, then one `members/batch` add for the missing ones; then a confirming read, and a membership HubSpot did not apply fails the apply with the observed members persisted (decision #9). Adding a user as primary member of this team moves them off their previous primary team — HubSpot keeps one primary team per user (**unverified**, the fake models it).
- Destroy: `DELETE` + confirming read until 404. Members lose the team (per the API); the users are untouched. Behaviour for a team that still has sub-teams is **unverified**; Terraform destroys a child `hubspot_team` before its parent anyway.
- Import: `{teamId}`; member sets stay null (unmanaged) until configured.
- Team IDs must agree with `/settings/v3/users/teams` (the data source, `hubspot_user`); the real-portal test reads the created team back through the data source to verify it.

#### `hubspot_team`, `hubspot_role` (data sources)
- Lookup by `id` xor exact `name`, with "not found" and "multiple matches" diagnostics (team and role names are not unique in HubSpot).
- `hubspot_team` exposes `id`, `name`, `user_ids` (primary members) and `secondary_user_ids`; `hubspot_role` exposes `id`, `name`, `requires_billing_write`.
- Roles are permission sets created in the HubSpot UI; a portal without any returns an empty list, so a name lookup fails with "not found" (a missing scope is a 403, reported as such).

### Records: `hubspot_crm_record` (the escape hatch)

For seed/reference records and CI fixtures only (decision #4: no typed record resources). One generic resource for every object type, backed by the CRM objects v3 API (`/crm/v3/objects/{objectType}`; date-versioned twin `/crm/objects/2026-03/{objectType}` has the same shapes).

**Wire facts (2026-03 spec + contacts guide):**
- Create `POST /crm/v3/objects/{type} {properties}` → 201 `{id, properties, createdAt, updatedAt, archived}`. Not idempotent; contacts with a duplicate email answer 409.
- Upsert `POST /crm/v3/objects/{type}/batch/upsert {inputs: [{idProperty, id: <value>, properties}]}` → 200 (or 207 with `errors[]`) `{status, results: [{id, new, properties}]}`. `idProperty` must be a property with unique values (`hasUniqueValue`), or `email` for contacts. Documented-idempotent, so the client may retry it.
- Read `GET …/{id}?properties=a,b` — a requested property that exists but has no value comes back as `null`; an unknown property is left out. Archived records answer 404 unless `archived=true`.
- Update `PATCH …/{id} {properties}`; an empty string clears a value.
- Archive `DELETE …/{id}` → 204 (recycle bin, restorable in the UI). GDPR erasure (contacts only): `POST /crm/v3/objects/contacts/gdpr-delete {objectId}` → 204, permanent.
- HubSpot normalizes some values (lowercased emails and domains, numbers, multi-select order). The provider therefore compares values with a small normalizer — exact, case-insensitive, numeric, and `;`-separated set equality — and keeps the configured spelling in state when HubSpot's value is equivalent.

#### `hubspot_crm_record`
- `object_type` (req, RequiresReplace): `contacts`, `companies`, `deals`, `tickets`, a custom object's `2-XXXX`/`p_name`, …
- `properties` (opt map of strings) and `sensitive_properties` (opt map of strings, `Sensitive`): the **managed** properties. Both maps are merged for the API; the second exists so that personal data is redacted from plan output and CI logs (it is still stored in state — see the state-security guide). A key may not appear in both. At least one property is required.
- **Only listed properties are managed.** Reads request only the managed keys, so edits to any other property never diff. Removing a key stops managing it and does **not** clear it in HubSpot; set it to `""` to clear it.
- `id_property` (opt, RequiresReplace): the unique property used for upsert identity (`email` for contacts, or a custom unique-value property). Its value must be among the managed properties (plan-time check). With `id_property` set, create **upserts**: an existing record with that value is updated and adopted rather than duplicated. This is the one deliberate exception to "never auto-adopt" (decision #7) and it is called out in the docs, with an apply-time warning when the record already existed, because destroying the resource then archives a record Terraform did not create. Changing the identity value forces replacement (it would be a different record). Without `id_property`, create is a plain `POST`.
- `gdpr_delete_on_destroy` (opt bool, default false): destroy permanently deletes the contact (GDPR) instead of archiving it. Contacts only (plan-time check).
- Computed: `id` (record ID, = `hs_object_id`).
- Read/Update/Create: confirming read by ID (strongly consistent — never search). After a write, a managed value HubSpot stored differently (not just normalized) fails the apply with HubSpot's value persisted, rather than an "inconsistent result" crash.
- Destroy: archive (or GDPR delete) + confirming read polled until 404.
- Import: `{objectType}/{recordId}`, or `{objectType}/{idProperty}/{value}` to look the record up by a unique property and set `id_property`. An import knows no managed keys yet, so the first plan writes the configured values once (an idempotent PATCH).
- Scopes: `crm.objects.{type}.read` + `.write` for the object type (`crm.objects.custom.*` for custom objects; tickets use the legacy `tickets` scope). Sensitive-data properties may need the `*.sensitive.*` scopes.
- Documented loudly: not for bulk data; every managed value (and the record ID) lands in state.

#### `hubspot_association`
A record-to-record edge for fixtures (contact ↔ company, deal ↔ company, custom-object rows …), with its association labels. Backed by Associations v4 record endpoints (`/crm/v4/objects/…`; date-versioned twin `/crm/objects/2026-03/…`).

**Wire facts (2026-03 spec + associations guide):**
- Unlabeled: `PUT /crm/v4/objects/{from}/{fromId}/associations/default/{to}/{toId}` (no body) creates the default association type of the pair.
- Labeled: `PUT /crm/v4/objects/{from}/{fromId}/associations/{to}/{toId}` with `[{associationCategory, associationTypeId}]` → 201. **Replaces** the pair's labels: "to replace the existing label, only include the new label … to append, include both".
- Read: `GET /crm/v4/objects/{from}/{fromId}/associations/{to}?limit=500&after=…` → `results[{toObjectId, associationTypes[{category, typeId, label}]}]`; the unlabeled default has `label: null`. Pages with `paging.next.after`.
- Remove specific labels: `POST /crm/v4/associations/{from}/{to}/batch/labels/archive {inputs:[{from:{id}, to:{id}, types:[{associationCategory, associationTypeId}]}]}` — removing the unlabeled default type removes every association of the pair.
- Remove the edge: `DELETE /crm/v4/objects/{from}/{fromId}/associations/{to}/{toId}` → 204, all types between the two records.
- Type IDs are **directional** (contact→company "Primary" = 1, company→contact "Primary" = 2), and `USER_DEFINED` IDs are portal-specific: CLAUDE.md gotcha.

**Schema:**
- `from_object_type`, `from_id`, `to_object_type`, `to_id` (req, RequiresReplace). One resource per directed record pair.
- `labels` (opt set of strings): association label **names** in the from→to direction, e.g. `"Primary"` (HubSpot-defined) or `"Decision maker"` (custom). They are resolved to type IDs by name against `GET /crm/v4/associations/{from}/{to}/labels` — never hard-coded, so one config works across portals. Null or empty = the plain unlabeled association. Unknown or ambiguous names fail **at plan time** when the object types are known (decision #6), listing the labels that exist.
- **Authoritative for the pair:** the labels on the edge are exactly `labels` (HubSpot's own PUT semantics are replace-all). Labels added in the UI show as drift and are removed on the next apply. Use one `hubspot_association` per record pair.
- Computed: `id` (`{from}/{fromId}/{to}/{toId}`), `type_ids` (set of the resolved, directional type IDs — handy for debugging and for other APIs).
- Create/Update: non-empty `labels` → labeled PUT with the full resolved set (replace); empty → the unlabeled PUT **only if the pair is not associated yet**, then remove any current labels via `batch/labels/archive` (never the default type). Confirmation needs **two consecutive clean reads ~1 s apart**; a label that comes back is archived again (≤ 3 times). Real-portal finding (2026-12-07): HubSpot restored an archived "Primary" right after the single read that confirmed its removal, nondeterministically (one of three runs), most likely racing with an unlabeled PUT on the existing pair. Labels HubSpot still does not apply fail the apply with the observed labels persisted.
- Read: page the from-record's associations to `to_object_type` and find `to_id`; missing edge or a 404 from-record ⇒ remove from state.
- Destroy: `DELETE` the pair (all association types between the two records — consistent with owning the pair), then a confirming read.
- Import: `{from_object_type}/{from_id}/{to_object_type}/{to_id}`; `labels` becomes the current labels.
- Scopes: `crm.objects.{type}.read` (+ `.write` to change) for **both** object types; label lookup needs the same.

### Pipeline rules: `hubspot_pipeline_rules`, `hubspot_pipeline_stage_permissions`

Backed by the Pipeline Rules API (`/crm/pipelines-rules/2026-09/{objectTypeId}/{pipelineId}`, GA since the 2026-09 release). Professional/Enterprise; approval stages Sales Hub Enterprise and deals only. Scopes (from the OpenAPI spec; the guide doesn't list them): `crm.pipelines.governance.read` / `.write` for rules, `crm.pipelines.stage_permissions.read` (+ `.write`, inferred — the write endpoint has no reference page) for stage permissions.

**Wire facts (2026-09 spec + guide):**
- `GET …/{objectTypeId}/{pipelineId}` → `{id: "{objectTypeId}-{pipelineId}", objectTypeId, pipelineId, governanceValidationRules, approvalStage?, createdAt, updatedAt}`.
- `governanceValidationRules = {noBackwardsMovementRule, noSkippingStagesRule, objectCreationRule}`, all three required. The first two are `{enabledForAllStages, pipelineStageIds[]}` (`enabledForAllStages: true` ⇒ `pipelineStageIds` must be empty); `objectCreationRule = {pipelineStageIds[]}` (empty = records may be created in any stage).
- `PUT …` `{governanceValidationRules (req), approval…}` → 200, **replaces the whole ruleset, approvals included**. `PATCH …` `{noBackwardsMovementRule?, noSkippingStagesRule?, objectCreationRule?, approvalStage?}` (rules at top level, not nested) → 200, full ruleset; omitted rules are unchanged. `DELETE …` → 204, removes validation **and approval** rules (stage permissions untouched).
- `GET …/stage-edit-permissions` → `{id, objectTypeId, pipelineId, stages[{pipelineStageId, label, permissionMode: OPEN|RESTRICTED, teamIds[], userIds[], superAdmin}], …}` — every stage, in display order. `PUT …/stage-edit-permissions {stages[{pipelineStageId, permissionMode, teamIds?, userIds?, superAdmin?}]}` (guide only). No DELETE.
- Approval rules: the spec calls the field `approvalStage` (one object), the guide `approvalStageRules` (an array). **Not managed in v1** (contradictory docs, Enterprise-only, a large `conditionalApprovalFilterBranch` schema); the provider never sends or removes them.
- **Verified on a real portal (2026-12-09, run 48290045513):** a pipeline without custom rules answers `GET` with **200 and an all-off ruleset** (`createdAt` 1970-01-01), not 404 — the provider's 404 path stays for safety; responses carry `approvalStage` (the spec's name, `null` when unset); a new pipeline's stages are all `OPEN`; `superAdmin: true` **cannot be combined** with `teamIds` / `userIds` (400 "Stage … cannot combine super admin access with team or user IDs") — `super_admin` means *Super Admins only*. **Still unverified:** whether `PUT stage-edit-permissions` resets stages it does not list (the provider always sends every stage); its exact scope.

**Shared keys:** `object_type` (RequiresReplace) — as in `hubspot_pipeline`: `deals`, `tickets` or a custom object's `2-XXXX` (mapped to `0-3` / `0-5` / unchanged for the API); `pipeline_id` (RequiresReplace), e.g. `hubspot_pipeline.sales.pipeline_id` or `default`. One resource per pipeline; import ID `{object_type}/{pipeline_id}` (decision #7). Stage IDs are sets (order is irrelevant), e.g. from `hubspot_pipeline.sales.stages[*].stage_id`.

#### `hubspot_pipeline_rules`
- `no_backwards_movement`, `no_skipping_stages` (opt single nested `{all_stages (opt bool, default false), stage_ids (opt set, default [])}`): unset = the rule is off. `all_stages = true` with `stage_ids` is a plan-time error (HubSpot rejects it); a block with neither is an error too (use no block).
- `creation_stage_ids` (opt set): the stages records may be created in; unset or `[]` = any stage.
- Authoritative for the three validation rules; approval rules are never touched.
- Create/Update: `PATCH` with all three rules (so approval rules survive); if the pipeline has no ruleset yet and `PATCH` answers 404, `PUT` the governance rules (there are no approvals to preserve). Response + confirming `GET` become state; a rule HubSpot did not apply fails the apply with its values persisted (decision #9).
- Read: `GET`; a 404 means either "no ruleset" or "no pipeline" — the provider then reads the pipeline (`/crm/v3/pipelines/{object_type}/{pipeline_id}`): gone ⇒ remove from state; present ⇒ all rules off.
- Destroy: **turns the three validation rules off** with a `PATCH` + confirming read. Not `DELETE`, which would also remove approval rules this resource doesn't manage.
- Plan time: stage IDs that are not stages of the pipeline fail (when the pipeline and IDs are known), listing the pipeline's stage IDs.

#### `hubspot_pipeline_stage_permissions`
- `restricted_stages` (opt map, key = stage ID): `{team_ids (opt set), user_ids (opt set), super_admin (opt bool, default false)}` → `RESTRICTED`. `super_admin = true` means **Super Admins only** and cannot be combined with teams or users (plan-time error; HubSpot rejects it). **Every stage not listed is `OPEN`**: the resource is authoritative for the pipeline's stage permissions; the PUT always lists every stage of the pipeline (read from `GET …/stage-edit-permissions`), so the result does not depend on how HubSpot treats omitted stages. An empty map makes every stage `OPEN`.
- A restricted stage with no teams, no users and `super_admin = false` is a plan-time error (nobody could edit it).
- Unknown stage IDs fail at plan time (when known), listing the pipeline's stages.
- Read: `GET`; RESTRICTED stages → map; 404 ⇒ pipeline gone ⇒ remove from state.
- Destroy: `PUT` every stage `OPEN` + confirming read.
- Teams and users: `hubspot_team.x.id`, `hubspot_user.x.id`, or the data sources.

### Currencies: `hubspot_company_currency`, `hubspot_currency` (+ `hubspot_currencies` / `hubspot_currency_codes` data sources)

Backed by the Multicurrency settings API (`/settings/currencies/2026-09`, GA; `/settings/currencies/2026-03` and `/settings/v3/currencies` serve the same shapes — all three are routed, verified 2026-12-08). Scopes `settings.currencies.read` (reads) and `settings.currencies.write` (writes). How many currencies a portal may have depends on its subscription.

**Wire facts (2026-09 spec + guide):**
- `GET /company-currency` → `{id, createdAt}` — `id` **is the currency code**. **Real-portal finding (2026-12-08):** on a portal that never set up multicurrency (a `DEVELOPER_TEST` portal with no additional currencies) it answers an **HTML 404** on every prefix, while `GET /account-info/v3/details` reports `companyCurrency: USD`. The provider therefore falls back to account-info's `companyCurrency` on a 404 (no extra scope needed). A `PUT` (even of the current value) creates the record — verified 2026-12-08. `PUT /company-currency {currencyCode}` → 200 `CompanyCurrency`. There is no "unset": a portal always has a company currency.
- `GET /codes` → `{results[{currencyCode, currencyName}]}` — the supported codes; no paging.
- `ExchangeRate = {id, fromCurrencyCode, toCurrencyCode, conversionRate (number), effectiveAt, createdAt, updatedAt, visibleInUI}`. `toCurrencyCode` is the company currency; `conversionRate` converts *from* the currency *to* the company currency.
- `POST /exchange-rates {fromCurrencyCode, conversionRate, effectiveAt?}` → 200 `ExchangeRate` — adds a currency, or adds a new (dated) rate for an existing one. `conversionRate > 0`, rounded to 6 decimals. **At most 1,000 rate creations per day** (single + batch).
- `GET /exchange-rates/current` → `{results[ExchangeRate]}` (no paging) — the current rate of each currency. `GET /exchange-rates?fromCurrencyCode&toCurrencyCode&limit&after` — history. `GET /exchange-rates/{id}`.
- `PATCH /exchange-rates/{id} {conversionRate}` → 200 `ExchangeRate` — changes that rate in place.
- `POST /exchange-rates/update-visibility {fromCurrencyCode, toCurrencyCode, visibleInUI}` → 204. **There is no delete**: hiding is the only way to remove a currency.
- With multiple currencies the company currency has a self-rate (`EUR→EUR = 1.0`) that the API cannot modify.
- Automatic exchange rates (a portal setting, UI-only): `GET /central-fx-rates/information` → `{centralExchangeRatesEnabled}`; `GET /central-fx-rates/unsupported-currencies` → codes automatic updates do not cover; `POST /central-fx-rates/add-currency {currencyCode}` → 200 `ExchangeRate` adds a currency whose rate HubSpot maintains. While the setting is on, manual rate writes for a supported currency are rejected; changing the company currency to an unsupported one turns the setting off.
- **Verified on a real portal (2026-12-08, runs 48079913229 / 48101988596):** `/exchange-rates/current` **lists hidden currencies** (`visibleInUI: false`); a rate change via `POST` adds a second dated rate record (history `0.0071` → `0.0072`, both kept); a hidden currency is re-added and shown again by the next create; `PUT /company-currency` with the current value creates the `company-currency` record (it answered 404 before, 200 with `createdAt` of the PUT afterwards) together with the self-rate. **Still unverified:** what changing the company currency to another code does to existing rates (the test portal keeps USD).

#### `hubspot_company_currency` (singleton)
- `currency_code` (req, 3 upper-case letters), updated in place with `PUT`. Computed `id` = `company_currency` (constant).
- Create **adopts the singleton**: it always exists, so create is the same `PUT` (the one place "never auto-adopt" does not apply — there is nothing else to adopt). A config change carries a plan **warning**: deal totals and reports are in the company currency, other currencies' rates are relative to it, and with automatic rates on an unsupported currency turns them off.
- Read: `GET`; `id` is the code. Never removed from state.
- Destroy: removes it from state with a **warning** and changes nothing in HubSpot (there is no unset; decision #5 — the warning says so rather than faking a delete).
- Import: `company_currency` (any ID is accepted and normalized).

#### `hubspot_currency`
- `currency_code` (req, RequiresReplace): one of `GET /codes`. Must not be the company currency (checked at create: its self-rate is fixed).
- `conversion_rate` (opt+computed string): how many units of the company currency one unit of this currency is worth, e.g. `"1.08"`. A string so that `0.1` never turns into float noise; validated as a positive decimal; **compared numerically after rounding to 6 decimals** (HubSpot rounds) — the configured spelling stays in state when HubSpot's value is equivalent.
- `automatic_rates` (opt bool, default `false`): HubSpot maintains the rate (automatic exchange rate updates). Exactly one of `conversion_rate` or `automatic_rates = true` (plan-time). Toggling it is in-place: it only decides whether Terraform manages the rate; there is no per-currency switch in the API.
- `visible` (opt+computed bool, default `true`): shown in HubSpot's currency settings; `false` hides the currency (in place, `update-visibility`).
- Computed: `id` (= `currency_code`), `exchange_rate_id`, `effective_at`, `to_currency_code` (the company currency the rate converts to).
- Plan-time checks (`ModifyPlan`, on create or when the rate/flag changes, provider configured): a manual `conversion_rate` for a currency that automatic updates own is rejected (`information` + `unsupported-currencies`); `automatic_rates = true` is rejected when the setting is off or the currency is unsupported.
- Create: read the current rates; a **visible** currency with that code already exists ⇒ error suggesting import (decision #7). Otherwise `POST /exchange-rates` (or `add-currency` with `automatic_rates`); if the result is hidden — re-adding a currency that a destroy hid — `update-visibility true`. Then a confirming read.
- Rate change: `POST /exchange-rates` — a **new rate effective now**; earlier rates stay in the history for the periods they covered. `PATCH /exchange-rates/{id}` would rewrite the current rate retroactively (conversions of the whole period it covered), so the provider never edits rates. Each change spends one of the 1,000 daily rate creations; an apply that does not change the rate writes nothing. `exchange_rate_id` / `effective_at` therefore change with every rate change.
- Read: `GET /exchange-rates/current`, matched by `fromCurrencyCode` (self-rate skipped). If the currency is not listed (hidden currencies may be absent), fall back to `GET /exchange-rates/{exchange_rate_id}`; 404 ⇒ remove from state. Mismatches after a write fail the apply with HubSpot's values persisted (decision #9).
- Destroy: **hide** (`update-visibility false`, `toCurrencyCode` from the rate) + confirming read until hidden. Documented in the destroy-semantics guide; records keep their currency values.
- Import: the currency code; `automatic_rates` stays `false`, `conversion_rate` becomes HubSpot's rate.
- A 429 with `policyName: DAILY` (the creation limit) is not retried (client rule) and is reported as such.

#### `hubspot_currencies`, `hubspot_currency_codes` (data sources)
- `hubspot_currency_codes`: `codes` list of `{code, name}` from `GET /codes`.
- `hubspot_currencies`: `company_currency`, `central_exchange_rates_enabled`, and `currencies` (list sorted by code, self-rate excluded) of `{currency_code, to_currency_code, conversion_rate, exchange_rate_id, effective_at, visible}` from `GET /exchange-rates/current`.

## 3. Data sources (ship early — they unlock references to unmanaged config)

`hubspot_property` / `hubspot_properties`, `hubspot_pipeline` (exposes `stages[]` with IDs — critical for referencing default-pipeline stages), `hubspot_object_schema`, `hubspot_owner` (by email), `hubspot_team`, `hubspot_role`, `hubspot_association_labels` (needed for HUBSPOT_DEFINED typeIds, e.g. primary company = 1), `hubspot_portal` (account-info: portal_id, time_zone). All name-based lookups need both "not found" and "multiple matches" diagnostics.

## 4. Cross-cutting decisions

- **HubSpot-defined defaults: adopt-via-import, never auto-manage.** Delete on an adopted non-deletable object returns a clear error offering `terraform state rm` — never fake success.
- **Partial failure:** one resource = one logical object; where a resource fans out into multiple writes (stages, options, memberships), apply in dependency order and **always persist state before returning error diagnostics** (framework: `resp.State.Set` even on error) so the next apply converges.
- **Rate limiting:** token-bucket ~100 req/10s default (tunable), reactive 429 backoff honoring `Retry-After`/policyName (`TEN_SECONDLY_ROLLING` retry, `DAILY` abort with actionable message), retry idempotent verbs on 5xx, never retry ambiguous non-idempotent POSTs (except documented-idempotent `batch/upsert`). Separate 5 req/s sub-limiter if search is ever used.
- **Provider config:**

```hcl
provider "hubspot" {
  access_token      = var.hubspot_token   # env HUBSPOT_ACCESS_TOKEN; sensitive
  use_hs_cli        = false               # env HUBSPOT_USE_HS_CLI; opt-in, unofficial, local runs only (see below)
  hs_cli_account    = "my-sandbox"        # env HUBSPOT_HS_CLI_ACCOUNT; CLI account name or ID, only with use_hs_cli
  developer_api_key = var.dev_key         # optional; webhook resources only
  base_url          = "https://api.hubapi.com"  # override for mocking
  rate_limit {
    max_requests_per_10s = 100
    max_retries          = 5
    retry_max_wait       = "60s"
  }
  default_purge_on_destroy = false
}
```

Validate token at Configure with `GET /account-info/v3/details` (cache `portal_id`). OAuth-app tokens out of scope for v1. Support provider aliases (multi-portal sandbox→prod promotion is the headline use case) with per-alias rate limiters.

- **HubSpot CLI login (`use_hs_cli`): shipped in 0.4 as an opt-in, unofficial convenience.**

  > ⚠️ **Not officially supported by HubSpot.** It is a convenient way to run Terraform or OpenTofu locally as yourself, and it can break without notice. Users and agents must use it with caution: whoever runs it acts as the logged-in person, with that person's HubSpot permissions.

  *What it does.* With `use_hs_cli = true` the provider reads the personal access key that `hs account auth` stores in `~/.hscli/config.yml`, exchanges it at `POST /localdevauth/v1/auth/refresh?portalId=…` for an access token, keeps the token in memory, and renews it five minutes before it expires (the CLI's own margin). `hs_cli_account` picks the account by name or ID and defaults to the CLI's default account. The client takes a `TokenSource`; a static `access_token` is a source that never changes.

  *Why it exists.* Creating a service key or private app takes a super admin, so teams end up sharing one long-lived `pat-` token for local runs. Per-user, short-lived credentials for interactive use are what AWS, Google and OWASP recommend, and other providers offer a CLI login for the same reason (azurerm: the Azure CLI "when running Terraform locally", a service principal in CI).

  *Why it needs caution.*
  - **No official support.** The exchange endpoint is the HubSpot CLI's own. It is absent from HubSpot's public API reference and appears only in the open-source `@hubspot/local-dev-lib`. HubSpot documents personal access keys as a credential "for the HubSpot CLI and local development tools". Its Developer Terms (§4.A.2) say undocumented interfaces are used at your own risk and that you must tell your users so, which is why the registry docs carry the warning.
  - **No precedent for the mechanism.** The providers we checked either ask the CLI for a token (azurerm, GitHub, Databricks) or read a documented credential format through the vendor's library (Google, AWS, Vault). azurerm used to parse the Azure CLI's token cache and replaced that with `az account get-access-token` in v1.20.0; the cache format later changed and broke tools that still read it. The HubSpot CLI has no command that prints a token, so that safer route is not available. The CLI's config file has already moved once (CLI 7.4.0).
  - **User-level token.** HubSpot rejects it on some account-level endpoints: the pipelines API answers 403. Only reads of account details, properties, property groups, custom object schemas and association labels are confirmed on a real portal.

  *Rules.*
  1. Opt-in only. Never a default, and never a silent fallback when no token is set.
  2. Local, interactive runs only. CI, releases and the real-portal tests stay on a `pat-` token. Hermetic tests cover the CLI login against the fake.
  3. `pat-` remains the reference mode. Every resource must work with it, and nothing may depend on a CLI login.
  4. Precedence: the provider block wins over the environment. `access_token` in the block beats `HUBSPOT_USE_HS_CLI`. `use_hs_cli = true` next to `access_token` in the block is a conflict error. `use_hs_cli` beats `HUBSPOT_ACCESS_TOKEN`. `HUBSPOT_HS_CLI_ACCOUNT` is ignored unless the CLI login is in use, while `hs_cli_account` in the block without `use_hs_cli` is an error.
  5. The key and its tokens are never logged, never written to state, and never quoted in errors. HubSpot's error text is not quoted either, because it can echo part of a credential. The CLI's config is never written.
  6. The key is exchanged at Configure, so an expired or revoked login fails there and names `hs account auth`.
  7. The "CLI login limitations" section of the authentication guide is part of the feature. Keep it current when behaviour or verified coverage changes.

  *Known gaps (follow-ups).*
  - The key is sent to whatever `base_url` is set. Pin the exchange to HubSpot's own host.
  - The exchange has no retry, rate limiting or timeout of its own, and a 401 from a token revoked early does not trigger a refresh.
  - Only `~/.hscli/config.yml` is read. The CLI also honours `HUBSPOT_CONFIG_PATH` and legacy `hubspot.config.yml` files; the provider does not.
  - Most resources are unverified with a CLI-login token.
  - Revisit the whole mechanism if HubSpot ships a supported way for other tools to obtain a token.

  *Sources.* HubSpot: [personal access keys](https://developers.hubspot.com/docs/developer-tooling/local-development/hubspot-cli/personal-access-key), [Developer Terms](https://legal.hubspot.com/developer-terms), [`hubspot-local-dev-lib`](https://github.com/HubSpot/hubspot-local-dev-lib). Precedent: [azurerm Azure CLI guide](https://github.com/hashicorp/terraform-provider-azurerm/blob/main/website/docs/guides/azure_cli.html.markdown), [azurerm PR #2387](https://github.com/hashicorp/terraform-provider-azurerm/pull/2387), [MSAL-based Azure CLI](https://learn.microsoft.com/en-us/cli/azure/msal-based-azure-cli). Credential guidance: [AWS IAM best practices](https://docs.aws.amazon.com/IAM/latest/UserGuide/best-practices.html), [OWASP Secrets Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Secrets_Management_Cheat_Sheet.html).

## 5. Delete semantics summary

| Resource | Destroy behavior |
|---|---|
| property | archive (auto-purge ~90d; name locked meanwhile) |
| object schema | soft-delete; hard delete only at 0 records |
| list | delete (restorable 90d; still readable with `deletedAt`) + confirming read |
| pipeline | true delete, guarded by validateReferencesBeforeDelete |
| association label | true delete (strips label from all records) |
| webhook subscription | true delete |
| dashboard | archive (restorable) + confirming read |
| report | archive (restorable) + confirming read; imported reports too — use a `removed` block to release without archiving |
| user | deprovision (`DELETE`) + confirming read; Super Admins refused with a `terraform state rm` hint |
| team | delete (`DELETE`) + confirming read; members lose the team, users untouched |
| crm_record | archive (restorable) + confirming read; `gdpr_delete_on_destroy` permanently deletes contacts |
| association (record edge) | remove every association type between the two records + confirming read; records untouched |
| currency | **hide** (`visibleInUI=false`, no delete API) + confirming read; re-adding un-hides it |
| company currency | removed from state only (a portal always has one) — warning |
| pipeline rules | validation rules turned off (`PATCH`) + confirming read; approval rules untouched |
| pipeline stage permissions | every stage set back to `OPEN` + confirming read |
