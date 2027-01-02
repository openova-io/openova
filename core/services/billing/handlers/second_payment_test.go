package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

// TestCheckout_OneOrganizationPaidTwice: two tabs hold the same order and both
// asked the tenant service before either paid. The second payment is refused
// in the customer's words and nothing is debited.
func TestCheckout_OneOrganizationPaidTwice(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tenant := httptest.NewServer(ownedBy("user-a", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"org-a","subdomain":"acme"}`))
	}))
	defer tenant.Close()
	h := &Handler{Store: store.New(db), TenantURL: tenant.URL, Packages: offerClient(t, readOfferTree(t))}
	expectCustomerRow := func() {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at")).
			WithArgs("user-a").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at"}).
			AddRow("cust-a", "user-a", "org-a", nil, "a@acme.test", time.Now()))
	}

	expectCustomerRow()
	expectLockedBalance(mock, "cust-a", 200000000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-1", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO credit_ledger")).
		WithArgs("cust-a", int64(-13990000), "order-payment", "order-1", "OMR").WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "org-a", sqlmock.AnyArg())
	expectKeyKeptAndCommit(mock)

	// The second tab's key and purchase match nothing here, so the refusal is
	// the one of the paid Organization itself.
	expectCustomerRow()
	expectNoOrders(mock)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs("cust-a").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-a"))
	expectNewCheckoutKey(mock)
	expectTenantPaid(mock, true)
	mock.ExpectRollback()

	pay := func() *httptest.ResponseRecorder {
		return postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: "org-a"}, "user-a")
	}
	if rec := pay(); rec.Code != http.StatusOK {
		t.Fatalf("first payment: %d %s", rec.Code, rec.Body.String())
	}
	rec := pay()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "This order is already paid. Nothing was charged now.") {
		t.Fatalf("second payment: %d %s, want 409 that says the order is paid", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestSettlementLaunchBody_CarriesThePaidCart: the launch names everything the
// order bought, and an order without a choice launches with empty lists, never
// with "not said".
func TestSettlementLaunchBody_CarriesThePaidCart(t *testing.T) {
	b := settlementLaunchBody(&store.Order{ID: "o1", TenantID: "org-a", PlanID: "m", PackageSKU: "plan.m",
		Apps: json.RawMessage(`["wiki"]`), Addons: json.RawMessage(`["addon.backup","waf"]`), Topology: "active-hot-standby"})
	want := launchCart{PlanID: "m", Apps: []string{"wiki"}, Addons: []string{"addon.backup", "waf"}, Topology: "active-hot-standby"}
	if !reflect.DeepEqual(b.Cart, want) {
		t.Errorf("cart %+v, want %+v", b.Cart, want)
	}
	for _, empty := range []string{"", "null", "[]"} {
		raw, err := json.Marshal(settlementLaunchBody(&store.Order{ID: "o2", PlanID: "s", Apps: json.RawMessage(empty), Addons: json.RawMessage(empty)}))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"cart":{"plan_id":"s","apps":[],"addons":[],"topology":""}`) {
			t.Errorf("columns %q: launch body %s, want empty lists", empty, raw)
		}
	}
}
