package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// organizationAnswers is every answer the tenant service gives about an
// Organization before its payment (InternalGetSubdomain and paymentRefusal in
// core/services/tenant/handlers), and what a checkout makes of it. "Try again"
// (503) stands only where the service did not answer about the Organization.
var organizationAnswers = []struct {
	name   string
	answer http.HandlerFunc
	status int
	says   string
}{
	{"waits for its payment", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"pending_payment","address_refusal":"","payment_refusal":""}`),
		http.StatusOK, `"paid_by_credit":true`},
	{"waits, its address cannot be made", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"pending_payment","address_refusal":"Choose another name.","payment_refusal":""}`),
		http.StatusUnprocessableEntity, "Choose another name. Nothing was charged."},
	{"waits, it has no address", answers(http.StatusOK, `{"id":"o","subdomain":"","status":"pending_payment","address_refusal":"","payment_refusal":""}`),
		http.StatusUnprocessableEntity, organizationWithoutAddress},
	{"provisioning", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"provisioning","payment_refusal":"This order is already paid."}`),
		http.StatusConflict, "This order is already paid. Nothing was charged now."},
	{"active", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"active","payment_refusal":"This Organization is already set up; there is nothing to pay."}`),
		http.StatusConflict, "already set up; there is nothing to pay. Nothing was charged now."},
	{"failed", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"failed","payment_refusal":"This order is already paid."}`),
		http.StatusConflict, "This order is already paid. Nothing was charged now."},
	{"suspended", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"suspended","payment_refusal":"This order is already paid."}`),
		http.StatusConflict, "This order is already paid. Nothing was charged now."},
	{"suspended, without its address", answers(http.StatusOK, `{"id":"o","status":"suspended","payment_refusal":"This order is already paid."}`),
		http.StatusConflict, "This order is already paid. Nothing was charged now."},
	{"deleted", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"deleted","payment_refusal":"This Organization was deleted."}`),
		http.StatusConflict, "This Organization was deleted. Nothing was charged now."},
	{"deleted, only the state is said", answers(http.StatusOK, `{"status":"deleted"}`),
		http.StatusConflict, organizationGone},
	{"deleted, its address is still said", answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"deleted"}`),
		http.StatusConflict, organizationGone},
	{"unknown", answers(http.StatusNotFound, `{"error":"tenant not found"}`),
		http.StatusConflict, organizationGone},
	{"the service fails", answers(http.StatusInternalServerError, `{"error":"failed to fetch tenant"}`),
		http.StatusServiceUnavailable, "try again in a moment"},
	{"the answer does not read", answers(http.StatusOK, `<html>`),
		http.StatusServiceUnavailable, "try again in a moment"},
	{"the answer is not about an Organization", answers(http.StatusOK, `{}`),
		http.StatusServiceUnavailable, "try again in a moment"},
	{"no answer at all", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		http.StatusServiceUnavailable, "try again in a moment"},
}

// The first order for an Organization in each state, on a real database: only
// the one that waits for its payment is paid.
func TestCheckout_EveryStateOfTheOrganization(t *testing.T) {
	for _, tc := range organizationAnswers {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			s.status["org-a"] = tc.answer
			rec := s.post("k1", xlFor("org-a"))
			var said map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &said); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("%d %s, want %d that says %q", rec.Code, rec.Body, tc.status, tc.says)
			}
			if tc.status == http.StatusOK {
				s.paid(1)
			} else {
				s.paid(0)
			}
		})
	}
}

// The customer paid, and the Organization then got into each state. His second
// tab never pays again, whatever the state; and the first one, which repeats its
// own request, always gets its order and is never told to try again.
func TestCheckout_APaidOrganizationInEveryState(t *testing.T) {
	noCheckoutLimit(t)
	for _, tc := range organizationAnswers {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			first := s.post("k1", xlFor("org-a"))
			s.status["org-a"] = tc.answer
			second := s.post("k2", xlFor("org-a"))
			switch {
			case tc.status == http.StatusOK, strings.HasPrefix(tc.name, "deleted, "):
				s.saysOrdered(second, "org-a")
			case second.Code != tc.status || !strings.Contains(second.Body.String(), tc.says):
				t.Errorf("%d %s, want %d that says %q", second.Code, second.Body, tc.status, tc.says)
			}
			s.sameAnswer(first, s.post("k1", xlFor("org-a")))
			s.paid(1)
		})
	}
}

// A deleted Organization of a customer who has the same purchase elsewhere: he
// is shown the order he still has, and one that was deleted with its
// Organization is not named.
func TestCheckout_ADeletedOrganizationNamesTheOrderThatLives(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-b"))
	s.status["org-a"] = answers(http.StatusOK, `{"status":"deleted"}`)
	s.saysOrdered(s.post("k2", xlFor("org-a")), "org-b")
	s.deleted("org-b")
	if rec := s.post("k3", xlFor("org-a")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), organizationGone) {
		t.Errorf("%d %s, want 409 that the Organization is gone", rec.Code, rec.Body)
	}
	s.status["org-b"] = answers(http.StatusInternalServerError, `{"error":"failed to fetch tenant"}`)
	if rec := s.post("k4", xlFor("org-a")); rec.Code != http.StatusBadGateway {
		t.Errorf("%d %s, want 502 while nobody can say it", rec.Code, rec.Body)
	}
	s.paid(1)
}

// The record of the Organization has waited too long for its payment. Billing
// holds the order as paid: the customer reads that, never that he shall order
// again. An order that was not paid is late, and when the orders cannot be read
// nobody tells him either.
func TestCheckout_AnOrderThatWaitedTooLong(t *testing.T) {
	late := answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"pending_payment","payment_refusal":"This order waited too long for its payment. Please place it again."}`)
	s := newKeyShop(t)
	s.status["org-a"] = late
	if rec := s.post("k1", xlFor("org-a")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "waited too long for its payment. Please place it again. Nothing was charged now.") {
		t.Errorf("not paid: %d %s", rec.Code, rec.Body)
	}
	s.paid(0)
	s.status["org-a"] = answers(http.StatusOK, `{"id":"o","subdomain":"acme","status":"pending_payment"}`)
	s.post("k2", xlFor("org-a"))
	s.paid(1)
	s.status["org-a"] = late
	if rec := s.post("k3", xlFor("org-a")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), orderAlreadyPaid+nothingChargedNow) {
		t.Errorf("paid: %d %s", rec.Code, rec.Body)
	}
	s.paid(1)
	s.exec(`ALTER TABLE orders RENAME TO orders_away`)
	if refusal := s.h.lateRefusal(context.Background(), "org-a", "late"); refusal.status != http.StatusServiceUnavailable || refusal.code != orderUnchecked {
		t.Errorf("the orders cannot be read: %+v; want 503", refusal)
	}
	s.exec(`ALTER TABLE orders_away RENAME TO orders`)
}
