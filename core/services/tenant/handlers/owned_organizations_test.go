package handlers

import (
	"encoding/json"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// Billing takes a body without the list as no answer, so "owns none" must be
// an empty list, never null (BSS-623).
func TestOwnedOrganizationsBody_AlwaysCarriesTheList(t *testing.T) {
	for want, owned := range map[string][]store.Tenant{
		`{"organizations":[]}`: nil,
		`{"organizations":[{"id":"o1","slug":"acme","status":"suspended"}]}`: {{ID: "o1", Slug: "acme", Status: "suspended"}},
	} {
		got, err := json.Marshal(ownedOrganizationsBody(owned))
		if err != nil || string(got) != want {
			t.Errorf("body = %s (%v), want %s", got, err, want)
		}
	}
}
