// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"fmt"
	"reflect"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const assocAddr = "hubspot_association.test"

// Directional type IDs used by the association tests (contacts → companies).
const (
	typeUnlabeled     = 279 // HubSpot's default contact→company type
	typePrimary       = 1   // HUBSPOT_DEFINED "Primary"
	typeDecisionMaker = 30  // USER_DEFINED, portal-specific
	typeBilling       = 31  // USER_DEFINED, portal-specific
)

// seedAssociationFixtures creates a contact, two companies and the
// contact→company labels; it returns the record IDs.
func seedAssociationFixtures(f *fakeHubSpot) (contact, acme, globex string) {
	contact = f.seedRecord("contacts", map[string]string{"email": "jane@example.com"})
	acme = f.seedRecord("companies", map[string]string{"name": "Acme"})
	globex = f.seedRecord("companies", map[string]string{"name": "Globex"})
	f.seedAssociationLabel("contacts", "companies", fakeAssocLabel{Category: "HUBSPOT_DEFINED", TypeID: typePrimary, Label: "Primary"})
	f.seedAssociationLabel("contacts", "companies", fakeAssocLabel{Category: "USER_DEFINED", TypeID: typeDecisionMaker, Label: "Decision maker"})
	f.seedAssociationLabel("contacts", "companies", fakeAssocLabel{Category: "USER_DEFINED", TypeID: typeBilling, Label: "Billing contact"})
	// The inverse side of a paired label exists only for companies → contacts.
	f.seedAssociationLabel("companies", "contacts", fakeAssocLabel{Category: "USER_DEFINED", TypeID: 33, Label: "Employer of"})
	return contact, acme, globex
}

func assocConfig(baseURL, fromID, toID, labels string) string {
	cfg := providerConfig(baseURL) + fmt.Sprintf(`
resource "hubspot_association" "test" {
  from_object_type = "contacts"
  from_id          = %q
  to_object_type   = "companies"
  to_id            = %q
`, fromID, toID)
	if labels != "" {
		cfg += "  labels           = " + labels + "\n"
	}
	return cfg + "}\n"
}

func expectEdge(f *fakeHubSpot, fromID, toID string, want ...int64) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		got := f.assocTypes("contacts", fromID, "companies", toID)
		if want == nil {
			if got != nil {
				return fmt.Errorf("edge %s→%s = %v, want none", fromID, toID, got)
			}
			return nil
		}
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("edge %s→%s types = %v, want %v", fromID, toID, got, want)
		}
		return nil
	}
}

func int64Set(ids ...int64) knownvalue.Check {
	checks := make([]knownvalue.Check, len(ids))
	for i, id := range ids {
		checks[i] = knownvalue.Int64Exact(id)
	}
	return knownvalue.SetExact(checks)
}

// TestAccAssociation_lifecycle: labeled create (labels resolved by name) →
// empty re-plan → add a label → drop labels to plain association → relabel →
// import → destroy removes the edge.
func TestAccAssociation_lifecycle(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectEdge(f, contact, acme),
		Steps: []resource.TestStep{
			{
				Config: assocConfig(srv.URL, contact, acme, `["Primary"]`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(assocAddr, tfjsonpath.New("id"), knownvalue.StringExact("contacts/"+contact+"/companies/"+acme)),
					statecheck.ExpectKnownValue(assocAddr, tfjsonpath.New("type_ids"), int64Set(typePrimary)),
				},
				Check: expectEdge(f, contact, acme, typePrimary, typeUnlabeled),
			},
			{
				Config: assocConfig(srv.URL, contact, acme, `["Primary"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: assocConfig(srv.URL, contact, acme, `["Primary", "Decision maker"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(assocAddr, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(assocAddr, tfjsonpath.New("type_ids"), int64Set(typePrimary, typeDecisionMaker)),
				},
				Check: expectEdge(f, contact, acme, typePrimary, typeDecisionMaker, typeUnlabeled),
			},
			{
				// No labels: the plain association stays, the labels go.
				Config: assocConfig(srv.URL, contact, acme, `[]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(assocAddr, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectEdge(f, contact, acme, typeUnlabeled),
			},
			{
				Config: assocConfig(srv.URL, contact, acme, `["Billing contact"]`),
				Check:  expectEdge(f, contact, acme, typeBilling, typeUnlabeled),
			},
			{
				ResourceName:      assocAddr,
				ImportState:       true,
				ImportStateId:     "contacts/" + contact + "/companies/" + acme,
				ImportStateVerify: true,
			},
		},
	})
}

// TestAccAssociation_unlabeled: null labels create the plain association.
func TestAccAssociation_unlabeled(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectEdge(f, contact, acme),
		Steps: []resource.TestStep{
			{
				Config: assocConfig(srv.URL, contact, acme, ""),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(assocAddr, tfjsonpath.New("type_ids"), knownvalue.SetSizeExact(0)),
				},
				Check: expectEdge(f, contact, acme, typeUnlabeled),
			},
			{
				// A label added in the UI is drift for the authoritative set.
				PreConfig: func() { f.setAssocOOB("contacts", contact, "companies", acme, typeUnlabeled, typeBilling) },
				Config:    assocConfig(srv.URL, contact, acme, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(assocAddr, plancheck.ResourceActionUpdate)},
				},
				Check: expectEdge(f, contact, acme, typeUnlabeled),
			},
		},
	})
}

// TestAccAssociation_putAppends: if HubSpot's labeled PUT appended instead of
// replacing, removed labels are still archived explicitly.
func TestAccAssociation_putAppends(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)
	f.setAssocPutAppends(true)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectEdge(f, contact, acme),
		Steps: []resource.TestStep{
			{Config: assocConfig(srv.URL, contact, acme, `["Primary", "Decision maker"]`)},
			{
				Config: assocConfig(srv.URL, contact, acme, `["Billing contact"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectEdge(f, contact, acme, typeBilling, typeUnlabeled),
			},
		},
	})
}

// TestAccAssociation_labelReappearsAfterArchive: HubSpot can restore a label
// just after the read that confirmed its removal (real portal, 2026-12-07).
// The apply must not stop at one confirming read: it re-reads, archives the
// label again, and converges. An existing pair also never gets the unlabeled
// PUT again (the likely trigger).
func TestAccAssociation_labelReappearsAfterArchive(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)
	var defaultPutsBefore int

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectEdge(f, contact, acme),
		Steps: []resource.TestStep{
			{
				Config: assocConfig(srv.URL, contact, acme, `["Primary"]`),
				Check: func(_ *terraform.State) error {
					defaultPutsBefore = f.assocDefaultPuts()
					return nil
				},
			},
			{
				PreConfig: func() { f.setAssocLabelReappears(typePrimary, 1) },
				Config:    assocConfig(srv.URL, contact, acme, `[]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeTestCheckFunc(
					expectEdge(f, contact, acme, typeUnlabeled),
					func(_ *terraform.State) error {
						if got := f.assocDefaultPuts(); got != defaultPutsBefore {
							return fmt.Errorf("an existing pair got %d unlabeled PUT(s)", got-defaultPutsBefore)
						}
						return nil
					},
				),
			},
		},
	})
}

// TestAccAssociation_endpointChangeReplaces: moving the edge to another
// record replaces it.
func TestAccAssociation_endpointChangeReplaces(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, globex := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectEdge(f, contact, globex),
		Steps: []resource.TestStep{
			{Config: assocConfig(srv.URL, contact, acme, `["Primary"]`)},
			{
				Config: assocConfig(srv.URL, contact, globex, `["Primary"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(assocAddr, plancheck.ResourceActionReplace)},
				},
				Check: resource.ComposeTestCheckFunc(
					expectEdge(f, contact, acme),
					expectEdge(f, contact, globex, typePrimary, typeUnlabeled),
				),
			},
		},
	})
}

// TestAccAssociation_disappears: an edge removed out of band is recreated,
// and an edge whose record was archived drops out of state.
func TestAccAssociation_disappears(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)
	cfg := assocConfig(srv.URL, contact, acme, `["Primary"]`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(_ *terraform.State) error {
					f.setAssocOOB("contacts", contact, "companies", acme)
					return nil
				},
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(assocAddr, plancheck.ResourceActionCreate)},
				},
			},
			{
				// The contact is archived: the edge is gone with it.
				PreConfig:          func() { f.archiveRecordOOB("contacts", contact) },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// TestAccAssociation_unknownLabel: a label name that does not exist for the
// direction fails at plan time and lists the labels that do.
func TestAccAssociation_unknownLabel(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      assocConfig(srv.URL, contact, acme, `["Champion"]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Champion.*Billing\s+contact.*Decision\s+maker.*Primary`),
			},
		},
	})
}

// TestAccAssociation_labelsAreDirectional: a label of the reverse direction
// (the other side of a paired label) does not resolve.
func TestAccAssociation_labelsAreDirectional(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      assocConfig(srv.URL, contact, acme, `["Employer of"]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Unknown\s+HubSpot\s+association\s+label.*Employer\s+of.*directional`),
			},
		},
	})
}

// TestAccAssociation_ambiguousLabel: two labels with the same name are an
// error, never a guess.
func TestAccAssociation_ambiguousLabel(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, acme, _ := seedAssociationFixtures(f)
	f.seedAssociationLabel("contacts", "companies", fakeAssocLabel{Category: "USER_DEFINED", TypeID: 32, Label: "Primary"})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      assocConfig(srv.URL, contact, acme, `["Primary"]`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Primary.*(more\s+than\s+one|ambiguous|2\s+labels)`),
			},
		},
	})
}

// TestAccAssociation_missingRecord: associating with a record that does not
// exist fails at apply with HubSpot's 404.
func TestAccAssociation_missingRecord(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	contact, _, _ := seedAssociationFixtures(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      assocConfig(srv.URL, contact, "999999", `["Primary"]`),
				ExpectError: regexp.MustCompile(`(?s)Unable\s+to\s+create\s+HubSpot\s+association`),
			},
		},
	})
}

// TestAccAssociation_validation: plan-time validation errors.
func TestAccAssociation_validation(t *testing.T) {
	_, srv := newFakeHubSpot(t)
	cases := map[string]struct {
		cfg  string
		want string
	}{
		"non-numeric from_id": {assocConfig(srv.URL, "abc", "1", ""), `from_id`},
		"non-numeric to_id":   {assocConfig(srv.URL, "1", "x", ""), `to_id`},
		"empty label":         {assocConfig(srv.URL, "1", "2", `[""]`), `labels`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      tc.cfg,
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}
