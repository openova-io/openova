package handlers

// order_change_test.go: an order that changes an Organization that runs is put
// to that Organization's own service before anything is debited, it is paid once,
// and the next one waits until it is applied. On a real database.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// changeShop is a keyShop whose Organization org-a runs: its service judges the
// changes and takes the settled ones.
type changeShop struct {
	*keyShop
	mu sync.Mutex
	// judge answers the question before the debit; nil is the yes.
	judge http.HandlerFunc
	// launch answers the offer of a settled order; nil applies it.
	launch http.HandlerFunc
	// withdraw answers the question whether a change goes back; withdrawals
	// counts the ones that were asked to do it.
	withdraw    http.HandlerFunc
	withdrawals int
	// applied is the order the Organization's record names.
	applied string
	asked   []map[string]any
	bearers []string
	offers  []map[string]any
}

func newChangeShop(t *testing.T) *changeShop {
	t.Helper()
	s := &changeShop{keyShop: newKeyShop(t), applied: "order-of-the-creation"}
	members, err := url.Parse(s.h.TenantURL)
	if err != nil {
		t.Fatal(err)
	}
	rest := httputil.NewSingleHostReverseProxy(members)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		check := r.URL.Path == "/tenant/orgs/org-a/order-check"
		if offer := strings.HasSuffix(r.URL.Path, "/launch"); check || offer {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			s.mu.Lock()
			defer s.mu.Unlock()
			answer := s.judge
			if check {
				s.asked, s.bearers = append(s.asked, body), append(s.bearers, r.Header.Get("Authorization"))
			} else {
				s.offers, answer = append(s.offers, body), s.launch
				s.launches.Add(1)
			}
			if answer != nil {
				answer(w, r)
				return
			}
			if !check {
				s.applied, _ = body["order_id"].(string)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": map[bool]string{true: "ok", false: "active"}[check],
				"order_id": s.applied, "slug": "acme"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/tenant/internal/tenants/org-a/orders/") && strings.HasSuffix(r.URL.Path, "/withdraw") {
			s.mu.Lock()
			defer s.mu.Unlock()
			if r.Method == http.MethodPost {
				s.withdrawals++
			}
			s.withdraw(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.h.TenantURL = srv.URL
	return s
}

// set changes what the Organization's service does.
func (s *changeShop) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func toXL(giveUp ...string) checkoutRequest {
	return checkoutRequest{PlanID: "xl", TenantID: "org-a", Apps: []string{"blog"}, Change: &orderChange{RemoveApps: giveUp}}
}

func (s *changeShop) ordered(rec *httptest.ResponseRecorder) string {
	s.Helper()
	var got checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.OrderID == "" {
		s.Fatalf("answered %d %s, want a paid order", rec.Code, rec.Body)
	}
	return got.OrderID
}

func (s *changeShop) pending(rec *httptest.ResponseRecorder) {
	s.Helper()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"order-pending"`) {
		s.Errorf("answered %d %s, want 409 order-pending", rec.Code, rec.Body)
	}
}

// debited asserts how many orders were paid, each the whole price of plan XL.
func (s *changeShop) debited(orders int) {
	s.Helper()
	var got, micro int64
	s.scan(&got, `SELECT count(*) FROM orders`)
	s.scan(&micro, `SELECT COALESCE(-SUM(amount_omr::bigint * 1000000 + amount_micro_omr), 0) FROM credit_ledger WHERE reason = 'order-payment'`)
	if got != int64(orders) || micro != int64(orders)*13_990_000 {
		s.Errorf("%d orders and %d micro-OMR debited, want %d and %d", got, micro, orders, orders*13_990_000)
	}
}

func (s *changeShop) sweep() {
	(&SettlementLaunchReconciler{Store: s.h.Store, Launcher: s.h}).Sweep(context.Background())
}

// as sends the change as another person.
func (s *changeShop) as(user, key string) *httptest.ResponseRecorder {
	s.Helper()
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request(key, user, toXL()))
	return rec
}

func TestChangeOrder_ARefusalTouchesNoMoney(t *testing.T) {
	const tryAgain = "no order was placed"
	for _, tc := range []struct {
		name, answer string
		status, want int
		says         string
	}{
		{"not signed in", `{"error":"invalid token"}`, 401, 401, "sign in again"},
		{"no right to order", `{"error":"owner role required"}`, 403, 403, "only an owner"},
		{"no such Organization reads the same", `{"error":"organization not found"}`, 404, 403, "only an owner"},
		{"a smaller plan", `{"error":"plan-smaller","message":"Plan S is smaller than plan M."}`, 409, 409, "Plan S is smaller"},
		{"an unknown Application", `{"error":"app-unknown","message":"No such Application: x"}`, 422, 422, "app-unknown"},
		{"a refusal that is no JSON", `<html>`, 409, 502, tryAgain},
		{"a yes without the address", `{"status":"ok","order_id":"o"}`, 200, 502, tryAgain},
		{"a yes that is no JSON", `<html>`, 200, 502, tryAgain},
		{"the service fails", `{}`, 500, 502, tryAgain},
		{"a service without the route", ``, 405, 502, tryAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newChangeShop(t)
			s.judge = answers(tc.status, tc.answer)
			rec := s.post("key-1", toXL())
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("answered %d %s, want %d with %q", rec.Code, rec.Body, tc.want, tc.says)
			}
			s.paid(0)
		})
	}
	// The Organization changed between the two questions.
	t.Run("refused directly before the debit", func(t *testing.T) {
		s := newChangeShop(t)
		s.judge = func(w http.ResponseWriter, r *http.Request) {
			if len(s.asked) > 1 {
				answers(409, `{"error":"plan-smaller"}`)(w, r)
				return
			}
			answers(200, `{"status":"ok","order_id":"order-of-the-creation","slug":"acme"}`)(w, r)
		}
		if rec := s.post("key-1", toXL()); rec.Code != http.StatusConflict {
			t.Errorf("answered %d %s, want 409", rec.Code, rec.Body)
		}
		s.paid(0)
	})
}

// The answer of a paid change says what was bought, and the Organization and the
// event get exactly that, with the order, its time and what is given up.
func TestChangeOrder_IsHandedOverWhole(t *testing.T) {
	s := newChangeShop(t)
	id := s.ordered(s.post("key-1", toXL("wiki")))
	s.paid(1)
	s.debited(1)

	change := map[string]any{"remove_apps": []any{"wiki"}}
	for i, asked := range s.asked {
		if s.bearers[i] != bearerOf(s.user) || asked["package_sku"] != "plan.xl" ||
			!reflect.DeepEqual(asked["apps"], []any{"blog"}) || !reflect.DeepEqual(asked["change"], change) {
			t.Errorf("question %d was asked as %q: %v", i, s.bearers[i], asked)
		}
	}
	if len(s.asked) != 2 {
		t.Errorf("%d questions, want one before the customer's row and one before the debit", len(s.asked))
	}
	offer := s.offers[0]
	if offer["order_id"] != id || offer["ordered_at"] == nil || offer["package_sku"] != "plan.xl" || !reflect.DeepEqual(offer["change"], change) {
		t.Errorf("the Organization was offered %v", offer)
	}
	var raw []byte
	s.scan(&raw, `SELECT payload FROM event_outbox WHERE subject = $1`, store.OrderPlacedSubject)
	for _, want := range []string{id, `"acme"`, `"wiki"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("order.placed names no %s: %s", want, raw)
		}
	}
	var state string
	s.scan(&state, `SELECT launch_state FROM orders`)
	if state != store.LaunchDone {
		t.Errorf("the applied order is %q, want it closed", state)
	}
}

// While a paid change is not applied, neither the same request again (its answer
// was lost), nor one after a reload, nor another owner pays for a second one.
func TestChangeOrder_TheNextOneWaitsUntilItIsApplied(t *testing.T) {
	s := newChangeShop(t)
	s.exec(`INSERT INTO customers (user_id, tenant_id, email) VALUES ($1, 'org-a', 'other@example.com')`, s.stranger)
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, reason) SELECT id, 100, 'test-credit' FROM customers WHERE user_id = $1`, s.stranger)
	s.launch = answers(http.StatusServiceUnavailable, `{"error":"try again"}`)

	first := s.post("key-1", toXL())
	id := s.ordered(first)
	s.sameAnswer(first, s.post("key-1", toXL()))
	s.pending(s.post("key-2", toXL()))
	s.pending(s.as(s.stranger, "key-3"))
	s.debited(1)

	// However long it takes.
	s.exec(`UPDATE orders SET created_at = now() - interval '3 days'`)
	s.pending(s.as(s.stranger, "key-4"))
	s.debited(1)

	// A record that names no order is older than the field: a paid order of the
	// last day holds the next one back, an older one is taken as applied.
	s.set(func() { s.applied = "" })
	s.exec(`UPDATE orders SET created_at = now() - interval '23 hours'`)
	s.pending(s.as(s.stranger, "key-5"))

	s.set(func() { s.launch = nil })
	s.sweep()
	if s.applied != id {
		t.Fatalf("the sweep applied %q, want %q", s.applied, id)
	}
	s.ordered(s.as(s.stranger, "key-6"))
	s.debited(2)
}

func TestChangeOrder_TwoOwnersAtOncePayOnce(t *testing.T) {
	s := newChangeShop(t)
	s.exec(`INSERT INTO customers (user_id, tenant_id, email) VALUES ($1, 'org-a', 'other@example.com')`, s.stranger)
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, reason) SELECT id, 100, 'test-credit' FROM customers WHERE user_id = $1`, s.stranger)
	s.launch = answers(http.StatusServiceUnavailable, `{"error":"try again"}`)
	reqs := []*http.Request{s.request("key-1", s.user, toXL()), s.request("key-2", s.stranger, toXL())}
	codes := make([]int, len(reqs))
	var wg sync.WaitGroup
	for i, r := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			s.h.Checkout(rec, r)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != http.StatusOK+http.StatusConflict {
		t.Errorf("answers %v, want one 200 and one 409", codes)
	}
	s.debited(1)
}

// Only an answer that names the order says that the Organization has it: one
// that runs is no proof, and the offer of the older order closes no newer one.
func TestChangeOrder_StaysOpenUntilItsOrderIsNamed(t *testing.T) {
	s := newChangeShop(t)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"active"}`)
	id := s.ordered(s.post("key-1", toXL()))
	open := func(when string, want bool) {
		t.Helper()
		var state string
		s.scan(&state, `SELECT launch_state FROM orders WHERE id = $1`, id)
		if (state != store.LaunchDone) != want {
			t.Errorf("%s: the order is %q, want open %v", when, state, want)
		}
	}
	open("the service named no order", true)
	var older string
	s.scan(&older, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at, launch_state, same_purchase_judged)
		SELECT customer_id, tenant_id, 'm', 0, 'completed', created_at - interval '1 hour', 'waits', true FROM orders RETURNING id`)
	if err := s.h.Store.NoteLaunch(context.Background(), older, store.LaunchDone, true); err != nil {
		t.Fatal(err)
	}
	open("the older order was launched", true)
	s.set(func() { s.launch = nil })
	s.sweep()
	open("the service named it", false)
}

// While the change is on its way the order is open and nobody's concern; when it
// failed, the order is open and in the sovereign-admin's list. Neither counts as
// a launch: when the Organization is deleted first, the payment goes back.
func TestChangeOrder_AFailedChangeIsFoundAndPaidBack(t *testing.T) {
	s := newChangeShop(t)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"active","change":"applying"}`)
	s.ordered(s.post("key-1", toXL()))
	sees := func(when, want string, marked bool) {
		t.Helper()
		var state string
		var taken bool
		s.scan(&state, `SELECT launch_state FROM orders`)
		s.scan(&taken, `SELECT launch_started_at IS NOT NULL FROM orders`)
		orders, err := s.h.Store.ListRecentOrders(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if state != want || taken || orders[0].LaunchWaits != marked {
			t.Errorf("%s: %q, taken %v, marked %v; want %q, marked %v", when, state, taken, orders[0].LaunchWaits, want, marked)
		}
	}
	sees("on its way", store.LaunchStarts, false)
	s.set(func() {
		s.launch = answers(http.StatusOK, `{"launched":false,"status":"active","change":"failed","reason":"refused"}`)
	})
	s.sweep()
	sees("failed", store.LaunchWaits, true)
	s.pending(s.post("key-2", toXL()))
	s.set(func() { s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`) })
	s.sweep()
	var status string
	s.scan(&status, `SELECT status FROM orders`)
	if status != store.OrderPaidBack {
		t.Errorf("the order of a deleted Organization is %q, want it paid back", status)
	}
}

// A pay-back of its first order closes the Organization for good: nobody buys a
// change for it from its first step on. A change that is in force is not one to
// pay back.
func TestChangeOrder_AndThePayBack(t *testing.T) {
	ctx := context.Background()
	s := newChangeShop(t)
	id := s.ordered(s.post("key-1", toXL()))
	var refused *store.PayBackRefusedError
	if _, err := s.h.Store.BeginPayBack(ctx, id, "admin", "asked"); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "has the change") {
		t.Errorf("a pay-back of the change: %v, want it refused", err)
	}
	// The first order of the Organization, whose pay-back began; then it ended.
	s.exec(`UPDATE orders SET org_change = NULL, launch_state = 'waits'`)
	if _, err := s.h.Store.BeginPayBack(ctx, id, "admin", "asked"); err != nil {
		t.Fatal(err)
	}
	s.pending(s.post("key-2", toXL()))
	s.exec(`UPDATE order_pay_backs SET paid_at = now()`)
	s.exec(`UPDATE orders SET status = $1`, store.OrderPaidBack)
	s.pending(s.post("key-3", toXL()))
	s.debited(1)
}

// The Organization was deleted after the payment and before the change was
// applied: what was paid for the change comes back, once.
func TestChangeOrder_OfADeletedOrganizationIsPaidBack(t *testing.T) {
	s := newChangeShop(t)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
	s.ordered(s.post("key-1", toXL()))
	s.sweep()
	s.sweep()
	var status string
	var balance int64
	s.scan(&status, `SELECT status FROM orders`)
	s.scan(&balance, `SELECT SUM(amount_omr::bigint * 1000000 + amount_micro_omr) FROM credit_ledger`)
	if status != store.OrderPaidBack || balance != 100_000_000 {
		t.Errorf("the order is %q and the wallet holds %d, want it paid back once", status, balance)
	}
}

// The change was in force when its Organization was deleted, and billing had not
// heard of it: it is paid back. Set back, the Organization names that order, and
// the customer can buy the next change; the one after it waits for that.
func TestChangeOrder_OnePaidBackInForceHoldsNoOtherBack(t *testing.T) {
	s := newChangeShop(t)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"active","change":"applying"}`)
	id := s.ordered(s.post("key-1", toXL()))
	s.set(func() { s.applied, s.launch = id, answers(http.StatusOK, `{"launched":false,"status":"deleted"}`) })
	s.sweep()
	s.wallet("deleted", store.OrderPaidBack, 100_000_000)

	// The order the Organization was created with.
	s.exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at, launch_state, same_purchase_judged)
		SELECT customer_id, tenant_id, 'm', 0, 'completed', created_at - interval '1 hour', 'launched', true FROM orders`)
	s.set(func() { s.launch = answers(http.StatusOK, `{"launched":false,"status":"active","change":"applying"}`) })
	s.ordered(s.post("key-2", toXL()))
	s.pending(s.post("key-3", toXL()))
}

// A change that gives nothing up is still a change; an order without one stays
// what it was on every wire.
func TestOrderChangeColumn(t *testing.T) {
	if got := (*orderChange)(nil).column(); got != nil {
		t.Errorf("no change is kept as %s", got)
	}
	if got := string((&orderChange{}).column()); got != `{"remove_apps":[]}` {
		t.Errorf("an empty change is kept as %s", got)
	}
	b, _ := json.Marshal(settlementLaunchBody(&store.Order{ID: "o", TenantID: "t"}))
	if strings.Contains(string(b), "change") {
		t.Errorf("an ordinary order's launch body names a change: %s", b)
	}
}

var (
	changeFailed = answers(http.StatusOK, `{"launched":false,"status":"active","change":"failed","reason":"no right"}`)
	withdraws    = answers(http.StatusOK, `{"name":"Acme GmbH","slug":"acme","status":"active","withdraws":true,"reason":"no right"}`)
	mayComeYet   = `{"name":"Acme GmbH","slug":"acme","status":"active","withdraws":false,"refused":"the change is being tried"}`
)

// payBack is the sovereign-admin's look at a pay-back and his request of it. He
// types no name: nothing is deleted.
func (s *changeShop) payBack(id string) (payBackPreview, int, string) {
	s.Helper()
	path := "/billing/admin/orders/" + id + "/pay-back"
	var seen payBackPreview
	look := erasureCall(s.h, "sovereign-admin", http.MethodGet, path, "")
	if err := json.Unmarshal(look.Body.Bytes(), &seen); err != nil || look.Code != http.StatusOK {
		s.Fatalf("the look: %d %s", look.Code, look.Body)
	}
	w := erasureCall(s.h, "sovereign-admin", http.MethodPost, path, `{"reason":"asked"}`)
	return seen, w.Code, w.Body.String()
}

// wallet asserts what the customer has and the status of his one order.
func (s *changeShop) wallet(when, status string, want int64) {
	s.Helper()
	var got string
	var balance int64
	s.scan(&got, `SELECT status FROM orders ORDER BY created_at LIMIT 1`)
	s.scan(&balance, `SELECT SUM(amount_omr::bigint * 1000000 + amount_micro_omr) FROM credit_ledger`)
	if got != status || balance != want {
		s.Errorf("%s: the order is %q and the wallet holds %d, want %q and %d", when, got, balance, status, want)
	}
}

// A change that failed is paid back while the Organization runs on: it is
// withdrawn there first, and two requests at the same moment move the money once.
func TestChangeOrder_AFailedOneIsPaidBackAndTheOrganizationStays(t *testing.T) {
	s := newChangeShop(t)
	s.launch, s.withdraw = changeFailed, withdraws
	id := s.ordered(s.post("key-1", toXL()))

	seen, _, _ := s.payBack(id)
	if !seen.Change || seen.Deletes || seen.Refused != "" || seen.FailedFor != "no right" || seen.Organization == nil || seen.Organization.Name != "Acme GmbH" {
		t.Errorf("seen before = %+v, want a change that goes back and no deletion", seen)
	}
	s.wallet("paid back", store.OrderPaidBack, 100_000_000)
	if s.withdrawals != 1 {
		t.Errorf("%d withdrawals, want 1", s.withdrawals)
	}
	if _, code, body := s.payBack(id); code != http.StatusOK {
		t.Errorf("a repeat: %d %s", code, body)
	}
	offers := len(s.offers)
	s.sweep()
	s.wallet("asked again", store.OrderPaidBack, 100_000_000)
	if len(s.offers) != offers {
		t.Error("an order that is paid back was offered")
	}
}

func TestChangeOrder_TwoPayBacksAtOnceMoveTheMoneyOnce(t *testing.T) {
	s := newChangeShop(t)
	s.launch, s.withdraw = changeFailed, withdraws
	id := s.ordered(s.post("key-1", toXL()))
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = erasureCall(s.h, "sovereign-admin", http.MethodPost, "/billing/admin/orders/"+id+"/pay-back", `{"reason":"asked"}`).Code
		}()
	}
	wg.Wait()
	for _, code := range codes {
		if code != http.StatusOK {
			t.Errorf("answers %v, want the one record four times", codes)
			break
		}
	}
	s.wallet("paid back", store.OrderPaidBack, 100_000_000)
}

// A change that may still succeed is not paid back: the order stays paid and is
// offered again. Also when that is known only at the withdrawal itself.
func TestChangeOrder_OneUnderWayIsNotPaidBack(t *testing.T) {
	s := newChangeShop(t)
	s.launch, s.withdraw = changeFailed, func(w http.ResponseWriter, r *http.Request) {
		answers(map[string]int{http.MethodGet: 200, http.MethodPost: 409}[r.Method], mayComeYet)(w, r)
	}
	id := s.ordered(s.post("key-1", toXL()))
	seen, code, body := s.payBack(id)
	if seen.Refused != "the change is being tried" || code != http.StatusConflict || s.withdrawals != 0 {
		t.Errorf("seen %+v, answered %d %s, %d withdrawals", seen, code, body, s.withdrawals)
	}
	s.set(func() {
		s.withdraw = func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				withdraws(w, r)
				return
			}
			answers(http.StatusConflict, mayComeYet)(w, r)
		}
	})
	if _, code, body := s.payBack(id); code != http.StatusConflict || !strings.Contains(body, "being tried") || s.withdrawals != 1 {
		t.Errorf("a try began meanwhile: %d %s, %d withdrawals", code, body, s.withdrawals)
	}
	s.wallet("refused", "completed", 86_010_000)
	s.set(func() { s.launch = nil })
	s.sweep()
	if s.applied != id {
		t.Errorf("applied %q, want the order that was offered again", s.applied)
	}
	if seen, code, body := s.payBack(id); code != http.StatusConflict || !strings.Contains(seen.Refused, "has the change") {
		t.Errorf("in force: seen %+v, answered %d %s", seen, code, body)
	}
	s.wallet("in force", "completed", 86_010_000)
}

// After the pay-back the customer can buy a change again. Until the money moved
// he cannot: his balance would be short of it.
func TestChangeOrder_AfterAPayBackTheNextOneIsTaken(t *testing.T) {
	s := newChangeShop(t)
	s.launch, s.withdraw = changeFailed, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			withdraws(w, r)
			return
		}
		answers(http.StatusInternalServerError, `{"error":"try again"}`)(w, r)
	}
	id := s.ordered(s.post("key-1", toXL()))
	s.pending(s.post("key-2", toXL()))
	if _, code, body := s.payBack(id); code != http.StatusAccepted {
		t.Fatalf("begun: %d %s", code, body)
	}
	s.pending(s.post("key-3", toXL()))
	s.wallet("begun", "completed", 86_010_000)

	s.set(func() { s.launch, s.withdraw = nil, withdraws })
	(&SettlementLaunchReconciler{Store: s.h.Store, Launcher: s.h, PayBacks: s.h}).Sweep(context.Background())
	s.wallet("paid back", store.OrderPaidBack, 100_000_000)
	next := s.ordered(s.post("key-4", toXL()))
	if s.applied != next || next == id {
		t.Errorf("applied %q, want the next order %q", s.applied, next)
	}
	s.wallet("ordered again", store.OrderPaidBack, 86_010_000)
}

// The sovereign-admin's list says why a change is not in force: the reason of
// the last try that ended, also when the service does not answer meanwhile.
func TestChangeOrder_TheListSaysWhyItFailed(t *testing.T) {
	s := newChangeShop(t)
	s.launch = answers(http.StatusServiceUnavailable, `{"error":"try again"}`)
	s.ordered(s.post("key-1", toXL()))
	says := func(want string) {
		t.Helper()
		orders, err := s.h.Store.ListRecentOrders(context.Background())
		if err != nil || len(orders) != 1 || orders[0].ChangeFailure != want {
			t.Errorf("the list = %+v, %v; want the reason %q", orders, err, want)
		}
	}
	says("no try of it has ended yet")
	long := strings.Repeat("x", 600)
	for _, step := range []struct {
		launch http.HandlerFunc
		want   string
	}{
		{changeFailed, "no right"},
		{answers(http.StatusServiceUnavailable, `{"error":"try again"}`), "no right"},
		{answers(http.StatusOK, `{"status":"active","change":"applying"}`), ""},
		{answers(http.StatusOK, `{"status":"active","change":"failed","reason":"`+long+`"}`), long[:500]},
		{nil, ""},
	} {
		s.set(func() { s.launch = step.launch })
		s.sweep()
		says(step.want)
	}
}
