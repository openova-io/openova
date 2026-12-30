package store

import (
	"strings"
	"testing"
)

// TestValidPlanSlug: the engine holds no list of plans, so a plan slug is
// valid when a package sku of the offer contract can carry it
// (^plan\.[a-z0-9][a-z0-9-]{0,30}$): a package the sovereign-admin made is a
// plan like S, M, L and XL. Anything the contract refuses is no plan.
func TestValidPlanSlug(t *testing.T) {
	longest := "a" + strings.Repeat("b", 30)
	for _, tc := range []struct {
		slug string
		want bool
	}{
		{"s", true},
		{"xl", true},
		{"flexi", true},
		{"platinum", true},
		{"9", true},
		{"gold-2", true},
		{longest, true},
		{longest + "c", false},
		{"", false},
		{"-gold", false},
		{"Gold", false},
		{"go ld", false},
		{"gold!", false},
		{"plan.s", false},
		{"gold_2", false},
	} {
		if got := ValidPlanSlug(tc.slug); got != tc.want {
			t.Errorf("ValidPlanSlug(%q) = %v, want %v", tc.slug, got, tc.want)
		}
	}
}

// TestPlanName: flexi is Flexi, a package of the default offer is the name
// the offer gives it, and a package the sovereign-admin made (settings carry
// no name) is its slug upper-cased.
func TestPlanName(t *testing.T) {
	for slug, want := range map[string]string{
		"flexi":    "Flexi",
		"s":        "S",
		"xl":       "XL",
		"platinum": "PLATINUM",
		"gold-2":   "GOLD-2",
	} {
		if got := PlanName(slug); got != want {
			t.Errorf("PlanName(%q) = %q, want %q", slug, got, want)
		}
	}
}
