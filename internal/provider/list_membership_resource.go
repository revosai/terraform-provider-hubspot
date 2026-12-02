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
	"github.com/hashicorp/terraform-plugin-framework/attr"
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
	_ resource.Resource                = &listMembershipResource{}
	_ resource.ResourceWithConfigure   = &listMembershipResource{}
	_ resource.ResourceWithImportState = &listMembershipResource{}
	_ resource.ResourceWithModifyPlan  = &listMembershipResource{}
)

const (
	// listMembershipPageSize is the API's maximum page size for membership
	// reads.
	listMembershipPageSize = 250
	// listMembershipChunkSize bounds the record IDs sent per membership write.
	listMembershipChunkSize = 10000
	// listMembershipReadBackAttempts bounds the re-reads after a write while
	// waiting for the change to become visible.
	listMembershipReadBackAttempts = 6
)

// listMembershipRecordIDPattern matches list and record IDs (numeric strings).
var listMembershipRecordIDPattern = numericIDRegexp

// listMembershipResource implements hubspot_list_membership: the static,
// authoritative membership of a MANUAL or SNAPSHOT list, managed via the
// Lists v3 membership endpoints. Intended for fixtures and small curated
// lists; DYNAMIC membership is computed by HubSpot and never managed.
type listMembershipResource struct {
	client *client.Client
}

// NewListMembershipResource returns the hubspot_list_membership resource.
func NewListMembershipResource() resource.Resource {
	return &listMembershipResource{}
}

type listMembershipResourceModel struct {
	ID        types.String `tfsdk:"id"`
	ListID    types.String `tfsdk:"list_id"`
	RecordIDs types.Set    `tfsdk:"record_ids"`
}

type membershipChangeWire struct {
	RecordIDsToAdd    []string `json:"recordIdsToAdd"`
	RecordIDsToRemove []string `json:"recordIdsToRemove"`
}

type membershipUpdateWire struct {
	// The API spells this field "recordsIdsAdded".
	RecordIDsAdded   []string `json:"recordsIdsAdded"`
	RecordIDsRemoved []string `json:"recordIdsRemoved"`
	RecordIDsMissing []string `json:"recordIdsMissing"`
}

type membershipPageWire struct {
	Results []struct {
		RecordID string `json:"recordId"`
	} `json:"results"`
	Paging *struct {
		Next *struct {
			After string `json:"after"`
		} `json:"next"`
	} `json:"paging"`
}

func (r *listMembershipResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_list_membership"
}

func (r *listMembershipResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages the membership of a `MANUAL` or `SNAPSHOT` CRM list " +
			"(`/crm/v3/lists/{listId}/memberships`). Requires the `crm.lists.read` and `crm.lists.write` scopes.\n\n" +
			"**Membership is authoritative.** The list contains exactly the records in `record_ids`: records " +
			"added in the HubSpot UI (or by a SNAPSHOT list's initial filter evaluation) show up as drift and are " +
			"removed on the next apply. Use one `hubspot_list_membership` per list.\n\n" +
			"**Intended for fixtures and small curated lists.** Record IDs are stored in state, so this is not a " +
			"way to manage large or personal-data-heavy lists. `DYNAMIC` lists are rejected — their membership is " +
			"computed from filters by HubSpot (manage the definition with `hubspot_list` instead). A known " +
			"`list_id` is checked at plan time; a list created in the same apply is checked when the membership " +
			"is written.\n\n" +
			"Record IDs must exist in the portal and belong to the list's object type; IDs that do not exist are " +
			"reported as an error after the valid ones are applied.\n\n" +
			"Changing `list_id` forces replacement. Destroying the resource removes the records in `record_ids` " +
			"from the list; the list itself and the records are left untouched.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The list ID (identical to `list_id`).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"list_id": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "ID of the `MANUAL` or `SNAPSHOT` list, e.g. `hubspot_list.example.list_id`. " +
					"Changing this forces replacement.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(listMembershipRecordIDPattern, "must be a numeric list ID"),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"record_ids": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				MarkdownDescription: "IDs of the records that are members of the list (numeric strings; an empty set " +
					"empties the list). Order does not matter.",
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(
						stringvalidator.RegexMatches(listMembershipRecordIDPattern, "record IDs must be numeric"),
					),
				},
			},
		},
	}
}

func (r *listMembershipResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	c, ok := clientFromProviderData(req.ProviderData)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected resource Configure type",
			fmt.Sprintf("Expected *client.Client, got %T. This is a bug in the provider.", req.ProviderData),
		)
		return
	}
	r.client = c
}

// ModifyPlan rejects a known list that is missing or DYNAMIC at plan time, on
// create and whenever list_id changes.
func (r *listMembershipResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var plan listMembershipResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.ListID.IsUnknown() || plan.ListID.IsNull() {
		return
	}
	if !req.State.Raw.IsNull() {
		var state listMembershipResourceModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() || state.ListID.Equal(plan.ListID) {
			return
		}
	}
	listID := plan.ListID.ValueString()
	processingType, err := r.listProcessingType(ctx, listID)
	switch {
	case client.IsNotFound(err) || errors.Is(err, errListDeleted):
		resp.Diagnostics.AddAttributeError(path.Root("list_id"), "HubSpot list not found",
			fmt.Sprintf("list %s not found: it does not exist or was deleted.", listID))
	case err != nil:
		resp.Diagnostics.AddAttributeError(path.Root("list_id"), "Unable to read HubSpot list",
			fmt.Sprintf("GET /crm/v3/lists/%s failed: %s", listID, err))
	case processingType != "MANUAL" && processingType != "SNAPSHOT":
		resp.Diagnostics.AddAttributeError(path.Root("list_id"), "List membership cannot be managed",
			dynamicListDetail(listID, processingType))
	}
}

func dynamicListDetail(listID, processingType string) string {
	return fmt.Sprintf("List %s is a %s list. Membership can only be managed on MANUAL or SNAPSHOT lists: "+
		"a DYNAMIC list's members are computed by HubSpot from its filters, so manage the filter definition with "+
		"hubspot_list instead.", listID, processingType)
}

// errListDeleted: the list exists but is deleted (deletedAt set). HubSpot
// keeps serving a deleted list, and its memberships, while it is restorable.
var errListDeleted = errors.New("list is deleted")

// listProcessingType returns the processing type of a live list, a 404 error
// for a missing list, or errListDeleted.
func (r *listMembershipResource) listProcessingType(ctx context.Context, listID string) (string, error) {
	var out listEnvelope
	if err := r.client.Get(ctx, "crm/v3/lists/"+url.PathEscape(listID), nil, &out); err != nil {
		return "", err
	}
	if out.List.deleted() {
		return "", errListDeleted
	}
	return out.List.ProcessingType, nil
}

func membershipsPath(listID string) string {
	return "crm/v3/lists/" + url.PathEscape(listID) + "/memberships"
}

// readMembers pages through the list's current membership.
func (r *listMembershipResource) readMembers(ctx context.Context, listID string) ([]string, error) {
	ids := []string{}
	after := ""
	for {
		q := url.Values{"limit": {fmt.Sprint(listMembershipPageSize)}}
		if after != "" {
			q.Set("after", after)
		}
		var page membershipPageWire
		if err := r.client.Get(ctx, membershipsPath(listID), q, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Results {
			ids = append(ids, m.RecordID)
		}
		if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" {
			return sortRecordIDs(ids), nil
		}
		after = page.Paging.Next.After
	}
}

// sortRecordIDs sorts numeric IDs numerically (shorter first, then lexically).
func sortRecordIDs(ids []string) []string {
	sort.Slice(ids, func(i, j int) bool {
		if len(ids[i]) != len(ids[j]) {
			return len(ids[i]) < len(ids[j])
		}
		return ids[i] < ids[j]
	})
	return ids
}

// membershipDiff returns the IDs to add (in want, not current) and remove (in
// current, not want), each sorted.
func membershipDiff(want, current []string) (add, remove []string) {
	in := func(s []string) map[string]bool {
		m := make(map[string]bool, len(s))
		for _, v := range s {
			m[v] = true
		}
		return m
	}
	wantSet, curSet := in(want), in(current)
	for id := range wantSet {
		if !curSet[id] {
			add = append(add, id)
		}
	}
	for id := range curSet {
		if !wantSet[id] {
			remove = append(remove, id)
		}
	}
	return sortRecordIDs(add), sortRecordIDs(remove)
}

// chunkIDs splits ids into consecutive chunks of at most size.
func chunkIDs(ids []string, size int) [][]string {
	var out [][]string
	for len(ids) > size {
		out = append(out, ids[:size])
		ids = ids[size:]
	}
	if len(ids) > 0 {
		out = append(out, ids)
	}
	return out
}

func sameIDs(a, b []string) bool {
	add, remove := membershipDiff(a, b)
	return len(add) == 0 && len(remove) == 0
}

// apply reconciles the list's membership to want against the server's
// current membership. It returns the membership read back afterwards, the IDs
// HubSpot reported missing, and whether readBack holds a successful read (so
// state can be persisted even when a later step failed).
func (r *listMembershipResource) apply(ctx context.Context, listID string, want []string, diags *diag.Diagnostics) (readBack, missing []string, readOK bool) {
	current, err := r.readMembers(ctx, listID)
	if err != nil {
		diags.AddError("Unable to read HubSpot list membership", membershipErrorDetail("GET", listID, "", err))
		return nil, nil, false
	}
	wrote := false
	add, remove := membershipDiff(want, current)
	addChunks, removeChunks := chunkIDs(add, listMembershipChunkSize), chunkIDs(remove, listMembershipChunkSize)
	p := membershipsPath(listID) + "/add-and-remove"
	for i := 0; i < len(addChunks) || i < len(removeChunks); i++ {
		body := membershipChangeWire{RecordIDsToAdd: []string{}, RecordIDsToRemove: []string{}}
		if i < len(addChunks) {
			body.RecordIDsToAdd = addChunks[i]
		}
		if i < len(removeChunks) {
			body.RecordIDsToRemove = removeChunks[i]
		}
		var out membershipUpdateWire
		if err := r.client.Put(ctx, p, body, &out); err != nil {
			diags.AddError("Unable to update HubSpot list membership", membershipErrorDetail("PUT", listID, "/add-and-remove", err))
			if !wrote {
				return nil, nil, false
			}
			// An earlier chunk succeeded: persist what the server now has.
			readBack, err = r.readMembers(ctx, listID)
			return readBack, sortRecordIDs(missing), err == nil
		}
		wrote = true
		missing = append(missing, out.RecordIDsMissing...)
	}
	if !wrote {
		return current, nil, true
	}

	// Read back until the change is visible (expected membership = want minus
	// the IDs HubSpot reported missing).
	expected, _ := membershipDiff(want, missing)
	for attempt := 1; ; attempt++ {
		readBack, err = r.readMembers(ctx, listID)
		if err != nil {
			diags.AddError("Unable to read back HubSpot list membership", membershipErrorDetail("GET", listID, "", err))
			return nil, nil, false
		}
		if sameIDs(readBack, expected) || attempt >= listMembershipReadBackAttempts {
			return readBack, sortRecordIDs(missing), true
		}
		select {
		case <-ctx.Done():
			return readBack, sortRecordIDs(missing), true
		case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
		}
	}
}

// membershipErrorDetail renders an API error, explaining HubSpot's 400 for a
// list whose memberships cannot be changed.
func membershipErrorDetail(method, listID, suffix string, err error) string {
	msg := fmt.Sprintf("%s /%s%s failed: %s", method, membershipsPath(listID), suffix, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
		msg += "\n\nMembership can only be managed on MANUAL or SNAPSHOT lists; a DYNAMIC list's members are " +
			"computed by HubSpot from its filters. Check the list's processing_type."
	}
	return msg
}

// finish writes the outcome of apply into state and diagnostics. With no
// successful read (readOK false) the state is left as it was.
func (r *listMembershipResource) finish(ctx context.Context, plan listMembershipResourceModel, want, readBack, missing []string, readOK bool, state interface {
	Set(context.Context, any) diag.Diagnostics
}, diags *diag.Diagnostics) {
	if !readOK {
		return
	}
	model := plan
	model.ID = plan.ListID
	switch {
	case len(missing) > 0:
		model.RecordIDs = recordIDSet(readBack, diags)
		diags.AddAttributeError(path.Root("record_ids"), "Some records do not exist",
			fmt.Sprintf("HubSpot reported that these records do not exist (or are not of the list's object "+
				"type), so they were not added to list %s: %s. The other records were applied.",
				plan.ListID.ValueString(), strings.Join(missing, ", ")))
	case !sameIDs(readBack, want):
		model.RecordIDs = recordIDSet(readBack, diags)
		add, remove := membershipDiff(want, readBack)
		diags.AddError("HubSpot list membership did not converge",
			fmt.Sprintf("After the update, list %s still differs from the configuration (missing: %v, unexpected: "+
				"%v). Re-run the apply.", plan.ListID.ValueString(), add, remove))
	}
	diags.Append(state.Set(ctx, &model)...)
}

func recordIDSet(ids []string, diags *diag.Diagnostics) types.Set {
	elems := make([]attr.Value, 0, len(ids))
	for _, id := range ids {
		elems = append(elems, types.StringValue(id))
	}
	s, d := types.SetValue(types.StringType, elems)
	diags.Append(d...)
	return s
}

func planRecordIDs(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	var ids []string
	diags.Append(s.ElementsAs(ctx, &ids, false)...)
	return ids
}

func (r *listMembershipResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan listMembershipResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want := planRecordIDs(ctx, plan.RecordIDs, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	readBack, missing, readOK := r.apply(ctx, plan.ListID.ValueString(), want, &resp.Diagnostics)
	r.finish(ctx, plan, want, readBack, missing, readOK, &resp.State, &resp.Diagnostics)
}

func (r *listMembershipResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan listMembershipResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want := planRecordIDs(ctx, plan.RecordIDs, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	readBack, missing, readOK := r.apply(ctx, plan.ListID.ValueString(), want, &resp.Diagnostics)
	r.finish(ctx, plan, want, readBack, missing, readOK, &resp.State, &resp.Diagnostics)
}

func (r *listMembershipResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state listMembershipResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	listID := state.ListID.ValueString()
	// A deleted list still serves its memberships, so check the list itself.
	if _, err := r.listProcessingType(ctx, listID); err != nil {
		if client.IsNotFound(err) || errors.Is(err, errListDeleted) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot list",
			fmt.Sprintf("GET /crm/v3/lists/%s failed: %s", listID, err))
		return
	}
	ids, err := r.readMembers(ctx, listID)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx) // the list was purged
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot list membership", membershipErrorDetail("GET", listID, "", err))
		return
	}
	state.ID = state.ListID
	state.RecordIDs = recordIDSet(ids, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Delete removes the managed record IDs from the list (never every member).
func (r *listMembershipResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state listMembershipResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ids := sortRecordIDs(planRecordIDs(ctx, state.RecordIDs, &resp.Diagnostics))
	listID := state.ListID.ValueString()
	for _, chunk := range chunkIDs(ids, listMembershipChunkSize) {
		var out membershipUpdateWire
		if err := r.client.Put(ctx, membershipsPath(listID)+"/remove", chunk, &out); err != nil {
			if client.IsNotFound(err) {
				return // the list is already gone
			}
			resp.Diagnostics.AddError("Unable to remove HubSpot list members", membershipErrorDetail("PUT", listID, "/remove", err))
			return
		}
	}
}

func (r *listMembershipResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !listMembershipRecordIDPattern.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected the numeric ID of a MANUAL or SNAPSHOT list, got: %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("list_id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
