package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// saysOrdered asserts the refusal of a purchase that already has an order and
// returns the order it names.
func (s *keyShop) saysOrdered(rec *httptest.ResponseRecorder, tenant string) string {
	s.Helper()
	var body struct {
		Code     string `json:"code"`
		OrderID  string `json:"order_id"`
		TenantID string `json:"tenant_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusConflict || body.Code != "already-ordered" || body.OrderID == "" || body.TenantID != tenant {
		s.Fatalf("status %d %s, want 409 already-ordered with the order of %s", rec.Code, rec.Body, tenant)
	}
	return body.OrderID
}

// A second device, or a browser whose storage was cleared, has neither the key
// nor the Organization of the first sending.
func TestSamePurchase_SecondDevice_OneOrderOneDebit(t *testing.T) {
	s := newKeyShop(t)
	if rec := s.post("device-1", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	second := s.post("device-2", xlFor("org-b"))
	s.paid(1)
	s.saysOrdered(second, "org-a")
}

// Two tabs that send within seconds: each with its own key and Organization.
func TestSamePurchase_TwoTabsAtOnce_OneOrderOneDebit(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	orgs := []string{"org-a", "org-b"}
	recs := s.atOnce(20, func(i int) *http.Request {
		return s.request(fmt.Sprintf("tab-%d", i), s.user, xlFor(orgs[i%2]))
	})
	n := map[int]int{}
	for _, r := range recs {
		n[r.Code]++
	}
	s.paid(1)
	if n[http.StatusOK] != 1 || n[http.StatusConflict] != 19 {
		t.Errorf("statuses %v, want one 200 and nineteen 409", n)
	}
}

// The order in which a cart was filled, a list sent empty or not at all, and a
// default that is named or left out do not make another purchase.
func TestSamePurchase_IsTheContentNotItsSpelling(t *testing.T) {
	s := newKeyShop(t)
	first := xlFor("org-a")
	first.Apps = []string{"app-1", "app-2"}
	if rec := s.post("k1", first); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	again := xlFor("org-b")
	again.Apps = []string{"app-2", "app-1", "app-1"}
	again.Addons = []string{}
	again.Topology = "single-region"
	s.saysOrdered(s.post("k2", again), "org-a")
	s.paid(1)
}

// Another purchase needs no consent.
func TestSamePurchase_AnotherPurchaseGoesThrough(t *testing.T) {
	s := newKeyShop(t)
	other := xlFor("org-b")
	other.Apps = []string{"app-1"}
	for i, req := range []checkoutRequest{xlFor("org-a"), other} {
		if rec := s.post(fmt.Sprintf("k%d", i), req); rec.Code != http.StatusOK {
			t.Fatalf("status %d %s", rec.Code, rec.Body)
		}
	}
	s.paid(2)
}

// The customer saw the open order and wants one more: the request names it.
// Two tabs that both consent beside the same order make one more, not two.
func TestSamePurchase_OneMoreWhenTheCustomerWantsIt(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	seen := s.saysOrdered(s.post("k2", xlFor("org-b")), "org-a")

	more := xlFor("org-b")
	more.BesidesOrder = seen
	answer := s.post("k3", more)
	if answer.Code != http.StatusOK {
		t.Fatalf("status %d %s", answer.Code, answer.Body)
	}
	s.paid(2)
	s.sameAnswer(answer, s.post("k3", more))
	if next := s.saysOrdered(s.post("k4", more), "org-b"); next == seen {
		t.Errorf("the refusal names the order already seen, %s", seen)
	}
	s.paid(2)
}

// An Organization is ordered once, whatever the second cart holds.
func TestSamePurchase_OneOrganizationIsOrderedOnce(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	other := xlFor("org-a")
	other.Apps = []string{"app-1"}
	seen := s.saysOrdered(s.post("k2", other), "org-a")
	other.BesidesOrder = seen // one more is an order for another Organization
	s.saysOrdered(s.post("k3", other), "org-a")
	s.paid(1)
}

// asked is the question a client sends before it creates an Organization.
func asked(besides string) checkoutRequest {
	return checkoutRequest{PlanID: "xl", AsksOnly: true, BesidesOrder: besides}
}

func (s *keyShop) saysNew(rec *httptest.ResponseRecorder) {
	s.Helper()
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"already_ordered":false}` {
		s.Errorf("%d %s, want 200 and not ordered", rec.Code, rec.Body)
	}
}

// A client asks before it creates an Organization. The question orders nothing,
// keeps nothing and does not use up the customer's checkout attempts.
func TestSamePurchase_IsAskedBeforeAnOrganizationExists(t *testing.T) {
	s := newKeyShop(t)
	s.saysNew(s.post("", asked("")))
	s.post("k1", xlFor("org-a"))
	var seen string
	for range 2 * globalCheckoutRateLimiter.max {
		seen = s.saysOrdered(s.post("", asked("")), "org-a")
	}
	s.saysNew(s.post("", asked(seen)))
	other := asked("")
	other.PlanID = "m"
	s.saysNew(s.post("", other))
	s.paid(1)

	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request("", "somebody-new", asked("")))
	s.saysNew(rec)
	var customers, keys int
	s.scan(&customers, `SELECT count(*) FROM customers`)
	s.scan(&keys, `SELECT count(*) FROM checkout_keys`)
	if customers != 1 || keys != 1 {
		t.Errorf("customers %d, keys %d after the questions, want 1 and 1", customers, keys)
	}
}

// The refusal keeps the voucher and the key: nothing is written.
func TestSamePurchase_RefusalWritesNothing(t *testing.T) {
	s := newKeyShop(t)
	s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('WELCOME', 14, true, 5)`)
	s.post("k1", xlFor("org-a"))
	again := xlFor("org-b")
	again.PromoCode = "WELCOME"
	s.saysOrdered(s.post("k2", again), "org-a")
	var used, keys int
	s.scan(&used, `SELECT times_redeemed FROM promo_codes WHERE code = 'WELCOME'`)
	s.scan(&keys, `SELECT count(*) FROM checkout_keys`)
	if used != 0 || keys != 1 {
		t.Errorf("times_redeemed %d, keys %d, want 0 and 1", used, keys)
	}
}
