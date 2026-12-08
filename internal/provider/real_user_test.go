// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for hubspot_user and the hubspot_team /
// hubspot_role data sources. Same env contract and safety guard as
// real_api_test.go. The token needs settings.users.read,
// settings.users.write and settings.users.teams.read.
//
// What TestAccReal_userLifecycle does to the portal: it provisions ONE user
// with the address tf_acc_test_<random>@example.com (example.com is reserved
// by RFC 2606 and accepts no mail), send_welcome_email = false and no role,
// so no paid seat is assigned. It tries to rename the user, which HubSpot
// refuses for a user who has not accepted the invitation (the provider must
// report that clearly). It creates two teams named tf_acc_test_… (with
// hubspot_team), adds both as the user's secondary teams and then removes
// one — HubSpot's user PUT cannot remove a team (verified 2026-12-08), so
// this exercises the provider's Teams API removal, for a pending user.
// Destroy removes the user and the teams, and CheckDestroy verifies on the
// real API that none of them is served any more (users: GET answers 404,
// verified 2026-12-07). The sweepers remove leaked tf_acc_test_ users (never
// Super Admins) and teams.

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// realTestUserDomain is the mail domain of test users: reserved, undeliverable.
const realTestUserDomain = "example.com"

func init() {
	resource.AddTestSweepers("hubspot_user", &resource.Sweeper{
		Name: "hubspot_user",
		F:    sweepRealUsers,
	})
}

type realDirectoryItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// realAPIDirectory lists /settings/v3/users/{teams|roles}.
func realAPIDirectory(token, kind string) ([]realDirectoryItem, error) {
	var page struct {
		Results []realDirectoryItem `json:"results"`
	}
	p := "/settings/v3/users/" + kind
	status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
	}
	return page.Results, nil
}

// uniqueByName returns an item whose name no other item shares, if any.
func uniqueByName(items []realDirectoryItem) (realDirectoryItem, bool) {
	count := map[string]int{}
	for _, it := range items {
		count[it.Name]++
	}
	for _, it := range items {
		if count[it.Name] == 1 {
			return it, true
		}
	}
	return realDirectoryItem{}, false
}

// realDirectorySteps builds data source steps for teams or roles: a lookup by
// ID and by unique name when the portal has some, and always the not-found
// path, so the endpoint and its scope are exercised either way.
func realDirectorySteps(t *testing.T, kind, dsType string) []resource.TestStep {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	items, err := realAPIDirectory(token, kind)
	if err != nil {
		t.Fatalf("listing %s (check the token's scopes): %v", kind, err)
	}
	missing := randomRealName("missing_")
	steps := []resource.TestStep{{
		Config:      realProviderConfig() + fmt.Sprintf("data %q \"x\" {\n  name = %q\n}\n", dsType, missing),
		ExpectError: regexp.MustCompile(`No\s+HubSpot\s+` + strings.TrimSuffix(kind, "s") + `\s+found`),
	}}
	if len(items) == 0 {
		t.Logf("portal has no %s; only the not-found lookup is exercised", kind)
		return steps
	}
	addr := "data." + dsType + ".by_id"
	steps = append(steps, resource.TestStep{
		Config: realProviderConfig() + fmt.Sprintf("data %q \"by_id\" {\n  id = %q\n}\n", dsType, items[0].ID),
		ConfigStateChecks: []statecheck.StateCheck{
			statecheck.ExpectKnownValue(addr, tfjsonpath.New("name"), knownvalue.StringExact(items[0].Name)),
		},
	})
	if it, ok := uniqueByName(items); ok {
		addr := "data." + dsType + ".by_name"
		steps = append(steps, resource.TestStep{
			Config: realProviderConfig() + fmt.Sprintf("data %q \"by_name\" {\n  name = %q\n}\n", dsType, it.Name),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact(it.ID)),
			},
		})
	}
	return steps
}

func TestAccReal_teamDataSource(t *testing.T) {
	requireRealPortal(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    realDirectorySteps(t, "teams", "hubspot_team"),
	})
}

func TestAccReal_roleDataSource(t *testing.T) {
	requireRealPortal(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    realDirectorySteps(t, "roles", "hubspot_role"),
	})
}

// realUserTeams names the two tf_acc_test_ teams the user test creates for
// its secondary-team steps (set once per test run).
var realUserTeams [2]string

func realUserConfig(email, first, teams string) string {
	cfg := realProviderConfig() + fmt.Sprintf(`
resource "hubspot_team" "a" {
  name = %q
}

resource "hubspot_team" "b" {
  name = %q
}
`, realUserTeams[0], realUserTeams[1]) + fmt.Sprintf(`
resource "hubspot_user" "test" {
  email              = %q
  first_name         = %q
  last_name          = "Acceptance"
  send_welcome_email = false
`, email, first)
	if teams != "" {
		cfg += "  secondary_team_ids = " + teams + "\n"
	}
	return cfg + "}\n"
}

// TestAccReal_userLifecycle: provision → perpetual-diff guard → rename
// refused (the invitation is never accepted) →
// add two secondary teams (its own tf_acc_test_ teams), then drop one —
// HubSpot's PUT cannot remove a team, so this exercises the Teams API
// removal → import by ID and
// by email → destroy, confirmed against the real API.
func TestAccReal_userLifecycle(t *testing.T) {
	requireRealPortal(t)
	realUserTeams = [2]string{randomRealName("user_team_"), randomRealName("user_team_")}
	email := randomRealName("user_") + "@" + realTestUserDomain
	addr := "hubspot_user.test"

	steps := []resource.TestStep{
		{
			Config: realUserConfig(email, "Terraform", ""),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownValue(addr, tfjsonpath.New("email"), knownvalue.StringExact(email)),
				statecheck.ExpectKnownValue(addr, tfjsonpath.New("super_admin"), knownvalue.Bool(false)),
			},
		},
		{
			Config: realUserConfig(email, "Terraform", ""),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
		},
		{
			// The test user can never accept the invitation (example.com),
			// and HubSpot refuses to rename a user who has not: the provider
			// must say so instead of passing on HubSpot's raw 400.
			Config:      realUserConfig(email, "OpenTofu", ""),
			ExpectError: regexp.MustCompile(`(?s)accepted\s+their\s+invitation`),
		},
	}
	both := realUserConfig(email, "Terraform", "[hubspot_team.a.id, hubspot_team.b.id]")
	one := realUserConfig(email, "Terraform", "[hubspot_team.a.id]")
	steps = append(steps,
		resource.TestStep{
			Config: both,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			Check: checkRealUserSecondaryTeams(addr, "hubspot_team.a", "hubspot_team.b"),
		},
		resource.TestStep{
			// The behaviour under test: the user leaves team b. HubSpot's
			// user PUT cannot do that; the provider uses the Teams API.
			Config: one,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			Check: checkRealUserSecondaryTeams(addr, "hubspot_team.a"),
		},
	)
	last := one
	steps = append(steps,
		resource.TestStep{
			Config:                  last,
			ResourceName:            addr,
			ImportState:             true,
			ImportStateVerify:       true,
			ImportStateVerifyIgnore: []string{"send_welcome_email"},
		},
		resource.TestStep{
			Config:                  last,
			ResourceName:            addr,
			ImportState:             true,
			ImportStateId:           email,
			ImportStateVerify:       true,
			ImportStateVerifyIgnore: []string{"send_welcome_email"},
		},
	)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             resource.ComposeTestCheckFunc(checkRealUsersDestroyed, checkRealTeamsDestroyed),
		Steps:                    steps,
	})
}

// checkRealUserSecondaryTeams compares the user's secondary teams on the real
// API with the IDs of the given hubspot_team resources.
func checkRealUserSecondaryTeams(userAddr string, teamAddrs ...string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		var want []string
		for _, a := range teamAddrs {
			want = append(want, s.RootModule().Resources[a].Primary.ID)
		}
		sort.Strings(want)
		var u struct {
			SecondaryTeamIDs []string `json:"secondaryTeamIds"`
		}
		p := "/settings/v3/users/" + url.PathEscape(s.RootModule().Resources[userAddr].Primary.ID)
		status, errBody, err := realAPIJSON(os.Getenv("HUBSPOT_ACCESS_TOKEN"), http.MethodGet, p, nil, &u)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
		}
		got := append([]string{}, u.SecondaryTeamIDs...)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			return fmt.Errorf("user secondary teams on the real API = %v, want %v", got, want)
		}
		return nil
	}
}

// checkRealUsersDestroyed confirms every hubspot_user in state is no longer
// served by ID or by email.
func checkRealUsersDestroyed(s *terraform.State) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	if token == "" {
		return fmt.Errorf("HUBSPOT_ACCESS_TOKEN disappeared mid-test; cannot verify destroy")
	}
	for addr, rs := range s.RootModule().Resources {
		if rs.Type != "hubspot_user" {
			continue
		}
		paths := []string{
			"/settings/v3/users/" + url.PathEscape(rs.Primary.ID),
			"/settings/v3/users/" + url.PathEscape(rs.Primary.Attributes["email"]) + "?idProperty=EMAIL",
		}
		for _, p := range paths {
			status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, nil)
			if err != nil {
				return fmt.Errorf("%s: checking destroy: %w", addr, err)
			}
			if status != http.StatusNotFound {
				return fmt.Errorf("%s: GET %s after destroy returned status %d (want 404): %s", addr, p, status, errBody)
			}
		}
	}
	return nil
}

// sweepRealUsers removes leaked tf_acc_test_ users. Super Admins are never
// touched.
func sweepRealUsers(_ string) error {
	token, ok, err := sweeperEnv("hubspot_user")
	if err != nil || !ok {
		return err
	}
	type user struct {
		ID         string `json:"id"`
		Email      string `json:"email"`
		SuperAdmin bool   `json:"superAdmin"`
	}
	var leaked []user
	for after := ""; ; {
		var page struct {
			Results []user `json:"results"`
			Paging  *struct {
				Next *struct {
					After string `json:"after"`
				} `json:"next"`
			} `json:"paging"`
		}
		p := "/settings/v3/users?limit=100"
		if after != "" {
			p += "&after=" + url.QueryEscape(after)
		}
		status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
		if err != nil {
			return fmt.Errorf("listing users: %w", err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
		}
		for _, u := range page.Results {
			if strings.HasPrefix(strings.ToLower(u.Email), realTestPrefix) && !u.SuperAdmin {
				leaked = append(leaked, u)
			}
		}
		if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" || page.Paging.Next.After == after {
			break
		}
		after = page.Paging.Next.After
	}
	for _, u := range leaked {
		log.Printf("[INFO] sweeper hubspot_user: removing leaked user %s (id %s)", u.Email, u.ID)
		p := "/settings/v3/users/" + url.PathEscape(u.ID)
		status, errBody, err := realAPIJSON(token, http.MethodDelete, p, nil, nil)
		if err != nil {
			return fmt.Errorf("removing user %s: %w", u.ID, err)
		}
		if status >= 300 && status != http.StatusNotFound {
			return fmt.Errorf("DELETE %s returned status %d: %s", p, status, errBody)
		}
	}
	return nil
}
