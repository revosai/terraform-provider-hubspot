// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"reflect"
	"slices"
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
	_ resource.Resource                   = &pipelineRulesResource{}
	_ resource.ResourceWithConfigure      = &pipelineRulesResource{}
	_ resource.ResourceWithImportState    = &pipelineRulesResource{}
	_ resource.ResourceWithValidateConfig = &pipelineRulesResource{}
	_ resource.ResourceWithModifyPlan     = &pipelineRulesResource{}
)

// pipelineRulesResource implements hubspot_pipeline_rules: the three
// validation rules of a pipeline. Approval rules are never touched.
type pipelineRulesResource struct {
	client *client.Client
}

// NewPipelineRulesResource returns the hubspot_pipeline_rules resource.
func NewPipelineRulesResource() resource.Resource {
	return &pipelineRulesResource{}
}

type pipelineRulesModel struct {
	ID                  types.String `tfsdk:"id"`
	ObjectType          types.String `tfsdk:"object_type"`
	PipelineID          types.String `tfsdk:"pipeline_id"`
	NoBackwardsMovement types.Object `tfsdk:"no_backwards_movement"`
	NoSkippingStages    types.Object `tfsdk:"no_skipping_stages"`
	CreationStageIDs    types.Set    `tfsdk:"creation_stage_ids"`
}

var seqRuleAttrTypes = map[string]attr.Type{
	"all_stages": types.BoolType,
	"stage_ids":  types.SetType{ElemType: types.StringType},
}

// seqRule is a sequence validation rule (no backwards movement, no
// skipping): off when neither all stages nor any stage is set.
type seqRule struct {
	All bool
	IDs []string
}

func (s seqRule) off() bool { return !s.All && len(s.IDs) == 0 }

type seqRuleWire struct {
	EnabledForAllStages bool     `json:"enabledForAllStages"`
	PipelineStageIDs    []string `json:"pipelineStageIds"`
}

type creationRuleWire struct {
	PipelineStageIDs []string `json:"pipelineStageIds"`
}

type governanceRulesWire struct {
	NoBackwardsMovementRule seqRuleWire      `json:"noBackwardsMovementRule"`
	NoSkippingStagesRule    seqRuleWire      `json:"noSkippingStagesRule"`
	ObjectCreationRule      creationRuleWire `json:"objectCreationRule"`
}

type pipelineRulesWire struct {
	GovernanceValidationRules governanceRulesWire `json:"governanceValidationRules"`
}

// rules is the provider's view of the three validation rules.
type rules struct {
	NoBackwards, NoSkipping seqRule
	Creation                []string
}

func fromWire(w governanceRulesWire) rules {
	norm := func(ids []string) []string {
		out := append([]string{}, ids...)
		sort.Strings(out)
		return out
	}
	return rules{
		NoBackwards: seqRule{All: w.NoBackwardsMovementRule.EnabledForAllStages, IDs: norm(w.NoBackwardsMovementRule.PipelineStageIDs)},
		NoSkipping:  seqRule{All: w.NoSkippingStagesRule.EnabledForAllStages, IDs: norm(w.NoSkippingStagesRule.PipelineStageIDs)},
		Creation:    norm(w.ObjectCreationRule.PipelineStageIDs),
	}
}

func (r rules) toWire() governanceRulesWire {
	seq := func(s seqRule) seqRuleWire {
		return seqRuleWire{EnabledForAllStages: s.All, PipelineStageIDs: append([]string{}, s.IDs...)}
	}
	return governanceRulesWire{
		NoBackwardsMovementRule: seq(r.NoBackwards),
		NoSkippingStagesRule:    seq(r.NoSkipping),
		ObjectCreationRule:      creationRuleWire{PipelineStageIDs: append([]string{}, r.Creation...)},
	}
}

func (r rules) stageIDs() []string {
	return slices.Concat(r.NoBackwards.IDs, r.NoSkipping.IDs, r.Creation)
}

func (r *pipelineRulesResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_pipeline_rules"
}

func (r *pipelineRulesResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	seq := func(desc string) schema.SingleNestedAttribute {
		return schema.SingleNestedAttribute{
			Optional:            true,
			MarkdownDescription: desc + " Unset = the rule is off. Set exactly one of `all_stages = true` or `stage_ids`.",
			Attributes: map[string]schema.Attribute{
				"all_stages": schema.BoolAttribute{
					Optional: true, Computed: true, Default: booldefault.StaticBool(false),
					MarkdownDescription: "Apply the rule to every stage. Defaults to `false`.",
				},
				"stage_ids": schema.SetAttribute{
					Optional: true, Computed: true, ElementType: types.StringType,
					Default:             setdefault.StaticValue(types.SetValueMust(types.StringType, nil)),
					MarkdownDescription: "Apply the rule to these stages only. Must be empty with `all_stages = true`.",
				},
			},
		}
	}
	attrs := pipelineKeyAttributes("rules")
	attrs["no_backwards_movement"] = seq("Records cannot be moved backwards **from** the selected stages.")
	attrs["no_skipping_stages"] = seq("Records cannot **skip** the selected stages.")
	attrs["creation_stage_ids"] = schema.SetAttribute{
		Optional:    true,
		ElementType: types.StringType,
		MarkdownDescription: "The stages new records may be created in. Unset or `[]` = records may be created in " +
			"any stage.",
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages the **validation rules** of a pipeline (Pipeline Rules API, " +
			"`/crm/pipelines-rules/2026-09`): whether records may move backwards, whether they may skip stages, and " +
			"which stages they may be created in. Requires the `crm.pipelines.governance.read` and " +
			"`crm.pipelines.governance.write` scopes and a Professional or Enterprise subscription.\n\n" +
			"The resource is authoritative for those three rules: a rule left out is off, and rules changed in " +
			"HubSpot are changed back. **Approval rules** (Sales Hub Enterprise) are not managed and are never " +
			"changed or removed. Stage IDs that are not stages of the pipeline fail at plan time.\n\n" +
			"Destroying the resource **turns the three validation rules off**; the pipeline, its stages and its " +
			"approval rules are untouched. For who may edit records in a stage, see " +
			"`hubspot_pipeline_stage_permissions`.",
		Attributes: attrs,
	}
}

func (r *pipelineRulesResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// seqRuleFromObject reads a configured or planned rule; ok=false while any
// part is unknown.
func seqRuleFromObject(ctx context.Context, o types.Object, diags *diag.Diagnostics) (seqRule, bool) {
	if o.IsNull() {
		return seqRule{}, true
	}
	if o.IsUnknown() {
		return seqRule{}, false
	}
	a := o.Attributes()
	all, _ := a["all_stages"].(types.Bool)
	ids, _ := a["stage_ids"].(types.Set)
	if all.IsUnknown() {
		return seqRule{}, false
	}
	list, ok := knownStrings(ctx, ids, diags)
	if !ok {
		return seqRule{}, false
	}
	return seqRule{All: all.ValueBool(), IDs: list}, true
}

func seqRuleObject(s seqRule) types.Object {
	if s.off() {
		return types.ObjectNull(seqRuleAttrTypes)
	}
	return types.ObjectValueMust(seqRuleAttrTypes, map[string]attr.Value{
		"all_stages": types.BoolValue(s.All),
		"stage_ids":  stringSet(s.IDs),
	})
}

// desired reads the planned rules; ok=false while anything is unknown.
func (m pipelineRulesModel) desired(ctx context.Context, diags *diag.Diagnostics) (rules, bool) {
	nb, ok1 := seqRuleFromObject(ctx, m.NoBackwardsMovement, diags)
	ns, ok2 := seqRuleFromObject(ctx, m.NoSkippingStages, diags)
	oc, ok3 := knownStrings(ctx, m.CreationStageIDs, diags)
	return rules{NoBackwards: nb, NoSkipping: ns, Creation: oc}, ok1 && ok2 && ok3
}

// fromRules stores HubSpot's rules, keeping the prior representation of an
// empty creation_stage_ids (null or []).
func (m *pipelineRulesModel) fromRules(r rules) {
	m.ID = types.StringValue(pipelineRulesID(m.ObjectType.ValueString(), m.PipelineID.ValueString()))
	m.NoBackwardsMovement = seqRuleObject(r.NoBackwards)
	m.NoSkippingStages = seqRuleObject(r.NoSkipping)
	switch {
	case len(r.Creation) > 0:
		m.CreationStageIDs = stringSet(r.Creation)
	case m.CreationStageIDs.IsUnknown() || m.CreationStageIDs.IsNull():
		m.CreationStageIDs = types.SetNull(types.StringType)
	default:
		m.CreationStageIDs = stringSet(nil)
	}
}

func (r *pipelineRulesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg pipelineRulesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for name, o := range map[string]types.Object{"no_backwards_movement": cfg.NoBackwardsMovement, "no_skipping_stages": cfg.NoSkippingStages} {
		if o.IsNull() || o.IsUnknown() {
			continue
		}
		a := o.Attributes()
		all, _ := a["all_stages"].(types.Bool)
		ids, _ := a["stage_ids"].(types.Set)
		if all.IsUnknown() || ids.IsUnknown() {
			continue
		}
		switch {
		case all.ValueBool() && len(ids.Elements()) > 0:
			resp.Diagnostics.AddAttributeError(path.Root(name), "Conflicting pipeline rule settings",
				"Set either all_stages = true or stage_ids, not both: HubSpot requires stage_ids to be empty when a "+
					"rule applies to all stages.")
		case !all.ValueBool() && len(ids.Elements()) == 0:
			resp.Diagnostics.AddAttributeError(path.Root(name), "Empty pipeline rule",
				"Set all_stages = true or list stage_ids. To turn the rule off, remove the "+name+" attribute.")
		}
	}
}

// ModifyPlan checks the stage IDs against the pipeline's stages.
func (r *pipelineRulesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil || (!req.State.Raw.IsNull() && req.Plan.Raw.Equal(req.State.Raw)) {
		return
	}
	var plan pipelineRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	objectType, ok1 := knownString(plan.ObjectType)
	pipelineID, ok2 := knownString(plan.PipelineID)
	want, ok3 := plan.desired(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || !ok1 || !ok2 || !ok3 || len(want.stageIDs()) == 0 {
		return
	}
	stages, err := pipelineStageIDs(ctx, r.client, objectType, pipelineID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot pipeline", pipelineRulesErrorDetail("read pipeline "+pipelineID, err))
		return
	}
	if stages == nil {
		return // the pipeline is created in this apply, or the apply reports it missing
	}
	checkStageIDs(&resp.Diagnostics, path.Root("no_backwards_movement").AtName("stage_ids"), pipelineID, want.NoBackwards.IDs, stages)
	checkStageIDs(&resp.Diagnostics, path.Root("no_skipping_stages").AtName("stage_ids"), pipelineID, want.NoSkipping.IDs, stages)
	checkStageIDs(&resp.Diagnostics, path.Root("creation_stage_ids"), pipelineID, want.Creation, stages)
}

// get reads the rules; found=false means HubSpot answered 404 (no ruleset or
// no pipeline).
func (r *pipelineRulesResource) get(ctx context.Context, objectType, pipelineID string) (rules, bool, error) {
	var w pipelineRulesWire
	if err := r.client.Get(ctx, pipelineRulesPath(objectType, pipelineID), nil, &w); err != nil {
		if client.IsNotFound(err) {
			return rules{}, false, nil
		}
		return rules{}, false, err
	}
	return fromWire(w.GovernanceValidationRules), true, nil
}

// write sets the three validation rules: a PATCH, which leaves approval
// rules alone, or a PUT when the pipeline has no ruleset yet.
func (r *pipelineRulesResource) write(ctx context.Context, objectType, pipelineID string, want rules) error {
	g := want.toWire()
	p := pipelineRulesPath(objectType, pipelineID)
	err := r.client.Patch(ctx, p, map[string]any{
		"noBackwardsMovementRule": g.NoBackwardsMovementRule,
		"noSkippingStagesRule":    g.NoSkippingStagesRule,
		"objectCreationRule":      g.ObjectCreationRule,
	}, nil)
	if client.IsNotFound(err) {
		err = r.client.Put(ctx, p, map[string]any{"governanceValidationRules": g}, nil)
	}
	return err
}

func rulesMismatch(want, got rules) string {
	norm := func(r rules) rules {
		for _, s := range []*[]string{&r.NoBackwards.IDs, &r.NoSkipping.IDs, &r.Creation} {
			if len(*s) == 0 {
				*s = nil
			}
			sort.Strings(*s)
		}
		return r
	}
	if reflect.DeepEqual(norm(want), norm(got)) {
		return ""
	}
	return fmt.Sprintf("HubSpot has %+v, want %+v.", norm(got), norm(want))
}

func (r *pipelineRulesResource) apply(ctx context.Context, plan pipelineRulesModel, state interface {
	Set(context.Context, any) diag.Diagnostics
}, diags *diag.Diagnostics) {
	want, _ := plan.desired(ctx, diags)
	if diags.HasError() {
		return
	}
	objectType, pipelineID := plan.ObjectType.ValueString(), plan.PipelineID.ValueString()
	if err := r.write(ctx, objectType, pipelineID, want); err != nil {
		diags.AddError("Unable to set HubSpot pipeline rules", pipelineRulesErrorDetail("set the rules of pipeline "+pipelineID, err))
		return
	}
	got, found, err := r.get(ctx, objectType, pipelineID)
	if err == nil && !found {
		err = fmt.Errorf("the rules of pipeline %s are missing right after they were written", pipelineID)
	}
	if err != nil {
		diags.AddError("Unable to read HubSpot pipeline rules", pipelineRulesErrorDetail("read the rules of pipeline "+pipelineID, err))
		return
	}
	s := plan
	s.fromRules(got)
	diags.Append(state.Set(ctx, s)...)
	if msg := rulesMismatch(want, got); msg != "" {
		diags.AddError("HubSpot did not apply the pipeline rules", msg)
	}
}

func (r *pipelineRulesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan pipelineRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *pipelineRulesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan pipelineRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *pipelineRulesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state pipelineRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, pipelineID := state.ObjectType.ValueString(), state.PipelineID.ValueString()
	got, found, err := r.get(ctx, objectType, pipelineID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot pipeline rules", pipelineRulesErrorDetail("read the rules of pipeline "+pipelineID, err))
		return
	}
	if !found {
		// No ruleset, or no pipeline: the pipeline decides.
		stages, err := pipelineStageIDs(ctx, r.client, objectType, pipelineID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot pipeline", pipelineRulesErrorDetail("read pipeline "+pipelineID, err))
			return
		}
		if stages == nil {
			resp.State.RemoveResource(ctx)
			return
		}
		got = rules{}
	}
	state.fromRules(got)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Delete turns the validation rules off (a DELETE would also remove the
// approval rules this resource doesn't manage).
func (r *pipelineRulesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state pipelineRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, pipelineID := state.ObjectType.ValueString(), state.PipelineID.ValueString()
	g := rules{}.toWire()
	err := r.client.Patch(ctx, pipelineRulesPath(objectType, pipelineID), map[string]any{
		"noBackwardsMovementRule": g.NoBackwardsMovementRule,
		"noSkippingStagesRule":    g.NoSkippingStagesRule,
		"objectCreationRule":      g.ObjectCreationRule,
	}, nil)
	if client.IsNotFound(err) {
		return // no ruleset (nothing is on) or no pipeline
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to turn off HubSpot pipeline rules", pipelineRulesErrorDetail("turn off the rules of pipeline "+pipelineID, err))
		return
	}
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		got, found, err := r.get(ctx, objectType, pipelineID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to read HubSpot pipeline rules", pipelineRulesErrorDetail("read the rules of pipeline "+pipelineID, err))
			return
		}
		if !found || rulesMismatch(rules{}, got) == "" {
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot pipeline rules are off", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot pipeline rules still on",
		fmt.Sprintf("HubSpot accepted turning off the rules of pipeline %s but still returns them. Check the pipeline's "+
			"rules in HubSpot and run the destroy again.", pipelineID))
}

func (r *pipelineRulesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importPipelineKey(ctx, req, resp)
}
