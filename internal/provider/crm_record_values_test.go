// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import "testing"

// crmValuesEquivalent decides whether HubSpot's stored value is only a
// normalization of the configured one (so the configured spelling is kept).
func TestCRMValuesEquivalent(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"x", "x", true},
		{"", "", true},
		{"Fixture@Example.com", "fixture@example.com", true}, // lowercased email
		{"Internal.Example.com", "internal.example.com", true},
		{"025", "25", true},          // leading zeros
		{"10.0", "10", true},         // trailing .0
		{"1e3", "1000", true},        // numeric
		{"true", "TRUE", true},       // case-only
		{"a;b;c", "c;a;b", true},     // multi-select order
		{"a; b", "b;a", true},        // spacing around separators
		{" padded ", "padded", true}, // trimmed
		{"x", "y", false},
		{"", "x", false},
		{"x", "", false},
		{"10", "10.5", false},
		{"a;b", "a;b;c", false},
		{"a;a;b", "a;b", true}, // duplicates collapse in a set
		{"Berlin", "berlin ", true},
	}
	for _, tc := range cases {
		if got := crmValuesEquivalent(tc.a, tc.b); got != tc.want {
			t.Errorf("crmValuesEquivalent(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		// Symmetry.
		if got := crmValuesEquivalent(tc.b, tc.a); got != tc.want {
			t.Errorf("crmValuesEquivalent(%q, %q) = %v, want %v (not symmetric)", tc.b, tc.a, got, tc.want)
		}
	}
}
