// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                   = &teamResource{}
	_ resource.ResourceWithConfigure      = &teamResource{}
	_ resource.ResourceWithImportState    = &teamResource{}
	_ resource.ResourceWithValidateConfig = &teamResource{}
)

const (
	teamsPath = "/settings/teams/2026-09"
	// teamMembersPageSize is the page size for membership reads.
	teamMembersPageSize = 100
	// Membership types of the Teams API.
	teamMemberPrimary   = "DEFAULT"
	teamMemberSecondary = "EXTRA"
)

// teamResource implements hubspot_team via the Teams API
// (/settings/teams/2026-09): name, parent team, and optionally the exact
// primary and secondary membership.
type teamResource struct {
	client *client.Client
}

// NewTeamResource returns the hubspot_team resource.
func NewTeamResource() resource.Resource {
	return &teamResource{}
}

type teamResourceModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	ParentTeamID     types.String `tfsdk:"parent_team_id"`
	PrimaryUserIDs   types.Set    `tfsdk:"primary_user_ids"`
	SecondaryUserIDs types.Set    `tfsdk:"secondary_user_ids"`
}

type teamAPIWire struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ParentTeamID string `json:"parentTeamId,omitempty"`
}

type teamMemberWire struct {
	UserID string `json:"userId"`
	Type   string `json:"type"`
}

type teamMembersPage struct {
	Results []teamMemberWire `json:"results"`
	Paging  *struct {
		Next *struct {
			After string `json:"after"`
		} `json:"next"`
	} `json:"paging"`
}

func (r *teamResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (r *teamResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	memberSet := func(desc string) schema.SetAttribute {
		return schema.SetAttribute{
			Optional:            true,
			ElementType:         types.StringType,
			MarkdownDescription: desc,
			Validators:          []validator.Set{setvalidator.ValueStringsAre(numericString("user ID"))},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a HubSpot team (`/settings/teams/2026-09`): its name, its parent team (for " +
			"nested teams) and, optionally, its exact membership. Requires the `settings.users.teams.read` and " +
			"`settings.users.teams.write` scopes. To look up a team managed elsewhere, use the `hubspot_team` data " +
			"source.\n\n" +
			"**Membership is opt-in.** With `primary_user_ids` and `secondary_user_ids` unset, the team's members are " +
			"not managed: they stay whatever HubSpot, SCIM or `hubspot_user` sets. Once set, the team has exactly " +
			"those primary and secondary members, and members added elsewhere are removed on the next apply. Manage " +
			"each membership from **one side only** — either here or with `hubspot_user`'s `primary_team_id` / " +
			"`secondary_team_ids` — otherwise the two resources keep undoing each other's changes. A user has one " +
			"primary team, so making them a primary member here moves them off their previous primary team.\n\n" +
			"All attributes update in place. Destroying the resource **deletes the team**; its members lose the " +
			"team, and the users themselves are untouched.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The team ID, usable as `hubspot_user.primary_team_id` or in `secondary_team_ids`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The team name. Changing it renames the team in place.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"parent_team_id": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "ID of the parent team, making this a sub-team, e.g. `hubspot_team.example.id`. " +
					"Removing it makes the team a top-level team again. Changes are made in place.",
				Validators: []validator.String{numericString("team ID")},
			},
			"primary_user_ids": memberSet("IDs of the users whose primary team this is. Unmanaged when not set; when " +
				"set (even to `[]`), the team has exactly these primary members. A user may not also be listed in " +
				"`secondary_user_ids`."),
			"secondary_user_ids": memberSet("IDs of the users who have this team as an additional (secondary) team. " +
				"Unmanaged when not set; when set (even to `[]`), the team has exactly these secondary members."),
		},
	}
}

func (r *teamResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected resource Configure type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	r.client = c
}

// ValidateConfig rejects a user listed as both primary and secondary member.
func (r *teamResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg teamResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	primary, ok1 := knownSet(ctx, cfg.PrimaryUserIDs, &resp.Diagnostics)
	secondary, ok2 := knownSet(ctx, cfg.SecondaryUserIDs, &resp.Diagnostics)
	if !ok1 || !ok2 {
		return
	}
	for _, p := range primary {
		for _, s := range secondary {
			if p == s {
				resp.Diagnostics.AddAttributeError(path.Root("secondary_user_ids"), "User listed as both member types",
					fmt.Sprintf("User %s is in both primary_user_ids and secondary_user_ids; a user is either a primary "+
						"or a secondary member of a team.", p))
			}
		}
	}
}

func teamPath(id string) string {
	return teamsPath + "/" + url.PathEscape(id)
}

func teamErrorDetail(action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		msg += "\n\nA 403 from the Teams API usually means the token is missing the settings.users.teams.read " +
			"(read) or settings.users.teams.write (create, update, delete, membership) scope."
	}
	return msg
}

func (r *teamResource) getTeam(ctx context.Context, id string) (*teamAPIWire, error) {
	var t teamAPIWire
	if err := r.client.Get(ctx, teamPath(id), nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// readMembers returns the team's primary and secondary member IDs, sorted.
func (r *teamResource) readMembers(ctx context.Context, id string) (primary, secondary []string, err error) {
	primary, secondary = []string{}, []string{}
	q := url.Values{}
	q.Set("limit", fmt.Sprint(teamMembersPageSize))
	for {
		var page teamMembersPage
		if err := r.client.Get(ctx, teamPath(id)+"/members", q, &page); err != nil {
			return nil, nil, err
		}
		for _, m := range page.Results {
			switch m.Type {
			case teamMemberPrimary:
				primary = append(primary, m.UserID)
			case teamMemberSecondary:
				secondary = append(secondary, m.UserID)
			}
		}
		if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" || page.Paging.Next.After == q.Get("after") {
			break
		}
		q.Set("after", page.Paging.Next.After)
	}
	sort.Strings(primary)
	sort.Strings(secondary)
	return primary, secondary, nil
}

// fromAPI copies the team's own fields into m.
func (m *teamResourceModel) fromAPI(t *teamAPIWire) {
	m.ID = types.StringValue(t.ID)
	m.Name = types.StringValue(t.Name)
	m.ParentTeamID = nullIfEmpty(t.ParentTeamID)
}

// memberWant is the configured membership of one type; managed is false
// when the set is null (that membership type is left alone).
type memberWant struct {
	ids     []string
	managed bool
}

// managedMembers returns the configured member sets, each managed on its own.
func managedMembers(ctx context.Context, m teamResourceModel, diags *diag.Diagnostics) (primary, secondary memberWant) {
	pick := func(s types.Set) memberWant {
		if s.IsNull() {
			return memberWant{}
		}
		ids, _ := knownSet(ctx, s, diags)
		if ids == nil {
			ids = []string{}
		}
		return memberWant{ids: ids, managed: true}
	}
	return pick(m.PrimaryUserIDs), pick(m.SecondaryUserIDs)
}

// setMembers records HubSpot's members in the sets that are configured.
func (m *teamResourceModel) setMembers(ctx context.Context, primary, secondary []string, diags *diag.Diagnostics) {
	var d diag.Diagnostics
	if !m.PrimaryUserIDs.IsNull() {
		m.PrimaryUserIDs, d = types.SetValueFrom(ctx, types.StringType, primary)
		diags.Append(d...)
	}
	if !m.SecondaryUserIDs.IsNull() {
		m.SecondaryUserIDs, d = types.SetValueFrom(ctx, types.StringType, secondary)
		diags.Append(d...)
	}
}

func setDiff(want, have []string) (missing, extra []string) {
	in := func(s []string, v string) bool {
		for _, x := range s {
			if x == v {
				return true
			}
		}
		return false
	}
	for _, w := range want {
		if !in(have, w) {
			missing = append(missing, w)
		}
	}
	for _, h := range have {
		if !in(want, h) {
			extra = append(extra, h)
		}
	}
	return missing, extra
}

// reconcileMembers makes each managed membership type exactly as wanted:
// removals first (so a user can move between the two types), then one
// batch add. Unmanaged types are left alone. It returns the members read
// back afterwards.
func (r *teamResource) reconcileMembers(ctx context.Context, id string, primary, secondary memberWant) ([]string, []string, error) {
	curP, curS, err := r.readMembers(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("reading members: %w", err)
	}
	var addP, delP, addS, delS []string
	if primary.managed {
		addP, delP = setDiff(primary.ids, curP)
	}
	if secondary.managed {
		addS, delS = setDiff(secondary.ids, curS)
	}
	for _, rm := range []struct {
		ids []string
		typ string
	}{{delP, teamMemberPrimary}, {delS, teamMemberSecondary}} {
		for _, u := range rm.ids {
			q := url.Values{}
			q.Set("type", rm.typ)
			if err := r.client.Delete(ctx, teamPath(id)+"/members/"+url.PathEscape(u), q); err != nil && !client.IsNotFound(err) {
				return nil, nil, fmt.Errorf("removing %s member %s: %w", strings.ToLower(rm.typ), u, err)
			}
		}
	}
	var inputs []teamMemberWire
	for _, u := range addP {
		inputs = append(inputs, teamMemberWire{UserID: u, Type: teamMemberPrimary})
	}
	for _, u := range addS {
		inputs = append(inputs, teamMemberWire{UserID: u, Type: teamMemberSecondary})
	}
	if len(inputs) > 0 {
		if err := r.client.Post(ctx, teamPath(id)+"/members/batch", map[string]any{"inputs": inputs}, nil); err != nil {
			return nil, nil, fmt.Errorf("adding members: %w", err)
		}
	}
	return r.readMembers(ctx, id)
}

// membersMismatch describes managed memberships HubSpot does not show.
func membersMismatch(wantP, wantS memberWant, haveP, haveS []string) string {
	var parts []string
	if wantP.managed && strings.Join(wantP.ids, ",") != strings.Join(haveP, ",") {
		parts = append(parts, fmt.Sprintf("primary_user_ids (wanted %v, HubSpot has %v)", wantP.ids, haveP))
	}
	if wantS.managed && strings.Join(wantS.ids, ",") != strings.Join(haveS, ",") {
		parts = append(parts, fmt.Sprintf("secondary_user_ids (wanted %v, HubSpot has %v)", wantS.ids, haveS))
	}
	return strings.Join(parts, "; ")
}

func (r *teamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan teamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	wantP, wantS := managedMembers(ctx, plan, &resp.Diagnostics)
	managed := wantP.managed || wantS.managed
	members := []teamMemberWire{} // required by the API, even when empty
	for _, u := range wantP.ids {
		members = append(members, teamMemberWire{UserID: u, Type: teamMemberPrimary})
	}
	for _, u := range wantS.ids {
		members = append(members, teamMemberWire{UserID: u, Type: teamMemberSecondary})
	}
	body := map[string]any{"name": plan.Name.ValueString(), "members": members}
	if v, ok := knownString(plan.ParentTeamID); ok {
		body["parentTeamId"] = v
	}
	var created teamAPIWire
	if err := r.client.Post(ctx, teamsPath, body, &created); err != nil {
		resp.Diagnostics.AddError("Unable to create HubSpot team", teamErrorDetail("create team "+plan.Name.ValueString(), err))
		return
	}

	state := plan
	state.ID = types.StringValue(created.ID)
	got, err := r.getTeam(ctx, created.ID)
	if err != nil {
		// The team exists: persist it so the next apply reconciles.
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.AddError("Unable to read back HubSpot team", teamErrorDetail("read team "+created.ID+" after creating it", err))
		return
	}
	state.fromAPI(got)
	if managed {
		haveP, haveS, err := r.readMembers(ctx, created.ID)
		if err != nil {
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			resp.Diagnostics.AddError("Unable to read back HubSpot team members", teamErrorDetail("read the members of team "+created.ID, err))
			return
		}
		state.setMembers(ctx, haveP, haveS, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		if mm := membersMismatch(wantP, wantS, haveP, haveS); mm != "" {
			resp.Diagnostics.AddError("HubSpot did not apply the team membership",
				fmt.Sprintf("Team %s was created, but HubSpot shows different members: %s. The state records HubSpot's "+
					"members, so the next plan shows the difference again.", created.ID, mm))
		}
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state teamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	got, err := r.getTeam(ctx, id)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot team", teamErrorDetail("read team "+id, err))
		return
	}
	state.fromAPI(got)
	if p, s := managedMembers(ctx, state, &resp.Diagnostics); p.managed || s.managed {
		haveP, haveS, err := r.readMembers(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot team members", teamErrorDetail("read the members of team "+id, err))
			return
		}
		state.setMembers(ctx, haveP, haveS, &resp.Diagnostics)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state teamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if !plan.Name.Equal(state.Name) || !plan.ParentTeamID.Equal(state.ParentTeamID) {
		body := map[string]any{"name": plan.Name.ValueString(), "parentTeamId": nil} // null removes the parent
		if v, ok := knownString(plan.ParentTeamID); ok {
			body["parentTeamId"] = v
		}
		if err := r.client.Patch(ctx, teamPath(id), body, nil); err != nil {
			resp.Diagnostics.AddError("Unable to update HubSpot team", teamErrorDetail("update team "+id, err))
			return
		}
	}

	next := plan
	next.ID = state.ID
	got, err := r.getTeam(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read back HubSpot team", teamErrorDetail("read team "+id+" after updating it", err))
		return
	}
	next.fromAPI(got)
	if wantP, wantS := managedMembers(ctx, plan, &resp.Diagnostics); wantP.managed || wantS.managed {
		haveP, haveS, err := r.reconcileMembers(ctx, id, wantP, wantS)
		if err != nil {
			// The team itself was updated: persist that much.
			next.PrimaryUserIDs, next.SecondaryUserIDs = state.PrimaryUserIDs, state.SecondaryUserIDs
			resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
			resp.Diagnostics.AddError("Unable to update HubSpot team members", teamErrorDetail("update the members of team "+id, err))
			return
		}
		next.setMembers(ctx, haveP, haveS, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
		if mm := membersMismatch(wantP, wantS, haveP, haveS); mm != "" {
			resp.Diagnostics.AddError("HubSpot did not apply the team membership",
				fmt.Sprintf("HubSpot shows different members for team %s: %s. The state records HubSpot's members, so "+
					"the next plan shows the difference again.", id, mm))
		}
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
}

func (r *teamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state teamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if err := r.client.Delete(ctx, teamPath(id), nil); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete HubSpot team", teamErrorDetail("delete team "+id, err))
		return
	}
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		_, err := r.getTeam(ctx, id)
		if client.IsNotFound(err) {
			return
		}
		if err != nil {
			resp.Diagnostics.AddError("Unable to confirm HubSpot team deletion", teamErrorDetail("read team "+id+" after deleting it", err))
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot team deletion", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot team still present after deletion",
		fmt.Sprintf("HubSpot accepted the deletion of team %s (%s) but still returns it. Check the team in HubSpot; if "+
			"it is gone there, run the destroy again.", id, state.Name.ValueString()))
}

func (r *teamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !numericIDRegexp.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected a numeric HubSpot team ID, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
