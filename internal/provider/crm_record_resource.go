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

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

var (
	_ resource.Resource                   = &crmRecordResource{}
	_ resource.ResourceWithConfigure      = &crmRecordResource{}
	_ resource.ResourceWithImportState    = &crmRecordResource{}
	_ resource.ResourceWithModifyPlan     = &crmRecordResource{}
	_ resource.ResourceWithValidateConfig = &crmRecordResource{}
)

// crmObjectTypePattern matches object type path segments: names (contacts,
// p_custom), and type IDs (0-1, 2-1234567).
var crmObjectTypePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// crmRecordResource implements hubspot_crm_record: one generic CRM record
// for seed data and fixtures, managing only the listed properties.
type crmRecordResource struct {
	client *client.Client
}

// NewCRMRecordResource returns the hubspot_crm_record resource.
func NewCRMRecordResource() resource.Resource {
	return &crmRecordResource{}
}

type crmRecordResourceModel struct {
	ID                  types.String `tfsdk:"id"`
	ObjectType          types.String `tfsdk:"object_type"`
	IDProperty          types.String `tfsdk:"id_property"`
	Properties          types.Map    `tfsdk:"properties"`
	SensitiveProperties types.Map    `tfsdk:"sensitive_properties"`
	GDPRDeleteOnDestroy types.Bool   `tfsdk:"gdpr_delete_on_destroy"`
}

// crmRecordWire is a SimplePublicObject: unset properties are null.
type crmRecordWire struct {
	ID         string             `json:"id"`
	Properties map[string]*string `json:"properties"`
}

type crmUpsertInput struct {
	IDProperty string            `json:"idProperty"`
	ID         string            `json:"id"`
	Properties map[string]string `json:"properties"`
}

type crmUpsertResponse struct {
	Status  string `json:"status"`
	Results []struct {
		ID  string `json:"id"`
		New bool   `json:"new"`
	} `json:"results"`
	NumErrors int `json:"numErrors"`
	Errors    []struct {
		Message  string `json:"message"`
		Category string `json:"category"`
	} `json:"errors"`
}

func (r *crmRecordResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_crm_record"
}

func (r *crmRecordResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages one CRM record of any object type (`/crm/v3/objects/{objectType}`) — a " +
			"deliberately generic **escape hatch for seed data and test fixtures**, such as a \"House Account\" " +
			"company, catalog-like custom-object rows or CI fixture contacts. It is **not** a way to manage CRM " +
			"data in bulk: every managed value, including personal data, is stored in Terraform state (see the " +
			"\"Sensitive data in state\" guide).\n\n" +
			"Requires the `crm.objects.{objectType}.read` and `crm.objects.{objectType}.write` scopes for the " +
			"record's object type (`crm.objects.custom.*` for custom objects; tickets use the `tickets` scope).\n\n" +
			"**Only listed properties are managed.** Reads request only the keys in `properties` and " +
			"`sensitive_properties`, so changes HubSpot users or workflows make to any other property never show " +
			"up as drift. Removing a key stops managing it and does **not** clear it in HubSpot — set it to `\"\"` " +
			"to clear it. HubSpot normalizes some values (lowercased emails and domains, number formatting, " +
			"multi-select order); such differences are not drift, and the configured spelling is kept in state.\n\n" +
			"**With `id_property`, creation is an upsert.** If a record with that unique value already exists it " +
			"is updated and adopted rather than duplicated (the apply warns when this happens) — and destroying " +
			"the resource then archives that pre-existing record. Changing the record's `id_property` value, " +
			"`id_property` itself (from one property to another) or `object_type` forces replacement.\n\n" +
			"Destroying the resource **archives** the record (restorable from HubSpot's recycle bin), or " +
			"permanently deletes it with `gdpr_delete_on_destroy` (contacts only).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The record ID (`hs_object_id`).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"object_type": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The record's object type: `contacts`, `companies`, `deals`, `tickets`, a custom " +
					"object's type ID (`2-XXXX`) or fully qualified name, and so on. Changing this forces replacement.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(crmObjectTypePattern, "must be an object type name or ID, e.g. companies or 2-1234567"),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"id_property": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "A property with unique values that identifies the record — `email` for " +
					"contacts, or a custom property created with `has_unique_value = true`. Its value must be set in " +
					"`properties` or `sensitive_properties`. When set, creation upserts (adopting an existing record " +
					"with that value), and changing the value forces replacement. Switching to a different property " +
					"forces replacement; adding or removing `id_property` does not.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(
					func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsNull() && !req.PlanValue.IsUnknown()
					},
					"Switching to a different id_property forces replacement.",
					"Switching to a different `id_property` forces replacement.",
				)},
			},
			"properties": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Managed property values, by internal property name. All values are strings, " +
					"as in HubSpot's API (numbers as `\"25\"`, booleans as `\"true\"`, multi-select options " +
					"`;`-separated, dates as `YYYY-MM-DD`). `\"\"` clears a value. At least one property is required " +
					"across `properties` and `sensitive_properties`.",
			},
			"sensitive_properties": schema.MapAttribute{
				Optional:    true,
				Sensitive:   true,
				ElementType: types.StringType,
				MarkdownDescription: "Managed property values that are redacted from plan output and logs — use it " +
					"for personal data such as `email`, `firstname` or `phone`. Same rules as `properties`; a property " +
					"may not appear in both maps. The values are still stored in state.",
			},
			"gdpr_delete_on_destroy": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "When `true`, destroying the resource **permanently deletes** the contact " +
					"(HubSpot's GDPR delete) instead of archiving it; this cannot be undone. Only valid for " +
					"`contacts`. Defaults to `false`.",
			},
		},
	}
}

func (r *crmRecordResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// stringMap converts a known map to Go; ok is false when null or unknown
// (or when any element is unknown).
func stringMap(ctx context.Context, m types.Map, diags *diag.Diagnostics) (map[string]string, bool) {
	if m.IsNull() || m.IsUnknown() {
		return nil, false
	}
	for _, v := range m.Elements() {
		if v.IsUnknown() {
			return nil, false
		}
	}
	out := map[string]string{}
	diags.Append(m.ElementsAs(ctx, &out, false)...)
	return out, true
}

func isContacts(objectType string) bool {
	return objectType == "contacts" || objectType == "0-1"
}

func (r *crmRecordResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg crmRecordResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.GDPRDeleteOnDestroy.ValueBool() && !cfg.ObjectType.IsUnknown() && !isContacts(cfg.ObjectType.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("gdpr_delete_on_destroy"), "GDPR delete is only available for contacts",
			fmt.Sprintf("HubSpot's GDPR delete only exists for contacts; object_type is %q. Remove gdpr_delete_on_destroy "+
				"(destroy then archives the record).", cfg.ObjectType.ValueString()))
	}
	if cfg.Properties.IsUnknown() || cfg.SensitiveProperties.IsUnknown() {
		return
	}
	plain, sensitive := len(cfg.Properties.Elements()), len(cfg.SensitiveProperties.Elements())
	if plain+sensitive == 0 {
		resp.Diagnostics.AddAttributeError(path.Root("properties"), "No properties to manage",
			"Set at least one property in properties or sensitive_properties.")
		return
	}
	for k := range cfg.Properties.Elements() {
		if _, dup := cfg.SensitiveProperties.Elements()[k]; dup {
			resp.Diagnostics.AddAttributeError(path.Root("sensitive_properties").AtMapKey(k), "Property set in both maps",
				fmt.Sprintf("Property %q is set in both properties and sensitive_properties; keep it in one of them.", k))
		}
	}
	if cfg.IDProperty.IsNull() || cfg.IDProperty.IsUnknown() {
		return
	}
	idp := cfg.IDProperty.ValueString()
	var v types.String
	if e, ok := cfg.Properties.Elements()[idp]; ok {
		v, _ = e.(types.String)
	} else if e, ok := cfg.SensitiveProperties.Elements()[idp]; ok {
		v, _ = e.(types.String)
	} else {
		resp.Diagnostics.AddAttributeError(path.Root("id_property"), "id_property value is not set",
			fmt.Sprintf("id_property is %q, so the record's %q value must be set in properties or sensitive_properties: "+
				"it is the record's identity.", idp, idp))
		return
	}
	if !v.IsUnknown() && strings.TrimSpace(v.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(path.Root("id_property"), "id_property value is empty",
			fmt.Sprintf("The %q value identifies the record and cannot be empty.", idp))
	}
}

// ModifyPlan forces replacement when the identity value changes.
func (r *crmRecordResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state crmRecordResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || plan.IDProperty.IsNull() || plan.IDProperty.IsUnknown() ||
		plan.IDProperty.ValueString() != state.IDProperty.ValueString() {
		return
	}
	idp := plan.IDProperty.ValueString()
	planVals, attr, ok := identityValue(ctx, plan, idp, &resp.Diagnostics)
	if !ok {
		return
	}
	stateVals, _, ok := identityValue(ctx, state, idp, &resp.Diagnostics)
	if !ok || crmValuesEquivalent(planVals, stateVals) {
		return
	}
	resp.RequiresReplace = append(resp.RequiresReplace, path.Root(attr))
	resp.Diagnostics.AddWarning("Changing the record identity replaces the CRM record",
		fmt.Sprintf("The %s value of %s record %s changes, which makes it a different record: the current record "+
			"will be archived (or permanently deleted, with gdpr_delete_on_destroy) and the new value upserted.",
			idp, state.ObjectType.ValueString(), state.ID.ValueString()))
}

// identityValue returns the id_property value and the attribute holding it.
func identityValue(ctx context.Context, m crmRecordResourceModel, idp string, diags *diag.Diagnostics) (string, string, bool) {
	for _, a := range []struct {
		name string
		m    types.Map
	}{{"properties", m.Properties}, {"sensitive_properties", m.SensitiveProperties}} {
		vals, ok := stringMap(ctx, a.m, diags)
		if !ok {
			if a.m.IsUnknown() {
				return "", "", false
			}
			continue
		}
		if v, ok := vals[idp]; ok {
			return v, a.name, true
		}
	}
	return "", "", false
}

func crmObjectsPath(objectType string) string {
	return "/crm/v3/objects/" + url.PathEscape(objectType)
}

func crmRecordPath(objectType, id string) string {
	return crmObjectsPath(objectType) + "/" + url.PathEscape(id)
}

func crmRecordErrorDetail(objectType, action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		msg += fmt.Sprintf("\n\nA 403 usually means the token is missing the record scopes for %q: "+
			"crm.objects.%s.read and crm.objects.%s.write (crm.objects.custom.read/write for custom objects, the "+
			"tickets scope for tickets). Properties that HubSpot classifies as sensitive data also need the "+
			"matching *.sensitive.* scopes.", objectType, objectType, objectType)
	}
	return msg
}

// managed returns the merged managed properties of a model.
func (m crmRecordResourceModel) managed(ctx context.Context, diags *diag.Diagnostics) map[string]string {
	out := map[string]string{}
	for _, mm := range []types.Map{m.Properties, m.SensitiveProperties} {
		if vals, ok := stringMap(ctx, mm, diags); ok {
			for k, v := range vals {
				out[k] = v
			}
		}
	}
	return out
}

func (r *crmRecordResource) getRecord(ctx context.Context, objectType, id string, keys []string) (*crmRecordWire, error) {
	q := url.Values{}
	if len(keys) > 0 {
		q.Set("properties", strings.Join(keys, ","))
	}
	var out crmRecordWire
	if err := r.client.Get(ctx, crmRecordPath(objectType, id), q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// readCreated reads a just-written record back by ID, tolerating a short
// visibility lag.
func (r *crmRecordResource) readCreated(ctx context.Context, objectType, id string, keys []string) (*crmRecordWire, error) {
	var lastErr error
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		got, err := r.getRecord(ctx, objectType, id, keys)
		if err == nil {
			return got, nil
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

// reconcile maps HubSpot's values onto the managed maps of m. A value
// equivalent to the one in m (configured or prior) keeps m's spelling;
// anything else takes HubSpot's value and is reported in mismatches.
func (m *crmRecordResourceModel) reconcile(ctx context.Context, got *crmRecordWire, diags *diag.Diagnostics) (mismatches []string) {
	fix := func(mm types.Map, sensitive bool) types.Map {
		vals, ok := stringMap(ctx, mm, diags)
		if !ok {
			return mm
		}
		for k, want := range vals {
			have := ""
			if p := got.Properties[k]; p != nil {
				have = *p
			}
			if !crmValuesEquivalent(want, have) {
				if sensitive {
					mismatches = append(mismatches, fmt.Sprintf("%s (sensitive value differs)", k))
				} else {
					mismatches = append(mismatches, fmt.Sprintf("%s (wanted %q, HubSpot has %q)", k, want, have))
				}
				vals[k] = have
			}
		}
		out, d := types.MapValueFrom(ctx, types.StringType, vals)
		diags.Append(d...)
		return out
	}
	m.Properties = fix(m.Properties, false)
	m.SensitiveProperties = fix(m.SensitiveProperties, true)
	sort.Strings(mismatches)
	return mismatches
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func crmMismatchDetail(objectType, id string, mismatches []string) string {
	return fmt.Sprintf("HubSpot accepted the write to %s record %s but stores different values for: %s. The state "+
		"now records HubSpot's values, so the next plan shows the difference again. Check the property's type and "+
		"options (e.g. an enumeration value that does not exist, or a calculated or read-only property).",
		objectType, id, strings.Join(mismatches, "; "))
}

func (r *crmRecordResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan crmRecordResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType := plan.ObjectType.ValueString()
	props := plan.managed(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	var id string
	if idp, ok := knownString(plan.IDProperty); ok {
		body := map[string]any{"inputs": []crmUpsertInput{{IDProperty: idp, ID: props[idp], Properties: props}}}
		var out crmUpsertResponse
		if err := r.client.Post(ctx, crmObjectsPath(objectType)+"/batch/upsert", body, &out); err != nil {
			resp.Diagnostics.AddError("Unable to upsert HubSpot CRM record",
				crmRecordErrorDetail(objectType, "upsert a "+objectType+" record by "+idp, err))
			return
		}
		if out.NumErrors > 0 || len(out.Errors) > 0 || len(out.Results) != 1 {
			msgs := make([]string, 0, len(out.Errors))
			for _, e := range out.Errors {
				msgs = append(msgs, e.Category+": "+e.Message)
			}
			resp.Diagnostics.AddError("Unable to upsert HubSpot CRM record",
				fmt.Sprintf("HubSpot's batch upsert of a %s record by %s returned %d result(s) and these errors: %s",
					objectType, idp, len(out.Results), strings.Join(msgs, "; ")))
			return
		}
		id = out.Results[0].ID
		if !out.Results[0].New {
			resp.Diagnostics.AddWarning("Adopted an existing HubSpot CRM record",
				fmt.Sprintf("A %s record with this %s already existed (ID %s). It was updated with the configured "+
					"properties and is now managed by Terraform: destroying the resource will archive it.",
					objectType, idp, id))
		}
	} else {
		var out crmRecordWire
		if err := r.client.Post(ctx, crmObjectsPath(objectType), map[string]any{"properties": props}, &out); err != nil {
			resp.Diagnostics.AddError("Unable to create HubSpot CRM record",
				crmRecordErrorDetail(objectType, "create a "+objectType+" record", err))
			return
		}
		id = out.ID
	}

	state := plan
	state.ID = types.StringValue(id)
	got, err := r.readCreated(ctx, objectType, id, sortedKeys(props))
	if err != nil {
		// The record exists: persist it so the next apply reconciles instead
		// of creating a duplicate.
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.AddError("Unable to read back HubSpot CRM record",
			crmRecordErrorDetail(objectType, "read "+objectType+" record "+id+" after writing it", err))
		return
	}
	mismatches := state.reconcile(ctx, got, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	if len(mismatches) > 0 {
		resp.Diagnostics.AddError("HubSpot stored different record values", crmMismatchDetail(objectType, id, mismatches))
	}
}

func (r *crmRecordResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state crmRecordResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, id := state.ObjectType.ValueString(), state.ID.ValueString()
	keys := sortedKeys(state.managed(ctx, &resp.Diagnostics))
	got, err := r.getRecord(ctx, objectType, id, keys)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read HubSpot CRM record",
			crmRecordErrorDetail(objectType, "read "+objectType+" record "+id, err))
		return
	}
	state.reconcile(ctx, got, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *crmRecordResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state crmRecordResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, id := state.ObjectType.ValueString(), state.ID.ValueString()
	props := plan.managed(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.Patch(ctx, crmRecordPath(objectType, id), map[string]any{"properties": props}, nil); err != nil {
		resp.Diagnostics.AddError("Unable to update HubSpot CRM record",
			crmRecordErrorDetail(objectType, "update "+objectType+" record "+id, err))
		return
	}
	got, err := r.getRecord(ctx, objectType, id, sortedKeys(props))
	if err != nil {
		resp.Diagnostics.AddError("Unable to read back HubSpot CRM record",
			crmRecordErrorDetail(objectType, "read "+objectType+" record "+id+" after updating it", err))
		return
	}
	next := plan
	next.ID = state.ID
	mismatches := next.reconcile(ctx, got, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	if len(mismatches) > 0 {
		resp.Diagnostics.AddError("HubSpot stored different record values", crmMismatchDetail(objectType, id, mismatches))
	}
}

func (r *crmRecordResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state crmRecordResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	objectType, id := state.ObjectType.ValueString(), state.ID.ValueString()

	var err error
	action := "archive " + objectType + " record " + id
	if state.GDPRDeleteOnDestroy.ValueBool() && isContacts(objectType) {
		action = "GDPR-delete contact " + id
		err = r.client.Post(ctx, "/crm/v3/objects/contacts/gdpr-delete", map[string]string{"objectId": id}, nil)
	} else {
		err = r.client.Delete(ctx, crmRecordPath(objectType, id), nil)
	}
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete HubSpot CRM record", crmRecordErrorDetail(objectType, action, err))
		return
	}

	// Confirming read: an archived record must stop being served.
	for attempt := 0; attempt < userConfirmAttempts; attempt++ {
		_, err := r.getRecord(ctx, objectType, id, nil)
		if client.IsNotFound(err) {
			return
		}
		if err != nil {
			resp.Diagnostics.AddError("Unable to confirm HubSpot CRM record deletion",
				crmRecordErrorDetail(objectType, "read "+objectType+" record "+id+" after deleting it", err))
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Unable to confirm HubSpot CRM record deletion", ctx.Err().Error())
			return
		case <-time.After(confirmDelay(attempt)):
		}
	}
	resp.Diagnostics.AddError("HubSpot CRM record still present after deletion",
		fmt.Sprintf("HubSpot accepted the request to %s but still serves the record. Check it in HubSpot; if it is "+
			"gone there, run the destroy again.", action))
}

func (r *crmRecordResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.SplitN(req.ID, "/", 3)
	bad := func() {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected {object_type}/{record_id} or {object_type}/{id_property}/{value}, got %q.", req.ID))
	}
	if len(parts) < 2 || !crmObjectTypePattern.MatchString(parts[0]) {
		bad()
		return
	}
	objectType, id := parts[0], parts[1]
	if len(parts) == 3 {
		idp, value := parts[1], parts[2]
		if idp == "" || value == "" {
			bad()
			return
		}
		q := url.Values{}
		q.Set("idProperty", idp)
		var got crmRecordWire
		if err := r.client.Get(ctx, crmRecordPath(objectType, value), q, &got); err != nil {
			if client.IsNotFound(err) {
				resp.Diagnostics.AddError("No HubSpot CRM record found",
					fmt.Sprintf("No %s record has %s %q (is %s a unique-value property?).", objectType, idp, value, idp))
				return
			}
			resp.Diagnostics.AddError("Unable to import HubSpot CRM record",
				crmRecordErrorDetail(objectType, "look up a "+objectType+" record by "+idp, err))
			return
		}
		id = got.ID
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id_property"), idp)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("properties"), map[string]string{idp: value})...)
	} else if !numericIDRegexp.MatchString(id) {
		bad()
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("object_type"), objectType)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("gdpr_delete_on_destroy"), false)...)
}
