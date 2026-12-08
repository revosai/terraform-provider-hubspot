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

func teamID(s *terraform.State, addr string) string {
	return s.RootModule().Resources[addr].Primary.ID
}

// expectTeam asserts the fake's view of a team in state.
func expectTeam(f *fakeHubSpot, addr, name, parent string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		t := f.teamOf(teamID(s, addr))
		if t == nil {
			return fmt.Errorf("%s: team %s does not exist in the fake", addr, teamID(s, addr))
		}
		wantParent := parent
		if strings.HasPrefix(parent, "hubspot_team.") {
			wantParent = teamID(s, parent)
		}
		if t.Name != name || t.ParentID != wantParent {
			return fmt.Errorf("%s: fake team = %+v, want name %q parent %q", addr, t, name, wantParent)
		}
		return nil
	}
}

// expectTeamMembers asserts a team's members in the fake.
func expectTeamMembers(f *fakeHubSpot, addr string, primary, secondary []string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		p, sec := f.teamMembersOf(teamID(s, addr))
		if !reflect.DeepEqual(p, primary) || !reflect.DeepEqual(sec, secondary) {
			return fmt.Errorf("%s members = primary %v secondary %v, want %v / %v", addr, p, sec, primary, secondary)
		}
		return nil
	}
}

func checkTeamsDestroyed(f *fakeHubSpot) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for addr, rs := range s.RootModule().Resources {
			if rs.Type == "hubspot_team" && !strings.HasPrefix(addr, "data.") && f.teamOf(rs.Primary.ID) != nil {
				return fmt.Errorf("team %s still exists after destroy", rs.Primary.ID)
			}
		}
		return nil
	}
}

func teamPairConfig(baseURL, childName, childParent string) string {
	cfg := providerConfig(baseURL) + `
resource "hubspot_team" "parent" {
  name = "Sales"
}

resource "hubspot_team" "child" {
  name = "` + childName + `"
`
	if childParent != "" {
		cfg += "  parent_team_id = " + childParent + "\n"
	}
	return cfg + "}\n"
}

// TestAccTeam_lifecycle: a team and a sub-team → empty re-plan → rename and
// detach the sub-team in place → import → destroy deletes both.
func TestAccTeam_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	child := "hubspot_team.child"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: teamPairConfig(srv.URL, "EMEA Sales", "hubspot_team.parent.id"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(child, tfjsonpath.New("id"), knownvalue.StringRegexp(regexp.MustCompile(`^[0-9]+$`))),
				},
				Check: resource.ComposeTestCheckFunc(
					expectTeam(f, "hubspot_team.parent", "Sales", ""),
					expectTeam(f, child, "EMEA Sales", "hubspot_team.parent"),
					func(_ *terraform.State) error {
						for _, r := range f.teamRequests() {
							if r.Method == http.MethodPost {
								if _, ok := r.Body["members"]; !ok {
									return fmt.Errorf("create must send members (required by the API): %v", r.Body)
								}
							}
						}
						return nil
					},
				),
			},
			{
				Config: teamPairConfig(srv.URL, "EMEA Sales", "hubspot_team.parent.id"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Rename and detach: in place.
				Config: teamPairConfig(srv.URL, "Europe", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(child, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectTeam(f, child, "Europe", ""),
			},
			{
				// Re-attach: in place.
				Config: teamPairConfig(srv.URL, "Europe", "hubspot_team.parent.id"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(child, plancheck.ResourceActionUpdate)},
				},
				Check: expectTeam(f, child, "Europe", "hubspot_team.parent"),
			},
			{
				ResourceName:      child,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

func teamMembersConfig(baseURL, primary, secondary string) string {
	cfg := providerConfig(baseURL) + `
resource "hubspot_team" "test" {
  name = "Partner Desk"
`
	if primary != "" {
		cfg += "  primary_user_ids = " + primary + "\n"
	}
	if secondary != "" {
		cfg += "  secondary_user_ids = " + secondary + "\n"
	}
	return cfg + "}\n"
}

// TestAccTeam_members: authoritative primary/secondary members — create with
// members, move one between the sets, drop and add others, empty both, then
// stop managing membership (null) so out-of-band changes are not drift.
func TestAccTeam_members(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	u1 := f.seedUser(fakeUser{Email: "u1@example.com"})
	u2 := f.seedUser(fakeUser{Email: "u2@example.com"})
	u3 := f.seedUser(fakeUser{Email: "u3@example.com"})
	addr := "hubspot_team.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: teamMembersConfig(srv.URL, hclIDs(u1), hclIDs(u2)),
				Check:  expectTeamMembers(f, addr, []string{u1}, []string{u2}),
			},
			{
				Config: teamMembersConfig(srv.URL, hclIDs(u1), hclIDs(u2)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// u2 secondary → primary, u1 dropped, u3 added as secondary.
				Config: teamMembersConfig(srv.URL, hclIDs(u2), hclIDs(u3)),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectTeamMembers(f, addr, []string{u2}, []string{u3}),
			},
			{
				Config: teamMembersConfig(srv.URL, "[]", "[]"),
				Check:  expectTeamMembers(f, addr, []string{}, []string{}),
			},
			{
				// Membership unmanaged: changes made elsewhere are not drift.
				Config: teamMembersConfig(srv.URL, "", ""),
				Check: func(s *terraform.State) error {
					f.editUserOOB(u1, func(u *fakeUser) { u.PrimaryTeamID = teamID(s, addr) })
					return nil
				},
			},
			{
				Config: teamMembersConfig(srv.URL, "", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectTeamMembers(f, addr, []string{u1}, []string{}),
			},
		},
	})
}

// TestAccTeam_membersDrift: with membership managed, a member added out of
// band is drift and is removed.
func TestAccTeam_membersDrift(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	u1 := f.seedUser(fakeUser{Email: "u1@example.com"})
	u2 := f.seedUser(fakeUser{Email: "u2@example.com"})
	addr := "hubspot_team.test"
	cfg := teamMembersConfig(srv.URL, hclIDs(u1), "[]")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					id := teamID(s, addr)
					f.editUserOOB(u2, func(u *fakeUser) { u.SecondaryTeamIDs = []string{id} })
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: expectTeamMembers(f, addr, []string{u1}, []string{}),
			},
		},
	})
}

// TestAccTeam_memberSetsAreIndependent: each member set is managed on its
// own — with only primary_user_ids set, secondary members are left alone.
func TestAccTeam_memberSetsAreIndependent(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	u1 := f.seedUser(fakeUser{Email: "u1@example.com"})
	u2 := f.seedUser(fakeUser{Email: "u2@example.com"})
	addr := "hubspot_team.test"
	cfg := teamMembersConfig(srv.URL, hclIDs(u1), "")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					id := teamID(s, addr)
					f.editUserOOB(u2, func(u *fakeUser) { u.SecondaryTeamIDs = []string{id} })
					return nil
				},
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// A primary change must not touch the unmanaged secondaries.
				Config: teamMembersConfig(srv.URL, "[]", ""),
				Check:  expectTeamMembers(f, addr, []string{}, []string{u2}),
			},
		},
	})
}

// TestAccTeam_membersUnknownAtPlan: member IDs of users created in the same
// apply are unknown at plan time; validation must not crash on them (real
// portal, 2026-12-08: "Value Conversion Error … Received unknown value").
func TestAccTeam_membersUnknownAtPlan(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: providerConfig(srv.URL) + `
resource "hubspot_user" "member" {
  email = "member@example.com"
}

resource "hubspot_team" "test" {
  name               = "Partner Desk"
  primary_user_ids   = []
  secondary_user_ids = [hubspot_user.member.id]
}
`,
				Check: func(s *terraform.State) error {
					member := s.RootModule().Resources["hubspot_user.member"].Primary.ID
					return expectTeamMembers(f, "hubspot_team.test", []string{}, []string{member})(s)
				},
			},
		},
	})
}

// TestAccTeam_primaryMovesUser: making a user a primary member moves them off
// their previous primary team (one primary team per user).
func TestAccTeam_primaryMovesUser(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedTeam("10", "Old team")
	u1 := f.seedUser(fakeUser{Email: "u1@example.com", PrimaryTeamID: "10"})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: teamMembersConfig(srv.URL, hclIDs(u1), ""),
				Check: func(s *terraform.State) error {
					if u := f.user(u1); u.PrimaryTeamID != teamID(s, "hubspot_team.test") {
						return fmt.Errorf("user primary team = %s, want the new team", u.PrimaryTeamID)
					}
					return nil
				},
			},
		},
	})
}

// TestAccTeam_dataSourceAgrees: the hubspot_team data source (User
// Provisioning API) finds a team created by the resource (Teams API) by ID.
func TestAccTeam_dataSourceAgrees(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: providerConfig(srv.URL) + `
resource "hubspot_team" "test" {
  name = "Inbound"
}

data "hubspot_team" "test" {
  id = hubspot_team.test.id
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("data.hubspot_team.test", tfjsonpath.New("name"), knownvalue.StringExact("Inbound")),
				},
			},
		},
	})
}

// TestAccTeam_disappears: a team deleted or renamed out of band is recreated
// or renamed back.
func TestAccTeam_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	addr := "hubspot_team.test"
	cfg := teamMembersConfig(srv.URL, "", "")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkTeamsDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					f.renameTeamOOB(teamID(s, addr), "Renamed in the UI")
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: func(s *terraform.State) error {
					f.deleteTeamOOB(teamID(s, addr))
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

// TestAccTeam_validation: plan-time validation errors.
func TestAccTeam_validation(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	cases := map[string]struct {
		attrs string
		want  string
	}{
		"empty name":         {`  name = ""`, `name`},
		"non-numeric parent": {"  name = \"x\"\n  parent_team_id = \"sales\"", `numeric`},
		"non-numeric member": {"  name = \"x\"\n  primary_user_ids = [\"jane\"]", `numeric`},
		"user in both sets":  {"  name = \"x\"\n  primary_user_ids = [\"1\"]\n  secondary_user_ids = [\"1\", \"2\"]", `both`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      providerConfig(srv.URL) + "resource \"hubspot_team\" \"test\" {\n" + tc.attrs + "\n}\n",
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}
