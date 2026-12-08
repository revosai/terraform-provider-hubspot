// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for hubspot_crm_record. Same env contract
// and safety guard as real_api_test.go. The token needs
// crm.objects.companies.read/write and crm.objects.contacts.read/write.
//
// What the tests do to the portal: create one company named tf_acc_test_…
// (plain create, then archived on destroy) and upsert one contact with the
// address tf_acc_test_…@example.com (reserved, undeliverable), which is
// GDPR-deleted on destroy. CheckDestroy verifies on the real API that the
// records are no longer served, and that the archived company is still
// readable with ?archived=true (archive, not delete). The sweepers archive
// leaked tf_acc_test_ companies and contacts.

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
	resource.AddTestSweepers("hubspot_crm_record", &resource.Sweeper{
		Name: "hubspot_crm_record",
		F:    sweepRealRecords,
	})
}

func realCompanyRecordConfig(name, city string) string {
	return realProviderConfig() + fmt.Sprintf(`
resource "hubspot_crm_record" "test" {
  object_type = "companies"
  properties = {
    name   = %q
    domain = "%s.Example.com"
    city   = %q
  }
}
`, name, strings.ReplaceAll(name, "_", "-"), city)
}

// TestAccReal_crmRecordLifecycle: create (with a domain HubSpot lowercases)
// → perpetual-diff guard → update → clear → import → archive on destroy.
func TestAccReal_crmRecordLifecycle(t *testing.T) {
	requireRealPortal(t)
	name := randomRealName("company_")
	addr := "hubspot_crm_record.test"

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRealRecordsDestroyed(true),
		Steps: []resource.TestStep{
			{
				Config: realCompanyRecordConfig(name, "Berlin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realCompanyRecordConfig(name, "Hamburg"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realCompanyRecordConfig(name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("properties").AtMapKey("city"), knownvalue.StringExact("")),
				},
			},
			{
				Config:       realCompanyRecordConfig(name, ""),
				ResourceName: addr,
				ImportState:  true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return "companies/" + s.RootModule().Resources[addr].Primary.ID, nil
				},
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"properties"},
			},
		},
	})
}

func realContactRecordConfig(email, first string) string {
	return realProviderConfig() + fmt.Sprintf(`
resource "hubspot_crm_record" "test" {
  object_type            = "contacts"
  id_property            = "email"
  gdpr_delete_on_destroy = true
  properties = {
    lifecyclestage = "lead"
  }
  sensitive_properties = {
    email     = %q
    firstname = %q
  }
}
`, email, first)
}

// TestAccReal_crmRecordUpsertContact: upsert by email (with a capitalized
// address HubSpot lowercases) → perpetual-diff guard → update → import by
// unique property → GDPR delete on destroy.
func TestAccReal_crmRecordUpsertContact(t *testing.T) {
	requireRealPortal(t)
	local := randomRealName("contact_")
	email := strings.ToUpper(local[:1]) + local[1:] + "@Example.com"
	addr := "hubspot_crm_record.test"

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRealRecordsDestroyed(false),
		Steps: []resource.TestStep{
			{
				Config: realContactRecordConfig(email, "Fixture"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: realContactRecordConfig(email, "Fixture2"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config:                  realContactRecordConfig(email, "Fixture2"),
				ResourceName:            addr,
				ImportState:             true,
				ImportStateId:           "contacts/email/" + strings.ToLower(email),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"properties", "sensitive_properties", "gdpr_delete_on_destroy"},
			},
		},
	})
}

// checkRealRecordsDestroyed confirms every hubspot_crm_record in state is no
// longer served. With archived, it also requires the record to be readable
// with ?archived=true, i.e. archived rather than deleted.
func checkRealRecordsDestroyed(archived bool) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
		if token == "" {
			return fmt.Errorf("HUBSPOT_ACCESS_TOKEN disappeared mid-test; cannot verify destroy")
		}
		for addr, rs := range s.RootModule().Resources {
			if rs.Type != "hubspot_crm_record" {
				continue
			}
			p := "/crm/v3/objects/" + url.PathEscape(rs.Primary.Attributes["object_type"]) + "/" + url.PathEscape(rs.Primary.ID)
			status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, nil)
			if err != nil {
				return fmt.Errorf("%s: checking destroy: %w", addr, err)
			}
			if status != http.StatusNotFound {
				return fmt.Errorf("%s: GET %s after destroy returned status %d (want 404): %s", addr, p, status, errBody)
			}
			if !archived {
				continue
			}
			var out struct {
				Archived bool `json:"archived"`
			}
			status, errBody, err = realAPIJSON(token, http.MethodGet, p+"?archived=true", nil, &out)
			if err != nil {
				return fmt.Errorf("%s: checking archive: %w", addr, err)
			}
			if status != http.StatusOK || !out.Archived {
				return fmt.Errorf("%s: GET %s?archived=true returned status %d archived=%v (want 200, archived): %s",
					addr, p, status, out.Archived, errBody)
			}
		}
		return nil
	}
}

// sweepRealRecords archives leaked tf_acc_test_ companies (by name) and
// contacts (by email).
func sweepRealRecords(_ string) error {
	token, ok, err := sweeperEnv("hubspot_crm_record")
	if err != nil || !ok {
		return err
	}
	for objectType, prop := range map[string]string{"companies": "name", "contacts": "email"} {
		var leaked []string
		for after, pages := "", 0; pages < 50; pages++ {
			var page struct {
				Results []struct {
					ID         string            `json:"id"`
					Properties map[string]string `json:"properties"`
				} `json:"results"`
				Paging *struct {
					Next *struct {
						After string `json:"after"`
					} `json:"next"`
				} `json:"paging"`
			}
			p := "/crm/v3/objects/" + objectType + "?limit=100&properties=" + prop
			if after != "" {
				p += "&after=" + url.QueryEscape(after)
			}
			status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
			if err != nil {
				return fmt.Errorf("listing %s: %w", objectType, err)
			}
			if status != http.StatusOK {
				return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
			}
			for _, r := range page.Results {
				if strings.HasPrefix(strings.ToLower(r.Properties[prop]), realTestPrefix) {
					leaked = append(leaked, r.ID)
				}
			}
			if page.Paging == nil || page.Paging.Next == nil || page.Paging.Next.After == "" {
				break
			}
			after = page.Paging.Next.After
		}
		for _, id := range leaked {
			log.Printf("[INFO] sweeper hubspot_crm_record: archiving leaked %s record %s", objectType, id)
			p := "/crm/v3/objects/" + objectType + "/" + url.PathEscape(id)
			status, errBody, err := realAPIJSON(token, http.MethodDelete, p, nil, nil)
			if err != nil {
				return fmt.Errorf("archiving %s %s: %w", objectType, id, err)
			}
			if status >= 300 && status != http.StatusNotFound {
				return fmt.Errorf("DELETE %s returned status %d: %s", p, status, errBody)
			}
		}
	}
	return nil
}
