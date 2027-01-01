package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

func TestSentCheckoutKey(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		refused      bool
	}{
		{"none", "", false},
		{"a made key", "3f0c1a52-9b1e-4a55-8a3e-2f7f5a0b7c11", false},
		{"longest", strings.Repeat("k", 255), false},
		{"too long", strings.Repeat("k", 256), true},
		{"a space inside", "one two", true},
		{"not ASCII", "schlüssel", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/billing/checkout", nil)
			r.Header.Set(idempotencyKeyHeader, tc.header)
			got, err := sentCheckoutKey(r)
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refused %v", err, tc.refused)
			}
			if !tc.refused && got != tc.header {
				t.Errorf("key = %q, want %q", got, tc.header)
			}
		})
	}
}

// Every field a client can send makes another content; two spellings of the
// same order do not.
func TestCheckoutKey_FingerprintIsTheContent(t *testing.T) {
	base := checkoutRequest{PlanID: "xl", TenantID: "org-fp"}
	of := func(req checkoutRequest) string {
		t.Helper()
		topology, err := normalizeTopology(req.Topology)
		if err != nil {
			t.Fatal(err)
		}
		key, err := req.checkoutKey("k", topology)
		if err != nil {
			t.Fatal(err)
		}
		return key.Fingerprint
	}
	same := base
	same.Apps, same.Addons, same.Topology = []string{}, []string{}, topologySingleRegion
	if of(same) != of(base) {
		t.Error("an empty list and the default topology must be the same content as leaving them out")
	}
	var changed checkoutRequest
	fields := reflect.TypeOf(changed)
	for i := 0; i < fields.NumField(); i++ {
		tag, _, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		body := map[string]any{"plan_id": "xl", "tenant_id": "org-fp"}
		switch fields.Field(i).Type.Kind() {
		case reflect.String:
			body[tag] = "other"
		case reflect.Slice:
			body[tag] = []string{"other"}
		case reflect.Bool:
			body[tag] = true
		case reflect.Pointer:
			body[tag] = map[string]any{}
			if fields.Field(i).Type.Elem().Kind() == reflect.Int64 {
				body[tag] = 13990
			}
		default:
			body[tag] = map[string]any{}
		}
		if tag == "topology" {
			body[tag] = topologyActiveHotStandby
		}
		raw, _ := json.Marshal(body)
		changed = checkoutRequest{}
		if err := json.Unmarshal(raw, &changed); err != nil {
			t.Fatalf("%s: %v", tag, err)
		}
		// The agreed price is a condition of the order, not a part of it.
		if same := of(changed) == of(base); same != strings.HasPrefix(tag, "expected_") {
			t.Errorf("another %s is the same content: %v", tag, same)
		}
	}
}

// ---- Postgres ----

// keyShop is a billing service on a real database with one customer who holds
// 100 OMR and owns two Organizations; plan XL costs 13.990.
type keyShop struct {
	*testing.T
	h        *Handler
	db       *sql.DB
	user     string
	stranger string
	prod     *capturingProducer
	launches *atomic.Int32
	// status answers the tenant service's internal route by Organization; the
	// ones not named are active.
	status map[string]http.HandlerFunc
}

func newKeyShop(t *testing.T) *keyShop {
	t.Helper()
	_, db, _ := pgWallet(t, 100_000_000)
	s := &keyShop{T: t, db: db, prod: &capturingProducer{}}
	s.h = &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t)), Producer: s.prod}
	s.scan(&s.user, `SELECT user_id FROM customers`)
	s.stranger = s.user + "-other"
	srv, launches := tenantStandIn(t, map[string]map[string]string{
		"org-a": {s.user: "owner", s.stranger: "owner"},
		"org-b": {s.user: "owner"},
		"org-c": {s.user: "owner"},
	})
	s.h.TenantURL, s.launches, s.status = srv.URL, launches, map[string]http.HandlerFunc{}
	members := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/tenant/internal/tenants/"), "/subdomain")
		if !ok {
			members.ServeHTTP(w, r)
			return
		}
		if answer := s.status[id]; answer != nil {
			answer(w, r)
			return
		}
		answers(http.StatusOK, `{"id":"x","subdomain":"x","status":"active"}`)(w, r)
	})
	s.exec(`DELETE FROM orders`)
	return s
}

// answers is a fixed answer of the tenant service.
func answers(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func (s *keyShop) scan(into any, q string, args ...any) {
	s.Helper()
	if err := s.db.QueryRow(q, args...).Scan(into); err != nil {
		s.Fatalf("%s: %v", q, err)
	}
}

func (s *keyShop) exec(q string, args ...any) {
	s.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		s.Fatalf("%s: %v", q, err)
	}
}

// request builds a checkout of the user as the owner of the Organization.
func (s *keyShop) request(key, user string, req checkoutRequest) *http.Request {
	s.Helper()
	body, err := json.Marshal(atShownTotal(s.h, req))
	if err != nil {
		s.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	if key != "" {
		r.Header.Set(idempotencyKeyHeader, key)
	}
	r = withCustomerClaims(r, user, user+"@example.com")
	r.Header.Set("Authorization", bearerOf(user))
	return r
}

func (s *keyShop) post(key string, req checkoutRequest) *httptest.ResponseRecorder {
	s.Helper()
	r := s.request(key, s.user, req)
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, r)
	return rec
}

// paid asserts how many orders and order debits there are.
func (s *keyShop) paid(orders int) {
	s.Helper()
	var gotOrders, debits, placed int
	s.scan(&gotOrders, `SELECT count(*) FROM orders`)
	s.scan(&debits, `SELECT count(*) FROM credit_ledger WHERE reason = 'order-payment'`)
	for _, typ := range s.prod.types() {
		if typ == "order.placed" {
			placed++
		}
	}
	if gotOrders != orders || debits != orders || placed != orders {
		s.Errorf("orders %d, debits %d, order.placed %d; want %d of each", gotOrders, debits, placed, orders)
	}
	if got := int(s.launches.Load()); got != orders {
		s.Errorf("%d launches asked of the tenant service, want %d", got, orders)
	}
}

func (s *keyShop) sameAnswer(first, second *httptest.ResponseRecorder) {
	s.Helper()
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		s.Fatalf("status %d (%s), then %d (%s); want 200 twice", first.Code, first.Body, second.Code, second.Body)
	}
	if first.Body.String() != second.Body.String() {
		s.Errorf("answers differ:\n%s\n%s", first.Body, second.Body)
	}
	var got checkoutResponse
	if err := json.Unmarshal(first.Body.Bytes(), &got); err != nil || got.OrderID == "" || !got.PaidByCredit {
		s.Errorf("answer = %s (%v), want a paid order", first.Body, err)
	}
}

func xlFor(org string) checkoutRequest { return checkoutRequest{PlanID: "xl", TenantID: org} }

func TestCheckoutKey_SameRequestTwice_OneOrderOneDebitSameAnswer(t *testing.T) {
	for _, key := range []string{"attempt-1", ""} {
		t.Run("key="+key, func(t *testing.T) {
			s := newKeyShop(t)
			first := s.post(key, xlFor("org-a"))
			s.sameAnswer(first, s.post(key, xlFor("org-a")))
			s.paid(1)
		})
	}
}

// Both requests are inside the handler before either has written: the test
// holds the customer row until the database shows two of them waiting for it.
func TestCheckoutKey_TwoAtOnce_OneOrderOneDebitSameAnswer(t *testing.T) {
	for _, key := range []string{"attempt-1", ""} {
		t.Run("key="+key, func(t *testing.T) {
			s := newKeyShop(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			hold, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback() }()
			if _, err := hold.ExecContext(ctx, `SELECT id FROM customers WHERE user_id = $1 FOR UPDATE`, s.user); err != nil {
				t.Fatal(err)
			}
			reqs := []*http.Request{s.request(key, s.user, xlFor("org-a")), s.request(key, s.user, xlFor("org-a"))}
			done := make(chan *httptest.ResponseRecorder, len(reqs))
			for _, r := range reqs {
				go func() {
					rec := httptest.NewRecorder()
					s.h.Checkout(rec, r)
					done <- rec
				}()
			}
			for waiting := 0; waiting < len(reqs); {
				if err := s.db.QueryRowContext(ctx,
					`SELECT count(*) FROM pg_stat_activity
					  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'SELECT id FROM customers%'`,
				).Scan(&waiting); err != nil {
					t.Fatalf("two requests never waited for the customer row: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			s.sameAnswer(<-done, <-done)
			s.paid(1)
		})
	}
}

// The first two requests of a user who has no customer row yet make one.
func TestCreateCustomer_SecondForTheSameUserIsTheFirst(t *testing.T) {
	s := newKeyShop(t)
	first := &store.Customer{UserID: "new-user", TenantID: "org-a", Email: "a@example.com"}
	second := &store.Customer{UserID: "new-user", TenantID: "org-b", Email: "b@example.com"}
	for _, c := range []*store.Customer{first, second} {
		if err := s.h.Store.CreateCustomer(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	if first.ID == "" || first.ID != second.ID {
		t.Errorf("ids %q and %q, want one customer", first.ID, second.ID)
	}
	var org string
	s.scan(&org, `SELECT tenant_id FROM customers WHERE user_id = 'new-user'`)
	if org != "org-a" {
		t.Errorf("tenant_id = %q: the second request changed the first one's row", org)
	}
}

func TestCheckoutKey_SameKeyOtherContent_422NothingWritten(t *testing.T) {
	s := newKeyShop(t)
	s.post("attempt-1", xlFor("org-a"))
	other := xlFor("org-a")
	other.PlanID = "m"
	rec := s.post("attempt-1", other)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d (%s), want 422", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "order_id") {
		t.Errorf("the refusal carries the first answer: %s", rec.Body)
	}
	s.saysPaid(rec)
	s.paid(1)
}

// saysPaid checks the code by which a client tells "this key has paid an
// order" from a refusal of the order itself (saysAlreadyPaid in
// core/marketplace/src/lib/checkoutAttempt.ts).
func (s *keyShop) saysPaid(rec *httptest.ResponseRecorder) {
	s.Helper()
	var body struct{ Error, Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		s.Fatalf("body %s: %v", rec.Body, err)
	}
	if rec.Code != http.StatusUnprocessableEntity || body.Error == "" || body.Code != "idempotency-key-reused" {
		s.Errorf("%d %s, want 422 with the code idempotency-key-reused", rec.Code, rec.Body)
	}
}

// A release of billing that reads one more field gives every kept key another
// fingerprint. The repeat then says that the key has paid, and pays nothing.
func TestCheckoutKey_KeptByAnEarlierRelease_SaysPaid(t *testing.T) {
	s := newKeyShop(t)
	s.post("attempt-1", xlFor("org-a"))
	s.exec(`UPDATE checkout_keys SET fingerprint = 'of-an-earlier-release'`)
	s.saysPaid(s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// question is what the storefront sends for an order whose voucher code it
// removed at sign-out (forgetVoucherCodes in
// core/marketplace/src/lib/checkoutAttempt.ts).
func question() checkoutRequest {
	return checkoutRequest{PlanID: "-", PackageSKU: "-", TenantID: "org-a", SpendLimitMonth: "0", AsksOnly: true}
}

// saysNotPlaced checks the code by which a client learns that the key has paid
// nothing and never will (saysNotPlaced in checkoutAttempt.ts).
func (s *keyShop) saysNotPlaced(rec *httptest.ResponseRecorder) {
	s.Helper()
	var body struct{ Error, Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		s.Fatalf("body %s: %v", rec.Body, err)
	}
	if rec.Code != http.StatusConflict || body.Error == "" || body.Code != "order-not-placed" {
		s.Errorf("%d %s, want 409 with the code order-not-placed", rec.Code, rec.Body)
	}
}

// inBackground runs one checkout and gives its answer when it has one.
func (s *keyShop) inBackground(key string, req checkoutRequest) <-chan *httptest.ResponseRecorder {
	r := s.request(key, s.user, req)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		s.h.Checkout(rec, r)
		done <- rec
	}()
	return done
}

// holdCustomer takes the customer row, so that a checkout waits where it would
// wait behind another one. waiting returns when n of them do; release runs
// the statements as the holder and lets the row go.
func (s *keyShop) holdCustomer() (waiting func(n int), release func(statements ...string)) {
	s.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	s.Cleanup(cancel)
	hold, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.Fatal(err)
	}
	if _, err := hold.ExecContext(ctx, `SELECT id FROM customers WHERE user_id = $1 FOR UPDATE`, s.user); err != nil {
		s.Fatal(err)
	}
	waiting = func(n int) {
		s.Helper()
		for got := 0; got < n; time.Sleep(10 * time.Millisecond) {
			if err := s.db.QueryRowContext(ctx,
				`SELECT count(*) FROM pg_stat_activity
				  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'SELECT id FROM customers%'`,
			).Scan(&got); err != nil {
				s.Fatalf("%d of %d requests waited for the customer row: %v", got, n, err)
			}
		}
	}
	return waiting, func(statements ...string) {
		s.Helper()
		for _, q := range statements {
			if _, err := hold.ExecContext(ctx, q); err != nil {
				s.Fatal(err)
			}
		}
		if err := hold.Commit(); err != nil {
			s.Fatal(err)
		}
	}
}

// The question learns whether the key has paid, and can never pay itself,
// although the customer's credit would cover an order. Asked again it gives
// the same answer.
func TestCheckoutKey_Question_NeverPays(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.saysNotPlaced(s.post("attempt-1", question()))
	s.saysNotPlaced(s.post("attempt-1", question()))
	s.paid(0)
	s.post("attempt-2", xlFor("org-a"))
	s.saysPaid(s.post("attempt-2", question()))
	s.paid(1)
	if rec := s.post("", question()); rec.Code != http.StatusBadRequest {
		t.Errorf("a question without a key: %d (%s), want 400", rec.Code, rec.Body)
	}
}

// "Not placed" is final: the first request, still on its way while the
// question was answered, is refused when it arrives. The customer orders anew
// under another key and pays once.
func TestCheckoutKey_FirstArrivesAfterTheQuestion_IsRefused(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.saysNotPlaced(s.post("attempt-1", question()))
	s.saysNotPlaced(s.post("attempt-1", xlFor("org-a")))
	s.paid(0)
	if rec := s.post("attempt-2", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("a new order: %d (%s)", rec.Code, rec.Body)
	}
	s.saysNotPlaced(s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// The first request runs already and has not paid yet when the question
// arrives. Whichever of the two takes the customer row first, their answers
// agree: placed and paid, or not placed and refused.
func TestCheckoutKey_QuestionWhileTheFirstRuns_AnswersAgree(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	waiting, release := s.holdCustomer()
	first := s.inBackground("attempt-1", xlFor("org-a"))
	waiting(1)
	asked := s.inBackground("attempt-1", question())
	select {
	case rec := <-asked:
		t.Errorf("answered while the first request still ran: %d %s", rec.Code, rec.Body)
	case <-time.After(300 * time.Millisecond):
		waiting(2)
	}
	release()
	placed := <-first
	if t.Failed() {
		return
	}
	answer := <-asked
	if placed.Code == http.StatusOK {
		s.saysPaid(answer)
		s.paid(1)
		return
	}
	s.saysNotPlaced(placed)
	s.saysNotPlaced(answer)
	s.paid(0)
}

// The first request reached billing before the question but read the key before
// it was closed: under the customer row it reads it again.
func TestCheckoutKey_ClosedWhileTheFirstWaits_IsRefused(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	waiting, release := s.holdCustomer()
	first := s.inBackground("attempt-1", xlFor("org-a"))
	waiting(1)
	release(`INSERT INTO checkout_keys (customer_id, tenant_id, key, fingerprint, order_id, answer, expires_at)
		SELECT id, 'org-a', 'sent:attempt-1', 'of the question', NULL, '', now() + interval '1 day'
		  FROM customers WHERE user_id = '` + s.user + `'`)
	s.saysNotPlaced(<-first)
	s.paid(0)
}

// A user whose very first order got no answer has no customer row yet.
func TestCheckoutKey_QuestionOfANewCustomer(t *testing.T) {
	s := newKeyShop(t)
	ask := func(req checkoutRequest) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.h.Checkout(rec, s.request("attempt-1", s.stranger, req))
		return rec
	}
	s.saysNotPlaced(ask(question()))
	s.saysNotPlaced(ask(xlFor("org-a")))
	s.paid(0)
}

// Nobody checked that the caller of a question owns the Organization it names,
// so that Organization does not get onto the caller's customer row: its deletion
// would mark the caller's ledger. The caller's first order names one.
func TestCheckoutKey_QuestionNamesNoOrganizationOnTheCustomer(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	send := func(key string, req checkoutRequest) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.h.Checkout(rec, s.request(key, s.stranger, req))
		return rec
	}
	organization := func() (org string) {
		s.scan(&org, `SELECT tenant_id FROM customers WHERE user_id = $1`, s.stranger)
		return org
	}
	ofAnother := question()
	ofAnother.TenantID = "org-b"
	s.saysNotPlaced(send("attempt-1", ofAnother))
	if org := organization(); org != "" {
		t.Errorf("after a question about another customer's Organization the row names %q, want none", org)
	}

	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason)
		SELECT id, 100, 100000000, 'grant' FROM customers WHERE user_id = $1`, s.stranger)
	if n, err := s.h.Store.MarkCreditLedgerTenantDeleted(context.Background(), "org-b"); err != nil || n != 0 {
		t.Errorf("the deletion of that Organization marked %d of the caller's ledger entries (%v), want 0", n, err)
	}

	if rec := send("attempt-2", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("the caller's own order: %d (%s), want 200", rec.Code, rec.Body)
	}
	if org := organization(); org != "org-a" {
		t.Errorf("after the caller's order the row names %q, want org-a", org)
	}
	s.saysNotPlaced(send("attempt-3", ofAnother))
	if org := organization(); org != "org-a" {
		t.Errorf("after a later question the row names %q, want org-a", org)
	}
}

// A question asks nothing of the offer: it is answered when that is gone.
func TestCheckoutKey_QuestionNeedsNoOffer(t *testing.T) {
	s := newKeyShop(t)
	s.h.Packages = nil
	s.saysNotPlaced(s.post("attempt-1", question()))
}

// The Organization can be gone when the client asks. The answer is about the
// caller's own key, so it does not depend on being the owner any more; an order
// for such an Organization is refused as before.
func TestCheckoutKey_QuestionAboutAnOrganizationThatIsGone(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.post("attempt-paid", xlFor("org-a"))
	srv, launches := tenantStandIn(t, nil)
	s.h.TenantURL, s.launches = srv.URL, launches

	s.saysPaid(s.post("attempt-paid", question()))
	s.saysNotPlaced(s.post("attempt-lost", question()))
	if rec := s.post("attempt-new", xlFor("org-a")); rec.Code != http.StatusForbidden {
		t.Errorf("an order for a gone Organization: %d (%s), want 403", rec.Code, rec.Body)
	}
	var rows, orders int
	s.scan(&rows, `SELECT count(*) FROM checkout_keys`)
	s.scan(&orders, `SELECT count(*) FROM orders`)
	if rows != 2 || orders != 1 || s.launches.Load() != 0 {
		t.Errorf("%d kept rows, %d orders, %d starts, want 2, 1 and 0", rows, orders, s.launches.Load())
	}
}

// paidByOlderBilling pays a checkout as a release of billing that knows no keys
// (olderBilling, checkout_two_versions_test.go): as a new order that no key
// answers for. The start of the Organization failed, so it still waits.
func (s *keyShop) paidByOlderBilling(req checkoutRequest) {
	s.Helper()
	if err := s.olderBilling(req); err != nil {
		s.Fatal(err)
	}
}

// paidByOlder asserts how many orders and debits there are, and that this
// release placed none of them: it started and published nothing.
func (s *keyShop) paidByOlder(orders int) {
	s.Helper()
	var gotOrders, debits int
	s.scan(&gotOrders, `SELECT count(*) FROM orders`)
	s.scan(&debits, `SELECT count(*) FROM credit_ledger WHERE reason = 'order-payment'`)
	if gotOrders != orders || debits != orders || len(s.prod.types()) != 0 || s.launches.Load() != 0 {
		s.Errorf("orders %d, debits %d, events %v, launches %d; want %d, %d, none, 0",
			gotOrders, debits, s.prod.types(), s.launches.Load(), orders, orders)
	}
}

// An earlier release of billing paid the order and kept no key, and its
// Organization has not started. Then billing is replaced, and after it the
// storefront: the older one repeats without a key, the new one asks. Both find
// the payment, and no later request for this Organization pays.
func TestCheckoutKey_QuestionAboutAnOrderOfAnOlderBilling_IsPlaced(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.paidByOlderBilling(xlFor("org-a"))
	var order string
	s.scan(&order, `SELECT id FROM orders`)
	s.saysOrdered(s.post("", xlFor("org-a")), "org-a")
	for range 2 {
		if got := s.saysOrdered(s.post("attempt-1", question()), "org-a"); got != order {
			t.Errorf("order %s is named, want %s", got, order)
		}
	}
	s.saysOrdered(s.post("attempt-1", xlFor("org-a")), "org-a")
	s.saysOrdered(s.post("attempt-2", xlFor("org-a")), "org-a")
	s.paidByOlder(1)
}

// Billing is being replaced, and the older and the new release answer in turn:
// the new one finds nothing and closes the key, then the first request arrives
// late at the older one, which knows of no closed key. The payment counts.
func TestCheckoutKey_OlderAndNewBillingInTurn_ThePaymentCounts(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.saysNotPlaced(s.post("attempt-1", question()))
	s.paidByOlderBilling(xlFor("org-a"))
	s.saysOrdered(s.post("attempt-1", question()), "org-a")
	s.saysOrdered(s.post("attempt-2", xlFor("org-a")), "org-a")
	s.paidByOlder(1)
}

// Only a paid order of the caller for this Organization answers his question:
// not one for another Organization, not one still open, not a colleague's.
func TestCheckoutKey_QuestionBesideOtherOrdersOfAnOlderBilling_IsNotPlaced(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.paidByOlderBilling(xlFor("org-b"))
	s.saysNotPlaced(s.post("attempt-1", question()))

	s.exec(`UPDATE orders SET tenant_id = 'org-a', status = 'pending'`)
	s.saysNotPlaced(s.post("attempt-2", question()))

	s.exec(`UPDATE orders SET status = 'completed'`)
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request("attempt-3", s.stranger, question()))
	s.saysNotPlaced(rec)
	s.paidByOlder(1)
}

// A key that is past its time answers for nothing any more: its order is found
// as one without a key.
func TestCheckoutKey_QuestionAfterTheKeysTime_IsPlaced(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	s.post("attempt-1", xlFor("org-a"))
	s.exec(`UPDATE checkout_keys SET expires_at = now() - interval '1 second'`)
	s.saysOrdered(s.post("attempt-1", question()), "org-a")
	s.paid(1)
}

// Nobody learns anything about another customer's key, also not by its name.
func TestCheckoutKey_QuestionAboutAnotherCustomersKey(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	first := s.post("attempt-1", xlFor("org-a"))
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request("attempt-1", s.stranger, question()))
	s.saysNotPlaced(rec)
	s.sameAnswer(first, s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// The kept rows never stand in the way of an erasure: they go with the order
// and with the customer.
func TestCheckoutKey_GoesWithTheOrderAndTheCustomer(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	rows := func(want int) {
		t.Helper()
		var n int
		s.scan(&n, `SELECT count(*) FROM checkout_keys`)
		if n != want {
			t.Errorf("%d kept rows, want %d", n, want)
		}
	}
	s.post("attempt-1", xlFor("org-a"))
	s.post("attempt-2", question())
	rows(2)
	s.exec(`DELETE FROM orders`)
	rows(1)
	s.exec(`DELETE FROM credit_ledger`)
	s.exec(`DELETE FROM customers WHERE user_id = $1`, s.user)
	rows(0)
}

// Migrate runs at every start of billing, also beside a running one.
func TestCheckoutKeysTable_MigrateAgainKeepsTheRows(t *testing.T) {
	s := newKeyShop(t)
	first := s.post("attempt-1", xlFor("org-a"))
	if err := s.h.Store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.sameAnswer(first, s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// The first attempt is refused for want of credit; the same key pays once
// there is enough.
func TestCheckoutKey_FailedAttemptMayRunAgain(t *testing.T) {
	s := newKeyShop(t)
	s.exec(`UPDATE credit_ledger SET amount_micro_omr = 1000000`)
	if rec := s.post("attempt-1", xlFor("org-a")); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status %d (%s), want 402", rec.Code, rec.Body)
	}
	s.paid(0)
	s.exec(`UPDATE credit_ledger SET amount_micro_omr = 100000000`)
	s.sameAnswer(s.post("attempt-1", xlFor("org-a")), s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

func TestCheckoutKey_VoucherIsRedeemedOnce(t *testing.T) {
	s := newKeyShop(t)
	s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('WELCOME', 14, true, 5)`)
	req := xlFor("org-a")
	req.PromoCode = "WELCOME"
	s.sameAnswer(s.post("attempt-1", req), s.post("attempt-1", req))
	s.paid(1)
	var used, redemptions int
	s.scan(&used, `SELECT times_redeemed FROM promo_codes WHERE code = 'WELCOME'`)
	s.scan(&redemptions, `SELECT count(*) FROM promo_redemptions`)
	if used != 1 || redemptions != 1 {
		t.Errorf("times_redeemed %d, redemptions %d, want 1 and 1", used, redemptions)
	}
}

// A key finds an answer only for the customer and the Organization it was
// used for: the same key is a new order for another of either, here one more
// besides the first.
func TestCheckoutKey_IsScopedToCallerAndOrganization(t *testing.T) {
	s := newKeyShop(t)
	first := s.post("shared", xlFor("org-a"))
	more := xlFor("org-b")
	more.BesidesOrder = s.saysOrdered(s.post("shared", more), "org-a")
	otherOrg := s.post("shared", more)
	if otherOrg.Code != http.StatusOK || otherOrg.Body.String() == first.Body.String() {
		t.Fatalf("another Organization: %d %s; first %s", otherOrg.Code, otherOrg.Body, first.Body)
	}
	s.paid(2)

	// Another caller's request for the paid Organization gets the refusal of a
	// paid Organization, never the first caller's kept answer.
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, s.request("shared", s.stranger, xlFor("org-a")))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already paid") || strings.Contains(rec.Body.String(), "order_id") {
		t.Fatalf("another caller: %d %s, want his own 409 for the paid Organization", rec.Code, rec.Body)
	}
	s.paid(2)
}

// A repeat is answered from the kept answer, also when the offer is gone.
func TestCheckoutKey_RepeatNeedsNoOffer(t *testing.T) {
	s := newKeyShop(t)
	first := s.post("attempt-1", xlFor("org-a"))
	s.h.Packages = nil
	s.sameAnswer(first, s.post("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// A sent key is kept 365 days, a request without one is a repeat for two
// minutes. An expired key is ignored and removed at the customer's next order;
// the same purchase is still recognised.
func TestCheckoutKey_KeepingTime(t *testing.T) {
	for _, tc := range []struct {
		key  string
		keep time.Duration
	}{{"attempt-1", 365 * 24 * time.Hour}, {"", 2 * time.Minute}} {
		t.Run("key="+tc.key, func(t *testing.T) {
			s := newKeyShop(t)
			s.post(tc.key, xlFor("org-a"))
			var kept int
			s.scan(&kept, `SELECT EXTRACT(EPOCH FROM expires_at - created_at)::int FROM checkout_keys`)
			if got := time.Duration(kept) * time.Second; got != tc.keep {
				t.Fatalf("kept %s, want %s", got, tc.keep)
			}

			s.exec(`UPDATE checkout_keys SET expires_at = now() + interval '5 seconds'`)
			s.post(tc.key, xlFor("org-a"))
			s.paid(1)

			s.exec(`UPDATE checkout_keys SET expires_at = now() - interval '1 second'`)
			more := xlFor("org-b")
			more.BesidesOrder = s.saysOrdered(s.post(tc.key, xlFor("org-a")), "org-a")
			s.paid(1)
			if rec := s.post(tc.key, more); rec.Code != http.StatusOK {
				t.Fatalf("after the keeping time: %d %s", rec.Code, rec.Body)
			}
			s.paid(2)
			var rows int
			s.scan(&rows, `SELECT count(*) FROM checkout_keys`)
			if rows != 1 {
				t.Errorf("%d keys, want the expired one removed", rows)
			}
		})
	}
}
