package handlers

// order_check_test.go: an order for an Organization that exists is put to the
// Organization's own service before anything is debited, and a change order is
// carried to the Organization with what it takes away.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
)

func TestCheckout_RefusedOrderTouchesNoMoney(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		answer     string
		wantStatus int
		wantBody   string
	}{
		{"not signed in", 401, `{"error":"invalid token"}`, 401, "sign in again"},
		{"no right to order", 403, `{"error":"owner role required"}`, 403, "only an owner"},
		{"no such organization reads the same", 404, `{"error":"organization not found"}`, 403, "only an owner"},
		{"plan too small", 409, `{"error":"plan capacity exceeded"}`, 409, "plan capacity exceeded"},
		{"unknown application", 422, `{"error":"app-unknown","message":"No such application: x"}`, 422, "app-unknown"},
		{"a refusal that is no JSON", 409, `<html>`, 502, "no order was placed"},
		{"the service fails", 500, `{}`, 502, "no order was placed"},
		{"a route that does not exist there", 405, ``, 502, "no order was placed"},
		{"a body the service cannot read", 400, `{}`, 502, "no order was placed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()
			refusedCheckout(t, srv.URL, tc.wantStatus, tc.wantBody)
		})
	}
	t.Run("the service cannot be reached", func(t *testing.T) {
		refusedCheckout(t, deadBSS(t), 502, "no order was placed")
	})
	t.Run("no address is set", func(t *testing.T) {
		refusedCheckout(t, "", 502, "no order was placed")
	})
}

// refusedCheckout sends an order; sqlmock expects nothing, so one statement
// against the database fails the test.
func refusedCheckout(t *testing.T, tenantURL string, wantStatus int, wantBody string) {
	t.Helper()
	user := "user-" + t.Name() // the checkout rate limit counts per person
	bss := growBSS(t)
	defer bss.Close()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: packages.NewClient(bss.URL, nil), TenantURL: tenantURL}
	r := httptest.NewRequest(http.MethodPost, "/billing/checkout",
		strings.NewReader(`{"plan_id":"m","package_sku":"plan.m","tenant_id":"org-1","change":{"remove_apps":[]}}`))
	rec := httptest.NewRecorder()
	h.Checkout(rec, withCustomerClaims(r, user, "u@org.test"))
	if rec.Code != wantStatus || !strings.Contains(rec.Body.String(), wantBody) {
		t.Errorf("answered %d %s, want %d with %q", rec.Code, rec.Body.String(), wantStatus, wantBody)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestCheckout_ChangeOfARunningOrganization(t *testing.T) {
	bss := growBSS(t)
	defer bss.Close()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	var asked, launched map[string]any
	var bearer string
	tenant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tenant/orgs/org-1/order-check":
			bearer = r.Header.Get("Authorization")
			_ = json.Unmarshal(b, &asked)
			_, _ = w.Write([]byte(`{"status":"ok","launched":true,"order_id":"order-b"}`))
			return
		case strings.HasSuffix(r.URL.Path, "/launch"):
			_ = json.Unmarshal(b, &launched)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer tenant.Close()
	prod := &capturingProducer{}
	h := &Handler{Store: store.New(db), Packages: packages.NewClient(bss.URL, nil), Producer: prod, TenantURL: tenant.URL}

	expectCustomer(mock, "user-change", "cust-1", "org-1")
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs("cust-1").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-1"))
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("org-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FROM orders WHERE tenant_id").WithArgs("org-1", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "recent"}).AddRow("order-b", true))
	expectBalance(mock, "cust-1", 5000000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WithArgs("cust-1", "org-1", "m", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), int64(4490), "completed", sqlmock.AnyArg(), sqlmock.AnyArg(),
			"plan.m", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), int64(4490), sqlmock.AnyArg(),
			jsonArg{`{"remove_apps":["wiki"]}`}).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-c", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO credit_ledger")).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	r := httptest.NewRequest(http.MethodPost, "/billing/checkout", strings.NewReader(
		`{"plan_id":"m","tenant_id":"org-1","package_sku":"plan.m","apps":["blog"],"change":{"remove_apps":["wiki"]}}`))
	r.Header.Set("Authorization", "Bearer the-customer")
	rec := httptest.NewRecorder()
	h.Checkout(rec, withCustomerClaims(r, "user-change", "u@org.test"))
	if rec.Code != http.StatusOK {
		t.Fatalf("answered %d %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	change := map[string]any{"remove_apps": []any{"wiki"}}
	if bearer != "Bearer the-customer" {
		t.Errorf("the check was asked as %q, want the customer's own token", bearer)
	}
	if asked["package_sku"] != "plan.m" || !reflect.DeepEqual(asked["apps"], []any{"blog"}) || !reflect.DeepEqual(asked["change"], change) {
		t.Errorf("the check was asked %v", asked)
	}
	if !reflect.DeepEqual(launched["change"], change) {
		t.Errorf("launch body carries change %v, want %v", launched["change"], change)
	}
	placed := false
	for _, e := range prod.published {
		if e.Type == "order.placed" {
			placed = true
			var p map[string]any
			if err := json.Unmarshal(e.Data, &p); err != nil || !reflect.DeepEqual(p["change"], change) {
				t.Errorf("order.placed carries change %v (%v), want %v", p["change"], err, change)
			}
		}
	}
	if !placed {
		t.Error("no order.placed")
	}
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
