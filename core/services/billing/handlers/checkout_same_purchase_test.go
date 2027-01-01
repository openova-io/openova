package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

// A customer orders an Organization once, whatever the second cart holds.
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

// colleague makes a second person with credit of his own an owner of org-a, of
// which the customer is an owner too, and of org-d, which is his alone.
func (s *keyShop) colleague() string {
	s.Helper()
	srv, launches := tenantStandIn(s.T, map[string]map[string]string{
		"org-a": {s.user: "owner", s.stranger: "owner"},
		"org-b": {s.user: "owner"},
		"org-d": {s.stranger: "owner"},
	})
	s.h.TenantURL, s.launches = srv.URL, launches
	s.exec(`INSERT INTO customers (user_id, tenant_id, email) VALUES ($1, 'org-d', $2)`, s.stranger, s.stranger+"@example.com")
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason)
	        SELECT id, 100, 100000000, 'test-credit' FROM customers WHERE user_id = $1`, s.stranger)
	return s.stranger
}

func (s *keyShop) postAs(user, key string, req checkoutRequest) *httptest.ResponseRecorder {
	s.Helper()
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request(key, user, req))
	return rec
}

// An Organization is paid once, whoever of its people orders: the second member
// is shown the first one's order, whatever his own cart holds, and pays nothing.
func TestSamePurchase_SecondMember_OrganizationIsPaidOnce(t *testing.T) {
	s := newKeyShop(t)
	other := s.colleague()
	s.post("k1", xlFor("org-a"))
	var placed string
	s.scan(&placed, `SELECT id FROM orders`)

	if seen := s.saysOrdered(s.postAs(other, "k2", xlFor("org-a")), "org-a"); seen != placed {
		t.Errorf("the second member is shown order %s, want %s", seen, placed)
	}
	differs := xlFor("org-a")
	differs.Apps, differs.BesidesOrder = []string{"app-1"}, placed
	s.saysOrdered(s.postAs(other, "k3", differs), "org-a")
	s.paid(1)
}

// Two members who order for one Organization within the same second hold two
// different customer rows; the Organization makes the second wait for the first.
func TestSamePurchase_TwoMembersAtOnce_OneOrderOneDebit(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	users := []string{s.user, s.colleague()}
	recs := s.atOnce(20, func(i int) *http.Request {
		return s.request(fmt.Sprintf("member-%d", i), users[i%2], xlFor("org-a"))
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

// What a colleague bought for other Organizations is his own: it is not named,
// and it does not stand in the way of the same purchase for another Organization.
func TestSamePurchase_AColleaguesOtherOrdersAreHisOwn(t *testing.T) {
	s := newKeyShop(t)
	other := s.colleague()
	if rec := s.postAs(other, "k1", xlFor("org-d")); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	s.saysNew(s.post("", asked("")))
	if rec := s.post("k2", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("the same purchase for another Organization: %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
	var theirs string
	s.scan(&theirs, `SELECT id FROM orders WHERE tenant_id = 'org-d'`)
	refused := s.post("k3", xlFor("org-a"))
	s.saysOrdered(refused, "org-a")
	if strings.Contains(refused.Body.String(), theirs) || strings.Contains(refused.Body.String(), "org-d") {
		t.Errorf("the answer names the colleague's other order: %s", refused.Body)
	}
}

// The second member who wants the purchase for an Organization of his own gets
// it, also after he was shown the first member's order.
func TestSamePurchase_SecondMemberOrdersForHisOwnOrganization(t *testing.T) {
	s := newKeyShop(t)
	other := s.colleague()
	s.post("k1", xlFor("org-a"))
	own := xlFor("org-d")
	own.BesidesOrder = s.saysOrdered(s.postAs(other, "k2", xlFor("org-a")), "org-a")
	if rec := s.postAs(other, "k3", own); rec.Code != http.StatusOK {
		t.Fatalf("a wanted purchase: %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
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

// An order without an Organization is only its own customer's: another one who
// asks before he has an Organization is not told of it.
func TestSamePurchase_NoOrganizationIsNotACommonOne(t *testing.T) {
	s := newKeyShop(t)
	other := s.colleague()
	s.postAs(other, "k1", xlFor("org-d"))
	s.exec(`UPDATE orders SET tenant_id = ''`)
	s.paid(1)
	s.saysNew(s.post("", asked("")))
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

// deleted deletes an Organization and lets billing handle the event.
func (s *keyShop) deleted(tenant string) {
	s.Helper()
	s.status[tenant] = answers(http.StatusOK, `{"status":"deleted"}`)
	s.reportedDeleted(tenant)
}

// reportedDeleted delivers the event of a deletion.
func (s *keyShop) reportedDeleted(tenant string) {
	s.Helper()
	c := &TenantConsumer{Store: s.h.Store}
	if err := c.handleTenantDeleted(context.Background(), mkTenantDeletedEvent(tenant, tenant)); err != nil {
		s.Fatal(err)
	}
}

// oneMore orders the purchase for org-a and then, on purpose, for org-b.
func (s *keyShop) oneMore() (first, second string) {
	s.Helper()
	s.post("k1", xlFor("org-a"))
	first = s.saysOrdered(s.post("k2", xlFor("org-b")), "org-a")
	more := xlFor("org-b")
	more.BesidesOrder = first
	if rec := s.post("k3", more); rec.Code != http.StatusOK {
		s.Fatalf("one more: status %d %s", rec.Code, rec.Body)
	}
	return first, s.saysOrdered(s.post("k4", xlFor("org-c")), "org-b")
}

// The newest order went with its Organization and an older one lives: the
// customer still has the purchase, so the older order is named, also to a client
// that consents beside the newest one.
func TestSamePurchase_NamesTheOrderThatStillLives(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	first, second := s.oneMore()
	s.deleted("org-b")
	s.deleted("org-b") // delivered at least once
	for i, besides := range []string{second, ""} {
		more := xlFor("org-c")
		more.BesidesOrder = besides
		rec := s.post(fmt.Sprintf("device-%d", i), more)
		s.paid(2)
		if got := s.saysOrdered(rec, "org-a"); got != first {
			t.Errorf("the checkout beside %q names %s, want %s", besides, got, first)
		}
		if got := s.saysOrdered(s.post("", asked(besides)), "org-a"); got != first {
			t.Errorf("the question beside %q names %s, want %s", besides, got, first)
		}
	}
	// Shown the order that lives, the customer may still want one more.
	more := xlFor("org-c")
	more.BesidesOrder = first
	if rec := s.post("on-purpose", more); rec.Code != http.StatusOK {
		t.Errorf("one more beside the living order: status %d %s", rec.Code, rec.Body)
	}
	s.paid(3)
}

// With no Organization of the purchase left there is nothing to go back to: the
// customer orders again without a consent. The deleted Organization itself gets
// no second order.
func TestSamePurchase_OfADeletedOrganizationIsOrderedAgain(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	s.deleted("org-a")
	s.saysOrdered(s.post("k2", xlFor("org-a")), "org-a")
	s.paid(1)
	s.saysNew(s.post("", asked("")))
	if rec := s.post("k3", xlFor("org-b")); rec.Code != http.StatusOK {
		t.Errorf("status %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
}

// Billing may not know of a deletion yet. The refusal therefore also lists the
// older orders of the purchase, newest first, for a client that knows better.
func TestSamePurchase_ListsTheOlderOrders(t *testing.T) {
	s := newKeyShop(t)
	first, _ := s.oneMore()
	var body struct {
		Older []struct {
			OrderID  string `json:"order_id"`
			TenantID string `json:"tenant_id"`
		} `json:"older"`
	}
	rec := s.post("", asked(""))
	s.saysOrdered(rec, "org-b")
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Older) != 1 || body.Older[0].OrderID != first || body.Older[0].TenantID != "org-a" {
		t.Errorf("older = %+v, want the one order %s of org-a", body.Older, first)
	}
	// Nobody was asked about an Organization that was never reported deleted.
	if living := livingIn(t, rec); len(living) != 0 {
		t.Errorf("living = %q, want none", living)
	}
}

func livingIn(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var body struct {
		Living []string `json:"living"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Living
}

// An Organization that was deleted and set back to active still has its order: a
// repeat of the purchase finds it, also when the event of the deletion comes
// again after the restore, and a second one needs the customer's own word.
func TestSamePurchase_OfARestoredOrganizationIsNotPaidAgain(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	s.deleted("org-a")
	s.status["org-a"] = answers(http.StatusOK, `{"status":"active"}`)
	repeat := s.post("k2", xlFor("org-b"))
	s.paid(1)
	seen := s.saysOrdered(repeat, "org-a")
	question := s.post("", asked(""))
	s.saysOrdered(question, "org-a")
	// The storefront orders one more by itself for an Organization its own list
	// misses, unless this answer says that it exists.
	for name, rec := range map[string]*httptest.ResponseRecorder{"order": repeat, "question": question} {
		if living := livingIn(t, rec); !slices.Equal(living, []string{"org-a"}) {
			t.Errorf("%s: living = %q, want org-a", name, living)
		}
	}

	s.reportedDeleted("org-a")
	s.saysOrdered(s.post("k3", xlFor("org-b")), "org-a")
	s.paid(1)

	s.saysNew(s.post("", asked(seen)))
	more := xlFor("org-b")
	more.BesidesOrder = seen
	if rec := s.post("k4", more); rec.Code != http.StatusOK {
		t.Errorf("one more on purpose: status %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
}

// The row of a deleted Organization goes when its installation is removed.
func TestSamePurchase_OfARemovedOrganizationIsOrderedAgain(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	s.deleted("org-a")
	s.status["org-a"] = answers(http.StatusNotFound, `{"error":"tenant not found"}`)
	s.saysNew(s.post("", asked("")))
	if rec := s.post("k2", xlFor("org-b")); rec.Code != http.StatusOK {
		t.Errorf("status %d %s", rec.Code, rec.Body)
	}
	s.paid(2)
}

// While nobody can say whether the Organization still is deleted, the customer
// neither pays again nor is told that he has no order.
func TestSamePurchase_WithoutAnAnswerOnTheOrganizationNothingIsPaid(t *testing.T) {
	noCheckoutLimit(t)
	for name, answer := range map[string]http.HandlerFunc{
		"error":              answers(http.StatusInternalServerError, `{"error":"failed to fetch tenant"}`),
		"no status":          answers(http.StatusOK, `{"id":"org-a","subdomain":"a"}`),
		"404 of another one": answers(http.StatusNotFound, "404 page not found"),
		"not readable":       answers(http.StatusOK, "<html>"),
	} {
		t.Run(name, func(t *testing.T) {
			s := newKeyShop(t)
			s.post("k1", xlFor("org-a"))
			s.reportedDeleted("org-a")
			s.status["org-a"] = answer
			for _, rec := range []*httptest.ResponseRecorder{s.post("k2", xlFor("org-b")), s.post("", asked(""))} {
				if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), msgTenantUnavailable) {
					t.Errorf("%d %s, want 502", rec.Code, rec.Body)
				}
			}
			s.paid(1)
			// Another purchase does not depend on the answer.
			other := xlFor("org-b")
			other.Apps = []string{"app-1"}
			if rec := s.post("k3", other); rec.Code != http.StatusOK {
				t.Errorf("another purchase: status %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// A deletion that billing hears of after it asked the tenant service is not
// confirmed: the order still counts, and the customer is asked.
func TestSamePurchase_ADeletionHeardOfAfterTheQuestionStillCounts(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-c"))
	more := xlFor("org-a")
	more.BesidesOrder = s.saysOrdered(s.post("", asked("")), "org-c")
	s.post("k2", more)
	s.paid(2)
	s.reportedDeleted("org-a")
	s.status["org-a"] = func(w http.ResponseWriter, r *http.Request) {
		s.reportedDeleted("org-c")
		answers(http.StatusOK, `{"status":"deleted"}`)(w, r)
	}
	s.saysOrdered(s.post("k3", xlFor("org-b")), "org-c")
	s.paid(2)
}

// The Organization controller announces the same deletion with the slug as the
// id, on every pass of it. Billing knows an Organization by its record alone: a
// living customer keeps the purchase and the ledger.
func TestTenantDeleted_TheControllersEventMarksNoCustomer(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-a"))
	s.exec(`UPDATE customers SET tenant_id = 'org-a'`)
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason) SELECT id, 5, 5000000, 'grant' FROM customers`)
	marked := func() (n int) {
		s.scan(&n, `SELECT count(*) FROM credit_ledger WHERE status = 'tenant_deleted'`)
		return n
	}
	s.reportedDeleted("acme")
	s.reportedDeleted("acme")
	var ids int
	s.scan(&ids, `SELECT count(*) FROM deleted_organizations`)
	if marked() != 0 || ids != 1 {
		t.Errorf("%d ledger rows marked and %d ids kept after the controller's event twice, want 0 and 1", marked(), ids)
	}
	s.saysOrdered(s.post("k2", xlFor("org-b")), "org-a")
	s.reportedDeleted("org-a")
	if marked() == 0 {
		t.Error("the event of the record marks nothing: the test proves nothing")
	}
}
