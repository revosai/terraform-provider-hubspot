---
page_title: "Authentication and scopes"
subcategory: ""
description: |-
  How to authenticate the HubSpot provider and which scopes each resource needs.
---

# Authentication and scopes

The provider authenticates with a single `pat-…` bearer token supplied as the
provider's `access_token` argument or, preferably, via the
`HUBSPOT_ACCESS_TOKEN` environment variable. A token set explicitly in
configuration takes precedence over the environment variable.

```shell
export HUBSPOT_ACCESS_TOKEN="pat-..."
```

```terraform
provider "hubspot" {
  # access_token is read from HUBSPOT_ACCESS_TOKEN when omitted.
}
```

## Service key vs. private app

Two credential types work identically — both are `pat-…` bearer tokens:

- **Service key** (recommended) — HubSpot's successor to private apps for
  data/config integrations. Create one under **Development → Keys → Service
  keys** as a super admin. Service keys support rotation with a 7-day grace
  period and per-key request logs. Their scopes are capped at the creating
  user's permissions.
- **Legacy private app token** — create under **Settings → Integrations →
  Private Apps**. Long-lived and portal-scoped.

OAuth is intentionally **not** supported: OAuth access tokens expire every ~30
minutes and require an interactive install flow, which does not fit
non-interactive Terraform runs.

## HubSpot CLI login

A developer running Terraform from their own machine can authenticate as
themselves instead of with a shared service key. Log in with the
[HubSpot CLI](https://developers.hubspot.com/docs/developer-tooling/local-development/hubspot-cli/install-the-cli),
then set `use_hs_cli`:

```shell
hs account auth
```

```terraform
provider "hubspot" {
  use_hs_cli     = true
  hs_cli_account = "my-sandbox" # name or account ID; defaults to the CLI's default account
}
```

`hs account auth` stores a **personal access key** in `~/.hscli/config.yml`.
The provider exchanges it for short-lived access tokens the same way the CLI
does, renews them during long runs, and never writes to the CLI's config.

The token carries the scopes chosen when the personal access key was
generated (on the page `hs account auth` opens), capped by the user's
permissions. Add the scopes from the table below that your
configuration needs.

`use_hs_cli` conflicts with `access_token`, and takes precedence over the
`HUBSPOT_ACCESS_TOKEN` environment variable. `HUBSPOT_USE_HS_CLI=true` and
`HUBSPOT_HS_CLI_ACCOUNT` set the same options from the environment.

The provider block always wins over the environment, so the CLI variables
are safe to export in your shell:

- An `access_token` in the provider block is used even when
  `HUBSPOT_USE_HS_CLI=true` is exported.
- `use_hs_cli` in the provider block overrides `HUBSPOT_USE_HS_CLI`.
- `HUBSPOT_HS_CLI_ACCOUNT` only picks the account for a CLI login. It is
  ignored when the CLI login is not in use.

### CLI login limitations

HubSpot does not officially support this way of authenticating a third-party
tool. It is a convenience for local work, so use it with caution. The same
goes for AI agents and scripts running on your machine: with `use_hs_cli`
they act as you, with your HubSpot permissions.

Read these before relying on `use_hs_cli`:

- **Local runs only.** Use it for interactive runs on a developer's own
  machine, and keep CI and other automation on a service key. A personal
  access key belongs to one person, carries that person's permissions, and
  stops working when the user is removed from the account.
- **It depends on an undocumented HubSpot endpoint.** The key exchange
  (`POST /localdevauth/v1/auth/refresh`) is the endpoint the HubSpot CLI
  itself calls. It is not in HubSpot's public API reference, and HubSpot
  documents personal access keys only as a credential for the CLI and its
  local development tools. HubSpot can change the exchange, or the location
  and layout of the CLI's config file, without notice (the config file
  already moved once, in CLI 7.4.0). `use_hs_cli` would then fail until the
  provider is updated. HubSpot's
  [Developer Terms](https://legal.hubspot.com/developer-terms) say that
  undocumented interfaces are used at your own risk, with no guarantee of
  stability or availability.
- **Not every endpoint accepts the token.** HubSpot rejects user-level
  tokens on some account-level endpoints. The pipelines API is the known
  case: it answers 403, so manage `hubspot_pipeline` and read the
  `hubspot_pipeline` data source with a service key. Other endpoints that
  are not listed as verified below may behave the same way.
- **Most resources are unverified.** Against a real portal, only reads of
  account details (`hubspot_portal`), properties, property groups, custom
  object schemas and association labels have been confirmed with a CLI
  login. Creating, updating and deleting are unverified for every resource.
  `hubspot_list`, `hubspot_list_membership`, `hubspot_workflow`,
  `hubspot_dashboard`, `hubspot_report`, `hubspot_user`,
  `hubspot_crm_record`, `hubspot_association`, `hubspot_team`,
  `hubspot_company_currency`, `hubspot_currency`, `hubspot_pipeline_rules`,
  `hubspot_pipeline_stage_permissions` and the `hubspot_owner`,
  `hubspot_team`, `hubspot_role`, `hubspot_currencies` and
  `hubspot_currency_codes` data sources have not been
  tried at all. The provider's real-portal test suite runs
  with a service key, so it does not cover this mode.

If a resource fails with a 403 under `use_hs_cli` although the key has the
scope listed in the table below, switch that configuration to a service key.

## Least privilege

The provider's configuration resources **never need CRM record scopes**
(`crm.objects.*`, beyond the owner read used by the `hubspot_owner` data
source). Only the fixture escape hatches `hubspot_crm_record` and `hubspot_association`
read and write records, and only for the object types you use them with — leave its scopes out
if you don't. Grant only the scopes you actually use — HubSpot evaluates
schema and record scopes **per object type**.

## Required scopes by resource

| Resource / data source | Required scopes |
|---|---|
| `hubspot_property`, `hubspot_property_group` (contacts) | `crm.schemas.contacts.read`, `crm.schemas.contacts.write` |
| `hubspot_property`, `hubspot_property_group` (companies) | `crm.schemas.companies.read`, `crm.schemas.companies.write` |
| `hubspot_property`, `hubspot_property_group` (deals) | `crm.schemas.deals.read`, `crm.schemas.deals.write` |
| `hubspot_property`, `hubspot_property_group` (custom objects) | `crm.schemas.custom.read`, `crm.schemas.custom.write` |
| `hubspot_object_schema` | `crm.schemas.custom.read`, `crm.schemas.custom.write` (Enterprise tier) |
| `hubspot_pipeline` | `crm.pipelines.write` (+ the object write scope, e.g. `crm.objects.deals.write` / `crm.objects.tickets.write`) |
| `hubspot_association_label` / `data.hubspot_association_labels` | the read/write schema scopes of **both** object types (custom labels require Professional/Enterprise) |
| `hubspot_list`, `hubspot_list_membership` | `crm.lists.read`, `crm.lists.write` |
| `hubspot_dashboard`, `hubspot_report` and their data sources | `reporting.full.read` + `reporting.full.write` (or `reporting.full.admin`); the portal must be enrolled in the Analytics Reporting API beta |
| `hubspot_workflow` / `data.hubspot_workflow` | `automation` |
| `hubspot_user` | `settings.users.read`, `settings.users.write` (+ `settings.users.teams.write` to remove a user from a secondary team — HubSpot's user update cannot, so the provider uses the Teams API; + `billing-write` to assign or remove a role with a paid seat, i.e. `requires_billing_write = true`) |
| `data.hubspot_role` | `settings.users.read` |
| `hubspot_association` | `crm.objects.{objectType}.read` + `.write` for **both** object types of the pair (e.g. `crm.objects.contacts.*` and `crm.objects.companies.*`) |
| `hubspot_crm_record` | `crm.objects.{objectType}.read`, `crm.objects.{objectType}.write` for each object type you use it with (e.g. `crm.objects.contacts.*`, `crm.objects.companies.*`; `crm.objects.custom.*` for custom objects; the `tickets` scope for tickets). Properties HubSpot classifies as sensitive data also need the matching `*.sensitive.*` scopes. `gdpr_delete_on_destroy` uses `crm.objects.contacts.write` |
| `data.hubspot_team` | `settings.users.teams.read` |
| `hubspot_team` | `settings.users.teams.read`, `settings.users.teams.write` |
| `hubspot_pipeline_rules` | `crm.pipelines.governance.read`, `crm.pipelines.governance.write` (+ the object read scope to check stage IDs, e.g. `crm.objects.deals.read`) |
| `hubspot_pipeline_stage_permissions` | `crm.pipelines.stage_permissions.read`, `crm.pipelines.stage_permissions.write` |
| `hubspot_company_currency`, `hubspot_currency` | `settings.currencies.read`, `settings.currencies.write` |
| `data.hubspot_currencies`, `data.hubspot_currency_codes` | `settings.currencies.read` |
| `data.hubspot_property`, `data.hubspot_properties` | `crm.schemas.{objectType}.read` |
| `data.hubspot_owner` | `crm.objects.owners.read` |
| `data.hubspot_portal` | none |

## Product-tier requirements

Scopes are not the only gate: some surfaces also require a HubSpot product
tier, and a token with the right scopes still gets a `403` on a portal whose
subscription lacks the feature.

| Surface | Account requirement | Quota notes |
|---|---|---|
| Custom properties (`hubspot_property`) | All tiers | Free portals are capped at 10 custom properties per object; paid tiers raise the cap. |
| Custom object schemas (`hubspot_object_schema`) | **Enterprise** | The number of custom object *types* is capped per tier. |
| Multiple pipelines per object (`hubspot_pipeline`) | **Professional/Enterprise** (Sales Hub for deals, Service Hub for tickets) | Pipeline count and 100-stages-per-pipeline caps vary by tier; every portal has one default pipeline on any tier. |
| Pipeline rules and stage permissions (`hubspot_pipeline_rules`, `hubspot_pipeline_stage_permissions`) | **Professional/Enterprise** | Approval rules (Sales Hub Enterprise, deals) are not managed by the provider. |
| Custom association labels (`hubspot_association_label`) | **Professional/Enterprise** | Label count per object-type pair is capped per tier. |
| Workflows (`hubspot_workflow`) | **Professional/Enterprise** (any Hub with automation) | Workflow count caps vary by tier. The backing Automation v4 API is a **public beta**. |
| API request volume (all resources) | All tiers | Free/Starter: 100 requests per 10s and 250,000/day; Pro/Enterprise raise both. The provider rate-limits itself and backs off on burst 429s, but fails fast when the daily quota is exhausted. |

## Interpreting 403 errors

A `403` from HubSpot has three common causes, and the provider surfaces which
one applies:

- **Missing scope** — the token lacks a scope listed above. Add it and
  re-issue the token.
- **Product tier** — the feature requires a higher subscription (custom objects
  need Enterprise; association labels and multiple pipelines need
  Professional/Enterprise).
- **Quota** — the daily API limit is exhausted. The provider fails fast rather
  than retrying.
