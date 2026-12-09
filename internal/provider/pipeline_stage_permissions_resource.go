// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                   = &pipelineStagePermissionsResource{}
	_ resource.ResourceWithConfigure      = &pipelineStagePermissionsResource{}
	_ resource.ResourceWithImportState    = &pipelineStagePermissionsResource{}
	_ resource.ResourceWithValidateConfig = &pipelineStagePermissionsResource{}
	_ resource.ResourceWithModifyPlan     = &pipelineStagePermissionsResource{}
)

// pipelineStagePermissionsResource implements
// hubspot_pipeline_stage_permissions: who may edit records in each stage of a
// pipeline. Stages not listed are OPEN.
type pipelineStagePermissionsResource struct {
	client *client.Client
}

// NewPipelineStagePermissionsResource returns the
// hubspot_pipeline_stage_permissions resource.
func NewPipelineStagePermissionsResource() resource.Resource {
	return &pipelineStagePermissionsResource{}
}

type pipelineStagePermissionsModel struct {
	ID               types.String `tfsdk:"id"`
	ObjectType       types.String `tfsdk:"object_type"`
	PipelineID       types.String `tfsdk:"pipeline_id"`
	RestrictedStages types.Map    `tfsdk:"restricted_stages"`
}

var stagePermAttrTypes = map[string]attr.Type{
	"team_ids":    types.SetType{ElemType: types.StringType},
	"user_ids":    types.SetType{ElemType: types.StringType},
	"super_admin": types.BoolType,
}

// stagePerm is a RESTRICTED stage's editors.
type stagePerm struct {
	Teams, Users []string
	SuperAdmin   bool
}

type stagePermWire struct {
	PipelineStageID string   `json:"pipelineStageId"`
	PermissionMode  string   `json:"permissionMode"`
	TeamIDs         []string `json:"teamIds"`
	UserIDs         []string `json:"userIds"`
	SuperAdmin      bool     `json:"superAdmin"`
}

func (r *pipelineStagePermissionsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_pipeline_stage_permissions"
}

func (r *pipelineStagePermissionsResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	attrs := pipelineKeyAttributes("stage permissions")
	emptySet := setdefault.StaticValue(types.SetValueMust(types.StringType, nil))
	attrs["restricted_stages"] = schema.MapNestedAttribute{
		Required: true,
		MarkdownDescription: "The stages whose records only some people may edit, keyed by stage ID (e.g. " +
			"`hubspot_pipeline.sales.stages[1].stage_id`). **Every stage not listed is open** to everyone who may " +
			"edit the object's records; `{}` opens every stage. Stage IDs that are not stages of the pipeline fail " +
			"at plan time.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"team_ids": schema.SetAttribute{
				Optional: true, Computed: true, ElementType: types.StringType, Default: emptySet,
				MarkdownDescription: "IDs of the teams that may edit records in the stage, e.g. `hubspot_team.x.id`.",
			},
			"user_ids": schema.SetAttribute{
				Optional: true, Computed: true, ElementType: types.StringType, Default: emptySet,
				MarkdownDescription: "IDs of the users that may edit records in the stage, e.g. `hubspot_user.x.id`.",
			},
			"super_admin": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Restrict the stage to **Super Admins only**. Defaults to `false`. HubSpot " +
					"does not allow combining it with `team_ids` or `user_ids` (plan-time error); a stage needs " +
					"either `super_admin = true` or at least one team or user.",
			},
		}},
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages who may **edit records in each stage** of a pipeline (Pipeline Rules API, " +
			"`/crm/pipelines-rules/2026-09/…/stage-edit-permissions`). Requires the " +
			"`crm.pipelines.stage_permissions.read` and `crm.pipelines.stage_permissions.write` scopes and a " +
			"Professional or Enterprise subscription.\n\n" +
			"The resource is authoritative for the whole pipeline: stages in `restricted_stages` are restricted " +
			"to the listed teams and users, or to Super Admins only, and **every other stage is open**. Permissions changed " +
			"in HubSpot are changed back on the next apply.\n\n" +
			"Destroying the resource **opens every stage** of the pipeline again. For movement and creation " +
			"rules, see `hubspot_pipeline_rules`.",
		Attributes: attrs,
	}
}

func (r *pipelineStagePermissionsResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// desired reads the planned restricted stages; ok=false while anything is
// unknown.
func (m pipelineStagePermissionsModel) desired(ctx context.Context, diags *diag.Diagnostics) (map[string]stagePerm, bool) {
	if m.RestrictedStages.IsUnknown() {
		return nil, false
	}
	out := map[string]stagePerm{}
	for id, v := range m.RestrictedStages.Elements() {
		o, _ := v.(types.Object)
		if o.IsUnknown() {
			return nil, false
		}
		a := o.Attributes()
		teamSet, _ := a["team_ids"].(types.Set)
		userSet, _ := a["user_ids"].(types.Set)
		teams, ok1 := knownStrings(ctx, teamSet, diags)
		users, ok2 := knownStrings(ctx, userSet, diags)
		super, _ := a["super_admin"].(types.Bool)
		if !ok1 || !ok2 || super.IsUnknown() {
			return nil, false
		}
		out[id] = stagePerm{Teams: teams, Users: users, SuperAdmin: super.ValueBool()}
	}
	return out, true
}

func stagePermsMap(perms map[string]stagePerm) types.Map {
	elems := map[string]attr.Value{}
	for id, p := range perms {
		elems[id] = types.ObjectValueMust(stagePermAttrTypes, map[string]attr.Value{
			"team_ids":    stringSet(p.Teams),
			"user_ids":    stringSet(p.Users),
			"super_admin": types.BoolValue(p.SuperAdmin),
		})
	}
	return types.MapValueMust(types.ObjectType{AttrTypes: stagePermAttrTypes}, elems)
}

func (r *pipelineStagePermissionsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.RestrictedStages.IsNull() || cfg.RestrictedStages.IsUnknown() {
		return
	}
	for id, v := range cfg.RestrictedStages.Elements() {
		o, _ := v.(types.Object)
		if o.IsNull() || o.IsUnknown() {
			continue
		}
		a := o.Attributes()
		teams, _ := a["team_ids"].(types.Set)
		users, _ := a["user_ids"].(types.Set)
		super, _ := a["super_admin"].(types.Bool)
		if teams.IsUnknown() || users.IsUnknown() || super.IsUnknown() {
			continue
		}
		if super.ValueBool() && len(teams.Elements())+len(users.Elements()) > 0 {
			resp.Diagnostics.AddAttributeError(path.Root("restricted_stages").AtMapKey(id), "Super Admins only",
				fmt.Sprintf("Stage %q sets super_admin = true together with team_ids or user_ids. super_admin = true "+
					"restricts the stage to Super Admins only, and HubSpot rejects combining it with teams or users. "+
					"Use either super_admin = true or team_ids / user_ids.", id))
			continue
		}
		if len(teams.Elements()) == 0 && len(users.Elements()) == 0 && !super.ValueBool() {
			resp.Diagnostics.AddAttributeError(path.Root("restricted_stages").AtMapKey(id), "Nobody could edit the stage",
				fmt.Sprintf("Stage %q is restricted without team_ids, user_ids or super_admin = true, so nobody could edit "+
					"its records. Add at least one, or remove the stage from restricted_stages to open it.", id))
		}
	}
}

// getStages reads every stage's permission, in display order; nil when the
// pipeline does not exist.
func (r *pipelineStagePermissionsResource) getStages(ctx context.Context, objectType, pipelineID string) ([]stagePermWire, error) {
	var out struct {
		Stages []stagePermWire `json:"stages"`
	}
	if err := r.client.Get(ctx, pipelineRulesPath(objectType, pipelineID)+"/stage-edit-permissions", nil, &out); err != nil {
		if client.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if out.Stages == nil {
		out.Stages = []stagePermWire{}
	}
	return out.Stages, nil
}

func restrictedOf(stages []stagePermWire) map[string]stagePerm {
	out := map[string]stagePerm{}
	for _, s := range stages {
		if s.PermissionMode != "RESTRICTED" {
			continue
		}
		teams, users := append([]string{}, s.TeamIDs...), append([]string{}, s.UserIDs...)
		sort.Strings(teams)
		sort.Strings(users)
		out[s.PipelineStageID] = stagePerm{Teams: teams, Users: users, SuperAdmin: s.SuperAdmin}
	}
	return out
}

func stageIDsOf(stages []stagePermWire) []string {
	ids := make([]string, len(stages))
	for i, s := range stages {
		ids[i] = s.PipelineStageID
	}
	return ids
}

// ModifyPlan checks the stage IDs against the pipeline's stages.
func (r *pipelineStagePermissionsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil || (!req.State.Raw.IsNull() && req.Plan.Raw.Equal(req.State.Raw)) {
		return
	}
	var plan pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	objectType, ok1 := knownString(plan.ObjectType)
	pipelineID, ok2 := knownString(plan.PipelineID)
	if resp.Diagnostics.HasError() || !ok1 || !ok2 || plan.RestrictedStages.IsUnknown() || len(plan.RestrictedStages.Elements()) == 0 {
		return
	}
	stages, err := r.getStages(ctx, objectType, pipelineID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot stage permissions", pipelineRulesErrorDetail("read the stage permissions of pipeline "+pipelineID, err))
		return
	}
	if stages == nil {
		return
	}
	ids := make([]string, 0, len(plan.RestrictedStages.Elements()))
	for id := range plan.RestrictedStages.Elements() {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	checkStageIDs(&resp.Diagnostics, path.Root("restricted_stages"), pipelineID, ids, stageIDsOf(stages))
}

// put sets every stage of the pipeline: the restricted ones from want, the
// rest OPEN.
func (r *pipelineStagePermissionsResource) put(ctx context.Context, objectType, pipelineID string, want map[string]stagePerm) error {
	stages, err := r.getStages(ctx, objectType, pipelineID)
	if err != nil {
		return err
	}
	if stages == nil {
		return fmt.Errorf("pipeline %s (%s) does not exist", pipelineID, objectType)
	}
	body := make([]stagePermWire, 0, len(stages))
	for _, s := range stages {
		w := stagePermWire{PipelineStageID: s.PipelineStageID, PermissionMode: "OPEN", TeamIDs: []string{}, UserIDs: []string{}}
		if p, ok := want[s.PipelineStageID]; ok {
			w.PermissionMode = "RESTRICTED"
			w.TeamIDs, w.UserIDs, w.SuperAdmin = append([]string{}, p.Teams...), append([]string{}, p.Users...), p.SuperAdmin
		}
		body = append(body, w)
	}
	return r.client.Put(ctx, pipelineRulesPath(objectType, pipelineID)+"/stage-edit-permissions", map[string]any{"stages": body}, nil)
}

func permsMismatch(want, got map[string]stagePerm) string {
	norm := func(m map[string]stagePerm) map[string]stagePerm {
		out := map[string]stagePerm{}
		for k, v := range m {
			for _, s := range []*[]string{&v.Teams, &v.Users} {
				if len(*s) == 0 {
					*s = nil
				}
				sort.Strings(*s)
			}
			out[k] = v
		}
		return out
	}
	if reflect.DeepEqual(norm(want), norm(got)) {
		return ""
	}
	return fmt.Sprintf("HubSpot restricts %+v, want %+v.", norm(got), norm(want))
}

func (r *pipelineStagePermissionsResource) apply(ctx context.Context, plan pipelineStagePermissionsModel, state interface {
	Set(context.Context, any) diag.Diagnostics
}, diags *diag.Diagnostics) {
	want, _ := plan.desired(ctx, diags)
	if diags.HasError() {
		return
	}
	objectType, pipelineID := plan.ObjectType.ValueString(), plan.PipelineID.ValueString()
	if err := r.put(ctx, objectType, pipelineID, want); err != nil {
		diags.AddError("Unable to set HubSpot stage permissions", pipelineRulesErrorDetail("set the stage permissions of pipeline "+pipelineID, err))
		return
	}
	stages, err := r.getStages(ctx, objectType, pipelineID)
	if err == nil && stages == nil {
		err = fmt.Errorf("pipeline %s is missing right after its stage permissions were set", pipelineID)
	}
	if err != nil {
		diags.AddError("Unable to read HubSpot stage permissions", pipelineRulesErrorDetail("read the stage permissions of pipeline "+pipelineID, err))
		return
	}
	got := restrictedOf(stages)
	s := plan
	s.ID = types.StringValue(pipelineRulesID(objectType, pipelineID))
	s.RestrictedStages = stagePermsMap(got)
	diags.Append(state.Set(ctx, s)...)
	if msg := permsMismatch(want, got); msg != "" {
		diags.AddError("HubSpot did not apply the stage permissions", msg)
	}
}

func (r *pipelineStagePermissionsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *pipelineStagePermissionsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *pipelineStagePermissionsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, pipelineID := state.ObjectType.ValueString(), state.PipelineID.ValueString()
	stages, err := r.getStages(ctx, objectType, pipelineID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot stage permissions", pipelineRulesErrorDetail("read the stage permissions of pipeline "+pipelineID, err))
		return
	}
	if stages == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.ID = types.StringValue(pipelineRulesID(objectType, pipelineID))
	state.RestrictedStages = stagePermsMap(restrictedOf(stages))
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Delete opens every stage of the pipeline again.
func (r *pipelineStagePermissionsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state pipelineStagePermissionsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, pipelineID := state.ObjectType.ValueString(), state.PipelineID.ValueString()
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		stages, err := r.getStages(ctx, objectType, pipelineID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot stage permissions", pipelineRulesErrorDetail("read the stage permissions of pipeline "+pipelineID, err))
			return
		}
		if stages == nil || len(restrictedOf(stages)) == 0 {
			return
		}
		if attempt == 0 {
			if err := r.put(ctx, objectType, pipelineID, nil); err != nil {
				resp.Diagnostics.AddError("Unable to open HubSpot pipeline stages", pipelineRulesErrorDetail("open the stages of pipeline "+pipelineID, err))
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot pipeline stages are open", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot pipeline stages still restricted",
		fmt.Sprintf("HubSpot accepted opening every stage of pipeline %s but still restricts some. Check the stage "+
			"permissions in HubSpot and run the destroy again.", pipelineID))
}

func (r *pipelineStagePermissionsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importPipelineKey(ctx, req, resp)
}
