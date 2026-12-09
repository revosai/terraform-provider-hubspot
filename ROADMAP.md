# Roadmap

The public roadmap for `terraform-provider-hubspot`. Order reflects admin
pain and API readiness; timelines are intentionally absent — phases ship
when they're done. Engineering detail behind each phase lives in
[`dev-docs/ROADMAP.md`](./dev-docs/ROADMAP.md).

_API statuses last verified against HubSpot's developer docs and changelog
(through the November 2026 Rollup): **2026-12-04**._

## API stability policy

**Beta HubSpot APIs are in scope.** A public-beta API (e.g. Automation v4
for workflows) is enough to build a resource on. Guardrails: the resource is
documented as beta-backed, uses a raw-JSON schema where the API surface is
still moving, and absorbs upstream changes in minor releases while marked
beta. Only the complete absence of a public API puts a feature out of scope.

## Status

### ✅ Shipped (v0.1 — "properties as code")

| Resource | Notes |
|---|---|
| `hubspot_property_group` | Full lifecycle + import |
| `hubspot_property` | All field types, ordered enumeration options, archive-aware destroy, name-purgatory handling, import |

### ✅ Shipped: data sources

`data.hubspot_property`, `data.hubspot_properties` (list),
`data.hubspot_owner`, `data.hubspot_portal`, `data.hubspot_pipeline`,
`data.hubspot_object_schema`, `data.hubspot_association_labels` (list) — the
read-only glue that lets configurations reference HubSpot-defined and unmanaged
objects, and resolve portal-specific IDs (custom-object `2-XXXX`, association
`type_id`) by name.

### 🔜 Next: service keys & further data sources

**Improved service key usage.** HubSpot Service Keys (public beta since
Feb 2026) are the designated successor to legacy private apps for
data-only integrations — same `pat-…` bearer format, so the provider
already accepts them transparently via `access_token`/`HUBSPOT_ACCESS_TOKEN`.
Planned improvements:

1. Documentation-first: recommend service keys (Development → Keys →
   Service keys) over legacy private apps in the auth guide, README, and
   provider description; document the caveats (beta, scopes capped at the
   creating user's permissions, no webhooks — app credentials remain
   required for webhook resources).
2. Migrate CI test credentials to a service key to gain 7-day-grace
   rotation and per-key request logs.
3. When HubSpot ships a service-key management API (creation and rotation
   are still UI-only and service keys are still in public beta as of
   2026-12-04): evaluate `hubspot_service_key` resource/data source and
   ephemeral-resource support (short-lived credential handling).
4. Re-evaluate defaults at service-key GA.

HubSpot disabled creating **new legacy private apps** on 2026-09-28 (new
accounts) and 2026-10-26 (existing accounts); existing private-app tokens
keep working. For a new credential, a service key is now the path.

### ⚠️ Next: migrate to HubSpot's date-based API paths

HubSpot is retiring numbered API versions. Endpoints under `/v1/`–`/v3/`
become **unsupported after September 2027**, and `v4` endpoints on
**2027-03-30**; "unsupported" means no further bug or security fixes.
The provider calls `/crm/v3/...` (properties, groups, pipelines, schemas,
lists), `/crm/v4/...` (association labels) and `/automation/v4/flows`
(workflows), so every resource needs to move to the date-based paths (e.g.
`/crm/properties/2026-09`, `/crm/pipelines/2026-09`). HubSpot advises
migrating straight to date-based paths and promises per-endpoint replacement
docs with its March 2027 release. `hubspot_workflow` is the most urgent
(see Phase 4).

All read-only glue data sources have now shipped (see above), including the
Phase 2 additions (pipeline, object schema, association labels).

### ✅ Shipped: HubSpot CLI login for local runs (v0.4, unofficial)

`use_hs_cli` lets a developer run Terraform or OpenTofu locally as the user
logged in with the HubSpot CLI (`hs account auth`), instead of sharing a
`pat-…` token.

**This is a convenience, not an officially supported HubSpot integration
path.** It relies on the CLI's undocumented key-exchange endpoint and can
break without notice. HubSpot does not accept its user-level token on every
API (`hubspot_pipeline` needs a service key), and most resources are
unverified with it. Users and agents should use it with caution and for local
runs only; CI and automation stay on a service key. See "CLI login
limitations" in the authentication guide.

Follow-ups: restrict the key exchange to HubSpot's own host, add retries and
a timeout to the exchange, and verify the remaining resources with a CLI
login.

### Phase 2 — schema plane complete (v0.3)

| Resource | Backing API | Status |
|---|---|---|
| `hubspot_pipeline` (deals/tickets/custom, stages inline) | Pipelines v3 | ✅ shipped |
| `hubspot_object_schema` (custom objects) | Schemas v3 (Enterprise) | ✅ shipped |
| `hubspot_association_label` (paired/unpaired labels) | Associations v4 | ✅ shipped |
| Data sources: pipeline, object schema, association labels | — | ✅ shipped |

### Phase 3 — lists + webhooks (v0.5)

| Resource | Backing API | Status |
|---|---|---|
| `hubspot_list` (dynamic/static/snapshot, JSON filter tree) | Lists v3 | ✅ shipped |
| `hubspot_list_membership` (static lists, fixtures; authoritative record IDs) | Lists v3 | ✅ shipped |
| Webhooks — scope under review (see below) | Webhooks Journal management API / legacy app webhooks | ⏸ re-scoping |

The original webhooks plan (`hubspot_webhook_settings`,
`hubspot_webhook_subscription` on Webhooks v3 with a developer API key) is
on hold. HubSpot's v3 webhooks API, and its date-based successor
`/app-webhooks/2026-09`, work only for **legacy public apps**, which become
unsupported in September 2027. Apps on HubSpot's new developer platform
declare push webhooks in project files (`*-hsmeta.json`), outside any API.
The forward-looking option is the **Webhooks Journal subscription API**
(`/webhooks-journal/subscriptions/2026-09`). It needs a new provider
credential: an app's OAuth client-credentials token, neither a `pat-` token
nor a developer API key. It also has no update endpoint.

### Phase 4 — workflows (v0.6, beta API)

Workflows as code via the Automation v4 **beta** API — the single loudest
HubSpot admin pain (backup, rollback, sandbox→production promotion of
automation).

| Resource | Backing API | Status |
|---|---|---|
| `hubspot_workflow` (raw JSON flow graph, `revisionId` optimistic locking) | Automation v4 (**beta**) | ✅ shipped |
| `data.hubspot_workflow` (lookup by flow ID or exact name) | Automation v4 (**beta**) | ✅ shipped |
| Migrate `hubspot_workflow` to the Automation Workflows API | Workflows `2027-03-beta` (**beta**) | ⚠️ needed before 2027-03-30 |

HubSpot's new **Automation Workflows API** (`/automation/workflows/2027-03-beta/workflows`,
public beta since the 2026-09 release) "replaces the legacy v2, v3, and v4
workflow read and write endpoints". `v4` endpoints lose support on
2027-03-30. The new API has a different flow shape (`triggerCriteria`,
`startActionId`, flat `actions`), a separate async publish step,
archive-via-update instead of `DELETE`, a validate endpoint, revision
history, and granular scopes (`workflows.read/.write/.publish/.delete`
instead of `automation`). A batch endpoint maps legacy (v3) workflow IDs to
the new flow IDs.

### Reporting — dashboards & reports (v0.3, beta API)

Reporting configuration as code via the Analytics Reporting API **beta**
(`/analytics/reporting/2027-03-beta`, released September 2026; each portal
opts in via a product update). The API manages report and dashboard
*metadata*, permissions and dashboard widgets — it does not expose a report's
configuration (query, visualization), so reports are created by cloning a
UI-built template.

| Resource | Backing API | Status |
|---|---|---|
| `hubspot_dashboard` (permissions, widget membership via `report_ids`, clone, archive-on-destroy) | Analytics Reporting (**beta**) | ✅ shipped |
| `hubspot_report` (clone from a template report, metadata + permissions, archive-on-destroy) | Analytics Reporting (**beta**) | ✅ shipped |
| `data.hubspot_dashboard(s)`, `data.hubspot_report(s)` (lookup/search + `raw_json` snapshots for git) | Analytics Reporting (**beta**) | ✅ shipped |
| Reporting tags (create/rename/delete tags; tag ↔ report/dashboard associations, max 5 per asset) | Analytics Reporting (**beta**) `/tags` | 🔓 unblocked — candidate |
| Report configuration (query/visualization) as code | none — the beta "does not yet support a report's configuration" | ⏳ blocked on HubSpot |
| Widget positioning | none — layout is read-only; added widgets are appended | ⏳ blocked on HubSpot |

`2027-03-beta` is still the newest Reporting API version (verified
2026-12-04).

### Phase 5 — people + escape hatch (v0.7)

| Resource | Notes |
|---|---|
| `hubspot_user` | ✅ shipped — provisioning, names, role/team assignment; only configured attributes are managed (safe alongside SCIM); destroy removes the user, Super Admins refused |
| `data.hubspot_team`, `data.hubspot_role` | ✅ shipped — lookup by ID or exact name. Roles are read-only in HubSpot's API |
| `hubspot_team` (resource) | ✅ shipped — create, rename, nest (`parent_team_id`) and delete teams via the Teams API (`/settings/teams/2026-09`, GA), with optional authoritative primary/secondary membership; the data source stays for teams managed elsewhere |
| `hubspot_crm_record` | ✅ shipped — deliberately generic escape hatch for seed/fixture records (upsert by unique property; manages only listed properties; redacted `sensitive_properties`; GDPR delete for contacts). Not a replacement for typed record resources — see the README FAQ |
| "Sensitive data in state" guide | ✅ shipped — what lands in state, redaction, encrypted backends (incl. OpenTofu state encryption), erasure requests |
| `hubspot_association` | ✅ shipped — record-to-record edges for fixtures; labels by name (portal-specific type IDs resolved at plan time), authoritative per record pair |

### Currencies (shipped)

Multi-currency configuration as code via the Multicurrency settings API
(`/settings/currencies/2026-09`, GA): the company currency, additional
account currencies with manual or automatic exchange rates, and their
visibility. Scopes: `settings.currencies.read` (read) and
`settings.currencies.write` (manage).

| Resource / data source | Notes | Status |
|---|---|---|
| `hubspot_company_currency` | Singleton: the currency used for deal totals and reports (`PUT /company-currency`). Destroy leaves the currency unchanged (there is no "unset") and says so | ✅ shipped |
| `hubspot_currency` | An additional account currency keyed by `currency_code`, with either a manual `conversion_rate` (to the company currency, up to 6 decimals) or automatic rates (`central-fx-rates/add-currency`), plus `visible`. **Destroy hides the currency**: HubSpot has no delete endpoint, and the provider says so rather than faking a delete | ✅ shipped |
| `data.hubspot_currency_codes` | HubSpot's supported currency codes and names | ✅ shipped |
| `data.hubspot_currencies` | The company currency and the current exchange rates (with IDs), incl. whether automatic rates are on | ✅ shipped |

Constraints handled: with *automatic exchange rate updates* turned on,
manual rates for supported currencies are rejected (checked at plan time via
`central-fx-rates/information`); a rate change adds a new dated rate record,
so the rate history is kept and never edited; the company currency's
self-rate (e.g. EUR/EUR = 1.0) is read-only and cannot be a
`hubspot_currency`; at most 1,000 rate creations per day (reported, not
retried); the number of currencies depends on the subscription.

### Phase 6 — v1.0 hardening

Import round-trip and upgrade-state test gates, plan-modifier audit,
rate-limit soak test, full registry documentation (per-resource scopes,
destroy-semantics table, promotion guide), and publication to **both** the
Terraform Registry and the OpenTofu Registry.

### Post-1.0 candidates

Forms (new editor), typed workflow action blocks,
typed list filter blocks, options management on HubSpot-defined enums,
webhooks journal subscriptions, CMS-domain data sources.

**Newly unblocked (HubSpot shipped an API since this roadmap was written,
verified 2026-12-04).** These are candidates awaiting prioritisation, not
commitments:

| Candidate | Backing API | Status | Tier |
|---|---|---|---|
| Pipeline rules (no backwards moves, no skipped stages, allowed creation stages, deal approval stages) and per-stage edit permissions (teams/users) | Pipeline Rules `/crm/pipelines-rules/2026-09` | **GA** (2026-09 release) — **shipped** as `hubspot_pipeline_rules` (validation rules) and `hubspot_pipeline_stage_permissions`; approval rules not yet managed (the spec and guide disagree on their shape) | Pro/Enterprise; approval stages Sales Hub Enterprise |
| Team management (create/rename/delete, nesting, primary/secondary members) | Teams `/settings/teams/2026-09` | **GA** (2026-09 release) — **shipped** as the `hubspot_team` resource (Phase 5) | not stated |
| Seat assignment on users (`seatNames`) | User API `/settings/users/2026-09` | **GA** (2026-09 release) | not stated |
| Lead scoring scores (fit/intent criteria groups, draft → publish) | Lead Scoring `/marketing/lead-scoring/2027-03-beta` | **beta** | could not confirm |
| Reporting tags | Analytics Reporting `2027-03-beta` | **beta** | as the Reporting beta (per-portal opt-in) |
| Forms (new editor) | Marketing Forms (date-based beta) | **beta** (2026-09 release); `/marketing/v3/forms` still works but is a legacy path | not stated |
| Currencies/FX rates | Multicurrency `/settings/currencies/2026-09` | GA — **shipped** (see "Currencies") | not stated |
| Typed workflow action blocks | Workflows `action-types` catalogue (typed input-field definitions) | **beta** — a discoverable catalogue, not yet a stable per-action schema | not stated |

## Out of scope — HubSpot has no public API

These become roadmap candidates the moment HubSpot ships an API; today they
cannot be managed by any provider. Re-checked 2026-12-04; rows that HubSpot
has since opened up moved to "Newly unblocked" above:

| Feature | API status |
|---|---|
| Conditional stage properties (required per pipeline stage) | None — [most-requested gap](https://community.hubspot.com/t5/HubSpot-Ideas/Expose-conditional-stage-properties-via-API/idi-p/1011599) |
| Stage colors, pipeline-level team access | UI-only (pipeline *rules* and per-stage edit permissions now have an API — see above) |
| Field-level property permissions | UI-only (not enforced on API writes) |
| Duplicate/dedupe rules | Read-only beta (Data Quality API, `2027-03-beta`: duplicates and custom rules readable, not writable) |
| Rollup property creation | UI-only (read-only via API) |
| Saved views / index-page filters | None (use `hubspot_list` instead) |
| Role (permission set) creation | Read-only API → data source (teams and seats now have write APIs — see above) |
| Private apps / service keys & scopes | UI-only (the provider's own out-of-band credential) |
| Private-app webhook subscriptions | UI / project files only (the Webhooks Journal API needs an app's client-credentials token) |
| Email sending domains (DKIM/SPF/DMARC) | None |
| Brands (formerly business units), tracking/consent settings | Brands read-only; tracking/consent client-side JS only |

## Input welcome

If a phase ordering doesn't match your needs, or HubSpot ships an API for
something in the out-of-scope table, please open an issue.
