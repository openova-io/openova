package handlers

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/billing/packages"
)

// orderingOrg is billing on a real database, with an Organization service that
// accepts every order and says which one it has applied.
type orderingOrg struct {
	h       *Handler
	db      *sql.DB
	applied atomic.Value
}

const planMBaisa = 4490

func newOrderingOrg(t *testing.T) *orderingOrg {
	t.Helper()
	h, db, _ := pgWallet(t, 0)
	o := &orderingOrg{h: h, db: db}
	o.applied.Store("")
	tenant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/order-check") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "launched": true, "order_id": o.applied.Load()})
	}))
	t.Cleanup(tenant.Close)
	bss := growBSS(t)
	t.Cleanup(bss.Close)
	h.TenantURL, h.Packages, h.Producer = tenant.URL, packages.NewClient(bss.URL, nil), &capturingProducer{}
	return o
}

// owner is a person with 50.000 in the wallet; the name is the user "user-"+name.
func (o *orderingOrg) owner(t *testing.T, name string) string {
	t.Helper()
	seedWallet(t, o.h.Store, o.db, name, 50000000)
	return "user-" + name
}

const (
	changeToM = `{"plan_id":"m","tenant_id":"org-1","package_sku":"plan.m","apps":[],"change":{"remove_apps":[]}}`
	planMOnly = `{"plan_id":"m","tenant_id":"org-1","package_sku":"plan.m","apps":[]}`
)

func (o *orderingOrg) order(user, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/billing/checkout", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer the-customer")
	r.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	o.h.Checkout(rec, withCustomerClaims(r, user, user+"@example.com"))
	return rec
}

func (o *orderingOrg) wantOrder(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var answer struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusOK || answer.OrderID == "" {
		t.Fatalf("answer = %d %s, want an order", rec.Code, rec.Body)
	}
	return answer.OrderID
}

func (o *orderingOrg) wantPending(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"order-pending"`) {
		t.Errorf("answer = %d %s, want 409 order-pending", rec.Code, rec.Body)
	}
}

// wantPaid checks that n orders of plan M exist and n were debited, in all.
func (o *orderingOrg) wantPaid(t *testing.T, n int64) {
	t.Helper()
	var orders, debited int64
	if err := o.db.QueryRow(`SELECT count(*) FROM orders WHERE tenant_id = 'org-1'`).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if err := o.db.QueryRow(`SELECT COALESCE(-SUM(amount_micro_omr), 0) FROM credit_ledger WHERE reason = 'order-payment'`).Scan(&debited); err != nil {
		t.Fatal(err)
	}
	if orders != n || debited != n*planMBaisa*1000 {
		t.Errorf("%d orders and %d micro-OMR debited, want %d orders and %d", orders, debited, n, n*planMBaisa*1000)
	}
}

// An order for an Organization that runs is paid once: while it is not applied,
// neither the same request again (the answer got lost), nor a new one after a
// reload, nor another owner of the Organization pays for a second one.
func TestIntegrationCheckout_NothingIsPaidWhileAnOrderIsPending(t *testing.T) {
	o := newOrderingOrg(t)
	first, second := o.owner(t, "one"), o.owner(t, "two")

	id := o.wantOrder(t, o.order(first, "key-1", changeToM))
	o.wantPending(t, o.order(first, "key-1", changeToM))
	o.wantPending(t, o.order(first, "key-2", changeToM))
	o.wantPending(t, o.order(second, "key-3", planMOnly))
	o.wantPaid(t, 1)

	// Past the settlement window it is still paid and still not applied.
	if _, err := o.db.Exec(`UPDATE orders SET created_at = now() - interval '3 days' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	o.applied.Store("an-earlier-order")
	o.wantPending(t, o.order(second, "key-4", changeToM))
	o.wantPaid(t, 1)

	o.applied.Store(id)
	o.wantOrder(t, o.order(second, "key-5", changeToM))
	o.wantPaid(t, 2)
}

func TestIntegrationCheckout_TwoOwnersAtOnceArePaidOnce(t *testing.T) {
	o := newOrderingOrg(t)
	users := []string{o.owner(t, "one"), o.owner(t, "two")}
	codes := make([]int, len(users))
	var wg sync.WaitGroup
	for i, user := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = o.order(user, "key-"+user, changeToM).Code
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != http.StatusOK+http.StatusConflict {
		t.Errorf("answers = %v, want one 200 and one 409", codes)
	}
	o.wantPaid(t, 1)
}

// A record that names no order is older than the field: only a recent paid
// order holds the next one back.
func TestIntegrationCheckout_ARecordWithoutAnOrder(t *testing.T) {
	o := newOrderingOrg(t)
	user := o.owner(t, "three")
	id := o.wantOrder(t, o.order(user, "key-1", changeToM))
	o.wantPending(t, o.order(user, "key-2", changeToM))
	if _, err := o.db.Exec(`UPDATE orders SET created_at = now() - interval '25 hours' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	o.wantOrder(t, o.order(user, "key-3", changeToM))
	o.wantPaid(t, 2)
}
