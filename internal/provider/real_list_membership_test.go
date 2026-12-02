// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for hubspot_list_membership (and the
// hubspot_list it is attached to). Same env contract and safety guard as
// real_api_test.go. The test adds existing contacts to a fresh MANUAL list —
// it never creates or modifies CRM records — so the token needs
// crm.lists.read, crm.lists.write and crm.objects.contacts.read, and the
// portal needs at least two contacts.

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
	resource.AddTestSweepers("hubspot_list", &resource.Sweeper{
		Name: "hubspot_list",
		F:    sweepRealLists,
	})
}

// realAPIContactIDs returns the IDs of up to n existing contacts.
func realAPIContactIDs(token string, n int) ([]string, error) {
	var page struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	path := fmt.Sprintf("/crm/v3/objects/contacts?limit=%d", n)
	status, errBody, err := realAPIJSON(token, http.MethodGet, path, nil, &page)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned status %d: %s", path, status, errBody)
	}
	ids := make([]string, 0, len(page.Results))
	for _, r := range page.Results {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func realListMembershipConfig(listName string, ids ...string) string {
	return realProviderConfig() + fmt.Sprintf(`
resource "hubspot_list" "test" {
  name            = %q
  object_type_id  = "0-1"
  processing_type = "MANUAL"
}

resource "hubspot_list_membership" "test" {
  list_id    = hubspot_list.test.list_id
  record_ids = %s
}
`, listName, hclIDs(ids...))
}

// TestAccReal_listMembershipLifecycle: create a MANUAL contact list with two
// members → perpetual-diff guard → shrink → empty → refill → import, with
// CheckDestroy confirming the list was deleted.
func TestAccReal_listMembershipLifecycle(t *testing.T) {
	requireRealPortal(t)
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	ids, err := realAPIContactIDs(token, 2)
	if err != nil {
		t.Fatalf("looking up contacts to add to the test list: %v", err)
	}
	if len(ids) < 2 {
		t.Fatalf("the test portal needs at least 2 contacts for the list membership test, found %d", len(ids))
	}
	a, b := ids[0], ids[1]
	name := randomRealName("list_")
	addr := "hubspot_list_membership.test"
	members := func(ids ...string) knownvalue.Check {
		checks := make([]knownvalue.Check, len(ids))
		for i, id := range ids {
			checks[i] = knownvalue.StringExact(id)
		}
		return knownvalue.SetExact(checks)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRealListsDestroyed,
		Steps: []resource.TestStep{
			{
				Config: realListMembershipConfig(name, a, b),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("record_ids"), members(a, b)),
				},
			},
			{
				Config: realListMembershipConfig(name, a, b),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realListMembershipConfig(name, b),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("record_ids"), members(b)),
				},
			},
			{
				Config: realListMembershipConfig(name),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("record_ids"), knownvalue.SetSizeExact(0)),
				},
			},
			{
				Config: realListMembershipConfig(name, a, b),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return s.RootModule().Resources[addr].Primary.Attributes["list_id"], nil
				},
			},
		},
	})
}

// checkRealListsDestroyed confirms every hubspot_list in state is deleted:
// a 404, or (while it is restorable, for 90 days) a 200 with deletedAt set.
func checkRealListsDestroyed(s *terraform.State) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	if token == "" {
		return fmt.Errorf("HUBSPOT_ACCESS_TOKEN disappeared mid-test; cannot verify destroy")
	}
	for addr, rs := range s.RootModule().Resources {
		if rs.Type != "hubspot_list" {
			continue
		}
		var out struct {
			List struct {
				DeletedAt string `json:"deletedAt"`
			} `json:"list"`
		}
		status, errBody, err := realAPIJSON(token, http.MethodGet, "/crm/v3/lists/"+url.PathEscape(rs.Primary.ID), nil, &out)
		if err != nil {
			return fmt.Errorf("%s: checking destroy: %w", addr, err)
		}
		switch {
		case status == http.StatusNotFound:
		case status == http.StatusOK && out.List.DeletedAt != "":
		case status == http.StatusOK:
			return fmt.Errorf("%s: list %s still exists after destroy (no deletedAt)", addr, rs.Primary.ID)
		default:
			return fmt.Errorf("%s: checking destroy of list %s: status %d: %s", addr, rs.Primary.ID, status, errBody)
		}
	}
	return nil
}

// sweepRealLists deletes leaked tf_acc_test_* lists (deleting a list also
// drops its memberships; HubSpot keeps it restorable for 90 days).
func sweepRealLists(_ string) error {
	token, ok, err := sweeperEnv("hubspot_list")
	if err != nil || !ok {
		return err
	}
	type found struct{ id, name string }
	var leaked []found
	for offset := 0; ; {
		var page struct {
			Lists []struct {
				ListID string `json:"listId"`
				Name   string `json:"name"`
			} `json:"lists"`
			HasMore bool `json:"hasMore"`
			Offset  int  `json:"offset"`
		}
		body := map[string]any{"query": realTestPrefix, "offset": offset, "count": 100, "additionalProperties": []string{}}
		status, errBody, err := realAPIJSON(token, http.MethodPost, "/crm/v3/lists/search", body, &page)
		if err != nil {
			return fmt.Errorf("searching lists: %w", err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("POST /crm/v3/lists/search returned status %d: %s", status, errBody)
		}
		for _, l := range page.Lists {
			if strings.HasPrefix(l.Name, realTestPrefix) {
				leaked = append(leaked, found{l.ListID, l.Name})
			}
		}
		if !page.HasMore || page.Offset <= offset {
			break
		}
		offset = page.Offset
	}
	for _, l := range leaked {
		log.Printf("[INFO] sweeper hubspot_list: deleting leaked list %q (id %s)", l.name, l.id)
		p := "/crm/v3/lists/" + url.PathEscape(l.id)
		status, errBody, err := realAPIJSON(token, http.MethodDelete, p, nil, nil)
		if err != nil {
			return fmt.Errorf("deleting list %s: %w", l.id, err)
		}
		if status >= 300 && status != http.StatusNotFound {
			return fmt.Errorf("DELETE %s returned status %d: %s", p, status, errBody)
		}
	}
	return nil
}
