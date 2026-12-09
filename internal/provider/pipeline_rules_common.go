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
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/revosai/terraform-provider-hubspot/internal/client"
)

// Shared plumbing of the Pipeline Rules API resources
// (/crm/pipelines-rules/2026-09/{objectTypeId}/{pipelineId}).

const pipelineRulesBase = "/crm/pipelines-rules/2026-09"

var pipelineRulesObjectTypeRegexp = regexp.MustCompile(`^(deals|tickets|[0-9]+-[0-9]+)$`)

// pipelineRulesObjectTypeID maps a hubspot_pipeline object_type to the
// objectTypeId the Pipeline Rules API takes.
func pipelineRulesObjectTypeID(objectType string) string {
	switch objectType {
	case "deals":
		return "0-3"
	case "tickets":
		return "0-5"
	}
	return objectType
}

func pipelineRulesPath(objectType, pipelineID string) string {
	return pipelineRulesBase + "/" + url.PathEscape(pipelineRulesObjectTypeID(objectType)) + "/" + url.PathEscape(pipelineID)
}

func pipelineRulesID(objectType, pipelineID string) string { return objectType + "/" + pipelineID }

// pipelineKeyAttributes returns the shared object_type / pipeline_id / id
// attributes.
func pipelineKeyAttributes(what string) map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"id": schema.StringAttribute{
			Computed:            true,
			MarkdownDescription: "`{object_type}/{pipeline_id}`, also the import ID.",
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		},
		"object_type": schema.StringAttribute{
			Required: true,
			MarkdownDescription: "Object type of the pipeline, as in `hubspot_pipeline`: `deals`, `tickets`, or a " +
				"custom object type ID (e.g. `2-12345`). Changing it **forces a new resource** (the " + what +
				" of the old pipeline are reset).",
			Validators: []validator.String{stringvalidator.RegexMatches(pipelineRulesObjectTypeRegexp,
				"must be deals, tickets or an object type ID such as 2-12345")},
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		},
		"pipeline_id": schema.StringAttribute{
			Required: true,
			MarkdownDescription: "ID of the pipeline, e.g. `hubspot_pipeline.sales.pipeline_id`, or `default` for " +
				"HubSpot's built-in deal pipeline. Changing it **forces a new resource** (the " + what +
				" of the old pipeline are reset).",
			Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		},
	}
}

func pipelineRulesErrorDetail(action string, err error) string {
	msg := fmt.Sprintf("HubSpot API request to %s failed: %s", action, err)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		msg += "\n\nA 403 from the Pipeline Rules API means a missing scope or product tier: rules need " +
			"crm.pipelines.governance.read / .write, stage permissions crm.pipelines.stage_permissions.read / " +
			".write, and pipeline rules need a Professional or Enterprise subscription."
	}
	return msg
}

// pipelineStageIDs returns the IDs of a pipeline's stages in display order,
// or (nil, nil) when the pipeline does not exist.
func pipelineStageIDs(ctx context.Context, c *client.Client, objectType, pipelineID string) ([]string, error) {
	var p struct {
		Stages []struct {
			ID           string `json:"id"`
			DisplayOrder int64  `json:"displayOrder"`
		} `json:"stages"`
	}
	if err := c.Get(ctx, pipelinePath(objectType, pipelineID), nil, &p); err != nil {
		if client.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	sort.SliceStable(p.Stages, func(i, j int) bool { return p.Stages[i].DisplayOrder < p.Stages[j].DisplayOrder })
	ids := make([]string, len(p.Stages))
	for i, s := range p.Stages {
		ids[i] = s.ID
	}
	return ids, nil
}

// checkStageIDs reports each wanted stage ID that is not a stage of the
// pipeline, as an error on attr.
func checkStageIDs(diags interface {
	AddAttributeError(path.Path, string, string)
}, attr path.Path, pipelineID string, want, stages []string) {
	for _, id := range want {
		if !slices.Contains(stages, id) {
			diags.AddAttributeError(attr, "Unknown pipeline stage",
				fmt.Sprintf("%q is not a stage of pipeline %s. Its stages are: %s.", id, pipelineID, strings.Join(stages, ", ")))
		}
	}
}

func stringSet(ids []string) types.Set {
	vals := make([]attr.Value, len(ids))
	for i, id := range ids {
		vals[i] = types.StringValue(id)
	}
	return types.SetValueMust(types.StringType, vals)
}

// importPipelineKey parses an {object_type}/{pipeline_id} import ID.
func importPipelineKey(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	objectType, pipelineID, ok := strings.Cut(req.ID, "/")
	if !ok || !pipelineRulesObjectTypeRegexp.MatchString(objectType) || pipelineID == "" {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected {object_type}/{pipeline_id}, e.g. deals/default, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("object_type"), objectType)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("pipeline_id"), pipelineID)...)
}
