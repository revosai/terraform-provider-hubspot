// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                = &associationResource{}
	_ resource.ResourceWithConfigure   = &associationResource{}
	_ resource.ResourceWithImportState = &associationResource{}
	_ resource.ResourceWithModifyPlan  = &associationResource{}
)

const (
	// associationPageSize is the API's maximum page size for association reads.
	associationPageSize = 500
	// associationSettleDelay separates the confirming reads after a write.
	associationSettleDelay = time.Second
	// associationMaxArchives bounds re-archiving a label HubSpot restores.
	associationMaxArchives = 3
)

// associationResource implements hubspot_association: the association
// between two CRM records, with an authoritative set of labels resolved by
// name (USER_DEFINED type IDs are portal-specific).
type associationResource struct {
	client *client.Client
}

// NewAssociationResource returns the hubspot_association resource.
func NewAssociationResource() resource.Resource {
	return &associationResource{}
}

type associationResourceModel struct {
	ID             types.String `tfsdk:"id"`
	FromObjectType types.String `tfsdk:"from_object_type"`
	FromID         types.String `tfsdk:"from_id"`
	ToObjectType   types.String `tfsdk:"to_object_type"`
	ToID           types.String `tfsdk:"to_id"`
	Labels         types.Set    `tfsdk:"labels"`
	TypeIDs        types.Set    `tfsdk:"type_ids"`
}

// assocTypeWire is one association type of a record pair or a label
// definition; label is null for the pair's unlabeled default type.
type assocTypeWire struct {
	Category string  `json:"category"`
	TypeID   int64   `json:"typeId"`
	Label    *string `json:"label"`
}

type assocSpecWire struct {
	AssociationCategory string `json:"associationCategory"`
	AssociationTypeID   int64  `json:"associationTypeId"`
}

type assocEdgesPage struct {
	Results []struct {
		ToObjectID       json.Number     `json:"toObjectId"`
		AssociationTypes []assocTypeWire `json:"associationTypes"`
	} `json:"results"`
	Paging *struct {
		Next *struct {
			After string `json:"after"`
		} `json:"next"`
	} `json:"paging"`
}

func (r *associationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_association"
}

func (r *associationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	objectType := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Required:            true,
			MarkdownDescription: desc + " Changing this forces replacement.",
			Validators: []validator.String{
				stringvalidator.RegexMatches(crmObjectTypePattern, "must be an object type name or ID, e.g. contacts or 2-1234567"),
			},
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		}
	}
	recordID := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Required:            true,
			MarkdownDescription: desc + " Changing this forces replacement.",
			Validators:          []validator.String{numericString("record ID")},
			PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Associates two CRM records — a contact with a company, a deal with a company, two " +
			"custom-object rows — optionally with association labels (`/crm/v4/objects/…/associations`). Like " +
			"`hubspot_crm_record`, it is meant for **seed data and test fixtures**, not for managing CRM data at " +
			"scale.\n\n" +
			"Requires the `crm.objects.{objectType}.read` and `.write` scopes for **both** object types.\n\n" +
			"**Labels are names, resolved per portal.** `labels` holds association label names in the from → to " +
			"direction (for example `Primary` or a custom `Decision maker`); the provider looks up the portal's " +
			"type IDs by name, so the same configuration works in every portal. An unknown or ambiguous name " +
			"fails at plan time. Define custom labels with `hubspot_association_label`.\n\n" +
			"**The resource owns the record pair.** The labels between the two records are exactly `labels` — " +
			"labels added in HubSpot show up as drift and are removed on the next apply — so use one " +
			"`hubspot_association` per pair. Without labels, the plain (unlabeled) association is managed.\n\n" +
			"Changing any of the four record attributes forces replacement. Destroying the resource removes " +
			"**every** association between the two records; the records themselves are untouched.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`{from_object_type}/{from_id}/{to_object_type}/{to_id}`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"from_object_type": objectType("Object type of the record the association starts from, e.g. `contacts`."),
			"from_id":          recordID("ID of the record the association starts from, e.g. `hubspot_crm_record.example.id`."),
			"to_object_type":   objectType("Object type of the associated record, e.g. `companies`."),
			"to_id":            recordID("ID of the associated record."),
			"labels": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default:     setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
				MarkdownDescription: "Association label names in the from → to direction (exact, case-sensitive), " +
					"e.g. `[\"Primary\", \"Decision maker\"]`. For paired labels use the name of the from → to side. " +
					"Empty or unset manages the plain unlabeled association. Labels set on the pair in HubSpot that " +
					"are not listed here are removed.",
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1)),
				},
			},
			"type_ids": schema.SetAttribute{
				Computed:    true,
				ElementType: types.Int64Type,
				MarkdownDescription: "The portal's association type IDs of `labels`, in the from → to direction " +
					"(the unlabeled default type is not included).",
			},
		},
	}
}

func (r *associationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func associationErrorDetail(from, to, action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusForbidden:
			msg += fmt.Sprintf("\n\nA 403 usually means the token is missing record scopes for %q or %q: "+
				"crm.objects.{type}.read and .write are needed for both object types.", from, to)
		case http.StatusNotFound:
			msg += "\n\nA 404 usually means one of the two records does not exist (or was archived)."
		}
	}
	return msg
}

// resolveLabels maps label names to the from→to association types.
func (r *associationResource) resolveLabels(ctx context.Context, from, to string, names []string) ([]assocSpecWire, diag.Diagnostics) {
	var diags diag.Diagnostics
	if len(names) == 0 {
		return nil, diags
	}
	var defs struct {
		Results []assocTypeWire `json:"results"`
	}
	if err := r.client.Get(ctx, assocLabelsPath(from, to), nil, &defs); err != nil {
		diags.AddError("Unable to read HubSpot association labels",
			associationErrorDetail(from, to, "list the "+from+" → "+to+" association labels", err))
		return nil, diags
	}
	byName := map[string][]assocTypeWire{}
	var available []string
	for _, d := range defs.Results {
		if d.Label == nil || *d.Label == "" {
			continue
		}
		if len(byName[*d.Label]) == 0 {
			available = append(available, strconv.Quote(*d.Label))
		}
		byName[*d.Label] = append(byName[*d.Label], d)
	}
	sort.Strings(available)
	specs := make([]assocSpecWire, 0, len(names))
	for _, n := range names {
		matches := byName[n]
		switch len(matches) {
		case 0:
			list := "none"
			if len(available) > 0 {
				list = strings.Join(available, ", ")
			}
			diags.AddAttributeError(path.Root("labels"), "Unknown HubSpot association label",
				fmt.Sprintf("No %s → %s association label is named %q. Labels for this direction: %s. Label names "+
					"are case-sensitive and directional: a paired label has a different name on each side.",
					from, to, n, list))
		case 1:
			specs = append(specs, assocSpecWire{AssociationCategory: matches[0].Category, AssociationTypeID: matches[0].TypeID})
		default:
			ids := make([]string, len(matches))
			for i, m := range matches {
				ids[i] = fmt.Sprintf("%d (%s)", m.TypeID, m.Category)
			}
			diags.AddAttributeError(path.Root("labels"), "Ambiguous HubSpot association label",
				fmt.Sprintf("The %s → %s label name %q matches more than one label: type IDs %s. Rename one of them "+
					"in HubSpot.", from, to, n, strings.Join(ids, ", ")))
		}
	}
	return specs, diags
}

func specIDs(specs []assocSpecWire) []int64 {
	out := make([]int64, len(specs))
	for i, s := range specs {
		out[i] = s.AssociationTypeID
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func knownStrings(ctx context.Context, s types.Set, diags *diag.Diagnostics) ([]string, bool) {
	if s.IsNull() {
		return []string{}, true
	}
	if s.IsUnknown() {
		return nil, false
	}
	for _, e := range s.Elements() {
		if e.IsUnknown() {
			return nil, false
		}
	}
	out, d := setStrings(ctx, s)
	diags.Append(d...)
	sort.Strings(out)
	return out, true
}

// ModifyPlan resolves label names at plan time (unknown or ambiguous names
// fail before apply) and plans the resulting type IDs.
func (r *associationResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var plan associationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.FromObjectType.IsUnknown() || plan.ToObjectType.IsUnknown() {
		return
	}
	names, ok := knownStrings(ctx, plan.Labels, &resp.Diagnostics)
	if !ok {
		return
	}
	if !req.State.Raw.IsNull() {
		var state associationResourceModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if prior, ok := knownStrings(ctx, state.Labels, &resp.Diagnostics); ok && strings.Join(prior, "\x00") == strings.Join(names, "\x00") &&
			state.FromObjectType.Equal(plan.FromObjectType) && state.ToObjectType.Equal(plan.ToObjectType) {
			return // unchanged: keep the prior type_ids without an API call
		}
	}
	specs, diags := r.resolveLabels(ctx, plan.FromObjectType.ValueString(), plan.ToObjectType.ValueString(), names)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ids, d := types.SetValueFrom(ctx, types.Int64Type, specIDs(specs))
	resp.Diagnostics.Append(d...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("type_ids"), ids)...)
}

func recordAssociationsPath(from, fromID, to string) string {
	return "/crm/v4/objects/" + url.PathEscape(from) + "/" + url.PathEscape(fromID) + "/associations/" + url.PathEscape(to)
}

// readEdge returns the labeled types of the from→to edge; found is false
// when the pair is not associated or the from-record does not exist.
func (r *associationResource) readEdge(ctx context.Context, from, fromID, to, toID string) (labeled []assocTypeWire, found bool, err error) {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(associationPageSize))
	for {
		var page assocEdgesPage
		if err := r.client.Get(ctx, recordAssociationsPath(from, fromID, to), q, &page); err != nil {
			if client.IsNotFound(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		for _, res := range page.Results {
			if res.ToObjectID.String() != toID {
				continue
			}
			for _, t := range res.AssociationTypes {
				if t.Label != nil && *t.Label != "" {
					labeled = append(labeled, t)
				}
			}
			return labeled, true, nil
		}
		if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" || page.Paging.Next.After == q.Get("after") {
			return nil, false, nil
		}
		q.Set("after", page.Paging.Next.After)
	}
}

// fromEdge fills labels and type_ids from the edge's labeled types.
func (m *associationResourceModel) fromEdge(ctx context.Context, labeled []assocTypeWire, diags *diag.Diagnostics) {
	names := make([]string, 0, len(labeled))
	ids := make([]int64, 0, len(labeled))
	for _, t := range labeled {
		names = append(names, *t.Label)
		ids = append(ids, t.TypeID)
	}
	sort.Strings(names)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var d diag.Diagnostics
	m.Labels, d = types.SetValueFrom(ctx, types.StringType, names)
	diags.Append(d...)
	m.TypeIDs, d = types.SetValueFrom(ctx, types.Int64Type, ids)
	diags.Append(d...)
	m.ID = types.StringValue(strings.Join([]string{m.FromObjectType.ValueString(), m.FromID.ValueString(),
		m.ToObjectType.ValueString(), m.ToID.ValueString()}, "/"))
}

// write makes the pair's labels exactly the planned ones: a labeled PUT (or
// the unlabeled PUT when there are none), then an explicit archive of any
// label that is still there — so the result does not depend on whether
// HubSpot's PUT replaces or appends. It returns the confirmed edge.
func (r *associationResource) write(ctx context.Context, plan associationResourceModel, verb string) ([]assocTypeWire, diag.Diagnostics) {
	var diags diag.Diagnostics
	from, fromID := plan.FromObjectType.ValueString(), plan.FromID.ValueString()
	to, toID := plan.ToObjectType.ValueString(), plan.ToID.ValueString()
	names, _ := knownStrings(ctx, plan.Labels, &diags)
	specs, d := r.resolveLabels(ctx, from, to, names)
	diags.Append(d...)
	if diags.HasError() {
		return nil, diags
	}
	pair := fmt.Sprintf("%s %s → %s %s", from, fromID, to, toID)
	var err error
	if len(specs) > 0 {
		err = r.client.Put(ctx, recordAssociationsPath(from, fromID, to)+"/"+url.PathEscape(toID), specs, nil)
	} else {
		// The unlabeled PUT only for a pair that is not associated yet: on an
		// existing pair it is a no-op at best, and on a real portal it raced
		// with the label archive below (an archived "Primary" came back).
		var exists bool
		if _, exists, err = r.readEdge(ctx, from, fromID, to, toID); err == nil && !exists {
			err = r.client.Put(ctx, "/crm/v4/objects/"+url.PathEscape(from)+"/"+url.PathEscape(fromID)+
				"/associations/default/"+url.PathEscape(to)+"/"+url.PathEscape(toID), nil, nil)
		}
	}
	if err != nil {
		diags.AddError("Unable to "+verb+" HubSpot association", associationErrorDetail(from, to, verb+" the association "+pair, err))
		return nil, diags
	}

	want := map[int64]bool{}
	for _, s := range specs {
		want[s.AssociationTypeID] = true
	}
	// Confirm with two consecutive clean reads, associationSettleDelay apart:
	// HubSpot was seen restoring an archived label just after the read that
	// confirmed its removal. A label that comes back is archived again, at
	// most associationMaxArchives times; anything still wrong after that is
	// reported by finish() with HubSpot's labels persisted.
	var labeled []assocTypeWire
	found, clean, archives := false, false, 0
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				diags.AddError("Unable to read back HubSpot association", ctx.Err().Error())
				return nil, diags
			case <-time.After(associationSettleDelay):
			}
		}
		labeled, found, err = r.readEdge(ctx, from, fromID, to, toID)
		if err != nil {
			diags.AddError("Unable to read back HubSpot association", associationErrorDetail(from, to, "read the association "+pair, err))
			return nil, diags
		}
		if !found {
			clean = false
			continue
		}
		var extra []assocSpecWire
		for _, t := range labeled {
			if !want[t.TypeID] {
				extra = append(extra, assocSpecWire{AssociationCategory: t.Category, AssociationTypeID: t.TypeID})
			}
		}
		if len(extra) == 0 {
			if clean {
				return labeled, diags
			}
			clean = true
			continue
		}
		clean = false
		if archives >= associationMaxArchives {
			return labeled, diags
		}
		archives++
		body := map[string]any{"inputs": []map[string]any{{
			"from": map[string]string{"id": fromID}, "to": map[string]string{"id": toID}, "types": extra,
		}}}
		if err := r.client.Post(ctx, "/crm/v4/associations/"+url.PathEscape(from)+"/"+url.PathEscape(to)+"/batch/labels/archive", body, nil); err != nil {
			diags.AddError("Unable to remove HubSpot association labels",
				associationErrorDetail(from, to, "remove labels from the association "+pair, err))
			return labeled, diags
		}
	}
	if !found {
		diags.AddError("HubSpot association not found after writing it",
			fmt.Sprintf("HubSpot accepted the association %s but does not return it.", pair))
		return nil, diags
	}
	return labeled, diags
}

// finish persists the confirmed edge and reports labels HubSpot did not apply.
func (r *associationResource) finish(ctx context.Context, plan associationResourceModel, labeled []assocTypeWire, diags *diag.Diagnostics, set func(associationResourceModel) diag.Diagnostics) {
	want, _ := knownStrings(ctx, plan.Labels, diags)
	state := plan
	state.fromEdge(ctx, labeled, diags)
	diags.Append(set(state)...)
	have, _ := knownStrings(ctx, state.Labels, diags)
	if strings.Join(want, "\x00") != strings.Join(have, "\x00") {
		diags.AddError("HubSpot did not apply the association labels",
			fmt.Sprintf("Wanted labels %q but HubSpot has %q on %s. The state records HubSpot's labels, so the next "+
				"plan shows the difference again (check the association limits configured for these object types).",
				want, have, state.ID.ValueString()))
	}
}

func (r *associationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan associationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	labeled, diags := r.write(ctx, plan, "create")
	resp.Diagnostics.Append(diags...)
	if labeled == nil && diags.HasError() {
		return
	}
	r.finish(ctx, plan, labeled, &resp.Diagnostics, func(m associationResourceModel) diag.Diagnostics {
		return resp.State.Set(ctx, &m)
	})
}

func (r *associationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state associationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	from, to := state.FromObjectType.ValueString(), state.ToObjectType.ValueString()
	labeled, found, err := r.readEdge(ctx, from, state.FromID.ValueString(), to, state.ToID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read HubSpot association",
			associationErrorDetail(from, to, "read the association "+state.ID.ValueString(), err))
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	state.fromEdge(ctx, labeled, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *associationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan associationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	labeled, diags := r.write(ctx, plan, "update")
	resp.Diagnostics.Append(diags...)
	if labeled == nil && diags.HasError() {
		return
	}
	r.finish(ctx, plan, labeled, &resp.Diagnostics, func(m associationResourceModel) diag.Diagnostics {
		return resp.State.Set(ctx, &m)
	})
}

func (r *associationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state associationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	from, fromID := state.FromObjectType.ValueString(), state.FromID.ValueString()
	to, toID := state.ToObjectType.ValueString(), state.ToID.ValueString()
	if err := r.client.Delete(ctx, recordAssociationsPath(from, fromID, to)+"/"+url.PathEscape(toID), nil); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to remove HubSpot association",
			associationErrorDetail(from, to, "remove the association "+state.ID.ValueString(), err))
		return
	}
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		_, found, err := r.readEdge(ctx, from, fromID, to, toID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to confirm HubSpot association removal",
				associationErrorDetail(from, to, "read the association "+state.ID.ValueString(), err))
			return
		}
		if !found {
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot association removal", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot association still present after removal",
		fmt.Sprintf("HubSpot accepted the removal of %s but still returns it. Check the records in HubSpot; if the "+
			"association is gone there, run the destroy again.", state.ID.ValueString()))
}

func (r *associationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 4 || !crmObjectTypePattern.MatchString(parts[0]) || !crmObjectTypePattern.MatchString(parts[2]) ||
		!numericIDRegexp.MatchString(parts[1]) || !numericIDRegexp.MatchString(parts[3]) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected {from_object_type}/{from_id}/{to_object_type}/{to_id}, e.g. contacts/51/companies/9001; got %q.", req.ID))
		return
	}
	for i, attrName := range []string{"from_object_type", "from_id", "to_object_type", "to_id"} {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrName), parts[i])...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
