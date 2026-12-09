// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the Pipeline Rules API (/crm/pipelines-rules/2026-09) for
// hubspot_pipeline_rules and hubspot_pipeline_stage_permissions, modeled on
// HubSpot's 2026-09 spec and guide. Pipelines and their stages come from the
// pipelines fake (f.pipelines). It emulates:
//   - GET/PUT/PATCH/DELETE /{objectTypeId}/{pipelineId}: 404 when the
//     pipeline does not exist; PUT needs all three validation rules and
//     replaces the whole ruleset (approval rule included); PATCH takes the
//     rules at top level and leaves omitted ones (and the approval rule)
//     unchanged; DELETE removes the ruleset, approval rule included (204);
//     `enabledForAllStages: true` with stage IDs and unknown stage IDs are
//     rejected (400),
//   - GET/PUT /{objectTypeId}/{pipelineId}/stage-edit-permissions: every
//     stage in display order (OPEN by default); PUT validates stage IDs.
//
// Verified on a real portal (2026-12-09): a pipeline without custom rules
// answers GET with 200 and an all-off ruleset (createdAt 1970-01-01), so
// rulesMissingAllOff defaults to true (false keeps the provider's 404 path
// tested); superAdmin=true cannot be combined with team or user IDs (400
// "Stage … cannot combine super admin access with team or user IDs.").
//
// Unverified on a real portal and therefore knobs, not facts:
//   - PUT stage-edit-permissions leaves stages it does not list unchanged
//     (permsPutResetsOmitted=true resets them to OPEN instead).

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
)

type fakeSeqRule struct {
	All bool
	IDs []string
}

type fakeRules struct {
	NoBackwards fakeSeqRule
	NoSkipping  fakeSeqRule
	Creation    []string
	Approval    any // raw approval rule, preserved or replaced verbatim
}

type fakeStagePerm struct {
	Restricted bool
	Teams      []string
	Users      []string
	SuperAdmin bool
}

type fakePipelineRules struct {
	rules    map[string]*fakeRules               // "objectType/pipelineId"
	perms    map[string]map[string]fakeStagePerm // "objectType/pipelineId" -> stageId
	requests []fakeCurrencyRequest

	rulesMissingAllOff    bool
	permsPutResetsOmitted bool
}

func (f *fakeHubSpot) pipelineRulesStore() *fakePipelineRules {
	if f.pipelineRules == nil {
		f.pipelineRules = &fakePipelineRules{
			rules:              map[string]*fakeRules{},
			perms:              map[string]map[string]fakeStagePerm{},
			rulesMissingAllOff: true,
		}
	}
	return f.pipelineRules
}

// --- test helpers -----------------------------------------------------------

// rulesOf returns a copy of a pipeline's ruleset, or nil.
func (f *fakeHubSpot) rulesOf(objectType, pipelineID string) *fakeRules {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.pipelineRulesStore().rules[objectType+"/"+pipelineID]; r != nil {
		c := *r
		return &c
	}
	return nil
}

// seedRules installs a ruleset out of band.
func (f *fakeHubSpot) seedRules(objectType, pipelineID string, r fakeRules) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipelineRulesStore().rules[objectType+"/"+pipelineID] = &r
}

// permsOf returns a pipeline's restricted stages (stage ID -> permission).
func (f *fakeHubSpot) permsOf(objectType, pipelineID string) map[string]fakeStagePerm {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]fakeStagePerm{}
	for id, p := range f.pipelineRulesStore().perms[objectType+"/"+pipelineID] {
		if p.Restricted {
			out[id] = p
		}
	}
	return out
}

// setStagePermOOB changes one stage's permission out of band.
func (f *fakeHubSpot) setStagePermOOB(objectType, pipelineID, stageID string, p fakeStagePerm) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.pipelineRulesStore()
	key := objectType + "/" + pipelineID
	if s.perms[key] == nil {
		s.perms[key] = map[string]fakeStagePerm{}
	}
	s.perms[key][stageID] = p
}

func (f *fakeHubSpot) setRulesMissingAllOff(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipelineRulesStore().rulesMissingAllOff = v
}

func (f *fakeHubSpot) setPermsPutResetsOmitted(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipelineRulesStore().permsPutResetsOmitted = v
}

// pipelineRulesRequests returns every Pipeline Rules API write so far.
func (f *fakeHubSpot) pipelineRulesRequests() []fakeCurrencyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pipelineRulesStore().requests)
}

// --- routing ----------------------------------------------------------------

// objectTypeFromID maps the Pipeline Rules API's objectTypeId to the
// pipelines fake's object type key.
func objectTypeFromID(id string) string {
	switch id {
	case "0-3":
		return "deals"
	case "0-5":
		return "tickets"
	}
	return id
}

func (f *fakeHubSpot) pipelineRulesRoute(w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) < 2 {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no route "+r.URL.Path)
		return
	}
	s := f.pipelineRulesStore()
	objectTypeID, pipelineID := rest[0], rest[1]
	objectType := objectTypeFromID(objectTypeID)
	p := f.pipelines[objectType][pipelineID]
	if p == nil {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND",
			fmt.Sprintf("Pipeline %s not found for object type %s", pipelineID, objectTypeID))
		return
	}
	var body map[string]any
	switch r.Method {
	case http.MethodPut, http.MethodPatch, http.MethodPost:
		var ok bool
		if body, ok = decodeBody(w, r); !ok {
			return
		}
		s.requests = append(s.requests, fakeCurrencyRequest{Method: r.Method, Path: r.URL.Path, Body: body})
	case http.MethodDelete:
		s.requests = append(s.requests, fakeCurrencyRequest{Method: r.Method, Path: r.URL.Path})
	}
	key := objectType + "/" + pipelineID
	stageIDs := map[string]bool{}
	for _, st := range p.Stages {
		stageIDs[st.ID] = true
	}
	switch {
	case len(rest) == 2:
		f.rulesRoute(w, r, s, key, objectTypeID, pipelineID, stageIDs, body)
	case len(rest) == 3 && rest[2] == "stage-edit-permissions":
		f.stagePermsRoute(w, r, s, key, objectTypeID, pipelineID, p, stageIDs, body)
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no route "+r.URL.Path)
	}
}

func parseSeqRule(v any, stageIDs map[string]bool) (fakeSeqRule, string) {
	m, ok := v.(map[string]any)
	if !ok {
		return fakeSeqRule{}, "rule must be an object with enabledForAllStages and pipelineStageIds"
	}
	all, okAll := m["enabledForAllStages"].(bool)
	ids, msg := parseStageIDs(m["pipelineStageIds"], stageIDs)
	if !okAll || msg != "" {
		return fakeSeqRule{}, "enabledForAllStages and pipelineStageIds are required. " + msg
	}
	if all && len(ids) > 0 {
		return fakeSeqRule{}, "pipelineStageIds must be empty when enabledForAllStages is true"
	}
	return fakeSeqRule{All: all, IDs: ids}, ""
}

func parseStageIDs(v any, stageIDs map[string]bool) ([]string, string) {
	raw, ok := v.([]any)
	if !ok {
		return nil, "pipelineStageIds must be an array"
	}
	ids := []string{}
	for _, x := range raw {
		id, _ := x.(string)
		if !stageIDs[id] {
			return nil, fmt.Sprintf("Unknown pipeline stage %q", id)
		}
		ids = append(ids, id)
	}
	return ids, ""
}

func parseCreationRule(v any, stageIDs map[string]bool) ([]string, string) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, "objectCreationRule must be an object with pipelineStageIds"
	}
	return parseStageIDs(m["pipelineStageIds"], stageIDs)
}

func rulesJSON(r *fakeRules, objectTypeID, pipelineID string) map[string]any {
	seq := func(x fakeSeqRule) map[string]any {
		return map[string]any{"enabledForAllStages": x.All, "pipelineStageIds": append([]string{}, x.IDs...)}
	}
	out := map[string]any{
		"id":           objectTypeID + "-" + pipelineID,
		"objectTypeId": objectTypeID,
		"pipelineId":   pipelineID,
		"governanceValidationRules": map[string]any{
			"noBackwardsMovementRule": seq(r.NoBackwards),
			"noSkippingStagesRule":    seq(r.NoSkipping),
			"objectCreationRule":      map[string]any{"pipelineStageIds": append([]string{}, r.Creation...)},
		},
		"createdAt": "2026-12-01T00:00:00Z",
		"updatedAt": "2026-12-01T00:00:00Z",
	}
	if r.Approval != nil {
		out["approvalStage"] = r.Approval
	}
	return out
}

func (f *fakeHubSpot) rulesRoute(w http.ResponseWriter, r *http.Request, s *fakePipelineRules, key, objectTypeID, pipelineID string, stageIDs map[string]bool, body map[string]any) {
	cur := s.rules[key]
	switch r.Method {
	case http.MethodGet:
		if cur == nil {
			if !s.rulesMissingAllOff {
				writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "No pipeline rules found for "+key)
				return
			}
			cur = &fakeRules{}
		}
		writeJSON(w, http.StatusOK, rulesJSON(cur, objectTypeID, pipelineID))
	case http.MethodPut:
		g, ok := body["governanceValidationRules"].(map[string]any)
		if !ok {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "governanceValidationRules is required")
			return
		}
		nb, m1 := parseSeqRule(g["noBackwardsMovementRule"], stageIDs)
		ns, m2 := parseSeqRule(g["noSkippingStagesRule"], stageIDs)
		oc, m3 := parseCreationRule(g["objectCreationRule"], stageIDs)
		if msg := strings.TrimSpace(m1 + " " + m2 + " " + m3); msg != "" {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
			return
		}
		next := &fakeRules{NoBackwards: nb, NoSkipping: ns, Creation: oc, Approval: body["approvalStage"]}
		s.rules[key] = next
		writeJSON(w, http.StatusOK, rulesJSON(next, objectTypeID, pipelineID))
	case http.MethodPatch:
		if cur == nil {
			if !s.rulesMissingAllOff {
				writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "No pipeline rules found for "+key)
				return
			}
			cur = &fakeRules{}
		}
		next := *cur
		var msgs []string
		if v, ok := body["noBackwardsMovementRule"]; ok {
			var m string
			next.NoBackwards, m = parseSeqRule(v, stageIDs)
			msgs = append(msgs, m)
		}
		if v, ok := body["noSkippingStagesRule"]; ok {
			var m string
			next.NoSkipping, m = parseSeqRule(v, stageIDs)
			msgs = append(msgs, m)
		}
		if v, ok := body["objectCreationRule"]; ok {
			var m string
			next.Creation, m = parseCreationRule(v, stageIDs)
			msgs = append(msgs, m)
		}
		if v, ok := body["approvalStage"]; ok {
			next.Approval = v
		}
		if msg := strings.TrimSpace(strings.Join(msgs, " ")); msg != "" {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
			return
		}
		s.rules[key] = &next
		writeJSON(w, http.StatusOK, rulesJSON(&next, objectTypeID, pipelineID))
	case http.MethodDelete:
		delete(s.rules, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeHubSpotError(w, http.StatusMethodNotAllowed, "VALIDATION_ERROR", "method not allowed")
	}
}

func (f *fakeHubSpot) stagePermsRoute(w http.ResponseWriter, r *http.Request, s *fakePipelineRules, key, objectTypeID, pipelineID string, p *fakePipeline, stageIDs map[string]bool, body map[string]any) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		raw, ok := body["stages"].([]any)
		if !ok {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "stages is required")
			return
		}
		next := map[string]fakeStagePerm{}
		if !s.permsPutResetsOmitted {
			for id, perm := range s.perms[key] {
				next[id] = perm
			}
		}
		for _, x := range raw {
			m, _ := x.(map[string]any)
			id, _ := m["pipelineStageId"].(string)
			mode, _ := m["permissionMode"].(string)
			if !stageIDs[id] {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("Unknown pipeline stage %q", id))
				return
			}
			if mode != "OPEN" && mode != "RESTRICTED" {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "permissionMode must be OPEN or RESTRICTED")
				return
			}
			perm := fakeStagePerm{Restricted: mode == "RESTRICTED"}
			if perm.Restricted {
				perm.Teams = anyStrings(m["teamIds"])
				perm.Users = anyStrings(m["userIds"])
				perm.SuperAdmin, _ = m["superAdmin"].(bool)
				if perm.SuperAdmin && len(perm.Teams)+len(perm.Users) > 0 {
					writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
						fmt.Sprintf("Stage %s cannot combine super admin access with team or user IDs.", id))
					return
				}
			}
			next[id] = perm
		}
		s.perms[key] = next
	default:
		writeHubSpotError(w, http.StatusMethodNotAllowed, "VALIDATION_ERROR", "method not allowed")
		return
	}
	stages := slices.Clone(p.Stages)
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].DisplayOrder < stages[j].DisplayOrder })
	out := []map[string]any{}
	for _, st := range stages {
		perm := s.perms[key][st.ID]
		mode := "OPEN"
		if perm.Restricted {
			mode = "RESTRICTED"
		}
		out = append(out, map[string]any{
			"pipelineStageId": st.ID, "label": st.Label, "permissionMode": mode,
			"teamIds": nonNil(perm.Teams), "userIds": nonNil(perm.Users), "superAdmin": perm.SuperAdmin,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": objectTypeID + "-" + pipelineID, "objectTypeId": objectTypeID, "pipelineId": pipelineID,
		"stages": out, "createdAt": "2026-12-01T00:00:00Z", "updatedAt": "2026-12-01T00:00:00Z",
	})
}

func anyStrings(v any) []string {
	raw, _ := v.([]any)
	out := []string{}
	for _, x := range raw {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
