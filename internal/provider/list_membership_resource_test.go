// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// hclIDs renders record IDs as an HCL list of strings.
func hclIDs(ids ...string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = strconv.Quote(id)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// managedListMembershipConfig renders a MANUAL company list plus its
// membership.
func managedListMembershipConfig(baseURL string, ids ...string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_list" "test" {
  name            = "Fixture companies"
  object_type_id  = "0-2"
  processing_type = "MANUAL"
}

resource "hubspot_list_membership" "test" {
  list_id    = hubspot_list.test.list_id
  record_ids = %s
}
`, hclIDs(ids...))
}

// seededListMembershipConfig renders a membership for an existing list ID.
func seededListMembershipConfig(baseURL, listID string, ids ...string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_list_membership" "test" {
  list_id    = %q
  record_ids = %s
}
`, listID, hclIDs(ids...))
}

func expectMembers(f *fakeHubSpot, listID string, want ...string) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		if want == nil {
			want = []string{}
		}
		if got := f.listMembersOf(listID); !reflect.DeepEqual(got, want) {
			return fmt.Errorf("list %s members = %v, want %v", listID, got, want)
		}
		return nil
	}
}

// expectLastChange asserts the most recent membership write.
func expectLastChange(f *fakeHubSpot, op string, add, remove []string) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		reqs := f.membershipRequests()
		if len(reqs) == 0 {
			return fmt.Errorf("no membership writes recorded")
		}
		last := reqs[len(reqs)-1]
		norm := func(s []string) []string {
			if len(s) == 0 {
				return nil
			}
			return s
		}
		if last.Op != op || !reflect.DeepEqual(norm(last.Add), norm(add)) || !reflect.DeepEqual(norm(last.Remove), norm(remove)) {
			return fmt.Errorf("last membership write = %+v, want op=%s add=%v remove=%v", last, op, add, remove)
		}
		return nil
	}
}

var membershipIDs = func(ids ...string) knownvalue.Check {
	checks := make([]knownvalue.Check, len(ids))
	for i, id := range ids {
		checks[i] = knownvalue.StringExact(id)
	}
	return knownvalue.SetExact(checks)
}

// TestAccListMembership_lifecycle: create (one add-and-remove), empty re-plan,
// authoritative in-place diff, out-of-band additions are drift and removed,
// emptying the list, import, and destroy removing exactly the managed IDs.
func TestAccListMembership_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-2", "101", "102", "103", "104", "105")
	const listID = "1" // first list the fake creates
	addr := "hubspot_list_membership.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			// The membership is destroyed before its list: a remove of the
			// managed IDs (never a delete-all).
			for _, r := range f.membershipRequests() {
				if r.Op == "delete-all" {
					return fmt.Errorf("destroy must not delete all memberships: %+v", r)
				}
			}
			reqs := f.membershipRequests()
			last := reqs[len(reqs)-1]
			if last.Op != "remove" || !reflect.DeepEqual(last.Remove, []string{"102", "103", "104"}) {
				return fmt.Errorf("destroy write = %+v, want remove [102 103 104]", last)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: managedListMembershipConfig(srv.URL, "101", "102"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("id"), knownvalue.StringExact(listID)),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("list_id"), knownvalue.StringExact(listID)),
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("record_ids"), membershipIDs("101", "102")),
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMembers(f, listID, "101", "102"),
					expectLastChange(f, "add-and-remove", []string{"101", "102"}, nil),
				),
			},
			{
				Config: managedListMembershipConfig(srv.URL, "102", "101"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Authoritative diff against the server: add 103/104, remove 101.
				Config: managedListMembershipConfig(srv.URL, "102", "103", "104"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMembers(f, listID, "102", "103", "104"),
					expectLastChange(f, "add-and-remove", []string{"103", "104"}, []string{"101"}),
				),
			},
			{
				// A record added in the UI is drift: the apply removes it.
				PreConfig: func() { f.addListMembersOOB(listID, "105") },
				Config:    managedListMembershipConfig(srv.URL, "102", "103", "104"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMembers(f, listID, "102", "103", "104"),
					expectLastChange(f, "add-and-remove", nil, []string{"105"}),
				),
			},
			{
				Config: managedListMembershipConfig(srv.URL),
				Check:  expectMembers(f, listID),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("record_ids"), knownvalue.SetSizeExact(0)),
				},
			},
			{
				Config: managedListMembershipConfig(srv.URL, "102", "103", "104"),
				Check:  expectMembers(f, listID, "102", "103", "104"),
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     listID,
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccListMembership_dynamicListRejectedAtPlan: a known DYNAMIC list is a
// plan-time error and nothing is written.
func TestAccListMembership_dynamicListRejectedAtPlan(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-1", "1")
	listID := f.seedList("Engaged", "0-1", "DYNAMIC")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      seededListMembershipConfig(srv.URL, listID, "1"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)DYNAMIC.*MANUAL\s+or\s+SNAPSHOT`),
		}},
	})
	if n := len(f.membershipRequests()); n != 0 {
		t.Fatalf("expected no membership writes, got %d", n)
	}
}

// TestAccListMembership_dynamicListUnknownAtPlan: when the list is created in
// the same apply its ID is unknown at plan time, so HubSpot's apply-time 400
// is translated into the same actionable error.
func TestAccListMembership_dynamicListUnknownAtPlan(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-1", "1")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(srv.URL) + `
resource "hubspot_list" "test" {
  name            = "Dynamic"
  object_type_id  = "0-1"
  processing_type = "DYNAMIC"
  filter_branch = jsonencode({
    filterBranchType = "OR"
    filterBranches   = []
  })
}

resource "hubspot_list_membership" "test" {
  list_id    = hubspot_list.test.list_id
  record_ids = ["1"]
}
`,
			ExpectError: regexp.MustCompile(`(?s)MANUAL\s+or\s+SNAPSHOT`),
		}},
	})
}

// TestAccListMembership_missingRecords: IDs that do not exist are an error
// naming them; the existing records are still applied and the state is
// persisted, so fixing the config converges.
func TestAccListMembership_missingRecords(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-2", "101", "102")
	listID := f.seedList("Fixtures", "0-2", "MANUAL")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      seededListMembershipConfig(srv.URL, listID, "101", "999"),
				ExpectError: regexp.MustCompile(`(?s)do\s+not\s+exist.*999`),
			},
			{
				Config: seededListMembershipConfig(srv.URL, listID, "101", "102"),
				Check:  expectMembers(f, listID, "101", "102"),
			},
		},
	})
}

// TestAccListMembership_listDeleted: a list deleted out of band drops the
// membership from state, and re-creating it against the missing list is a
// plan-time "not found" error.
func TestAccListMembership_listDeleted(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-2", "101")
	listID := f.seedList("Fixtures", "0-2", "MANUAL")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: seededListMembershipConfig(srv.URL, listID, "101")},
			{
				PreConfig:   func() { f.deleteListOOB(listID) },
				Config:      seededListMembershipConfig(srv.URL, listID, "101"),
				ExpectError: regexp.MustCompile(`(?s)list\s+` + listID + `\s+not\s+found`),
			},
		},
	})
}

// TestAccListMembership_importPaginates: importing a list larger than one
// 250-record page reads every page.
func TestAccListMembership_importPaginates(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	ids := make([]string, 0, 300)
	for i := 1; i <= 300; i++ {
		ids = append(ids, strconv.Itoa(1000+i))
	}
	f.seedRecords("0-1", ids...)
	listID := f.seedList("Big", "0-1", "MANUAL")
	f.addListMembersOOB(listID, ids...)
	cfg := seededListMembershipConfig(srv.URL, listID, ids...)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ResourceName:       "hubspot_list_membership.test",
				ImportState:        true,
				ImportStateId:      listID,
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if n := states[0].Attributes["record_ids.#"]; n != "300" {
						return fmt.Errorf("imported record_ids.# = %s, want 300", n)
					}
					return nil
				},
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// TestAccListMembership_validation: record IDs must be numeric.
func TestAccListMembership_validation(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	listID := f.seedList("Fixtures", "0-2", "MANUAL")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      seededListMembershipConfig(srv.URL, listID, "acme"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)numeric`),
		}},
	})
	if n := len(f.membershipRequests()); n != 0 {
		t.Fatalf("expected no membership writes, got %d", n)
	}
}

// TestAccListMembership_listIDRequiresReplace: moving the membership to
// another list plans a replacement — the old list's managed members are
// removed and the new list is filled.
func TestAccListMembership_listIDRequiresReplace(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-2", "101", "102")
	first := f.seedList("First", "0-2", "MANUAL")
	second := f.seedList("Second", "0-2", "SNAPSHOT")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: seededListMembershipConfig(srv.URL, first, "101", "102"),
				Check:  expectMembers(f, first, "101", "102"),
			},
			{
				Config: seededListMembershipConfig(srv.URL, second, "101", "102"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("hubspot_list_membership.test", plancheck.ResourceActionReplace),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectMembers(f, first),
					expectMembers(f, second, "101", "102"),
				),
			},
		},
	})
}

// TestAccListMembership_listDeletedInUI: a list deleted in the UI stays
// readable with deletedAt set and its memberships are still served, so the
// membership must notice the deletion via the list itself: refresh drops it
// and re-creating it is a plan-time error.
func TestAccListMembership_listDeletedInUI(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.seedRecords("0-2", "101")
	listID := f.seedList("Fixtures", "0-2", "MANUAL")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: seededListMembershipConfig(srv.URL, listID, "101")},
			{
				PreConfig:   func() { f.archiveListOOB(listID) },
				Config:      seededListMembershipConfig(srv.URL, listID, "101"),
				ExpectError: regexp.MustCompile(`(?s)list\s+` + listID + `\s+not\s+found.*deleted`),
			},
		},
	})
}
