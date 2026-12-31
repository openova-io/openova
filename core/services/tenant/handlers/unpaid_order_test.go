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
	offered := func(domain string) bool { return domain != "gone.example" }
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
			if got := takenSlugRefusal(tc.holder, "u-1", tc.domain, tc.deferred, offered); got != tc.want {
				t.Fatalf("refusal = %q, want %q", got, tc.want)
			}
		})
	}
	if got := takenSlugRefusal(with(func(c *store.Tenant) { c.LaunchGivenUp = true }), "u-1", "one.example", true, offered); got != "" {
		t.Fatalf("his own order, whose first workflow ended: refusal = %q, want none", got)
	}
	got := takenSlugRefusal(&parked, "u-1", "two.example", true, offered)
	if !strings.Contains(got, `under "one.example"`) || got == slugTaken {
		t.Fatalf("a changed domain: refusal = %q, want the domain he holds", got)
	}
	// A domain the pool no longer offers is no advice, nor is an empty one.
	for domain, want := range map[string]string{
		"gone.example": `You already hold "acme" from an order that is not paid yet, under a domain that is no longer offered. Choose another name.`,
		"":             `You already hold "acme" from an order that is not paid yet and names no domain. Choose another name.`,
	} {
		got := takenSlugRefusal(with(func(c *store.Tenant) { c.ParentDomain = domain }), "u-1", "two.example", true, offered)
		if got != want {
			t.Errorf("held under %q: refusal = %q, want %q", domain, got, want)
		}
	}
}
