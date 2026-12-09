// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for hubspot_pipeline_rules and
// hubspot_pipeline_stage_permissions. Same env contract and safety guard as
// real_api_test.go. The token needs crm.pipelines.governance.read/.write,
// crm.pipelines.stage_permissions.read/.write, the deal pipeline scopes of
// hubspot_pipeline, and settings.users.teams.read/.write for the team. A
// missing scope fails the test, it never skips it.
//
// What TestAccReal_pipelineRulesLifecycle does to the portal: it creates ONE
// deal pipeline labelled tf_acc_test_… with three stages and ONE team named
// tf_acc_test_…, logs what the Pipeline Rules API answers for the fresh
// pipeline (to settle the unverified "no ruleset" behaviour), sets validation
// rules and stage permissions on it, changes them, imports both resources,
// and destroys everything (rules off, stages open, pipeline and team
// deleted). It never touches existing pipelines. The sweepers delete leaked
// tf_acc_test_ deal pipelines and teams.

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func init() {
	resource.AddTestSweepers("hubspot_pipeline", &resource.Sweeper{
		Name: "hubspot_pipeline",
		F:    sweepRealDealPipelines,
	})
}

func realPipelineRulesConfig(label, team, rules, perms string) string {
	cfg := realProviderConfig() + fmt.Sprintf(`
resource "hubspot_pipeline" "test" {
  object_type = "deals"
  label       = %q
  stages = [
    { label = "One", display_order = 0, metadata = { probability = "0.1" } },
    { label = "Two", display_order = 1, metadata = { probability = "0.5" } },
    { label = "Three", display_order = 2, metadata = { probability = "1.0" } },
  ]
}

resource "hubspot_team" "test" {
  name = %q
}

locals {
  s = [for st in hubspot_pipeline.test.stages : st.stage_id]
}
`, label, team)
	if rules != "" {
		cfg += `
resource "hubspot_pipeline_rules" "test" {
  object_type = "deals"
  pipeline_id = hubspot_pipeline.test.pipeline_id
` + rules + `
}
`
	}
	if perms != "" {
		cfg += `
resource "hubspot_pipeline_stage_permissions" "test" {
  object_type = "deals"
  pipeline_id = hubspot_pipeline.test.pipeline_id
` + perms + `
}
`
	}
	return cfg
}

// TestAccReal_pipelineRulesLifecycle: pipeline + team → log the raw rules /
// stage permissions of the fresh pipeline → rules and permissions → change
// them → re-plan empty → import → destroy.
func TestAccReal_pipelineRulesLifecycle(t *testing.T) {
	requireRealPortal(t)
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	label := randomRealName("pipeline_")
	team := randomRealName("team_")
	var pipelineID string

	rules1 := `
  no_backwards_movement = { all_stages = true }
  no_skipping_stages    = { stage_ids = [local.s[1]] }
  creation_stage_ids    = [local.s[0]]
`
	perms1 := `
  restricted_stages = {
    (local.s[1]) = { team_ids = [hubspot_team.test.id] }
    (local.s[2]) = { super_admin = true }
  }
`
	rules2 := `  no_skipping_stages = { stage_ids = [local.s[1], local.s[2]] }`
	perms2 := `
  restricted_stages = {
    (local.s[2]) = { super_admin = true }
  }
`
	logRaw := func(s *terraform.State) error {
		pipelineID = s.RootModule().Resources["hubspot_pipeline.test"].Primary.Attributes["pipeline_id"]
		for _, p := range []string{"", "/stage-edit-permissions"} {
			path := "/crm/pipelines-rules/2026-09/0-3/" + pipelineID + p
			status, body, err := realAPIBody(token, path)
			if err != nil {
				return err
			}
			t.Logf("fresh pipeline: GET %s → %d %s", path, status, strings.Join(strings.Fields(body), " "))
			if status == http.StatusForbidden || status == http.StatusUnauthorized {
				return fmt.Errorf("GET %s returned %d (missing scope or tier): %s", path, status, body)
			}
		}
		return nil
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             resource.ComposeTestCheckFunc(checkRealTeamsDestroyed, checkRealDealPipelineGone(token, &pipelineID)),
		Steps: []resource.TestStep{
			{Config: realPipelineRulesConfig(label, team, "", ""), Check: logRaw},
			{
				Config: realPipelineRulesConfig(label, team, rules1, perms1),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("hubspot_pipeline_rules.test", tfjsonpath.New("no_backwards_movement").AtMapKey("all_stages"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue("hubspot_pipeline_rules.test", tfjsonpath.New("creation_stage_ids"), knownvalue.SetSizeExact(1)),
					statecheck.ExpectKnownValue("hubspot_pipeline_stage_permissions.test", tfjsonpath.New("restricted_stages"), knownvalue.MapSizeExact(2)),
				},
			},
			{Config: realPipelineRulesConfig(label, team, rules1, perms1), PlanOnly: true},
			{
				Config: realPipelineRulesConfig(label, team, rules2, perms2),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("hubspot_pipeline_rules.test", tfjsonpath.New("no_backwards_movement"), knownvalue.Null()),
					statecheck.ExpectKnownValue("hubspot_pipeline_rules.test", tfjsonpath.New("no_skipping_stages").AtMapKey("stage_ids"), knownvalue.SetSizeExact(2)),
					statecheck.ExpectKnownValue("hubspot_pipeline_stage_permissions.test", tfjsonpath.New("restricted_stages"), knownvalue.MapSizeExact(1)),
				},
			},
			{Config: realPipelineRulesConfig(label, team, rules2, perms2), PlanOnly: true},
			{
				ResourceName:      "hubspot_pipeline_rules.test",
				ImportState:       true,
				ImportStateIdFunc: func(*terraform.State) (string, error) { return "deals/" + pipelineID, nil },
				ImportStateVerify: true,
			},
			{
				ResourceName:      "hubspot_pipeline_stage_permissions.test",
				ImportState:       true,
				ImportStateIdFunc: func(*terraform.State) (string, error) { return "deals/" + pipelineID, nil },
				ImportStateVerify: true,
			},
			{
				// Destroying only the rule resources: rules off, stages open.
				Config: realPipelineRulesConfig(label, team, "", ""),
				Check: func(*terraform.State) error {
					var r struct {
						Rules struct {
							NS struct {
								All bool     `json:"enabledForAllStages"`
								IDs []string `json:"pipelineStageIds"`
							} `json:"noSkippingStagesRule"`
						} `json:"governanceValidationRules"`
					}
					status, body, err := realAPIJSON(token, http.MethodGet, "/crm/pipelines-rules/2026-09/0-3/"+pipelineID, nil, &r)
					t.Logf("after destroying the rules: GET rules → %d %s", status, strings.Join(strings.Fields(body), " "))
					if err != nil {
						return err
					}
					if status == http.StatusOK && (r.Rules.NS.All || len(r.Rules.NS.IDs) > 0) {
						return fmt.Errorf("no-skipping rule still on after destroy: %s", body)
					}
					var p struct {
						Stages []struct {
							Mode string `json:"permissionMode"`
						} `json:"stages"`
					}
					if _, body, err := realAPIJSON(token, http.MethodGet, "/crm/pipelines-rules/2026-09/0-3/"+pipelineID+"/stage-edit-permissions", nil, &p); err != nil {
						return err
					} else {
						for _, st := range p.Stages {
							if st.Mode != "OPEN" {
								return fmt.Errorf("a stage is still restricted after destroy: %s", body)
							}
						}
					}
					return nil
				},
			},
		},
	})
}

// checkRealDealPipelineGone verifies the test pipeline was deleted.
func checkRealDealPipelineGone(token string, id *string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if *id == "" {
			return nil
		}
		status, err := realAPIStatus(token, "/crm/v3/pipelines/deals/"+*id)
		if err != nil {
			return err
		}
		if status != http.StatusNotFound {
			return fmt.Errorf("deal pipeline %s still exists after destroy (status %d)", *id, status)
		}
		return nil
	}
}

func sweepRealDealPipelines(_ string) error {
	token, ok, err := sweeperEnv("hubspot_pipeline")
	if err != nil || !ok {
		return err
	}
	var page struct {
		Results []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"results"`
	}
	status, body, err := realAPIJSON(token, http.MethodGet, "/crm/v3/pipelines/deals", nil, &page)
	if err != nil {
		return fmt.Errorf("listing deal pipelines: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET /crm/v3/pipelines/deals returned status %d: %s", status, body)
	}
	for _, p := range page.Results {
		if !strings.HasPrefix(p.Label, realTestPrefix) {
			continue
		}
		log.Printf("[INFO] sweeper hubspot_pipeline: deleting leaked deal pipeline %s (%q)", p.ID, p.Label)
		if err := realAPIDelete(token, "/crm/v3/pipelines/deals/"+p.ID); err != nil {
			return fmt.Errorf("sweeping deal pipeline %s: %w", p.ID, err)
		}
	}
	return nil
}
