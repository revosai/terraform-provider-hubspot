// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const userAddr = "hubspot_user.test"

// seedUserDirectory installs the roles and teams the user tests reference.
func seedUserDirectory(f *fakeHubSpot) {
	f.seedRole("100", "Sales Rep", false)
	f.seedRole("101", "Sales Manager", true)
	f.seedTeam("10", "EMEA Sales")
	f.seedTeam("11", "Partner Desk")
	f.seedTeam("12", "Inbound")
}

// userConfig renders a hubspot_user from raw HCL attribute lines.
func userConfig(baseURL, attrs string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_user" "test" {
%s
}
`, attrs)
}

// expectFakeUser asserts the fake's view of the user in state.
func expectFakeUser(f *fakeHubSpot, check func(u *fakeUser) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[userAddr]
		if !ok {
			return fmt.Errorf("%s not in state", userAddr)
		}
		u := f.user(rs.Primary.ID)
		if u == nil {
			return fmt.Errorf("user %s does not exist in the fake", rs.Primary.ID)
		}
		return check(u)
	}
}

func sortedCopy(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

func strSet(ids ...string) knownvalue.Check {
	checks := make([]knownvalue.Check, len(ids))
	for i, id := range ids {
		checks[i] = knownvalue.StringExact(id)
	}
	return knownvalue.SetExact(checks)
}

// checkUsersDestroyed confirms every hubspot_user in state is gone.
func checkUsersDestroyed(f *fakeHubSpot) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for _, rs := range s.RootModule().Resources {
			if rs.Type == "hubspot_user" && f.user(rs.Primary.ID) != nil {
				return fmt.Errorf("user %s still exists after destroy", rs.Primary.ID)
			}
		}
		return nil
	}
}

// TestAccUser_lifecycle: create with names, role and teams → empty re-plan →
// in-place role and team changes (including removing a secondary team) →
// import by ID and by email → destroy removes the user.
func TestAccUser_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)

	create := `
  email              = "jane.doe@example.com"
  first_name         = "Jane"
  last_name          = "Doe"
  role_id            = "100"
  primary_team_id    = "10"
  secondary_team_ids = ["11", "12"]
  send_welcome_email = true`
	update := `
  email              = "jane.doe@example.com"
  first_name         = "Janet"
  last_name          = "Doe"
  role_id            = "101"
  primary_team_id    = "12"
  secondary_team_ids = ["11"]
  send_welcome_email = true`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: userConfig(srv.URL, create),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("id"), knownvalue.StringRegexp(regexp.MustCompile(`^[0-9]+$`))),
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("super_admin"), knownvalue.Bool(false)),
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("role_ids"), knownvalue.ListExact([]knownvalue.Check{knownvalue.StringExact("100")})),
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("send_welcome_email"), knownvalue.Bool(true)),
				},
				Check: resource.ComposeTestCheckFunc(
					expectFakeUser(f, func(u *fakeUser) error {
						if u.Email != "jane.doe@example.com" || u.FirstName != "Jane" || u.LastName != "Doe" ||
							u.RoleID != "100" || u.PrimaryTeamID != "10" ||
							!reflect.DeepEqual(sortedCopy(u.SecondaryTeamIDs), []string{"11", "12"}) {
							return fmt.Errorf("fake user after create = %+v", u)
						}
						return nil
					}),
					func(_ *terraform.State) error {
						reqs := f.userRequests()
						if len(reqs) == 0 || reqs[0].Method != http.MethodPost || reqs[0].Body["sendWelcomeEmail"] != true {
							return fmt.Errorf("create must send sendWelcomeEmail=true, got %+v", reqs)
						}
						return nil
					},
				),
			},
			{
				Config: userConfig(srv.URL, create),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// HubSpot only renames users who accepted their invitation.
				PreConfig: func() { f.activateUser(f.userByEmail("jane.doe@example.com").ID) },
				Config:    userConfig(srv.URL, update),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("secondary_team_ids"), strSet("11")),
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("role_ids"), knownvalue.ListExact([]knownvalue.Check{knownvalue.StringExact("101")})),
				},
				Check: expectFakeUser(f, func(u *fakeUser) error {
					if u.FirstName != "Janet" || u.RoleID != "101" || u.PrimaryTeamID != "12" ||
						!reflect.DeepEqual(u.SecondaryTeamIDs, []string{"11"}) {
						return fmt.Errorf("fake user after update = %+v", u)
					}
					return nil
				}),
			},
			{
				// Emptying the secondary teams is an in-place update too.
				Config: userConfig(srv.URL, `
  email              = "jane.doe@example.com"
  first_name         = "Janet"
  last_name          = "Doe"
  role_id            = "101"
  primary_team_id    = "12"
  secondary_team_ids = []
  send_welcome_email = true`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionUpdate)},
				},
				Check: expectFakeUser(f, func(u *fakeUser) error {
					if len(u.SecondaryTeamIDs) != 0 {
						return fmt.Errorf("secondary teams = %v, want none", u.SecondaryTeamIDs)
					}
					return nil
				}),
			},
			{
				Config: userConfig(srv.URL, update),
			},
			{
				// Import by ID. send_welcome_email is create-time only and
				// not readable, so import leaves it at its default.
				ResourceName:            userAddr,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"send_welcome_email"},
			},
			{
				ResourceName:            userAddr,
				ImportState:             true,
				ImportStateId:           "jane.doe@example.com",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"send_welcome_email"},
			},
		},
	})
}

// TestAccUser_sendWelcomeEmailIsCreateOnly: editing send_welcome_email after
// creation plans nothing and sends nothing.
func TestAccUser_sendWelcomeEmailIsCreateOnly(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: userConfig(srv.URL, `  email = "quiet@example.com"`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("send_welcome_email"), knownvalue.Bool(false)),
				},
				Check: func(_ *terraform.State) error {
					reqs := f.userRequests()
					if len(reqs) != 1 || reqs[0].Body["sendWelcomeEmail"] != false {
						return fmt.Errorf("create must send sendWelcomeEmail=false by default, got %+v", reqs)
					}
					return nil
				},
			},
			{
				Config: userConfig(srv.URL, `
  email              = "quiet@example.com"
  send_welcome_email = true`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// TestAccUser_unmanagedAttributes: attributes left out of the configuration
// adopt HubSpot's values, out-of-band edits to them are not drift, and a
// write of a managed attribute never clears them.
func TestAccUser_unmanagedAttributes(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: userConfig(srv.URL, `
  email   = "contractor@example.com"
  role_id = "100"`),
			},
			{
				// SCIM / the UI assigns teams and names: not drift.
				PreConfig: func() {
					u := f.userByEmail("contractor@example.com")
					f.editUserOOB(u.ID, func(u *fakeUser) {
						u.FirstName = "Con"
						u.PrimaryTeamID = "10"
						u.SecondaryTeamIDs = []string{"11"}
					})
				},
				Config: userConfig(srv.URL, `
  email   = "contractor@example.com"
  role_id = "100"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("primary_team_id"), knownvalue.StringExact("10")),
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("first_name"), knownvalue.StringExact("Con")),
				},
			},
			{
				// Changing the role keeps the unmanaged teams and name.
				Config: userConfig(srv.URL, `
  email   = "contractor@example.com"
  role_id = "101"`),
				Check: expectFakeUser(f, func(u *fakeUser) error {
					if u.RoleID != "101" || u.FirstName != "Con" || u.PrimaryTeamID != "10" ||
						!reflect.DeepEqual(u.SecondaryTeamIDs, []string{"11"}) {
						return fmt.Errorf("unmanaged attributes were clobbered: %+v", u)
					}
					return nil
				}),
			},
			{
				// Dropping role_id from the configuration stops managing it;
				// it is not cleared in HubSpot.
				Config: userConfig(srv.URL, `  email = "contractor@example.com"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectFakeUser(f, func(u *fakeUser) error {
					if u.RoleID != "101" {
						return fmt.Errorf("role was cleared: %+v", u)
					}
					return nil
				}),
			},
		},
	})
}

// TestAccUser_managedDrift: an out-of-band change to a managed attribute is
// drift and is reverted in place.
func TestAccUser_managedDrift(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)
	cfg := userConfig(srv.URL, `
  email              = "drift@example.com"
  role_id            = "100"
  secondary_team_ids = ["11"]`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					u := f.userByEmail("drift@example.com")
					f.editUserOOB(u.ID, func(u *fakeUser) {
						u.RoleID = "101"
						u.SecondaryTeamIDs = []string{"11", "12"}
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionUpdate)},
				},
				Check: expectFakeUser(f, func(u *fakeUser) error {
					if u.RoleID != "100" || !reflect.DeepEqual(u.SecondaryTeamIDs, []string{"11"}) {
						return fmt.Errorf("drift not reverted: %+v", u)
					}
					return nil
				}),
			},
		},
	})
}

// TestAccUser_pendingUserRoleChange: a user who has not accepted the
// invitation yet can still get a new role or teams. HubSpot rejects any name
// in the PUT for such a user, so unchanged names must not be sent (real
// portal, 2026-12-07: 400 USER_NOT_ON_ANY_HUBS).
func TestAccUser_pendingUserRoleChange(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)
	cfg := func(role string) string {
		return userConfig(srv.URL, fmt.Sprintf(`
  email      = "invited@example.com"
  first_name = "Invited"
  last_name  = "User"
  role_id    = %q`, role))
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: cfg("100")},
			{
				Config: cfg("101"),
				Check: resource.ComposeTestCheckFunc(
					expectFakeUser(f, func(u *fakeUser) error {
						if u.RoleID != "101" || u.FirstName != "Invited" {
							return fmt.Errorf("fake user after role change = %+v", u)
						}
						return nil
					}),
					func(_ *terraform.State) error {
						reqs := f.userRequests()
						last := reqs[len(reqs)-1]
						if _, ok := last.Body["firstName"]; ok {
							return fmt.Errorf("unchanged firstName was sent in the PUT: %v", last.Body)
						}
						return nil
					},
				),
			},
		},
	})
}

// TestAccUser_pendingUserRename: renaming a user who has not accepted the
// invitation fails with an actionable error, not HubSpot's raw 400.
func TestAccUser_pendingUserRename(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: userConfig(srv.URL, "  email = \"pending@example.com\"\n  first_name = \"Old\"")},
			{
				Config:      userConfig(srv.URL, "  email = \"pending@example.com\"\n  first_name = \"New\""),
				ExpectError: regexp.MustCompile(`(?s)accepted\s+their\s+invitation`),
			},
		},
	})
}

// TestAccUser_secondaryTeamRemovalUsesTeamsAPI: HubSpot's user PUT never
// removes a secondary team (real portal, 2026-12-08), so removals must go
// through the Teams API member DELETE with type=EXTRA.
func TestAccUser_secondaryTeamRemovalUsesTeamsAPI(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: userConfig(srv.URL, "  email = \"teams@example.com\"\n  secondary_team_ids = [\"11\", \"12\"]")},
			{
				Config: userConfig(srv.URL, "  email = \"teams@example.com\"\n  secondary_team_ids = [\"11\"]"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeTestCheckFunc(
					expectFakeUser(f, func(u *fakeUser) error {
						if !reflect.DeepEqual(u.SecondaryTeamIDs, []string{"11"}) {
							return fmt.Errorf("secondary teams = %v, want [11]", u.SecondaryTeamIDs)
						}
						return nil
					}),
					func(s *terraform.State) error {
						want := "/settings/teams/2026-09/12/members/" + s.RootModule().Resources[userAddr].Primary.ID + "?type=EXTRA"
						for _, r := range f.teamRequests() {
							if r.Method == http.MethodDelete && r.Path == want {
								return nil
							}
						}
						return fmt.Errorf("no Teams API removal %s among %+v", want, f.teamRequests())
					},
				),
			},
		},
	})
}

// TestAccUser_emailForcesReplacement: email is immutable in HubSpot.
func TestAccUser_emailForcesReplacement(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: userConfig(srv.URL, `  email = "old@example.com"`)},
			{
				Config: userConfig(srv.URL, `  email = "new@example.com"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionReplace)},
				},
				Check: func(_ *terraform.State) error {
					if f.userByEmail("old@example.com") != nil || f.userByEmail("new@example.com") == nil {
						return fmt.Errorf("replacement did not swap the users")
					}
					return nil
				},
			},
		},
	})
}

// TestAccUser_disappears: a user removed out of band is recreated.
func TestAccUser_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	cfg := userConfig(srv.URL, `  email = "gone@example.com"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					f.deleteUserOOB(s.RootModule().Resources[userAddr].Primary.ID)
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(userAddr, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

// TestAccUser_existingEmailIsNotAdopted: creating a user whose email already
// exists fails with import guidance (never auto-adopt).
func TestAccUser_existingEmailIsNotAdopted(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	id := f.seedUser(fakeUser{Email: "taken@example.com"})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      userConfig(srv.URL, `  email = "taken@example.com"`),
				ExpectError: regexp.MustCompile(`(?s)already\s+exists.*import.*` + id),
			},
		},
	})
}

// TestAccUser_superAdminDestroyRefused: a Super Admin adopted via import is
// never deleted through the API; destroy explains `state rm`.
func TestAccUser_superAdminDestroyRefused(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	id := f.seedUser(fakeUser{Email: "owner@example.com", SuperAdmin: true})
	cfg := userConfig(srv.URL, `  email = "owner@example.com"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ResourceName:       userAddr,
				ImportState:        true,
				ImportStateId:      id,
				ImportStatePersist: true,
			},
			{
				Config: cfg,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(userAddr, tfjsonpath.New("super_admin"), knownvalue.Bool(true)),
				},
			},
			{
				Config:      cfg,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?s)Super\s+Admin.*state\s+rm`),
				Check: func(_ *terraform.State) error {
					for _, r := range f.userRequests() {
						if r.Method == http.MethodDelete {
							return fmt.Errorf("a DELETE was sent for a Super Admin")
						}
					}
					return nil
				},
			},
			{
				// Remove it out of band so the final cleanup destroy is a no-op.
				PreConfig: func() { f.deleteUserOOB(id) },
				Config:    cfg,
				Destroy:   true,
			},
		},
	})
}

// TestAccUser_teamRemovalNotApplied: if HubSpot still does not drop a
// secondary team (here: the Teams API removal silently does nothing), the
// apply fails with an actionable error instead of an "inconsistent result"
// crash, and state records what HubSpot holds.
func TestAccUser_teamRemovalNotApplied(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{
				Config: userConfig(srv.URL, `
  email              = "sticky@example.com"
  secondary_team_ids = ["11", "12"]`),
			},
			{
				PreConfig: func() { f.setTeamMemberDeleteNoop(true) },
				Config: userConfig(srv.URL, `
  email              = "sticky@example.com"
  secondary_team_ids = ["11"]`),
				ExpectError: regexp.MustCompile(`(?s)did\s+not\s+apply.*secondary_team_ids`),
			},
			{
				// State holds HubSpot's view, so the same config still diffs.
				Config: userConfig(srv.URL, `
  email              = "sticky@example.com"
  secondary_team_ids = ["11"]`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				PreConfig: func() { f.setTeamMemberDeleteNoop(false) },
				Config: userConfig(srv.URL, `
  email              = "sticky@example.com"
  secondary_team_ids = ["11"]`),
			},
		},
	})
}

// TestAccUser_deleteConfirmingRead: destroy waits until HubSpot stops serving
// the removed user.
func TestAccUser_deleteConfirmingRead(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setUserDeleteLag(2)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkUsersDestroyed(f),
		Steps: []resource.TestStep{
			{Config: userConfig(srv.URL, `  email = "lag@example.com"`)},
		},
	})
}

// TestAccUser_validation: plan-time validation errors.
func TestAccUser_validation(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	cases := map[string]struct {
		attrs string
		want  string
	}{
		"bad email":              {`  email = "not-an-email"`, `email`},
		"non-numeric role":       {"  email = \"a@example.com\"\n  role_id = \"admin\"", `numeric`},
		"non-numeric team":       {"  email = \"a@example.com\"\n  primary_team_id = \"emea\"", `numeric`},
		"primary also secondary": {"  email = \"a@example.com\"\n  primary_team_id = \"10\"\n  secondary_team_ids = [\"10\", \"11\"]", `primary_team_id.*secondary_team_ids|secondary_team_ids.*primary_team_id`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      userConfig(srv.URL, tc.attrs),
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}
