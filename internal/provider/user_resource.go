// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                   = &userResource{}
	_ resource.ResourceWithConfigure      = &userResource{}
	_ resource.ResourceWithImportState    = &userResource{}
	_ resource.ResourceWithModifyPlan     = &userResource{}
	_ resource.ResourceWithValidateConfig = &userResource{}
)

const (
	usersPath = "/settings/v3/users"
	// userConfirmAttempts bounds the reads that wait for a just-written user
	// to become visible (or a removed one to disappear).
	userConfirmAttempts = 8
	userConfirmBackoff  = 200 * time.Millisecond
	userConfirmMaxWait  = 5 * time.Second
)

// userEmailPattern is a deliberately loose email check: HubSpot validates
// the address itself; this only catches obvious typos at plan time.
var userEmailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// userResource implements hubspot_user via the User Provisioning API
// (/settings/v3/users). Attributes left out of the configuration are
// unmanaged: they take HubSpot's value and are never written.
type userResource struct {
	client *client.Client
}

// NewUserResource returns the hubspot_user resource.
func NewUserResource() resource.Resource {
	return &userResource{}
}

type userResourceModel struct {
	ID               types.String `tfsdk:"id"`
	Email            types.String `tfsdk:"email"`
	FirstName        types.String `tfsdk:"first_name"`
	LastName         types.String `tfsdk:"last_name"`
	RoleID           types.String `tfsdk:"role_id"`
	PrimaryTeamID    types.String `tfsdk:"primary_team_id"`
	SecondaryTeamIDs types.Set    `tfsdk:"secondary_team_ids"`
	SendWelcomeEmail types.Bool   `tfsdk:"send_welcome_email"`
	SuperAdmin       types.Bool   `tfsdk:"super_admin"`
	RoleIDs          types.List   `tfsdk:"role_ids"`
}

// userWire is the PublicUser shape of the User Provisioning API.
type userWire struct {
	ID               string   `json:"id,omitempty"`
	Email            string   `json:"email,omitempty"`
	FirstName        string   `json:"firstName,omitempty"`
	LastName         string   `json:"lastName,omitempty"`
	RoleID           string   `json:"roleId,omitempty"`
	RoleIDs          []string `json:"roleIds,omitempty"`
	PrimaryTeamID    string   `json:"primaryTeamId,omitempty"`
	SecondaryTeamIDs []string `json:"secondaryTeamIds,omitempty"`
	SuperAdmin       bool     `json:"superAdmin,omitempty"`
}

// userCreateWire is the provisioning request; sendWelcomeEmail is required.
type userCreateWire struct {
	Email            string   `json:"email"`
	SendWelcomeEmail bool     `json:"sendWelcomeEmail"`
	FirstName        string   `json:"firstName,omitempty"`
	LastName         string   `json:"lastName,omitempty"`
	RoleID           string   `json:"roleId,omitempty"`
	PrimaryTeamID    string   `json:"primaryTeamId,omitempty"`
	SecondaryTeamIDs []string `json:"secondaryTeamIds,omitempty"`
}

// userUpdateWire is the PUT body. secondaryTeamIds is always sent (the full
// set) so that an empty set really empties it. firstName/lastName are sent
// only when they change: HubSpot rejects ANY name in the PUT for a user who
// has not accepted the invitation yet (400 USER_NOT_ON_ANY_HUBS, observed on
// a real portal 2026-12-07), which would otherwise block role and team
// changes for invited users.
type userUpdateWire struct {
	FirstName        string   `json:"firstName,omitempty"`
	LastName         string   `json:"lastName,omitempty"`
	RoleID           string   `json:"roleId,omitempty"`
	PrimaryTeamID    string   `json:"primaryTeamId,omitempty"`
	SecondaryTeamIDs []string `json:"secondaryTeamIds"`
}

func (r *userResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_user"
}

func (r *userResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	optionalID := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Optional:            true,
			Computed:            true,
			MarkdownDescription: desc,
			Validators:          []validator.String{numericString("ID")},
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}
	optionalName := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Optional:            true,
			Computed:            true,
			MarkdownDescription: desc,
			Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Provisions a HubSpot user and manages their role and team assignment " +
			"(`/settings/v3/users`). Requires the `settings.users.read` and `settings.users.write` scopes; " +
			"assigning or removing a role that carries a paid seat (see `hubspot_role.requires_billing_write`) " +
			"also requires `billing-write`.\n\n" +
			"**Only configured attributes are managed.** `first_name`, `last_name`, `role_id`, `primary_team_id` " +
			"and `secondary_team_ids` take HubSpot's current value when left out of the configuration, and " +
			"changes made in HubSpot (by an admin or by SCIM) to those attributes are not drift. Removing an " +
			"attribute from the configuration stops managing it; it does **not** clear it in HubSpot. This makes " +
			"it safe to adopt users whose lifecycle is partly managed elsewhere.\n\n" +
			"Roles (permission sets) cannot be created through HubSpot's API: create them in the HubSpot UI and look " +
			"them up with the `hubspot_role` data source. Teams can be managed with the `hubspot_team` resource or " +
			"looked up with the `hubspot_team` data source. Manage each team membership from **one side only** — " +
			"here (`primary_team_id` / `secondary_team_ids`) or with `hubspot_team`'s `primary_user_ids` / " +
			"`secondary_user_ids` — otherwise the two resources keep undoing each other's changes.\n\n" +
			"Creating a user can send an invitation (see `send_welcome_email`) and, with a role that has a paid " +
			"seat, assign that seat. Creating a user whose email already exists in the account fails: import the " +
			"existing user instead.\n\n" +
			"Changing `email` forces replacement: the user is removed and a new one is provisioned (HubSpot " +
			"unassigns the old user's records), so the plan carries a warning. All other attributes update in " +
			"place.\n\n" +
			"Destroying the resource **removes the user** from the account. A Super Admin cannot be removed " +
			"through the API: destroy fails with a hint to use `terraform state rm` (or `tofu state rm`).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The HubSpot user ID.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"email": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The user's email address. HubSpot cannot change a user's email: changing this " +
					"forces replacement (the user is removed and a new one is provisioned).",
				Validators: []validator.String{
					stringvalidator.RegexMatches(userEmailPattern, "must be an email address"),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"first_name": optionalName("The user's first name. Unmanaged when not set. HubSpot treats the name as part of " +
				"the user's global identity, so a change can show in every account the user belongs to. HubSpot only " +
				"changes the name of a user who has accepted their invitation: set the name at creation, or rename after " +
				"the invitation is accepted (renaming a pending user fails with an explanation; nothing is changed)."),
			"last_name": optionalName("The user's last name. Unmanaged when not set; see `first_name`."),
			"role_id": optionalID("ID of the user's role (permission set), e.g. `data.hubspot_role.example.id`. " +
				"Unmanaged when not set; removing it from the configuration does not unassign the role."),
			"primary_team_id": optionalID("ID of the user's primary team, e.g. `data.hubspot_team.example.id`. " +
				"Unmanaged when not set. Must not also be listed in `secondary_team_ids`."),
			"secondary_team_ids": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "IDs of the user's additional teams. Unmanaged when not set; when set, the user " +
					"belongs to exactly these secondary teams (an empty set removes them all). HubSpot's user update " +
					"cannot remove a team, so removals go through the Teams API and need the " +
					"`settings.users.teams.write` scope.",
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(numericString("team ID")),
				},
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
			},
			"send_welcome_email": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Whether HubSpot emails the new user an invitation. Defaults to `false`. Only " +
					"used when the user is created: later changes are ignored (no update, no replacement), and an " +
					"imported user keeps the default.",
				PlanModifiers: []planmodifier.Bool{keepStateBool{}},
			},
			"super_admin": schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "Whether the user is a Super Admin. Super Admins cannot be removed through the " +
					"API.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"role_ids": schema.ListAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Every role ID assigned to the user, as reported by HubSpot.",
				PlanModifiers:       []planmodifier.List{listplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *userResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ValidateConfig rejects a primary team that is also listed as secondary.
func (r *userResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg userResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.PrimaryTeamID.IsNull() || cfg.PrimaryTeamID.IsUnknown() || cfg.SecondaryTeamIDs.IsNull() || cfg.SecondaryTeamIDs.IsUnknown() {
		return
	}
	for _, e := range cfg.SecondaryTeamIDs.Elements() {
		if s, ok := e.(types.String); ok && !s.IsUnknown() && s.ValueString() == cfg.PrimaryTeamID.ValueString() {
			resp.Diagnostics.AddAttributeError(path.Root("secondary_team_ids"), "Primary team listed as secondary",
				fmt.Sprintf("Team %s is the primary_team_id and must not also be listed in secondary_team_ids.",
					cfg.PrimaryTeamID.ValueString()))
		}
	}
}

// ModifyPlan warns about replacements, refuses to plan the destroy of a
// Super Admin, and marks role_ids unknown when the role changes.
func (r *userResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if req.Plan.Raw.IsNull() {
		if state.SuperAdmin.ValueBool() {
			resp.Diagnostics.AddError("Cannot remove a HubSpot Super Admin", superAdminDetail(state.ID.ValueString()))
		}
		return
	}
	var plan userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.Email.IsUnknown() && plan.Email.ValueString() != state.Email.ValueString() {
		if state.SuperAdmin.ValueBool() {
			resp.Diagnostics.AddAttributeError(path.Root("email"), "Cannot replace a HubSpot Super Admin",
				"Changing email replaces the user, and "+superAdminDetail(state.ID.ValueString()))
			return
		}
		resp.Diagnostics.AddAttributeWarning(path.Root("email"), "Changing email replaces the HubSpot user",
			fmt.Sprintf("HubSpot cannot change a user's email, so user %s (%s) will be removed and a new user "+
				"provisioned for %s. HubSpot unassigns the removed user's records, and the new user gets a new ID "+
				"(and an invitation if send_welcome_email is true).",
				state.ID.ValueString(), state.Email.ValueString(), plan.Email.ValueString()))
		return
	}
	if plan.RoleID.IsUnknown() || plan.RoleID.ValueString() != state.RoleID.ValueString() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("role_ids"), types.ListUnknown(types.StringType))...)
	}
}

func superAdminDetail(id string) string {
	return fmt.Sprintf("HubSpot user %s is a Super Admin, and Super Admins cannot be removed through the API. "+
		"Remove the Super Admin permission in HubSpot first, or stop managing the user without removing it: "+
		"`terraform state rm <address>` (or `tofu state rm <address>`), or a `removed` block with "+
		"`destroy = false`.", id)
}

// isPendingUserRenameError reports HubSpot's refusal to rename a user who
// has not accepted the invitation yet.
func isPendingUserRenameError(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.Message, "USER_NOT_ON_ANY_HUBS")
}

func userPath(id string) string {
	return usersPath + "/" + url.PathEscape(id)
}

// userErrorDetail renders an API error, translating a 403 into scope hints.
func userErrorDetail(action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		msg += "\n\nA 403 from the User Provisioning API usually means the token is missing a scope: " +
			"settings.users.read to read users and roles, settings.users.write to create, update or remove " +
			"users, settings.users.teams.read to read teams. Assigning or removing a role that carries a paid " +
			"seat (hubspot_role.requires_billing_write) also requires billing-write."
	}
	return msg
}

func (r *userResource) getUser(ctx context.Context, id string) (*userWire, error) {
	var u userWire
	if err := r.client.Get(ctx, userPath(id), nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *userResource) getUserByEmail(ctx context.Context, email string) (*userWire, error) {
	q := url.Values{}
	q.Set("idProperty", "EMAIL")
	var u userWire
	if err := r.client.Get(ctx, userPath(email), q, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func confirmDelay(attempt int) time.Duration {
	d := userConfirmBackoff << attempt
	if d > userConfirmMaxWait {
		d = userConfirmMaxWait
	}
	return d
}

// readCreatedUser reads a just-created user back by ID, tolerating a short
// visibility lag (404s) after the provisioning call.
func (r *userResource) readCreatedUser(ctx context.Context, id string) (*userWire, error) {
	var lastErr error
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		u, err := r.getUser(ctx, id)
		if err == nil {
			return u, nil
		}
		if !client.IsNotFound(err) {
			return nil, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(confirmDelay(attempt)):
		}
	}
	return nil, lastErr
}

// toModel copies the API view into m, keeping the configured email's casing
// when HubSpot only normalized it, and the prior send_welcome_email.
func (m *userResourceModel) fromAPI(u *userWire) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(u.ID)
	if m.Email.IsNull() || m.Email.IsUnknown() || !strings.EqualFold(m.Email.ValueString(), u.Email) {
		m.Email = types.StringValue(u.Email)
	}
	m.FirstName = nullIfEmpty(u.FirstName)
	m.LastName = nullIfEmpty(u.LastName)
	m.RoleID = nullIfEmpty(u.RoleID)
	m.PrimaryTeamID = nullIfEmpty(u.PrimaryTeamID)
	teams := append([]string{}, u.SecondaryTeamIDs...)
	sort.Strings(teams)
	set, d := types.SetValueFrom(context.Background(), types.StringType, teams)
	diags.Append(d...)
	m.SecondaryTeamIDs = set
	roles := u.RoleIDs
	if roles == nil {
		roles = []string{}
	}
	list, d := types.ListValueFrom(context.Background(), types.StringType, roles)
	diags.Append(d...)
	m.RoleIDs = list
	m.SuperAdmin = types.BoolValue(u.SuperAdmin)
	if m.SendWelcomeEmail.IsNull() || m.SendWelcomeEmail.IsUnknown() {
		m.SendWelcomeEmail = types.BoolValue(false)
	}
	return diags
}

func nullIfEmpty(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

// knownString returns a planned string and whether it is a concrete value.
func knownString(v types.String) (string, bool) {
	if v.IsNull() || v.IsUnknown() {
		return "", false
	}
	return v.ValueString(), true
}

// knownSet returns a set's strings; ok is false when the set is null,
// unknown, or holds any unknown element (e.g. an ID of a resource created in
// the same apply, at plan time).
func knownSet(ctx context.Context, v types.Set, diags *diag.Diagnostics) ([]string, bool) {
	if v.IsNull() || v.IsUnknown() {
		return nil, false
	}
	for _, e := range v.Elements() {
		if e.IsUnknown() {
			return nil, false
		}
	}
	out, d := setStrings(ctx, v)
	diags.Append(d...)
	sort.Strings(out)
	return out, true
}

// unappliedChanges lists the configured attributes whose read-back value
// differs from the plan, i.e. changes HubSpot accepted but did not apply.
func unappliedChanges(ctx context.Context, plan, cfg, got userResourceModel, diags *diag.Diagnostics) []string {
	var out []string
	strs := []struct {
		name      string
		cfg, want types.String
		have      types.String
	}{
		{"first_name", cfg.FirstName, plan.FirstName, got.FirstName},
		{"last_name", cfg.LastName, plan.LastName, got.LastName},
		{"role_id", cfg.RoleID, plan.RoleID, got.RoleID},
		{"primary_team_id", cfg.PrimaryTeamID, plan.PrimaryTeamID, got.PrimaryTeamID},
	}
	for _, s := range strs {
		if s.cfg.IsNull() {
			continue
		}
		if want, ok := knownString(s.want); ok && want != s.have.ValueString() {
			out = append(out, fmt.Sprintf("%s (wanted %q, HubSpot has %q)", s.name, want, s.have.ValueString()))
		}
	}
	if !cfg.SecondaryTeamIDs.IsNull() {
		if want, ok := knownSet(ctx, plan.SecondaryTeamIDs, diags); ok {
			have, _ := knownSet(ctx, got.SecondaryTeamIDs, diags)
			if strings.Join(want, ",") != strings.Join(have, ",") {
				out = append(out, fmt.Sprintf("secondary_team_ids (wanted %v, HubSpot has %v)", want, have))
			}
		}
	}
	return out
}

func unappliedDetail(id string, changes []string) string {
	return fmt.Sprintf("HubSpot accepted the request but did not apply the change to: %s. The state now records "+
		"what HubSpot holds for user %s, so the next plan shows the difference again. If HubSpot keeps refusing "+
		"(for example a team removal), make the change in the HubSpot UI.", strings.Join(changes, "; "), id)
}

func (r *userResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, cfg userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := userCreateWire{
		Email:            plan.Email.ValueString(),
		SendWelcomeEmail: plan.SendWelcomeEmail.ValueBool(),
	}
	body.FirstName, _ = knownString(plan.FirstName)
	body.LastName, _ = knownString(plan.LastName)
	body.RoleID, _ = knownString(plan.RoleID)
	body.PrimaryTeamID, _ = knownString(plan.PrimaryTeamID)
	body.SecondaryTeamIDs, _ = knownSet(ctx, plan.SecondaryTeamIDs, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	var created userWire
	if err := r.client.Post(ctx, usersPath, body, &created); err != nil {
		if existing, lookupErr := r.getUserByEmail(ctx, body.Email); lookupErr == nil && existing.ID != "" {
			resp.Diagnostics.AddError("HubSpot user already exists",
				fmt.Sprintf("A user with email %s already exists in this HubSpot account (user ID %s). The provider "+
					"never adopts existing users automatically: import it instead, e.g. "+
					"`terraform import <address> %s` (or `tofu import <address> %s`), or an `import` block.\n\n"+
					"HubSpot's response: %s", body.Email, existing.ID, existing.ID, existing.ID, err))
			return
		}
		resp.Diagnostics.AddError("Unable to create HubSpot user", userErrorDetail("create user "+body.Email, err))
		return
	}

	got, err := r.readCreatedUser(ctx, created.ID)
	if err != nil {
		// The user exists: persist what the create returned so the next
		// apply reconciles instead of provisioning a duplicate.
		state := plan
		resp.Diagnostics.Append(state.fromAPI(&created)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.AddError("Unable to read back HubSpot user",
			userErrorDetail("read user "+created.ID+" after creating it", err))
		return
	}
	state := plan
	resp.Diagnostics.Append(state.fromAPI(got)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	if changes := unappliedChanges(ctx, plan, cfg, state, &resp.Diagnostics); len(changes) > 0 {
		resp.Diagnostics.AddError("HubSpot did not apply the user configuration", unappliedDetail(state.ID.ValueString(), changes))
	}
}

func (r *userResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	u, err := r.getUser(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot user", userErrorDetail("read user "+state.ID.ValueString(), err))
		return
	}
	resp.Diagnostics.Append(state.fromAPI(u)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *userResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, cfg, state userResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	// Start from HubSpot's current values so unmanaged fields are re-sent
	// unchanged: the API does not document what an omitted PUT field means.
	current, err := r.getUser(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot user", userErrorDetail("read user "+id+" before updating it", err))
		return
	}
	body := userUpdateWire{
		RoleID:           current.RoleID,
		PrimaryTeamID:    current.PrimaryTeamID,
		SecondaryTeamIDs: append([]string{}, current.SecondaryTeamIDs...),
	}
	renaming := false
	if v, ok := knownString(plan.FirstName); ok && !cfg.FirstName.IsNull() && v != current.FirstName {
		body.FirstName, renaming = v, true
	}
	if v, ok := knownString(plan.LastName); ok && !cfg.LastName.IsNull() && v != current.LastName {
		body.LastName, renaming = v, true
	}
	if v, ok := knownString(plan.RoleID); ok && !cfg.RoleID.IsNull() {
		body.RoleID = v
	}
	if v, ok := knownString(plan.PrimaryTeamID); ok && !cfg.PrimaryTeamID.IsNull() {
		body.PrimaryTeamID = v
	}
	if v, ok := knownSet(ctx, plan.SecondaryTeamIDs, &resp.Diagnostics); ok && !cfg.SecondaryTeamIDs.IsNull() {
		body.SecondaryTeamIDs = v
	}
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.Put(ctx, userPath(id), body, nil); err != nil {
		if renaming && isPendingUserRenameError(err) {
			resp.Diagnostics.AddError("Cannot rename a HubSpot user who has not accepted the invitation",
				fmt.Sprintf("HubSpot only changes the name of a user who has accepted their invitation, and user %s (%s) "+
					"has not yet. Nothing was changed. Set first_name and last_name when the user is created, or apply "+
					"the rename after the user has accepted their invitation.\n\nHubSpot's response: %s",
					id, state.Email.ValueString(), err))
			return
		}
		resp.Diagnostics.AddError("Unable to update HubSpot user", userErrorDetail("update user "+id, err))
		return
	}

	// HubSpot's user PUT never removes a secondary team (real portal,
	// 2026-12-08): drop each one through the Teams API instead.
	if !cfg.SecondaryTeamIDs.IsNull() {
		_, removed := setDiff(body.SecondaryTeamIDs, current.SecondaryTeamIDs)
		for _, team := range removed {
			q := url.Values{}
			q.Set("type", teamMemberSecondary)
			p := teamPath(team) + "/members/" + url.PathEscape(id)
			if err := r.client.Delete(ctx, p, q); err != nil && !client.IsNotFound(err) {
				resp.Diagnostics.AddError("Unable to remove HubSpot user from team",
					teamErrorDetail(fmt.Sprintf("remove user %s from secondary team %s", id, team), err)+
						"\n\nHubSpot's user update cannot remove a secondary team, so the provider removes it through the "+
						"Teams API, which needs the settings.users.teams.write scope.")
				return
			}
		}
	}

	got, err := r.getUser(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read back HubSpot user", userErrorDetail("read user "+id+" after updating it", err))
		return
	}
	next := plan
	resp.Diagnostics.Append(next.fromAPI(got)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	if changes := unappliedChanges(ctx, plan, cfg, next, &resp.Diagnostics); len(changes) > 0 {
		resp.Diagnostics.AddError("HubSpot did not apply the user update", unappliedDetail(id, changes))
	}
}

func (r *userResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state userResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	current, err := r.getUser(ctx, id)
	if err != nil {
		if client.IsNotFound(err) {
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot user", userErrorDetail("read user "+id+" before removing it", err))
		return
	}
	if current.SuperAdmin {
		resp.Diagnostics.AddError("Cannot remove a HubSpot Super Admin", superAdminDetail(id))
		return
	}
	if err := r.client.Delete(ctx, userPath(id), nil); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to remove HubSpot user", userErrorDetail("remove user "+id, err))
		return
	}

	// Confirming read: the user must stop being served.
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		_, err := r.getUser(ctx, id)
		if client.IsNotFound(err) {
			return
		}
		if err != nil {
			resp.Diagnostics.AddError("Unable to confirm HubSpot user removal",
				userErrorDetail("read user "+id+" after removing it", err))
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot user removal", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot user still present after removal",
		fmt.Sprintf("HubSpot accepted the removal of user %s (%s) but still returns it. Check the user in HubSpot; "+
			"if it is gone there, run the destroy again.", id, state.Email.ValueString()))
}

func (r *userResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	if strings.Contains(id, "@") {
		u, err := r.getUserByEmail(ctx, id)
		if err != nil {
			if client.IsNotFound(err) {
				resp.Diagnostics.AddError("No HubSpot user found", fmt.Sprintf("No user exists with email %q.", id))
				return
			}
			resp.Diagnostics.AddError("Unable to import HubSpot user", userErrorDetail("look up user "+id, err))
			return
		}
		id = u.ID
	} else if !numericIDRegexp.MatchString(id) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a numeric HubSpot user ID or an email address, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("send_welcome_email"), false)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("secondary_team_ids"), types.SetValueMust(types.StringType, []attr.Value{}))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("role_ids"), types.ListValueMust(types.StringType, []attr.Value{}))...)
}
