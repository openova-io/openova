package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgpool"
)

// The parent domain the Organization is asked for is the one the customer was
// sold (#4999), the pool's first domain when he chose none, and never another
// one than the chosen: an address that cannot be made fails the order with the
// reason (BSS-604).

func parentDomainPayload(chosen string) tenantCreatedPayload {
	return tenantCreatedPayload{
		ID:           "tenant-abc",
		Slug:         "acme",
		OwnerEmail:   "owner@example.com",
		PlanID:       "s",
		ParentDomain: chosen,
	}
}

func TestCreateOrganization_KeepsTheDomainThatWasSold(t *testing.T) {
	for _, tc := range []struct{ name, chosen, want string }{
		{"a served choice is kept", "omani.rest", "omani.rest"},
		{"a choice with spaces, capitals and a dot", " .Omani.Rest ", "omani.rest"},
		{"no choice gets the first domain", "", "omani.homes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, api, pub := apiHarness(t, http.StatusCreated, `{"status":"accepted"}`)
			if err := h.createOrganization(context.Background(), "evt-served", parentDomainPayload(tc.chosen)); err != nil {
				t.Fatal(err)
			}
			if c := api.calls(); len(c) != 1 || c[0].body["parentDomain"] != tc.want {
				t.Fatalf("catalyst-api was asked %v, want one call under %s", c, tc.want)
			}
			if pub.byType("provision.org_create_failed") != nil {
				t.Error("a served domain must not fail the Organization")
			}
		})
	}
}

// TestCreateOrganization_RefusesADomainOutsideThePool: before BSS-604 the
// Organization was made under the pool's first domain with only a log line.
func TestCreateOrganization_RefusesADomainOutsideThePool(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusCreated, `{"status":"accepted"}`)
	_ = h.createOrganization(context.Background(), "evt-unserved", parentDomainPayload("unserved.example"))
	if c := api.calls(); len(c) != 0 {
		t.Fatalf("an Organization was made under another address than the one sold: %v", c)
	}
	if pub.byType("provision.org_create_failed") == nil {
		t.Fatal("the refusal was not published as provision.org_create_failed")
	}
}

// TestCreateOrganization_NeverSendsAnEmptyDomainOn: where no domain is offered
// and none was chosen, the order fails with the reason; before, catalyst-api was
// asked for an Organization without a domain.
func TestCreateOrganization_NeverSendsAnEmptyDomainOn(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusCreated, `{"status":"accepted"}`)
	h.Pool = orgpool.New("")
	_ = h.createOrganization(context.Background(), "evt-no-domain", parentDomainPayload(""))
	if c := api.calls(); len(c) != 0 {
		t.Fatalf("an Organization was asked for without a domain: %v", c)
	}
	if pub.byType("provision.org_create_failed") == nil {
		t.Fatal("the refusal was not published as provision.org_create_failed")
	}
}
