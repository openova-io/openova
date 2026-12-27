package handlers

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// A customer whose payment failed keeps the name he chose; nobody else gets it,
// and the domain he was sold is never changed under an open payment.
func TestTakenSlugRefusal(t *testing.T) {
	parked := store.Tenant{Slug: "acme", OwnerID: "u-1", Status: statusPendingPayment, ParentDomain: "one.example"}
	with := func(change func(*store.Tenant)) *store.Tenant {
		c := parked
		change(&c)
		return &c
	}
	for _, tc := range []struct {
		name     string
		holder   *store.Tenant
		domain   string
		deferred bool
		want     string
	}{
		{"his own unpaid order", &parked, "one.example", true, ""},
		{"another customer's unpaid order", with(func(c *store.Tenant) { c.OwnerID = "u-2" }), "one.example", true, slugTaken},
		{"his own paid Organization", with(func(c *store.Tenant) { c.Status = "active" }), "one.example", true, slugTaken},
		{"not an order of the storefront", &parked, "one.example", false, slugTaken},
		{"the record is gone", nil, "one.example", true, slugTaken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := takenSlugRefusal(tc.holder, "u-1", tc.domain, tc.deferred); got != tc.want {
				t.Fatalf("refusal = %q, want %q", got, tc.want)
			}
		})
	}
	got := takenSlugRefusal(&parked, "u-1", "two.example", true)
	if !strings.Contains(got, `under "one.example"`) || got == slugTaken {
		t.Fatalf("a changed domain: refusal = %q, want the domain he holds", got)
	}
}

// An unpaid order taken up with another package: the plan that runs is the one
// of the order that was paid.
func TestApplyLaunchCommerce_ThePaidPackageSetsThePlan(t *testing.T) {
	tn := store.Tenant{PlanID: "l", PackageSKU: "plan.l"}
	delta := applyLaunchCommerce(&tn, launchRequest{PackageSKU: "plan.s"})
	if tn.PlanID != "s" || delta.PlanID != "s" {
		t.Fatalf("plan = %q, delta %q, want s", tn.PlanID, delta.PlanID)
	}
	if again := applyLaunchCommerce(&tn, launchRequest{PackageSKU: "plan.s"}); again.PlanID != "" {
		t.Fatalf("an unchanged plan is written again: %q", again.PlanID)
	}
}
