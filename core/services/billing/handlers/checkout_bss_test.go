package handlers

// checkout_bss_test.go — Checkout and Quote price every order from the
// committed offer (offer_fixture_test.go), and from nothing else.

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
)

// deadBSS is the address of a server that is closed: connection refused.
func deadBSS(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

// jsonArg is a sqlmock matcher for a JSONB argument: equal as JSON, not as bytes.
type jsonArg struct{ want string }

func (j jsonArg) Match(v driver.Value) bool {
	var raw []byte
	switch x := v.(type) {
	case []byte:
		raw = x
	case string:
		raw = []byte(x)
	default:
		return false
	}
	var got, want any
	if json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(j.want), &want) != nil {
		return false
	}
	return reflect.DeepEqual(got, want)
}

func expectCustomer(mock sqlmock.Sqlmock, userID, custID, tenantID string) {
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at",
	)).WithArgs(userID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at",
		}).AddRow(custID, userID, tenantID, nil, "ops@t99.omani.works", time.Now()))
}

func postCheckout(t *testing.T, h *Handler, req checkoutRequest, userID string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(req)
	r := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r = withCustomerClaims(r, userID, "ops@t99.omani.works")
	rec := httptest.NewRecorder()
	h.Checkout(rec, r)
	return rec
}

// expectBalance answers the standing-credit read with micro-OMR.
func expectBalance(mock sqlmock.Sqlmock, custID string, micro int64) {
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000",
	)).WithArgs(custID).
		WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(micro))
}

// expectLockedBalance opens the order-and-debit transaction: BEGIN, the
// customer row lock, and the balance read under it, in micro-OMR.
func expectLockedBalance(mock sqlmock.Sqlmock, custID string, micro int64) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs(custID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(custID))
	expectBalance(mock, custID, micro)
}

// Plan M + optional backup → 4.490 + 1.500 = 5.990, from one document.
func TestPriceOrder_PackageM_WithBackup_Is4490Plus1500(t *testing.T) {
	h := &Handler{Packages: offerClient(t, shopOffer(t))}

	p, err := h.priceOrder(context.Background(), pricingRequest{
		PlanID: "m", PackageSKU: "plan.m", Addons: []string{"addon.backup"}, Topology: topologySingleRegion,
	})
	if err != nil {
		t.Fatalf("priceOrder: %v", err)
	}
	if p.PlanBaisa != 4490 || p.TopologyBaisa != 0 || p.TotalBaisa != 5990 {
		t.Errorf("plan=%d topology=%d total=%d, want 4490 / 0 / 5990", p.PlanBaisa, p.TopologyBaisa, p.TotalBaisa)
	}
	if p.WholeOMR() != 6 {
		t.Errorf("WholeOMR = %d, want 6 (5.990 rounded up for the whole-OMR ledger)", p.WholeOMR())
	}
	if p.PriceSource != "offer:0" || p.OfferVersion != 0 || p.PackageSKU != "plan.m" || p.PackageName != "M" ||
		p.Currency != "OMR" || p.Decimals != 3 {
		t.Errorf("provenance: %+v", p)
	}
	want := []store.OrderLine{{SKU: "addon.backup", Name: "Backup", AmountBaisa: 1500}}
	if !reflect.DeepEqual(p.Lines, want) {
		t.Errorf("lines = %+v, want %+v", p.Lines, want)
	}
	resp := p.response("m")
	if resp.AmountBaisa != 5990 || resp.AmountOMR != 6 || resp.PlanID != "m" || resp.PriceSource != "offer:0" ||
		!reflect.DeepEqual(resp.Lines, want) {
		t.Errorf("response = %+v", resp)
	}
}

// Plan XL + backup → 13.990; the backup XL includes is redundant at zero.
func TestPriceOrder_PackageXL_WithBackup_IsRedundantAt13990(t *testing.T) {
	h := &Handler{Packages: offerClient(t, shopOffer(t))}

	p, err := h.priceOrder(context.Background(), pricingRequest{
		PlanID: "xl", PackageSKU: "plan.xl", Addons: []string{"addon.backup"}, Topology: topologySingleRegion,
	})
	if err != nil {
		t.Fatalf("priceOrder: %v", err)
	}
	if p.TotalBaisa != 13990 || p.PlanBaisa != 13990 {
		t.Errorf("plan=%d total=%d, want 13990 / 13990", p.PlanBaisa, p.TotalBaisa)
	}
	want := []store.OrderLine{{SKU: "addon.backup", Name: "Backup", AmountBaisa: 0, Redundant: true}}
	if !reflect.DeepEqual(p.Lines, want) {
		t.Errorf("lines = %+v, want %+v", p.Lines, want)
	}
}

// The offer's version is the provenance: version 7 prices "offer:7".
func TestPriceOrder_CarriesTheOfferVersion(t *testing.T) {
	m := readOfferTree(t)
	m["version"] = json.Number("7")
	h := &Handler{Packages: offerClient(t, m)}

	p, err := h.priceOrder(context.Background(), pricingRequest{PlanID: "s", Topology: topologySingleRegion})
	if err != nil {
		t.Fatalf("priceOrder: %v", err)
	}
	if p.PriceSource != "offer:7" || p.OfferVersion != 7 || p.PackageSKU != "plan.s" || p.TotalBaisa != 2490 {
		t.Errorf("provenance = %q / %d / %q / %d, want offer:7 / 7 / plan.s / 2490",
			p.PriceSource, p.OfferVersion, p.PackageSKU, p.TotalBaisa)
	}
	if r := p.response("s"); r.PriceSource != "offer:7" || r.OfferVersion != 7 {
		t.Errorf("response provenance = %q / %d", r.PriceSource, r.OfferVersion)
	}
}

// No offer URL configured → 503 "offer-unavailable", never a price.
func TestPriceOrder_NoOfferConfigured_IsUnavailable(t *testing.T) {
	h := &Handler{} // Packages nil

	_, err := h.priceOrder(context.Background(), pricingRequest{PlanID: "m", PackageSKU: "plan.m", Topology: topologySingleRegion})
	if !errors.Is(err, packages.ErrUnavailable) {
		t.Fatalf("want packages.ErrUnavailable, got %v", err)
	}
	status, body := pricingErrorResponse(err)
	if status != http.StatusServiceUnavailable || body["error"] != "offer-unavailable" {
		t.Errorf("response = %d %v, want 503 offer-unavailable", status, body)
	}
}

// Plan S + an add-on that is not_offered on S → 422 naming the add-on and the
// package, before any promo or order side effect.
func TestCheckout_PackageS_NotOfferedAddon_422NamesBoth(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	// An order the offer refuses touches no store, not even the customer row.
	h := &Handler{Store: store.New(db), Packages: offerClient(t, shopOffer(t))}

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "s", PackageSKU: "plan.s", TenantID: "org-s",
		Addons: []string{"addon.dedicated-ip"}, PromoCode: "WOULD-BURN-A-SLOT-IF-REDEEMED",
	}, "user-s")

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Error      string `json:"error"`
		AddonSKU   string `json:"addon_sku"`
		PackageSKU string `json:"package_sku"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("422 body is not JSON: %v", err)
	}
	if body.AddonSKU != "addon.dedicated-ip" || body.PackageSKU != "plan.s" {
		t.Errorf("structured fields = %+v", body)
	}
	for _, want := range []string{"addon.dedicated-ip", "plan.s"} {
		if !strings.Contains(body.Error, want) {
			t.Errorf("error %q does not name %q", body.Error, want)
		}
	}
	// No promo redemption, no order: the refusal came before any side effect.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// An add-on no feature of the offer sells is refused the same way.
func TestCheckout_UnknownAddon_422(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, shopOffer(t))}

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "m", PackageSKU: "plan.m", TenantID: "org-m", Addons: []string{"addon.teleport"},
	}, "user-m")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "addon.teleport") || !strings.Contains(rec.Body.String(), "plan.m") {
		t.Errorf("body does not name the add-on and the package: %s", rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// The offer publisher answers an error → 503 "offer-unavailable", no order.
func TestCheckout_OfferDown_503OfferUnavailable(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	down := offerServer(t, nil, http.StatusBadGateway)
	h := &Handler{Store: store.New(db), Packages: packages.NewClient(down.URL, nil)}

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "m", PackageSKU: "plan.m", TenantID: "org-down", Addons: []string{"addon.backup"},
	}, "user-down")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"offer-unavailable"`) {
		t.Fatalf("want 503 offer-unavailable, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// The full credit-only settlement of an offer-priced order: plan M + backup
// (5.990) against 6 OMR of standing credit. The order row carries the exact
// baisa total, the whole-OMR view rounded up, the package sku, the price
// source, the lines and the offer version; the response carries the same.
// The ledger debit is the exact 5.990 (-5990000 micro-OMR), so 0.010 is left
// (credit_balance, the whole-OMR view rounded down, is 0). The offer is
// version 7, so a version that is not the zero value reaches the order row,
// the response and the order.placed event.
func TestCheckout_PackageM_WithBackup_CreditOnly_PersistsProvenance(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	offer := shopOffer(t)
	offer["version"] = json.Number("7")
	prod := &capturingProducer{}
	h := &Handler{Store: store.New(db), Packages: offerClient(t, offer), Producer: prod}

	expectCustomer(mock, "user-bss", "cust-bss", "org-bss")
	expectLockedBalance(mock, "cust-bss", 6000000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WithArgs("cust-bss", "org-bss", "m",
			sqlmock.AnyArg(), jsonArg{`["addon.backup"]`}, "single-region",
			6, int64(5990), "completed", // whole-OMR view rounded up; exact baisa
			sqlmock.AnyArg(), sqlmock.AnyArg(),
			"plan.m", "offer:7",
			jsonArg{`[{"sku":"addon.backup","name":"Backup","amount_baisa":1500}]`},
			"capped", nil, nil, // overage_mode capped, no grow ceiling, no spend limit
			int64(5990), // prepaid_baisa: M 4.490 + backup 1.500
			int64(7),    // offer_version
		).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-bss", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)",
	)).WithArgs("cust-bss", int64(-5990000), "order-payment", "order-bss").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "m", PackageSKU: "plan.m", TenantID: "org-bss", Addons: []string{"addon.backup"},
	}, "user-bss")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var resp checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.PaidByCredit || resp.OrderID != "order-bss" || resp.CreditBalance != 0 {
		t.Errorf("settlement: %+v", resp)
	}
	if resp.QuoteResponse == nil {
		t.Fatal("response carries no priced lines")
	}
	if resp.PriceSource != "offer:7" || resp.OfferVersion != 7 || resp.PackageSKU != "plan.m" ||
		resp.AmountBaisa != 5990 || resp.AmountOMR != 6 || resp.PlanAmountBaisa != 4490 {
		t.Errorf("provenance on response = %+v", resp.QuoteResponse)
	}
	wantLines := []store.OrderLine{{SKU: "addon.backup", Name: "Backup", AmountBaisa: 1500}}
	if !reflect.DeepEqual(resp.Lines, wantLines) {
		t.Errorf("lines = %+v, want %+v", resp.Lines, wantLines)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
	prod.mu.Lock()
	defer prod.mu.Unlock()
	for _, e := range prod.published {
		if e.Type != "order.placed" {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Data, &p); err != nil {
			t.Fatal(err)
		}
		if p["offer_version"] != 7.0 || p["price_source"] != "offer:7" || p["package_sku"] != "plan.m" {
			t.Errorf("order.placed provenance = %v / %v / %v, want 7 / offer:7 / plan.m",
				p["offer_version"], p["price_source"], p["package_sku"])
		}
		return
	}
	t.Fatal("no order.placed published")
}

// Credit one baisa short of a 5.990 order does NOT cover it: the comparison
// is exact, the answer is 402 with the 0.001 OMR missing, and no order and
// no debit are written.
func TestCheckout_CreditShortByOneBaisa_IsNotCovered(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, shopOffer(t))}

	expectCustomer(mock, "user-short", "cust-short", "org-short")
	expectLockedBalance(mock, "cust-short", 5989000)
	mock.ExpectRollback()

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "m", PackageSKU: "plan.m", TenantID: "org-short", Addons: []string{"addon.backup"},
	}, "user-short")
	assertInsufficientCredit(t, rec, 1000)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// A balance of exactly 5.990 — whole-unit 5 plus 0.990 held in micro-OMR —
// covers a 5.990 order: it settles from credit, the debit is -5990000
// micro-OMR, and nothing is left.
func TestCheckout_ExactBalance_CoversSubOMRTotal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, shopOffer(t))}

	expectCustomer(mock, "user-exact", "cust-exact", "org-exact")
	expectLockedBalance(mock, "cust-exact", 5990000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-exact", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)",
	)).WithArgs("cust-exact", int64(-5990000), "order-payment", "order-exact").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	rec := postCheckout(t, h, checkoutRequest{
		PlanID: "m", PackageSKU: "plan.m", TenantID: "org-exact", Addons: []string{"addon.backup"},
	}, "user-exact")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 (5.990 covers 5.990), got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var resp checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.PaidByCredit || resp.OrderID != "order-exact" || resp.CreditBalance != 0 {
		t.Errorf("settlement: %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// POST /billing/quote — the same lines Checkout would bill, with NO store
// wired (nil) and nothing created.
func TestQuote_PricesWithoutStoreOrOrder(t *testing.T) {
	h := &Handler{Packages: offerClient(t, shopOffer(t))} // Store nil on purpose
	mux := h.Routes()

	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/billing/quote", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	rec := post(`{"plan_id":"m","package_sku":"plan.m","addons":["addon.backup"],"topology":"single-region"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var q QuoteResponse
	if err := json.NewDecoder(rec.Body).Decode(&q); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if q.AmountBaisa != 5990 || q.AmountOMR != 6 || q.PlanAmountBaisa != 4490 || q.PriceSource != "offer:0" ||
		q.PackageSKU != "plan.m" || q.PlanID != "m" || q.Topology != topologySingleRegion || q.Currency != "OMR" {
		t.Errorf("quote = %+v", q)
	}
	if len(q.Lines) != 1 || q.Lines[0].SKU != "addon.backup" || q.Lines[0].AmountBaisa != 1500 {
		t.Errorf("lines = %+v", q.Lines)
	}

	// Redundant on XL — reported, priced at 0.
	rec = post(`{"package_sku":"plan.xl","addons":["addon.backup"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("XL: want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	q = QuoteResponse{}
	if err := json.NewDecoder(rec.Body).Decode(&q); err != nil {
		t.Fatalf("decode XL: %v", err)
	}
	if q.AmountBaisa != 13990 || len(q.Lines) != 1 || !q.Lines[0].Redundant || q.Lines[0].AmountBaisa != 0 {
		t.Errorf("XL quote = %+v", q)
	}

	// Not offered → 422 naming both; unknown topology → 400; nothing to price → 400.
	if rec = post(`{"package_sku":"plan.s","addons":["addon.dedicated-ip"]}`); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "addon.dedicated-ip") || !strings.Contains(rec.Body.String(), "plan.s") {
		t.Errorf("not offered: got %d %s", rec.Code, rec.Body.String())
	}
	if rec = post(`{"package_sku":"plan.m","topology":"multi-region"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad topology: got %d", rec.Code)
	}
	if rec = post(`{"addons":["addon.backup"]}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "plan_id or package_sku is required") {
		t.Errorf("no plan or package: got %d %s", rec.Code, rec.Body.String())
	}
}

// Without package_sku the order is the package plan.<plan_id>; a plan the
// offer lacks is refused, an unreadable offer is 503, an unsold package 422.
func TestQuote_PlanIDIsThePlanPackageOfTheOffer(t *testing.T) {
	served := offerClient(t, readOfferTree(t))
	notSynced := packages.NewClient(offerServer(t, nil, http.StatusServiceUnavailable).URL, nil)
	unreachable := packages.NewClient(deadBSS(t), nil)
	for _, tc := range []struct {
		name   string
		client *packages.Client
		req    string
		status int
		body   []string
	}{
		{"plan m", served, `{"plan_id":"m"}`, http.StatusOK,
			[]string{`"amount_baisa":4490`, `"package_sku":"plan.m"`, `"price_source":"offer:0"`}},
		{"plan m, hot standby", served, `{"plan_id":"m","topology":"active-hot-standby"}`, http.StatusOK,
			[]string{`"amount_baisa":9490`, `"topology_amount_baisa":5000`}},
		{"plan key with case and space", served, `{"plan_id":"M "}`, http.StatusOK,
			[]string{`"amount_baisa":4490`, `"package_sku":"plan.m"`}},
		{"plan unknown to the offer", served, `{"plan_id":"zz"}`, http.StatusConflict,
			[]string{`"code":"offer_package_required"`, `this plan is not in the published offer; choose a package`}},
		{"storefront plan id", served, `{"plan_id":"6f1c2a9e-1b7d-4c55-9d1e-3a8b2f0c4d71"}`, http.StatusConflict,
			[]string{`"code":"offer_package_required"`}},
		{"both present, a plan id the offer lacks", served,
			`{"plan_id":"6f1c2a9e-1b7d-4c55-9d1e-3a8b2f0c4d71","package_sku":"plan.s"}`, http.StatusOK,
			[]string{`"amount_baisa":2490`, `"package_sku":"plan.s"`}},
		{"both present, a plan key of another package", served, `{"plan_id":"m","package_sku":"plan.s"}`, http.StatusOK,
			[]string{`"amount_baisa":2490`, `"package_sku":"plan.s"`}},
		{"package unknown to the offer", served, `{"package_sku":"plan.zz"}`, http.StatusUnprocessableEntity,
			[]string{`"package_sku":"plan.zz"`}},
		{"offer not synced", notSynced, `{"plan_id":"m"}`, http.StatusServiceUnavailable,
			[]string{`{"error":"offer-unavailable"}`}},
		{"offer unreachable", unreachable, `{"plan_id":"m"}`, http.StatusServiceUnavailable,
			[]string{`{"error":"offer-unavailable"}`}},
	} {
		h := &Handler{Packages: tc.client}
		r := httptest.NewRequest(http.MethodPost, "/billing/quote", strings.NewReader(tc.req))
		rec := httptest.NewRecorder()
		h.Quote(rec, r)
		if rec.Code != tc.status {
			t.Errorf("%s: want %d, got %d (body=%s)", tc.name, tc.status, rec.Code, rec.Body.String())
			continue
		}
		for _, want := range tc.body {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: body lacks %s: %s", tc.name, want, rec.Body.String())
			}
		}
	}
}

// Checkout without package_sku follows the same rule, and a refusal comes
// before any promo redemption or order.
func TestCheckout_PlanID_UnknownOrUnreadable_NoOrder(t *testing.T) {
	served := offerClient(t, readOfferTree(t))
	unreachable := packages.NewClient(deadBSS(t), nil)
	for _, tc := range []struct {
		name   string
		client *packages.Client
		planID string
		status int
		body   string
	}{
		// A storefront cart without a package: refused, never guessed.
		{"storefront plan id", served, "6f1c2a9e-1b7d-4c55-9d1e-3a8b2f0c4d71", http.StatusConflict,
			`{"code":"offer_package_required","error":"this plan is not in the published offer; choose a package"}`},
		{"offer unreachable", unreachable, "m", http.StatusServiceUnavailable, `{"error":"offer-unavailable"}`},
	} {
		// Every store statement is counted, even an ignored one: nothing is
		// read or stored, no credit is spent.
		var touched atomic.Int64
		db := sql.OpenDB(touchCounter{&touched})
		h := &Handler{Store: store.New(db), Packages: tc.client}
		rec := postCheckout(t, h, checkoutRequest{PlanID: tc.planID, TenantID: "org-np", PromoCode: "WOULD-BURN-A-SLOT-IF-REDEEMED"}, "user-np")
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
			t.Errorf("%s: want %d with %s, got %d (body=%s)", tc.name, tc.status, tc.body, rec.Code, rec.Body.String())
		}
		// No customer, no promo redemption, no order.
		if n := touched.Load(); n != 0 {
			t.Errorf("%s: %d store statements ran before the refusal", tc.name, n)
		}
		_ = db.Close()
	}
}

// touchCounter is a database that refuses and counts every statement.
type touchCounter struct{ n *atomic.Int64 }

func (c touchCounter) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c touchCounter) Driver() driver.Driver                        { return nil }
func (c touchCounter) Close() error                                 { return nil }

func (c touchCounter) Prepare(q string) (driver.Stmt, error) {
	c.n.Add(1)
	return nil, errors.New("unexpected statement: " + q)
}

func (c touchCounter) Begin() (driver.Tx, error) {
	c.n.Add(1)
	return nil, errors.New("unexpected transaction")
}

// An order is settled from credit, exactly to the third decimal: a total of
// 4.495 OMR is quoted, and the checkout debits it to the last unit.
func TestCheckout_ThirdDecimalTotal_QuotedAndSettled(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	m := readOfferTree(t)
	offerPackage(t, m, "plan.m")["price_month"] = "4.495"
	h := &Handler{Store: store.New(db), Packages: offerClient(t, m)}

	r := httptest.NewRequest(http.MethodPost, "/billing/quote", strings.NewReader(`{"package_sku":"plan.m"}`))
	rec := httptest.NewRecorder()
	h.Quote(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"amount_baisa":4495`) {
		t.Fatalf("quote: want 200 with 4495, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	expectCustomer(mock, "user-third", "cust-third", "org-third")
	expectLockedBalance(mock, "cust-third", 4495000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-third", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)",
	)).WithArgs("cust-third", int64(-4495000), "order-payment", "order-third").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	rec = postCheckout(t, h, checkoutRequest{PlanID: "m", PackageSKU: "plan.m", TenantID: "org-third"}, "user-third")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"paid_by_credit":true`) {
		t.Fatalf("checkout: want 200 paid by credit, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// A voucher code is one code whatever its case and the blanks around it: the
// checkout redeems the stored, upper-case spelling, as the preview reads it.
func TestCheckout_VoucherTypedInLowerCase_RedeemsTheStoredCode(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	// The voucher is 3.990 OMR short, so the answer after its redemption is
	// the 402 of the rolled-back transaction.
	expectCustomer(mock, "user-case", "cust-case", "tenant-cust-case")
	expectLockRedeemBalance(mock, "cust-case", "SPRING-GIFT-2026", 10, 10000000)
	mock.ExpectRollback()

	assertInsufficientCredit(t, postXLCheckout(t, h, "user-case", "cust-case", " spring-Gift-2026 "), 3990000)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// The admin promo routes write and retire the same upper-case spelling.
func TestAdminPromos_CodeIsUpperCase(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db)}

	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO promo_codes")).
		WithArgs("SPRING-GIFT-2026", 10, "", "", true, 1).
		WillReturnResult(sqlmock.NewResult(0, 1))
	rec := httptest.NewRecorder()
	h.AdminUpsertPromo(rec, withSuperadmin(httptest.NewRequest(http.MethodPost, "/billing/admin/promos",
		strings.NewReader(`{"code":"spring-gift-2026","credit_omr":10,"active":true,"max_redemptions":1}`))))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":"SPRING-GIFT-2026"`) {
		t.Fatalf("upsert: want 200 with the upper-case code, got %d (body=%s)", rec.Code, rec.Body.String())
	}

	mock.ExpectExec(regexp.QuoteMeta("UPDATE promo_codes SET deleted_at = now()")).
		WithArgs("SPRING-GIFT-2026").WillReturnResult(sqlmock.NewResult(0, 1))
	r := httptest.NewRequest(http.MethodDelete, "/billing/admin/promos/spring-gift-2026", nil)
	r.SetPathValue("code", "spring-gift-2026")
	rec = httptest.NewRecorder()
	h.AdminDeletePromo(rec, withSuperadmin(r))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}
