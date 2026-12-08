// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for the hubspot_team resource. Same env
// contract and safety guard as real_api_test.go. The token needs
// settings.users.teams.read + settings.users.teams.write, and
// settings.users.read + settings.users.write for the member user.
//
// What TestAccReal_teamLifecycle does to the portal: it creates two teams
// named tf_acc_test_… (a parent and a sub-team) and ONE user with the
// address tf_acc_test_<random>@example.com (reserved, undeliverable;
// send_welcome_email = false, no role, so no paid seat). It renames and
// detaches/re-attaches the sub-team, makes the user a secondary and then a
// primary member of it, reads the team back through the hubspot_team data
// source (team IDs must agree between the Teams and User Provisioning APIs),
// imports it, and destroys everything; CheckDestroy verifies on the real API
// that the teams and the user are gone. The sweepers remove leaked
// tf_acc_test_ teams and users.

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func init() {
	resource.AddTestSweepers("hubspot_team", &resource.Sweeper{
		Name: "hubspot_team",
		F:    sweepRealTeams,
	})
}

// realTeamConfig renders a parent team, a sub-team and a member user.
// members is "" (unmanaged), "secondary" or "primary".
func realTeamConfig(parent, child, email string, attached bool, members string) string {
	cfg := realProviderConfig() + fmt.Sprintf(`
resource "hubspot_user" "member" {
  email              = %q
  send_welcome_email = false
}

resource "hubspot_team" "parent" {
  name = %q
}

resource "hubspot_team" "child" {
  name = %q
`, email, parent, child)
	if attached {
		cfg += "  parent_team_id = hubspot_team.parent.id\n"
	}
	switch members {
	case "secondary":
		cfg += "  primary_user_ids   = []\n  secondary_user_ids = [hubspot_user.member.id]\n"
	case "primary":
		cfg += "  primary_user_ids   = [hubspot_user.member.id]\n  secondary_user_ids = []\n"
	}
	return cfg + `}

data "hubspot_team" "child" {
  id = hubspot_team.child.id
}
`
}

// TestAccReal_teamLifecycle: team + sub-team → perpetual-diff guard → rename
// and detach → re-attach → secondary member → primary member → import.
func TestAccReal_teamLifecycle(t *testing.T) {
	requireRealPortal(t)
	parent := randomRealName("team_")
	child := randomRealName("team_")
	email := randomRealName("team_member_") + "@" + realTestUserDomain
	addr := "hubspot_team.child"
	var memberID string

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             resource.ComposeTestCheckFunc(checkRealTeamsDestroyed, checkRealUsersDestroyed),
		Steps: []resource.TestStep{
			{
				Config: realTeamConfig(parent, child, email, true, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					// The User Provisioning API sees the team under the same ID.
					statecheck.ExpectKnownValue("data.hubspot_team.child", tfjsonpath.New("name"), knownvalue.StringExact(child)),
				},
				Check: func(s *terraform.State) error {
					memberID = s.RootModule().Resources["hubspot_user.member"].Primary.ID
					return nil
				},
			},
			{
				Config: realTeamConfig(parent, child+"_renamed", email, false, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realTeamConfig(parent, child+"_renamed", email, true, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realTeamConfig(parent, child+"_renamed", email, true, "secondary"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(s *terraform.State) error {
					return checkRealTeamMembers(s.RootModule().Resources[addr].Primary.ID, nil, []string{memberID})
				},
			},
			{
				// Secondary → primary: the user moves between membership types.
				Config: realTeamConfig(parent, child+"_renamed", email, true, "primary"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(s *terraform.State) error {
					return checkRealTeamMembers(s.RootModule().Resources[addr].Primary.ID, []string{memberID}, nil)
				},
			},
			{
				Config:                  realTeamConfig(parent, child+"_renamed", email, true, "primary"),
				ResourceName:            addr,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"primary_user_ids", "secondary_user_ids"},
			},
		},
	})
}

// checkRealTeamMembers compares a team's members on the real API.
func checkRealTeamMembers(teamID string, primary, secondary []string) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	var page struct {
		Results []struct {
			UserID string `json:"userId"`
			Type   string `json:"type"`
		} `json:"results"`
	}
	p := "/settings/teams/2026-09/" + url.PathEscape(teamID) + "/members?limit=100"
	status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
	}
	var gotP, gotS []string
	for _, m := range page.Results {
		switch m.Type {
		case "DEFAULT":
			gotP = append(gotP, m.UserID)
		case "EXTRA":
			gotS = append(gotS, m.UserID)
		}
	}
	if strings.Join(gotP, ",") != strings.Join(primary, ",") || strings.Join(gotS, ",") != strings.Join(secondary, ",") {
		return fmt.Errorf("team %s members on the real API: primary %v secondary %v, want %v / %v", teamID, gotP, gotS, primary, secondary)
	}
	return nil
}

// checkRealTeamsDestroyed confirms every hubspot_team in state is gone.
func checkRealTeamsDestroyed(s *terraform.State) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	if token == "" {
		return fmt.Errorf("HUBSPOT_ACCESS_TOKEN disappeared mid-test; cannot verify destroy")
	}
	for addr, rs := range s.RootModule().Resources {
		if rs.Type != "hubspot_team" || strings.HasPrefix(addr, "data.") {
			continue
		}
		p := "/settings/teams/2026-09/" + url.PathEscape(rs.Primary.ID)
		status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, nil)
		if err != nil {
			return fmt.Errorf("%s: checking destroy: %w", addr, err)
		}
		if status != http.StatusNotFound {
			return fmt.Errorf("%s: GET %s after destroy returned status %d (want 404): %s", addr, p, status, errBody)
		}
	}
	return nil
}

// sweepRealTeams deletes leaked tf_acc_test_ teams, sub-teams first.
func sweepRealTeams(_ string) error {
	token, ok, err := sweeperEnv("hubspot_team")
	if err != nil || !ok {
		return err
	}
	type team struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		ParentTeamID string `json:"parentTeamId"`
	}
	var leaked []team
	for after, pages := "", 0; pages < 50; pages++ {
		var page struct {
			Results []team `json:"results"`
			Paging  *struct {
				Next *struct {
					After string `json:"after"`
				} `json:"next"`
			} `json:"paging"`
		}
		p := "/settings/teams/2026-09?limit=100"
		if after != "" {
			p += "&after=" + url.QueryEscape(after)
		}
		status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
		if err != nil {
			return fmt.Errorf("listing teams: %w", err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
		}
		for _, t := range page.Results {
			if strings.HasPrefix(t.Name, realTestPrefix) {
				leaked = append(leaked, t)
			}
		}
		if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" || page.Paging.Next.After == after {
			break
		}
		after = page.Paging.Next.After
	}
	// Sub-teams (those with a parent) first.
	for _, pass := range []bool{true, false} {
		for _, t := range leaked {
			if (t.ParentTeamID != "") != pass {
				continue
			}
			log.Printf("[INFO] sweeper hubspot_team: deleting leaked team %q (id %s)", t.Name, t.ID)
			p := "/settings/teams/2026-09/" + url.PathEscape(t.ID)
			status, errBody, err := realAPIJSON(token, http.MethodDelete, p, nil, nil)
			if err != nil {
				return fmt.Errorf("deleting team %s: %w", t.ID, err)
			}
			if status >= 300 && status != http.StatusNotFound {
				return fmt.Errorf("DELETE %s returned status %d: %s", p, status, errBody)
			}
		}
	}
	return nil
}
