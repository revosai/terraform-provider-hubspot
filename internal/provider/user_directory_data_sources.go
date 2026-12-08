// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

// The User Provisioning API lists teams and roles, read-only, as whole
// unpaginated collections; both data sources look one up by ID or exact name.

var (
	_ datasource.DataSource                     = &teamDataSource{}
	_ datasource.DataSourceWithConfigure        = &teamDataSource{}
	_ datasource.DataSourceWithConfigValidators = &teamDataSource{}
	_ datasource.DataSource                     = &roleDataSource{}
	_ datasource.DataSourceWithConfigure        = &roleDataSource{}
	_ datasource.DataSourceWithConfigValidators = &roleDataSource{}
)

type teamWire struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	UserIDs          []string `json:"userIds"`
	SecondaryUserIDs []string `json:"secondaryUserIds"`
}

type roleWire struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	RequiresBillingWrite bool   `json:"requiresBillingWrite"`
}

// findByIDOrName picks the single item matching id (when set) or name.
// It returns a diagnostic summary/detail pair when there is not exactly one.
func findByIDOrName[T any](items []T, kind, id, name string, key func(T) (string, string)) (*T, string, string) {
	var matches []T
	for _, it := range items {
		itID, itName := key(it)
		if (id != "" && itID == id) || (id == "" && itName == name) {
			matches = append(matches, it)
		}
	}
	what := fmt.Sprintf("name %q", name)
	if id != "" {
		what = fmt.Sprintf("ID %q", id)
	}
	switch len(matches) {
	case 0:
		return nil, "No HubSpot " + kind + " found",
			fmt.Sprintf("No %s exists with %s. %ss are created in the HubSpot UI; names match exactly (case-sensitive).",
				kind, what, strings.ToUpper(kind[:1])+kind[1:])
	case 1:
		return &matches[0], "", ""
	default:
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i], _ = key(m)
		}
		sort.Strings(ids)
		return nil, "Multiple HubSpot " + kind + "s found",
			fmt.Sprintf("%s matches %d %ss (IDs %s); look it up by id instead.", what, len(matches), kind, strings.Join(ids, ", "))
	}
}

func lookupKey(id, name types.String) (string, string) {
	return id.ValueString(), name.ValueString()
}

// ---------------------------------------------------------------------------
// hubspot_team
// ---------------------------------------------------------------------------

type teamDataSource struct {
	client *client.Client
}

// NewTeamDataSource returns the hubspot_team data source.
func NewTeamDataSource() datasource.DataSource {
	return &teamDataSource{}
}

type teamDataSourceModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	UserIDs          types.Set    `tfsdk:"user_ids"`
	SecondaryUserIDs types.Set    `tfsdk:"secondary_user_ids"`
}

func (d *teamDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (d *teamDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up a HubSpot team by ID or exact name (`/settings/v3/users/teams`), e.g. a team created in " +
			"the HubSpot UI or by SCIM, to assign it to users with `hubspot_user`. (HubSpot's newer Teams API can " +
			"also create and change teams; a `hubspot_team` resource is planned.) " +
			"Requires the `settings.users.teams.read` scope.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "The team ID. Exactly one of `id` or `name` must be set.",
			},
			"name": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "The team name (exact, case-sensitive match). Exactly one of `id` or `name` must be set; a name shared by several teams is an error.",
			},
			"user_ids": schema.SetAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "IDs of the users whose primary team this is.",
			},
			"secondary_user_ids": schema.SetAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "IDs of the users who belong to this team as a secondary team.",
			},
		},
	}
}

func (d *teamDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
	}
}

func (d *teamDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected data source Configure type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	d.client = c
}

func (d *teamDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg teamDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var page struct {
		Results []teamWire `json:"results"`
	}
	if err := d.client.Get(ctx, usersPath+"/teams", nil, &page); err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot teams", userErrorDetail("list teams", err))
		return
	}
	id, name := lookupKey(cfg.ID, cfg.Name)
	t, summary, detail := findByIDOrName(page.Results, "team", id, name, func(t teamWire) (string, string) { return t.ID, t.Name })
	if t == nil {
		resp.Diagnostics.AddError(summary, detail)
		return
	}
	state := teamDataSourceModel{ID: types.StringValue(t.ID), Name: types.StringValue(t.Name)}
	state.UserIDs = sortedStringSet(t.UserIDs, &resp.Diagnostics)
	state.SecondaryUserIDs = sortedStringSet(t.SecondaryUserIDs, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func sortedStringSet(ids []string, diags *diag.Diagnostics) types.Set {
	out := append([]string{}, ids...)
	sort.Strings(out)
	set, d := types.SetValueFrom(context.Background(), types.StringType, out)
	diags.Append(d...)
	return set
}

// ---------------------------------------------------------------------------
// hubspot_role
// ---------------------------------------------------------------------------

type roleDataSource struct {
	client *client.Client
}

// NewRoleDataSource returns the hubspot_role data source.
func NewRoleDataSource() datasource.DataSource {
	return &roleDataSource{}
}

type roleDataSourceModel struct {
	ID                   types.String `tfsdk:"id"`
	Name                 types.String `tfsdk:"name"`
	RequiresBillingWrite types.Bool   `tfsdk:"requires_billing_write"`
}

func (d *roleDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_role"
}

func (d *roleDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up a HubSpot role (permission set) by ID or exact name " +
			"(`/settings/v3/users/roles`). Roles are created in the HubSpot UI — the API is read-only — and are " +
			"assigned to users with `hubspot_user`. Requires the `settings.users.read` scope.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "The role ID. Exactly one of `id` or `name` must be set.",
			},
			"name": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "The role name (exact, case-sensitive match). Exactly one of `id` or `name` must be set; a name shared by several roles is an error.",
			},
			"requires_billing_write": schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "Whether the role carries a paid seat. Assigning it to (or removing it from) a " +
					"user also requires the `billing-write` scope.",
			},
		},
	}
}

func (d *roleDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(path.MatchRoot("id"), path.MatchRoot("name")),
	}
}

func (d *roleDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected data source Configure type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	d.client = c
}

func (d *roleDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg roleDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var page struct {
		Results []roleWire `json:"results"`
	}
	if err := d.client.Get(ctx, usersPath+"/roles", nil, &page); err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot roles", userErrorDetail("list roles", err))
		return
	}
	id, name := lookupKey(cfg.ID, cfg.Name)
	role, summary, detail := findByIDOrName(page.Results, "role", id, name, func(r roleWire) (string, string) { return r.ID, r.Name })
	if role == nil {
		resp.Diagnostics.AddError(summary, detail)
		return
	}
	state := roleDataSourceModel{
		ID:                   types.StringValue(role.ID),
		Name:                 types.StringValue(role.Name),
		RequiresBillingWrite: types.BoolValue(role.RequiresBillingWrite),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
