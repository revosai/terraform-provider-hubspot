// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"net/http"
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

const recordAddr = "hubspot_crm_record.test"

func recordConfig(baseURL, attrs string) string {
	return providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_crm_record" "test" {
%s
}
`, attrs)
}

func recordID(s *terraform.State) string {
	return s.RootModule().Resources[recordAddr].Primary.ID
}

// expectRecord asserts properties of the record in state, as the fake holds
// them (normalized). A want value of "" asserts the property is unset.
func expectRecord(f *fakeHubSpot, objectType string, want map[string]string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		got := f.record(objectType, recordID(s))
		if got == nil {
			return fmt.Errorf("record %s/%s is not live in the fake", objectType, recordID(s))
		}
		for k, v := range want {
			if got[k] != v {
				return fmt.Errorf("record property %s = %q, want %q (record %v)", k, got[k], v, got)
			}
		}
		return nil
	}
}

func checkRecordsArchived(f *fakeHubSpot, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for _, rs := range s.RootModule().Resources {
			if rs.Type != "hubspot_crm_record" {
				continue
			}
			if got := f.recordState(rs.Primary.Attributes["object_type"], rs.Primary.ID); got != want {
				return fmt.Errorf("record %s after destroy is %s, want %s", rs.Primary.ID, got, want)
			}
		}
		return nil
	}
}

// TestAccCRMRecord_lifecycle: plain create (no id_property) with values
// HubSpot normalizes → empty re-plan → in-place update → clearing with "" →
// dropping a key stops managing it → unmanaged edits are not drift, managed
// edits are → import → destroy archives.
func TestAccCRMRecord_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	create := `
  object_type = "companies"
  properties = {
    name              = "House Account"
    domain            = "Internal.Example.com"
    numberofemployees = "025"
    city              = "Berlin"
  }`
	update := `
  object_type = "companies"
  properties = {
    name              = "House Account (EU)"
    domain            = "Internal.Example.com"
    numberofemployees = "025"
    city              = ""
  }`
	dropped := `
  object_type = "companies"
  properties = {
    name   = "House Account (EU)"
    domain = "Internal.Example.com"
  }`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{
				Config: recordConfig(srv.URL, create),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(recordAddr, tfjsonpath.New("id"), knownvalue.StringRegexp(regexp.MustCompile(`^[0-9]+$`))),
					// The configured spelling is kept when HubSpot's is equivalent.
					statecheck.ExpectKnownValue(recordAddr, tfjsonpath.New("properties").AtMapKey("domain"), knownvalue.StringExact("Internal.Example.com")),
					statecheck.ExpectKnownValue(recordAddr, tfjsonpath.New("properties").AtMapKey("numberofemployees"), knownvalue.StringExact("025")),
				},
				Check: expectRecord(f, "companies", map[string]string{"name": "House Account", "domain": "internal.example.com", "numberofemployees": "25", "city": "Berlin"}),
			},
			{
				Config: recordConfig(srv.URL, create),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: recordConfig(srv.URL, update),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(recordAddr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectRecord(f, "companies", map[string]string{"name": "House Account (EU)", "city": ""}),
			},
			{
				// Dropping keys stops managing them; nothing is cleared.
				Config:    recordConfig(srv.URL, dropped),
				Check:     expectRecord(f, "companies", map[string]string{"numberofemployees": "25"}),
			},
			{
				// An unmanaged property changes in HubSpot: no drift. A managed
				// one changes: drift, reverted in place.
				Config: recordConfig(srv.URL, dropped),
				Check: func(s *terraform.State) error {
					f.editRecordOOB("companies", recordID(s), map[string]string{"description": "edited in the UI", "numberofemployees": "99"})
					return nil
				},
			},
			{
				Config: recordConfig(srv.URL, dropped),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config:    recordConfig(srv.URL, dropped),
				Check: func(s *terraform.State) error {
					f.editRecordOOB("companies", recordID(s), map[string]string{"name": "Renamed in the UI"})
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: recordConfig(srv.URL, dropped),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(recordAddr, plancheck.ResourceActionUpdate)},
				},
				Check: expectRecord(f, "companies", map[string]string{"name": "House Account (EU)"}),
			},
			{
				// An import knows no managed keys; the first plan writes them.
				ResourceName: recordAddr,
				ImportState:  true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return "companies/" + recordID(s), nil
				},
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"properties"},
			},
		},
	})
}

// TestAccCRMRecord_upsertAdoptsExisting: with id_property, create updates and
// adopts an existing record instead of duplicating it.
func TestAccCRMRecord_upsertAdoptsExisting(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	existing := f.seedRecord("contacts", map[string]string{"email": "fixture@example.com", "firstname": "Old", "phone": "+49 30 1234"})

	cfg := recordConfig(srv.URL, `
  object_type = "contacts"
  id_property = "email"
  properties = {
    lifecyclestage = "customer"
  }
  sensitive_properties = {
    email     = "Fixture@Example.com"
    firstname = "Fixture"
  }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(recordAddr, tfjsonpath.New("id"), knownvalue.StringExact(existing)),
				},
				Check: resource.ComposeTestCheckFunc(
					expectRecord(f, "contacts", map[string]string{"firstname": "Fixture", "lifecyclestage": "customer", "phone": "+49 30 1234"}),
					func(_ *terraform.State) error {
						for _, r := range f.recordRequests() {
							if r.Method == http.MethodPost && !strings.HasSuffix(r.Path, "/batch/upsert") {
								return fmt.Errorf("id_property set, but a plain create was sent: %s", r.Path)
							}
						}
						return nil
					},
				),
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

// TestAccCRMRecord_upsertCreatesNew: with id_property and no match, upsert
// creates the record.
func TestAccCRMRecord_upsertCreatesNew(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.defineRecordProperty("companies", "external_id", true)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{
				Config: recordConfig(srv.URL, `
  object_type = "companies"
  id_property = "external_id"
  properties = {
    external_id = "house-account"
    name        = "House Account"
  }`),
				Check: expectRecord(f, "companies", map[string]string{"external_id": "house-account", "name": "House Account"}),
			},
			{
				// Import by unique property sets id_property.
				ResourceName:            recordAddr,
				ImportState:             true,
				ImportStateId:           "companies/external_id/house-account",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"properties"},
			},
		},
	})
}

// TestAccCRMRecord_identityChangeReplaces: a new id_property value is a
// different record.
func TestAccCRMRecord_identityChangeReplaces(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	cfg := func(email string) string {
		return recordConfig(srv.URL, fmt.Sprintf(`
  object_type = "contacts"
  id_property = "email"
  sensitive_properties = {
    email = %q
  }`, email))
	}

	var first string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{
				Config: cfg("a@example.com"),
				Check: func(s *terraform.State) error {
					first = recordID(s)
					return nil
				},
			},
			{
				Config: cfg("b@example.com"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(recordAddr, plancheck.ResourceActionReplace)},
				},
				Check: func(s *terraform.State) error {
					if recordID(s) == first || f.recordState("contacts", first) != "archived" {
						return fmt.Errorf("identity change did not replace the record (old %s is %s)", first, f.recordState("contacts", first))
					}
					return nil
				},
			},
			{
				// Equivalent spelling of the identity is not a change.
				Config: cfg("B@Example.com"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(recordAddr, plancheck.ResourceActionUpdate)},
				},
			},
		},
	})
}

// TestAccCRMRecord_disappears: a record archived out of band is recreated.
func TestAccCRMRecord_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	cfg := recordConfig(srv.URL, `
  object_type = "deals"
  properties = {
    dealname = "Fixture deal"
    amount   = "1000"
  }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					f.archiveRecordOOB("deals", recordID(s))
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(recordAddr, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

// TestAccCRMRecord_gdprDelete: destroy permanently deletes the contact.
func TestAccCRMRecord_gdprDelete(t *testing.T) {
	f, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "purged"),
		Steps: []resource.TestStep{
			{
				Config: recordConfig(srv.URL, `
  object_type            = "contacts"
  gdpr_delete_on_destroy = true
  sensitive_properties = {
    email = "erase.me@example.com"
  }`),
			},
		},
	})
}

// TestAccCRMRecord_deleteConfirmingRead: destroy waits until the archived
// record stops being served.
func TestAccCRMRecord_deleteConfirmingRead(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	f.setRecordDeleteLag(2)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkRecordsArchived(f, "archived"),
		Steps: []resource.TestStep{
			{Config: recordConfig(srv.URL, "  object_type = \"companies\"\n  properties = { name = \"Lagging\" }")},
		},
	})
}

// TestAccCRMRecord_unknownProperty: HubSpot's 400 for an undefined property
// is surfaced at apply.
func TestAccCRMRecord_unknownProperty(t *testing.T) {
	_, srv := newFakeHubSpot(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      recordConfig(srv.URL, "  object_type = \"companies\"\n  properties = { no_such_property = \"x\" }"),
				ExpectError: regexp.MustCompile(`(?s)PROPERTY_DOESNT_EXIST`),
			},
		},
	})
}

// TestAccCRMRecord_validation: plan-time validation errors.
func TestAccCRMRecord_validation(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	cases := map[string]struct {
		attrs string
		want  string
	}{
		"no properties":           {`  object_type = "companies"`, `properties`},
		"empty properties":        {"  object_type = \"companies\"\n  properties = {}", `properties`},
		"id_property not managed": {"  object_type = \"companies\"\n  id_property = \"external_id\"\n  properties = { name = \"x\" }", `id_property`},
		"key in both maps":        {"  object_type = \"contacts\"\n  properties = { email = \"a@example.com\" }\n  sensitive_properties = { email = \"a@example.com\" }", `both`},
		"gdpr on companies":       {"  object_type = \"companies\"\n  gdpr_delete_on_destroy = true\n  properties = { name = \"x\" }", `contacts`},
		"slash in object_type":    {"  object_type = \"companies/1\"\n  properties = { name = \"x\" }", `object_type`},
		"empty id value":          {"  object_type = \"contacts\"\n  id_property = \"email\"\n  properties = { email = \"\" }", `id_property`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      recordConfig(srv.URL, tc.attrs),
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}
