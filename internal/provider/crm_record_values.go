// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"strconv"
	"strings"
)

// crmValuesEquivalent reports whether two CRM property values differ only
// by HubSpot's normalization: surrounding whitespace, letter case (emails,
// domains), number formatting ("025" = "25" = "25.0") and the order of a
// multi-select's ";"-separated options. It is symmetric. An empty value is
// only equivalent to another empty value, so clearing is never masked.
func crmValuesEquivalent(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	if fa, errA := strconv.ParseFloat(a, 64); errA == nil {
		if fb, errB := strconv.ParseFloat(b, 64); errB == nil {
			return fa == fb
		}
	}
	if strings.Contains(a, ";") || strings.Contains(b, ";") {
		return sameOptionSet(a, b)
	}
	return false
}

func sameOptionSet(a, b string) bool {
	set := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, part := range strings.Split(s, ";") {
			if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
				out[p] = true
			}
		}
		return out
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if !sb[k] {
			return false
		}
	}
	return true
}
