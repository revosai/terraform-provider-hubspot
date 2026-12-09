# Changelog

## 0.5.0 (Unreleased)

FEATURES:

* **New Resource:** `hubspot_user` — provision HubSpot users and manage their names, role and team assignment. Only configured attributes are managed: attributes left out take HubSpot's value and are never written, so users partly managed by SCIM or the HubSpot UI can be adopted safely. Changing `email` replaces the user (with a plan-time warning); `send_welcome_email` is create-time only and defaults to `false`; destroy removes the user and confirms it is gone; Super Admins are refused at plan time with a `state rm` hint; import by user ID or email. HubSpot only renames users who have accepted their invitation: renaming a pending user fails with an explanation, while role and team changes work for pending users too. HubSpot's user update cannot remove a secondary team, so removals go through the Teams API (needs `settings.users.teams.write`)
* **New Resource:** `hubspot_crm_record` — the deliberately generic escape hatch for seed data and test fixtures: one CRM record of any object type. Only the listed properties are managed (edits to any other property are never drift; removing a key stops managing it); `sensitive_properties` redacts personal data from plan output; with `id_property` creation is an upsert that adopts an existing record (with a warning) and changing the identity value replaces the record; HubSpot's value normalization (case, number format, multi-select order) is not drift; destroy archives, or permanently deletes contacts with `gdpr_delete_on_destroy`; import by `{object_type}/{record_id}` or `{object_type}/{id_property}/{value}`
* **New Resource:** `hubspot_association` — the association between two CRM records, for fixtures, with labels given by name: the provider resolves them to the portal's directional type IDs (USER_DEFINED IDs differ per portal), and unknown, ambiguous or wrong-direction names fail at plan time. The resource owns the record pair: labels added in HubSpot are drift and are removed; destroy removes every association between the two records; import by `{from_object_type}/{from_id}/{to_object_type}/{to_id}`
* **New Guide:** "Sensitive data in state" — which resources store personal data in state, what `sensitive_properties` does and does not protect, encrypted backends (including OpenTofu state encryption), and handling erasure requests
* **New Resource:** `hubspot_team` — create, rename and delete teams and nest them under a parent team (`parent_team_id`), via HubSpot's Teams API. Membership is optional and each set is managed on its own: with `primary_user_ids` / `secondary_user_ids` unset, membership is left to HubSpot, SCIM or `hubspot_user`; when set, the team has exactly those members. Manage each membership from one side only (here or on `hubspot_user`). Destroy deletes the team; import by team ID
* **New Data Source:** `hubspot_team` — look up a team by ID or exact name, with its primary and secondary member user IDs
* **New Resource:** `hubspot_pipeline_rules` — a pipeline's validation rules (Pipeline Rules API): `no_backwards_movement` and `no_skipping_stages` (all stages or specific ones) and `creation_stage_ids`. Authoritative for the three rules; approval rules (Sales Hub Enterprise) are never changed. Unknown stage IDs fail at plan time; destroy turns the rules off; import by `{object_type}/{pipeline_id}`
* **New Resource:** `hubspot_pipeline_stage_permissions` — who may edit records in each stage of a pipeline: `restricted_stages` keyed by stage ID with teams, users and Super Admins; every other stage is open. Destroy opens every stage; import by `{object_type}/{pipeline_id}`
* **New Resource:** `hubspot_currency` — an additional account currency with either a manual `conversion_rate` (a decimal string compared numerically after HubSpot's 6-decimal rounding; a change adds a new dated rate, so the rate history is kept) or `automatic_rates = true` (HubSpot maintains the rate), plus `visible`. With automatic exchange rate updates on, a manual rate for a covered currency fails at plan time. HubSpot cannot delete currencies: destroy hides the currency, and creating it again shows it again; an existing visible currency must be imported (by currency code)
* **New Resource:** `hubspot_company_currency` — the portal's company currency, a singleton: create adopts and sets it, changes are in place with a plan-time warning, destroy only removes it from state (with a warning); import as `company_currency`
* **New Data Source:** `hubspot_currencies` — the company currency, whether automatic exchange rates are on, and every currency's current rate
* **New Data Source:** `hubspot_currency_codes` — every currency code HubSpot supports, with its name
* **New Data Source:** `hubspot_role` — look up a role (permission set) by ID or exact name, including whether it carries a paid seat (`requires_billing_write`)

BUG FIXES:

* resource/hubspot_pipeline: creating a pipeline without `display_order` failed on the real API (`400 … required fields were not set: [displayOrder]`); the pipeline now goes after the existing ones
* resource/hubspot_pipeline_stage_permissions: `super_admin = true` means Super Admins only; combining it with `team_ids` or `user_ids` is now a plan-time error (HubSpot rejected it at apply time)


## 0.4.0 (December 3, 2026)

FEATURES:

* provider: `use_hs_cli` authenticates as the developer logged in with the HubSpot CLI (`hs account auth`), exchanging the CLI's personal access key for short-lived access tokens; `hs_cli_account` picks the CLI account (`HUBSPOT_USE_HS_CLI`, `HUBSPOT_HS_CLI_ACCOUNT`). Meant for local runs only: the key exchange is an undocumented HubSpot endpoint, `hubspot_pipeline` still needs a service key, and most resources are unverified with a CLI login (see "CLI login limitations" in the authentication guide)
* **New Resource:** `hubspot_list_membership` — manage the membership of a `MANUAL` or `SNAPSHOT` list as an authoritative set of record IDs (fixtures and small curated lists). Diffs are computed against HubSpot's current membership, so records added in the UI show as drift; `DYNAMIC` and missing lists are rejected at plan time; record IDs that do not exist are reported by ID; destroy removes only the managed records; import by list ID

BUG FIXES:

* `hubspot_list`: a list deleted outside Terraform (e.g. in the HubSpot UI) is now detected. HubSpot keeps serving a deleted list with `deletedAt` set while it is restorable, so refresh used to keep it in state and never plan a re-create. Destroy now also confirms the list is reported as deleted
* `hubspot_property_group`: a refresh shortly after creating a group no longer drops it from state. HubSpot's group reads are eventually consistent and can briefly return 404 for a group that exists; the provider took that as an out-of-band deletion and planned a re-create, which failed with `409 GROUP_EXISTS` and left the group unmanaged. A 404 is now confirmed over up to 4 reads before the group is treated as deleted, so detecting a real deletion takes a few seconds longer
* `hubspot_workflow`: updating a workflow shortly after creating it no longer fails with `404 Existing CRM object not found for flowId: … during update request`. The Automation v4 beta can briefly reject a PUT to a freshly created flow even though a GET of the same flow succeeds; the update now retries GET-then-PUT up to 4 times with a short backoff. A 404 on the GET itself is not retried and is reported as before

NOTES:

* provider: building from source now requires Go 1.26 (the `go.mod` directive was raised by the `golang.org/x/time` 0.16.0 update). The published release binaries are unaffected

## 0.3.1 (October 13, 2026)

BUG FIXES:

* `hubspot_dashboard`, `hubspot_report`, `hubspot_dashboard(s)` / `hubspot_report(s)` data sources: request the optional response sections (`permissions`, `tags`, `widgets`) as repeated `properties` query parameters, as the Reporting API requires. The comma-joined form sent by 0.3.0 made HubSpot omit all of them, so `report_ids` widget membership could never be verified (apply failed with "shows reports [] but the configuration wants …") and `permissions`, `tags` and `widgets` read back empty

## 0.3.0 (October 12, 2026)

FEATURES:

* **New Resource:** `hubspot_dashboard` — manage reporting dashboards via the Analytics Reporting API **beta**: name/description/owner/business unit, `permissions` (`PRIVATE`/`EVERYONE_VIEW`/`EVERYONE_EDIT`/`SPECIFIC` with user/team view & edit grants), exact widget membership through `report_ids` (null = widgets left unmanaged), create-time cloning (`clone_from_dashboard_id`, `clone_reports`); read-only `widgets` layout and `tags`; destroy archives (restorable); import by dashboard ID
* **New Resource:** `hubspot_report` — manage reports via the Analytics Reporting API **beta**: created by cloning a UI-built template (`source_report_id`; the API has no from-scratch create), metadata and `permissions` managed in place, existing reports adoptable via import; destroy archives (restorable)
* **New Data Source:** `hubspot_dashboard` / `hubspot_report` — look up by ID or exact name (incl. archived), exposing every API field plus `raw_json`, a canonical snapshot (sorted keys, view-tracking fields stripped) for committing reporting configuration to git
* **New Data Source:** `hubspot_dashboards` / `hubspot_reports` — search with owner/tag/business-unit/dashboard/archived filters, fully paginated, each item with `raw_json`
* **New Guide:** "Reporting as code" — managing dashboards and reports, adopting an existing portal with `import` + `-generate-config-out`, and full-fidelity snapshots of reporting configuration (Terraform and OpenTofu)

## 0.2.0 (August 19, 2026)

FEATURES:

* **New Resource:** `hubspot_workflow` — manage workflows via the Automation v4 **beta** API: raw `flow_json` graph compared semantically (absorbs server-injected defaults), `revisionId` optimistic locking handled GET-then-PUT (concurrent UI edits never strand an apply), `flow_type`/`object_type_id` RequiresReplace, `enabled` defaults to off, import by flow ID
* **New Data Source:** `hubspot_workflow` — look up a workflow by flow ID or exact name (ambiguous names error); exposes the complete flow definition JSON for point-in-time backups

## 0.1.0 (July 24, 2026)

BUG FIXES:

* `hubspot_object_schema`: absorb HubSpot's stale schema-read cache. `GET /crm/v3/schemas/{id}` is served from a load-balanced cache whose nodes lag writes by minutes, so single reads flip-flop between the current schema and a pre-write snapshot (e.g. `primary_display_property` reverting to `hs_object_id` right after create). Reads now re-sample until one agrees with the last-written state (genuine out-of-band drift is still reported from the freshest read), creates/updates wait until the write is visible, and imports keep the freshest of several sampled reads.

FEATURES:

* **New Provider:** `hubspot` — manage HubSpot portal configuration (config plane, not CRM records) as code
* **New Resource:** `hubspot_property_group` — manage CRM property groups (create/update/import; replace on `object_type`/`name` change)
* **New Resource:** `hubspot_property` — manage CRM object properties incl. enumeration options (list order = display order), archive-on-destroy with name-purgatory error handling, `{object_type}/{name}` import
* **New Resource:** `hubspot_pipeline` — manage deal/ticket/custom-object pipelines with inline stages (matched by `stage_id` so reorders/renames are in-place updates), string-typed deal-stage probabilities, `validateReferencesBeforeDelete` on destroy, `{object_type}/{pipeline_id}` import
* **New Resource:** `hubspot_object_schema` — manage custom object definitions (Enterprise): labels, display/required/searchable properties, create-time bootstrap properties and associations, `name` RequiresReplace, `force_delete`-gated two-phase (archive-then-purge) destroy, import by `object_type_id`
* **New Resource:** `hubspot_association_label` — manage custom association labels (Associations v4), paired (`inverse_label`) or unpaired; `name` is write-only/RequiresReplace (not returned by HubSpot), paired↔unpaired flips RequiresReplace, `{from_object_type}/{to_object_type}/{type_id}` import
* **New Resource:** `hubspot_list` — manage `MANUAL`/`DYNAMIC`/`SNAPSHOT` CRM lists (Lists v3), definition only (membership never tracked); `filter_branch` JSON is compared semantically to absorb server-injected defaults; SNAPSHOT filter edits RequiresReplace; archive-on-destroy (restorable 90 days), import by list id
* **New Data Source:** `hubspot_property` — read any property (including HubSpot-defined defaults) by object type and name
* **New Data Source:** `hubspot_properties` — list every property on an object type (archived excluded unless `include_archived`), for HCL-side filtering (e.g. custom-only)
* **New Data Source:** `hubspot_owner` — look up a CRM owner by email or owner ID
* **New Data Source:** `hubspot_portal` — the authenticated portal's ID and account defaults
* **New Data Source:** `hubspot_pipeline` — read a pipeline and its stages by `object_type` and `pipeline_id`
* **New Data Source:** `hubspot_object_schema` — resolve a custom object's portal-specific `object_type_id` by name
* **New Data Source:** `hubspot_association_labels` — list association labels between an object-type pair (resolve portal-specific `type_id`s by name)

NOTES:

* Documentation & repository hygiene: registry guides (authentication/scopes, getting-started, destroy semantics), import examples for all resources, README badges, and community-health files (`CODE_OF_CONDUCT.md`, `SECURITY.md`, `SUPPORT.md`, `RELEASING.md`, issue/PR templates, `CODEOWNERS`, Dependabot). CI now validates and spell-checks generated docs.
* Documentation: new sandbox→production promotion guide (workspaces/aliases, portal-specific ID rules, portal guard); product-tier requirements table in the authentication guide; env-var table on the provider index; import examples and getting-started now show OpenTofu (`tofu`) alongside Terraform. CI gains a schema description-coverage gate (`make check-descriptions`).
