package handlers

// The tenant service returns a server-authoritative `console_host`
// (`console.<slug>.<parentDomain>`) that the storefront sends the customer to
// after the order. The Organization is made under the same parent domain, so
// the host must follow the domain the customer was sold (#4821, #4999), and a
// domain that is not served here is refused before the order (BSS-604).

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/tenant/store"
)

var testPool = orgpool.New("homes.example", "homes.example", "rest.example")

func TestConsoleHost_FollowsTheChosenDomain(t *testing.T) {
	for _, tc := range []struct{ name, chosen, want string }{
		{"a served choice is kept", ".rest.example", "console.acme.rest.example"},
		{"no choice gets the first domain", "", "console.acme.homes.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domain, err := testPool.Resolve(tc.chosen)
			if err != nil {
				t.Fatal(err)
			}
			got := deriveTenantConsoleHost(&store.Tenant{Slug: "acme", ParentDomain: domain})
			if got != tc.want {
				t.Fatalf("console_host = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCreateOrg_RefusesADomainOutsideThePool: the order is refused with the
// reason, before the store is asked (the Handler has none), so nothing is
// written and nothing is paid.
func TestCreateOrg_RefusesADomainOutsideThePool(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pool   orgpool.Pool
		chosen string
		want   string
	}{
		{"other domains are offered", testPool, ".works.example", `Addresses under "works.example" cannot be made here. Choose one of: homes.example, rest.example.`},
		{"no domain is offered", orgpool.New(""), ".works.example", `Addresses under "works.example" cannot be made here: this installation offers no domains.`},
		{"no domain is offered and none was chosen", orgpool.New(""), "", "An address cannot be made here: this installation offers no domains."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := createOrgWith(t, &Handler{Pool: tc.pool}, `{"slug":"acme","name":"Acme","parent_domain":"`+tc.chosen+`"}`)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422; body %s", rec.Code, rec.Body.String())
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["error"] != tc.want {
				t.Fatalf("error %q, want %q", got["error"], tc.want)
			}
		})
	}
}

// TestCreateOrg_GoesOnWithAServedDomain is the control: the same Handler
// without a store gets past the address check and stops only at the store.
func TestCreateOrg_GoesOnWithAServedDomain(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("the order did not reach the store: a served domain was refused")
		}
	}()
	rec := createOrgWith(t, &Handler{Pool: testPool, Offer: soldOffer(t)}, `{"slug":"acme","name":"Acme","plan_id":"s","parent_domain":".rest.example"}`)
	t.Logf("answer %d: %s", rec.Code, rec.Body.String())
}

// TestAddressRefusal_OnlyBeforeThePayment: the pool may shrink, and a name may
// become the platform's, between the order and its payment; an Organization that has its address keeps it.
func TestAddressRefusal_OnlyBeforeThePayment(t *testing.T) {
	h := &Handler{Pool: testPool, SovereignFQDN: "north.rest.example"}
	for _, tc := range []struct {
		status, slug, domain string
		refused              bool
	}{
		{statusPendingPayment, "acme", "works.example", true},
		{statusPendingPayment, "acme", "rest.example", false},
		{statusPendingPayment, "acme", "", false},
		{statusPendingPayment, "docs", "rest.example", true},
		{statusPendingPayment, "north", "rest.example", true},
		{"active", "acme", "works.example", false},
		{"active", "docs", "rest.example", false},
	} {
		got := h.addressRefusal(&store.Tenant{Status: tc.status, Slug: tc.slug, ParentDomain: tc.domain})
		if (got != "") != tc.refused {
			t.Errorf("status %q, %q under %q: refusal %q, want refused=%v", tc.status, tc.slug, tc.domain, got, tc.refused)
		}
	}
	if got := (&Handler{}).addressRefusal(&store.Tenant{Status: statusPendingPayment, Slug: "acme"}); got == "" {
		t.Error("an unpaid order without a domain, where none is offered, can be paid")
	}
}
