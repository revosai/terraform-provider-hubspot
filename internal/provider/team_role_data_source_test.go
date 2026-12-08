// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

import (
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func TestAccTeamDataSource_byNameAndID(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)
	primary := f.seedUser(fakeUser{Email: "p@example.com", PrimaryTeamID: "10"})
	secondary := f.seedUser(fakeUser{Email: "s@example.com", PrimaryTeamID: "12", SecondaryTeamIDs: []string{"10"}})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(srv.URL) + `
data "hubspot_team" "by_name" {
  name = "EMEA Sales"
}

data "hubspot_team" "by_id" {
  id = "11"
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("data.hubspot_team.by_name", tfjsonpath.New("id"), knownvalue.StringExact("10")),
					statecheck.ExpectKnownValue("data.hubspot_team.by_name", tfjsonpath.New("user_ids"), strSet(primary)),
					statecheck.ExpectKnownValue("data.hubspot_team.by_name", tfjsonpath.New("secondary_user_ids"), strSet(secondary)),
					statecheck.ExpectKnownValue("data.hubspot_team.by_id", tfjsonpath.New("name"), knownvalue.StringExact("Partner Desk")),
					statecheck.ExpectKnownValue("data.hubspot_team.by_id", tfjsonpath.New("user_ids"), knownvalue.SetSizeExact(0)),
				},
			},
		},
	})
}

func TestAccTeamDataSource_errors(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)
	f.seedTeam("13", "EMEA Sales") // a duplicate name

	cases := map[string]struct {
		hcl  string
		want string
	}{
		"not found by name": {`name = "Nope"`, `No\s+HubSpot\s+team\s+found`},
		"not found by id":   {`id = "999"`, `No\s+HubSpot\s+team\s+found`},
		"multiple matches":  {`name = "EMEA Sales"`, `Multiple\s+HubSpot\s+teams.*10.*13`},
		"neither":           {``, `id.*name|name.*id`},
		"both":              {"id = \"10\"\n  name = \"Inbound\"", `id.*name|name.*id`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      providerConfig(srv.URL) + "data \"hubspot_team\" \"t\" {\n  " + tc.hcl + "\n}\n",
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}

func TestAccRoleDataSource_byNameAndID(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerConfig(srv.URL) + `
data "hubspot_role" "by_name" {
  name = "Sales Manager"
}

data "hubspot_role" "by_id" {
  id = "100"
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("data.hubspot_role.by_name", tfjsonpath.New("id"), knownvalue.StringExact("101")),
					statecheck.ExpectKnownValue("data.hubspot_role.by_name", tfjsonpath.New("requires_billing_write"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue("data.hubspot_role.by_id", tfjsonpath.New("name"), knownvalue.StringExact("Sales Rep")),
					statecheck.ExpectKnownValue("data.hubspot_role.by_id", tfjsonpath.New("requires_billing_write"), knownvalue.Bool(false)),
				},
			},
		},
	})
}

func TestAccRoleDataSource_errors(t *testing.T) {
	f, srv := newFakeHubSpot(t)
	seedUserDirectory(f)
	f.seedRole("102", "Sales Rep", false) // a duplicate name

	cases := map[string]struct {
		hcl  string
		want string
	}{
		"not found by name": {`name = "Nope"`, `No\s+HubSpot\s+role\s+found`},
		"not found by id":   {`id = "999"`, `No\s+HubSpot\s+role\s+found`},
		"multiple matches":  {`name = "Sales Rep"`, `Multiple\s+HubSpot\s+roles.*100.*102`},
		"neither":           {``, `id.*name|name.*id`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config:      providerConfig(srv.URL) + "data \"hubspot_role\" \"r\" {\n  " + tc.hcl + "\n}\n",
						ExpectError: regexp.MustCompile(`(?s)` + tc.want),
					},
				},
			})
		})
	}
}
