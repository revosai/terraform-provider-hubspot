// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// seedRulesPipeline installs a deal pipeline "default" with stages s1..s3.
func seedRulesPipeline(f *fakeHubSpot, objectType, id string) {
	f.seedDefaultPipeline(objectType, id, "Pipeline "+id, []fakeStage{
		{ID: "s1", Label: "One", DisplayOrder: 0},
		{ID: "s2", Label: "Two", DisplayOrder: 1},
		{ID: "s3", Label: "Three", DisplayOrder: 2},
	})
}

func rulesConfig(baseURL, objectType, pipelineID, body string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_pipeline_rules" "test" {
  object_type = %q
  pipeline_id = %q
%s
}
`, objectType, pipelineID, body)
}

func expectRules(f *fakeHubSpot, objectType, pipelineID string, want fakeRules) resource.TestCheckFunc {
	return func(*terraform.State) error {
		got := f.rulesOf(objectType, pipelineID)
		if got == nil {
			return fmt.Errorf("no ruleset for %s/%s in the fake", objectType, pipelineID)
		}
		norm := func(r fakeRules) fakeRules {
			r.Approval = nil
			for _, s := range []*[]string{&r.NoBackwards.IDs, &r.NoSkipping.IDs, &r.Creation} {
				if len(*s) == 0 {
					*s = nil
				}
			}
			return r
		}
		if !reflect.DeepEqual(norm(*got), norm(want)) {
			return fmt.Errorf("rules = %+v, want %+v", norm(*got), norm(want))
		}
		return nil
	}
}

// checkRulesOff: destroy turns the validation rules off (never DELETE).
func checkRulesOff(f *fakeHubSpot, objectType, pipelineID string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if r := f.rulesOf(objectType, pipelineID); r != nil {
			if r.NoBackwards.All || r.NoSkipping.All || len(r.NoBackwards.IDs)+len(r.NoSkipping.IDs)+len(r.Creation) > 0 {
				return fmt.Errorf("rules still on after destroy: %+v", *r)
			}
		}
		for _, q := range f.pipelineRulesRequests() {
			if q.Method == http.MethodDelete {
				return fmt.Errorf("destroy sent DELETE %s (it would remove approval rules too)", q.Path)
			}
		}
		return nil
	}
}

func rulesRequestMethods(f *fakeHubSpot) []string {
	var out []string
	for _, q := range f.pipelineRulesRequests() {
		if !strings.HasSuffix(q.Path, "/stage-edit-permissions") {
			out = append(out, q.Method)
		}
	}
	return out
}

// TestAccPipelineRules_lifecycle: rules on a pipeline without a ruleset
// (first write is a PUT) → empty re-plan → turn a rule off and clear the
// creation stages (PATCH) → import → destroy turns everything off.
func TestAccPipelineRules_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	f.setRulesMissingAllOff(false) // the 404 path: the first write must be a PUT
	addr := "hubspot_pipeline_rules.test"
	full := `
  no_backwards_movement = { all_stages = true }
  no_skipping_stages    = { stage_ids = ["s2"] }
  creation_stage_ids    = ["s1"]
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRulesOff(f, "deals", "default"),
		Steps: []resource.TestStep{
			{
				Config: rulesConfig(srv.URL, "deals", "default", full),
				Check: resource.ComposeTestCheckFunc(
					expectRules(f, "deals", "default", fakeRules{
						NoBackwards: fakeSeqRule{All: true},
						NoSkipping:  fakeSeqRule{IDs: []string{"s2"}},
						Creation:    []string{"s1"},
					}),
					func(*terraform.State) error {
						if m := rulesRequestMethods(f); len(m) == 0 || m[len(m)-1] != http.MethodPut {
							return fmt.Errorf("rule writes = %v, want the create to end with a PUT (no ruleset existed)", m)
						}
						return nil
					},
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact("deals/default")),
				},
			},
			{Config: rulesConfig(srv.URL, "deals", "default", full), PlanOnly: true},
			{
				Config: rulesConfig(srv.URL, "deals", "default", `  no_skipping_stages = { stage_ids = ["s2", "s3"] }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeTestCheckFunc(
					expectRules(f, "deals", "default", fakeRules{NoSkipping: fakeSeqRule{IDs: []string{"s2", "s3"}}}),
					func(*terraform.State) error {
						if m := rulesRequestMethods(f); m[len(m)-1] != http.MethodPatch {
							return fmt.Errorf("rule writes = %v, want the update to be a PATCH", m)
						}
						return nil
					},
				),
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "deals/default",
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccPipelineRules_preservesApproval: approval rules (not managed) survive
// create, update and destroy.
func TestAccPipelineRules_preservesApproval(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	approval := map[string]any{"pipelineStageId": "s3", "approverUserIds": []any{"7"}, "approvalMode": "ALL"}
	f.seedRules("deals", "default", fakeRules{Approval: approval})
	hasApproval := func(*terraform.State) error {
		r := f.rulesOf("deals", "default")
		if r == nil || !reflect.DeepEqual(r.Approval, approval) {
			return fmt.Errorf("approval rule lost: %+v", r)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             resource.ComposeTestCheckFunc(checkRulesOff(f, "deals", "default"), hasApproval),
		Steps: []resource.TestStep{
			{Config: rulesConfig(srv.URL, "deals", "default", `  creation_stage_ids = ["s1"]`), Check: hasApproval},
			{Config: rulesConfig(srv.URL, "deals", "default", `  creation_stage_ids = ["s1", "s2"]`), Check: hasApproval},
		},
	})
}

// TestAccPipelineRules_allOffWhenMissing: HubSpot answers a pipeline without
// custom rules with an all-off ruleset (real portal, 2026-12-09); the create
// is a PATCH.
func TestAccPipelineRules_allOffWhenMissing(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: rulesConfig(srv.URL, "deals", "default", `  no_backwards_movement = { stage_ids = ["s3"] }`),
			Check:  expectRules(f, "deals", "default", fakeRules{NoBackwards: fakeSeqRule{IDs: []string{"s3"}}}),
		}},
	})
}

// TestAccPipelineRules_drift: rules changed in HubSpot are restored.
func TestAccPipelineRules_drift(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	cfg := rulesConfig(srv.URL, "deals", "default", `  creation_stage_ids = ["s1"]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					f.seedRules("deals", "default", fakeRules{NoSkipping: fakeSeqRule{All: true}, Creation: []string{"s2"}})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("hubspot_pipeline_rules.test", plancheck.ResourceActionUpdate)},
				},
				Check: expectRules(f, "deals", "default", fakeRules{Creation: []string{"s1"}}),
			},
		},
	})
}

// TestAccPipelineRules_disappears: a deleted pipeline removes the rules from
// state (the next plan wants to create them).
func TestAccPipelineRules_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedDefaultPipeline("tickets", "p1", "P1", []fakeStage{{ID: "s1", Label: "One"}})
	cfg := rulesConfig(srv.URL, "tickets", "p1", `  creation_stage_ids = ["s1"]`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { f.deletePipeline("tickets", "p1") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// TestAccPipelineRules_objectTypes: tickets map to 0-5 and custom objects
// pass their objectTypeId through.
func TestAccPipelineRules_objectTypes(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "tickets", "0")
	seedRulesPipeline(f, "2-123", "77")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
resource "hubspot_pipeline_rules" "tickets" {
  object_type        = "tickets"
  pipeline_id        = "0"
  creation_stage_ids = ["s1"]
}
resource "hubspot_pipeline_rules" "custom" {
  object_type        = "2-123"
  pipeline_id        = "77"
  no_skipping_stages = { all_stages = true }
}
`,
			Check: resource.ComposeTestCheckFunc(
				expectRules(f, "tickets", "0", fakeRules{Creation: []string{"s1"}}),
				expectRules(f, "2-123", "77", fakeRules{NoSkipping: fakeSeqRule{All: true}}),
			),
		}},
	})
}

// TestAccPipelineRules_validation: plan-time errors.
func TestAccPipelineRules_validation(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	cases := map[string]struct{ objectType, body, want string }{
		"all and ids":     {"deals", `  no_backwards_movement = { all_stages = true, stage_ids = ["s1"] }`, `Conflicting pipeline rule settings`},
		"empty rule":      {"deals", `  no_skipping_stages = {}`, `Empty pipeline rule`},
		"unknown stage":   {"deals", `  creation_stage_ids = ["nope"]`, `Unknown pipeline stage.*"nope" is not a stage of pipeline\s+default\.\s+Its\s+stages\s+are:\s+s1,\s+s2,\s+s3`},
		"bad object type": {"contacts", `  creation_stage_ids = ["s1"]`, `must be deals, tickets or an object type ID`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      rulesConfig(srv.URL, tc.objectType, "default", tc.body),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`(?s)` + tc.want),
				}},
			})
		})
	}
}

// --- hubspot_pipeline_stage_permissions --------------------------------------

func permsConfig(baseURL, body string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_pipeline_stage_permissions" "test" {
  object_type = "deals"
  pipeline_id = "default"
%s
}
`, body)
}

func expectPerms(f *fakeHubSpot, want map[string]fakeStagePerm) resource.TestCheckFunc {
	return func(*terraform.State) error {
		got := f.permsOf("deals", "default")
		norm := func(m map[string]fakeStagePerm) map[string]fakeStagePerm {
			out := map[string]fakeStagePerm{}
			for k, v := range m {
				v.Teams, v.Users = nonNilSorted(v.Teams), nonNilSorted(v.Users)
				out[k] = v
			}
			return out
		}
		if !reflect.DeepEqual(norm(got), norm(want)) {
			return fmt.Errorf("restricted stages = %+v, want %+v", got, want)
		}
		return nil
	}
}

func nonNilSorted(s []string) []string {
	out := append([]string{}, s...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// lastPermsPutStages returns the stage IDs of the last stage-permissions PUT.
func lastPermsPutStages(f *fakeHubSpot) []string {
	var ids []string
	for _, q := range f.pipelineRulesRequests() {
		if q.Method == http.MethodPut && strings.HasSuffix(q.Path, "/stage-edit-permissions") {
			ids = nil
			stages, _ := q.Body["stages"].([]any)
			for _, s := range stages {
				m, _ := s.(map[string]any)
				id, _ := m["pipelineStageId"].(string)
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// TestAccPipelineStagePermissions_lifecycle: restrict two stages (the PUT lists
// every stage) → empty re-plan → open one again → import → destroy opens all.
func TestAccPipelineStagePermissions_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	addr := "hubspot_pipeline_stage_permissions.test"
	two := `
  restricted_stages = {
    s2 = { team_ids = ["1001"] }
    s3 = { user_ids = ["7", "8"] }
  }
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectPerms(f, map[string]fakeStagePerm{}),
		Steps: []resource.TestStep{
			{
				Config: permsConfig(srv.URL, two),
				Check: resource.ComposeTestCheckFunc(
					expectPerms(f, map[string]fakeStagePerm{
						"s2": {Restricted: true, Teams: []string{"1001"}},
						"s3": {Restricted: true, Users: []string{"7", "8"}},
					}),
					func(*terraform.State) error {
						if got := lastPermsPutStages(f); !reflect.DeepEqual(got, []string{"s1", "s2", "s3"}) {
							return fmt.Errorf("PUT listed stages %v, want every stage [s1 s2 s3]", got)
						}
						return nil
					},
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact("deals/default")),
				},
			},
			{Config: permsConfig(srv.URL, two), PlanOnly: true},
			{
				Config: permsConfig(srv.URL, `  restricted_stages = { s3 = { super_admin = true } }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: expectPerms(f, map[string]fakeStagePerm{
					"s3": {Restricted: true, SuperAdmin: true},
				}),
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "deals/default",
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccPipelineStagePermissions_resetsOmitted: the result is the same when
// HubSpot resets stages a PUT leaves out (unverified alternative).
func TestAccPipelineStagePermissions_resetsOmitted(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	f.setPermsPutResetsOmitted(true)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectPerms(f, map[string]fakeStagePerm{}),
		Steps: []resource.TestStep{
			{
				Config: permsConfig(srv.URL, `  restricted_stages = { s1 = { super_admin = true } }`),
				Check:  expectPerms(f, map[string]fakeStagePerm{"s1": {Restricted: true, SuperAdmin: true}}),
			},
		},
	})
}

// TestAccPipelineStagePermissions_drift: a stage restricted in HubSpot is
// opened again; an empty map opens every stage.
func TestAccPipelineStagePermissions_drift(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	cfg := permsConfig(srv.URL, `  restricted_stages = {}`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: expectPerms(f, map[string]fakeStagePerm{})},
			{
				PreConfig: func() { f.setStagePermOOB("deals", "default", "s1", fakeStagePerm{Restricted: true, SuperAdmin: true}) },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("hubspot_pipeline_stage_permissions.test", plancheck.ResourceActionUpdate)},
				},
				Check: expectPerms(f, map[string]fakeStagePerm{}),
			},
		},
	})
}

// TestAccPipelineStagePermissions_disappears: a deleted pipeline removes the
// resource from state.
func TestAccPipelineStagePermissions_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	cfg := permsConfig(srv.URL, `  restricted_stages = { s1 = { super_admin = true } }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { f.deletePipeline("deals", "default") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// TestAccPipelineStagePermissions_validation: plan-time errors.
func TestAccPipelineStagePermissions_validation(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedRulesPipeline(f, "deals", "default")
	cases := map[string]struct{ body, want string }{
		"nobody can edit":         {`  restricted_stages = { s1 = {} }`, `Nobody could edit the stage`},
		"super admin with others": {`  restricted_stages = { s1 = { team_ids = ["1001"], super_admin = true } }`, `Super Admins only`},
		"unknown stage":           {`  restricted_stages = { nope = { super_admin = true } }`, `Unknown pipeline stage.*"nope" is not a stage of pipeline\s+default\.\s+Its\s+stages\s+are:\s+s1,\s+s2,\s+s3`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      permsConfig(srv.URL, tc.body),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(`(?s)` + tc.want),
				}},
			})
		})
	}
}
