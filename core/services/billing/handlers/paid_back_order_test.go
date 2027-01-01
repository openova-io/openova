package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

// paidBackAs reads what became of the money of org's order.
func (s *payBackShop) paidBackAs(user, role, org string) (int, map[string]any, string) {
	s.Helper()
	r := httptest.NewRequest(http.MethodGet, "/billing/tenants/"+org+"/paid-back", nil)
	r = r.WithContext(middleware.WithClaims(r.Context(), jwt.MapClaims{"sub": user, "role": role}))
	w := httptest.NewRecorder()
	s.h.Routes().ServeHTTP(w, r)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body, w.Body.String()
}

// The customer whose order was paid back reads the amount, the reason and the
// time. Nobody else learns of it, and nobody reads who decided it.
func TestPaidBackOrder(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	var buyer string
	s.scan(&buyer, `SELECT user_id FROM customers c JOIN orders o ON o.customer_id = c.id`)
	if code, _, body := s.paidBackAs(buyer, "member", "org-a"); code != http.StatusNotFound {
		t.Fatalf("before the pay-back: %d %s, want 404", code, body)
	}
	if code, _, body := s.ask(); code != http.StatusOK {
		t.Fatalf("the pay-back: %d %s", code, body)
	}
	for _, who := range [][2]string{{buyer, "member"}, {"admin-1", "superadmin"}} {
		code, got, body := s.paidBackAs(who[0], who[1], "org-a")
		if code != http.StatusOK || got["order_id"] != s.order || got["amount_micro_omr"] != 13_990_000.0 || got["currency"] != "OMR" ||
			got["reason"] != "the setup failed twice" {
			t.Errorf("%s: %d %s", who[1], code, body)
		}
		if at, err := time.Parse(time.RFC3339, fmt.Sprint(got["paid_at"])); err != nil || time.Since(at) > time.Hour {
			t.Errorf("%s: paid at %v", who[1], got["paid_at"])
		}
		if strings.Contains(body, "admin-1") || strings.Contains(body, "customer") {
			t.Errorf("%s reads who: %s", who[1], body)
		}
	}
	s.exec(`INSERT INTO customers (tenant_id, user_id, email) VALUES ('org-other', 'user-other', 'other@example.com')`)
	for _, other := range [][3]string{{"somebody", "member", "org-a"}, {"user-other", "member", "org-a"}, {"", "", "org-a"}, {buyer, "member", "org-b"}} {
		if code, _, body := s.paidBackAs(other[0], other[1], other[2]); code != http.StatusNotFound || strings.Contains(body, "setup") {
			t.Errorf("%v: %d %s, want 404", other, code, body)
		}
	}
	// An order of the same Organization that is paid: nothing to say about the old one.
	s.exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, amount_baisa, status) SELECT customer_id, tenant_id, plan_id, amount_omr, amount_baisa, 'completed' FROM orders`)
	if code, _, body := s.paidBackAs(buyer, "member", "org-a"); code != http.StatusNotFound {
		t.Errorf("with a paid order: %d %s, want 404", code, body)
	}
}

// Asked for, and the money has not moved: the customer reads that it is on its way.
func TestPaidBackOrder_TheMoneyIsOnItsWay(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	var buyer string
	s.scan(&buyer, `SELECT user_id FROM customers c JOIN orders o ON o.customer_id = c.id`)
	s.exec(`INSERT INTO order_pay_backs (order_id, requested_by, reason) SELECT id, 'admin-1', 'begun' FROM orders`)
	code, got, body := s.paidBackAs(buyer, "member", "org-a")
	if code != http.StatusOK || got["paid_at"] != nil || got["reason"] != "begun" || got["requested_at"] == nil {
		t.Errorf("%d %s, want the record without a time of payment", code, body)
	}
	s.ended = true
}

// What the customer reads when the catalog does not answer is about the
// applications, and no answer to him speaks of a key.
func TestCheckout_TheReasonIsTheRealOne(t *testing.T) {
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		says   string
	}{
		"the catalog does not answer":  {answers(http.StatusBadGateway, `{"error":"The applications cannot be checked right now. Please try again."}`), "The list of applications cannot be read just now"},
		"the caller cannot be checked": {answers(http.StatusBadGateway, `{"error":"caller-check-failed"}`), "Your order could not be checked just now."},
		"a gateway answered":           {answers(http.StatusBadGateway, `<html>`), "Your order could not be checked just now."},
		"an empty answer":              {answers(http.StatusOK, ``), "Your order could not be checked just now."},
	} {
		t.Run(name, func(t *testing.T) {
			s := newKeyShop(t)
			s.status["org-a"] = c.answer
			rec := s.post("k1", xlFor("org-a"))
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), c.says) ||
				!strings.Contains(rec.Body.String(), "Nothing was charged.") || !strings.Contains(rec.Body.String(), `"code":"order-unchecked"`) || strings.Contains(strings.ToLower(rec.Body.String()), "address") {
				t.Errorf("%d %s, want 503 %q", rec.Code, rec.Body, c.says)
			}
			s.debited(0)
			s.status["org-a"] = answers(http.StatusOK, `{"subdomain":"acme","status":"pending_payment"}`)
			if rec := s.post("k1", xlFor("org-a")); rec.Code != http.StatusOK {
				t.Errorf("the same order again: %d %s", rec.Code, rec.Body)
			}
			s.debited(1)
			// The key names another order now.
			other := xlFor("org-a")
			other.Addons = []string{"addon.other"}
			if rec := s.post("k1", other); rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "Key") ||
				!strings.Contains(rec.Body.String(), `"idempotency-key-reused"`) {
				t.Errorf("another order under the key: %d %s", rec.Code, rec.Body)
			}
		})
	}
}
