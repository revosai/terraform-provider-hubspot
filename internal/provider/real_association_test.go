// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Real-portal acceptance coverage for hubspot_association. Same env contract
// and safety guard as real_api_test.go. The token needs
// crm.objects.contacts.read/write and crm.objects.companies.read/write.
//
// What the test does to the portal: it creates one tf_acc_test_ company and
// one tf_acc_test_…@example.com contact with hubspot_crm_record (archived
// at the end; the contact is GDPR-deleted), associates them with HubSpot's
// built-in "Primary" label, switches to the plain association, imports it,
// and then removes only the association — verifying on the real API that
// the pair is no longer associated while both records still exist. The
// hubspot_crm_record sweeper cleans up leaked records.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func realAssociationRecords(company, email string) string {
	return realProviderConfig() + fmt.Sprintf(`
resource "hubspot_crm_record" "company" {
  object_type = "companies"
  properties = {
    name = %q
  }
}

resource "hubspot_crm_record" "contact" {
  object_type            = "contacts"
  id_property            = "email"
  gdpr_delete_on_destroy = true
  sensitive_properties = {
    email = %q
  }
}
`, company, email)
}

func realAssociationConfig(company, email, labels string) string {
	return realAssociationRecords(company, email) + fmt.Sprintf(`
resource "hubspot_association" "test" {
  from_object_type = "contacts"
  from_id          = hubspot_crm_record.contact.id
  to_object_type   = "companies"
  to_id            = hubspot_crm_record.company.id
  labels           = %s
}
`, labels)
}

// TestAccReal_associationLifecycle: Primary-labeled association → plain
// association → import → association removed while the records remain.
func TestAccReal_associationLifecycle(t *testing.T) {
	requireRealPortal(t)
	company := randomRealName("assoc_company_")
	email := randomRealName("assoc_contact_") + "@" + realTestUserDomain
	addr := "hubspot_association.test"
	var fromID, toID string

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRealRecordsDestroyed(false),
		Steps: []resource.TestStep{
			{
				Config: realAssociationConfig(company, email, `["Primary"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("labels"), strSet("Primary")),
					// HubSpot-defined contact→company "Primary" is type 1 in every portal.
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("type_ids"), int64Set(1)),
				},
				Check: func(s *terraform.State) error {
					a := s.RootModule().Resources[addr].Primary.Attributes
					fromID, toID = a["from_id"], a["to_id"]
					return nil
				},
			},
			{
				Config: realAssociationConfig(company, email, `[]`),
				// HubSpot was seen restoring an archived "Primary" right after
				// the read that confirmed its removal (2026-12-07, run
				// 47933135382). The label must stay removed: poll for ~6s.
				Check: func(_ *terraform.State) error {
					return checkRealPairStaysUnlabeled(t, fromID, toID, 4)
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(addr, tfjsonpath.New("labels"), knownvalue.SetSizeExact(0)),
				},
			},
			{
				Config:            realAssociationConfig(company, email, `[]`),
				ResourceName:      addr,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Drop only the association; the records stay, so the API
				// can confirm the pair is no longer associated.
				Config: realAssociationRecords(company, email),
				Check: func(_ *terraform.State) error {
					return checkRealPairUnassociated(fromID, toID)
				},
			},
		},
	})
}

// checkRealPairStaysUnlabeled polls the contact's company associations n
// times, two seconds apart, logging them, and fails if the pair with
// companyID carries any label.
func checkRealPairStaysUnlabeled(t *testing.T, contactID, companyID string, n int) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	p := "/crm/v4/objects/contacts/" + url.PathEscape(contactID) + "/associations/companies?limit=500"
	for i := 0; i < n; i++ {
		if i > 0 {
			time.Sleep(2 * time.Second)
		}
		var page struct {
			Results []struct {
				ToObjectID       json.Number `json:"toObjectId"`
				AssociationTypes []struct {
					Category string  `json:"category"`
					TypeID   int64   `json:"typeId"`
					Label    *string `json:"label"`
				} `json:"associationTypes"`
			} `json:"results"`
		}
		status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
		if err != nil {
			return fmt.Errorf("GET %s: %w", p, err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
		}
		var parts []string
		for _, r := range page.Results {
			var types []string
			for _, at := range r.AssociationTypes {
				label := "<unlabeled>"
				if at.Label != nil {
					label = *at.Label
				}
				types = append(types, fmt.Sprintf("%s/%d %q", at.Category, at.TypeID, label))
			}
			parts = append(parts, fmt.Sprintf("company %s: [%s]", r.ToObjectID.String(), strings.Join(types, ", ")))
			if r.ToObjectID.String() == companyID {
				for _, at := range r.AssociationTypes {
					if at.Label != nil && *at.Label != "" {
						return fmt.Errorf("t+%ds: label %q (type %d) is back on contact %s → company %s",
							2*i, *at.Label, at.TypeID, contactID, companyID)
					}
				}
			}
		}
		t.Logf("t+%ds contact %s companies: %s", 2*i, contactID, strings.Join(parts, "; "))
	}
	return nil
}

// checkRealPairUnassociated confirms contact fromID has no association to
// company toID.
func checkRealPairUnassociated(fromID, toID string) error {
	token := os.Getenv("HUBSPOT_ACCESS_TOKEN")
	var page struct {
		Results []struct {
			ToObjectID json.Number `json:"toObjectId"`
		} `json:"results"`
	}
	p := "/crm/v4/objects/contacts/" + url.PathEscape(fromID) + "/associations/companies?limit=500"
	status, errBody, err := realAPIJSON(token, http.MethodGet, p, nil, &page)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET %s returned status %d: %s", p, status, errBody)
	}
	for _, r := range page.Results {
		if strings.TrimSpace(r.ToObjectID.String()) == toID {
			return fmt.Errorf("contact %s is still associated with company %s after the association was destroyed", fromID, toID)
		}
	}
	return nil
}
