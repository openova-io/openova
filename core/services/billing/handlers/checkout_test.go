package handlers

// Tests for POST /billing/checkout. Every order is settled from the
// customer's credit balance in ONE transaction: the customer row lock, the
// voucher of the request redeemed, the balance read, then the order and
// its debit. When the balance covers the exact total in micro-OMR the
// transaction commits; when it does not, the answer is 402 with the exact
// amount missing and the transaction rolls back, so the voucher is not
// redeemed. No card-payment session is opened and no subscription row is
// written on either path.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

// withCustomerClaims attaches a normal-customer JWT-claims context so the
// Checkout handler (which calls UserIDFromContext, not the operator-only
// requireVoucherIssuer guard) accepts the request.
func withCustomerClaims(r *http.Request, userID, email string) *http.Request {
	ctx := middleware.WithClaims(r.Context(), jwt.MapClaims{
		"sub":   userID,
		"email": email,
	})
	return r.WithContext(ctx)
}

// TestCheckout_VoucherCoversFullTotal_PaidByCredit is the regression test
// for "Marketplace checkout returns 503 when voucher already covers 100%
// of total". A customer with no prior credit redeems a promo code that
// covers the plan price; the handler completes the order from credit and
// returns 200 with `paid_by_credit: true`. No settings probe and no
// subscription write runs: sqlmock fails the test on any statement it
// was not told to expect.
func TestCheckout_VoucherCoversFullTotal_PaidByCredit(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	h := &Handler{
		Store:    store.New(db),
		Packages: offerClient(t, readOfferTree(t)),
	}

	// 1. GetCustomerByUserID — pre-existing customer (skip CreateCustomer).
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at",
	)).WithArgs("user-acme-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at",
		}).AddRow("cust-acme", "user-acme-1", "tenant-acme", nil, "ops@acme.test", time.Now()))

	// 2. The order is priced from the committed offer → XL 13.990 OMR.

	// 3. CreditOnlyCheckout — ONE transaction: the customer lock, the
	//    voucher redeemed (credit 14), the balance read (14 OMR), the order
	//    INSERT, the credit-spend ledger row, COMMIT. Nothing else.
	expectLockRedeemBalance(mock, "cust-acme", "WELCOME50", 14, 14000000)
	mock.ExpectQuery(regexp.QuoteMeta(
		"INSERT INTO orders",
	)).WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).
		AddRow("order-acme-1", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)",
	)).WithArgs("cust-acme", int64(-13990000), "order-payment", "order-acme-1", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 4. The voucher's credit writes the wallet-credited event in the same
	//    transaction, naming the new order, then the paid order's own event
	//    follows, before the COMMIT.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM orders WHERE customer_id = $1 AND status = 'completed'")).
		WithArgs("cust-acme", 50).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("order-acme-1"))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO event_outbox (id, subject, payload)")).
		WithArgs(sqlmock.AnyArg(), "catalyst.wallet.credited.v1",
			[]byte(`{"orderIds":["order-acme-1"],"amountMicro":14000000,"balanceAfterMicro":10000,"cause":"voucher"}`)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant-acme", sqlmock.AnyArg())
	expectKeyKeptAndCommit(mock)

	body, _ := json.Marshal(atShownTotal(h, checkoutRequest{
		PlanID:    "xl",
		TenantID:  "tenant-acme",
		PromoCode: "WELCOME50",
	}))
	req := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = withCustomerClaims(req, "user-acme-1", "ops@acme.test")
	ownsTenant(t, h, req, "user-acme-1", "tenant-acme")

	rec := httptest.NewRecorder()
	h.Checkout(rec, req)

	if rec.Code != http.StatusOK {
		raw, _ := io.ReadAll(rec.Body)
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, string(raw))
	}

	var resp checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.PaidByCredit {
		t.Errorf("paid_by_credit: want true, got false (response=%+v)", resp)
	}
	if resp.OrderID != "order-acme-1" {
		t.Errorf("order_id: want order-acme-1, got %q", resp.OrderID)
	}
	if resp.CreditBalance != 0 {
		t.Errorf("credit_balance: want 0 (0.010 OMR left, under one whole OMR), got %d",
			resp.CreditBalance)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_PreExistingCreditCoversTotal_PaidByCredit locks in the
// other half of the contract: a customer whose ledger balance ALREADY
// covers the order (no fresh promo redemption) settles from credit. This
// is the path seen when a previously-issued voucher was redeemed in an
// earlier session and the customer is now upgrading to a plan it covers.
func TestCheckout_PreExistingCreditCoversTotal_PaidByCredit(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	// GetCustomerByUserID — has 200 OMR of standing credit.
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at",
	)).WithArgs("user-acme-2").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at",
		}).AddRow("cust-acme-2", "user-acme-2", "tenant-acme-2", nil, "ops2@acme.test", time.Now()))

	// No promo code in request → no voucher statements. CreditOnlyCheckout:
	// 200 OMR standing balance under the lock, the XL order is 13.990.
	expectLockedBalance(mock, "cust-acme-2", 200000000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).
			AddRow("order-acme-2", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)",
	)).WithArgs("cust-acme-2", int64(-13990000), "order-payment", "order-acme-2", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant-acme-2", sqlmock.AnyArg())
	expectKeyKeptAndCommit(mock)

	body, _ := json.Marshal(atShownTotal(h, checkoutRequest{
		PlanID:   "xl",
		TenantID: "tenant-acme-2",
	}))
	req := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = withCustomerClaims(req, "user-acme-2", "ops2@acme.test")
	ownsTenant(t, h, req, "user-acme-2", "tenant-acme-2")

	rec := httptest.NewRecorder()
	h.Checkout(rec, req)

	if rec.Code != http.StatusOK {
		raw, _ := io.ReadAll(rec.Body)
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, string(raw))
	}

	var resp checkoutResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if !resp.PaidByCredit {
		t.Errorf("paid_by_credit: want true, got false")
	}
	if resp.CreditBalance != 186 {
		// 200 standing - 13.990 order = 186.010 leftover, 186 whole OMR.
		t.Errorf("credit_balance: want 186 leftover, got %d", resp.CreditBalance)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_VoucherPartialCover_402RollsBackRedemption is the t38
// TBD-V9 (#2000) regression test: a customer redeems voucher WALK-T38-2138
// (credit=10) on an order whose total exceeds the credit grant. The
// redemption (promo_codes.times_redeemed, the promo_redemptions row, the
// credit grant) must not survive the failed order, or the voucher stays
// Exhausted 1/1 with no order to show for it. The redemption is written in
// the checkout transaction, so the shortfall ROLLS IT BACK with the
// transaction: no undo statement runs, no commit runs, and the answer is
// 402 with the exact shortfall.
func TestCheckout_VoucherPartialCover_402RollsBackRedemption(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// XL total = 13.990 OMR. Voucher credit = 10. 3.990 OMR is missing.
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	// 1. GetCustomerByUserID.
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at",
	)).WithArgs("user-t38").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at",
		}).AddRow("cust-t38", "user-t38", "tenant-t38", nil, "walk@t38.test", time.Now()))

	// 2. The checkout transaction: lock, voucher credit=10 (does NOT cover
	//    the 13.990 OMR XL), balance 10 OMR under the lock, then ROLLBACK —
	//    the contract this test guards. No settings probe runs: there is no
	//    card payment to fall back to.
	expectLockRedeemBalance(mock, "cust-t38", "WALK-T38-2138", 10, 10000000)
	mock.ExpectRollback()

	body, _ := json.Marshal(atShownTotal(h, checkoutRequest{
		PlanID:    "xl",
		TenantID:  "tenant-t38",
		PromoCode: "WALK-T38-2138",
	}))
	req := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = withCustomerClaims(req, "user-t38", "walk@t38.test")
	ownsTenant(t, h, req, "user-t38", "tenant-t38")

	rec := httptest.NewRecorder()
	h.Checkout(rec, req)

	assertInsufficientCredit(t, rec, 3990000)
	if err := mock.ExpectationsWereMet(); err != nil {
		// A failure here typically means the transaction committed or the
		// voucher was redeemed outside it — exactly the regression this test
		// guards (voucher counter stays advanced after a refused order).
		t.Fatalf("unexpected store interactions (regression — voucher redeemed outside the rolled-back tx): %v", err)
	}
}

// assertInsufficientCredit checks the 402 answer of a short balance: the
// error code and the exact shortfall in micro-OMR.
func assertInsufficientCredit(t *testing.T, rec *httptest.ResponseRecorder, wantMissing int64) {
	t.Helper()
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("want 402, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Error        string `json:"error"`
		MissingMicro int64  `json:"missing_micro"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode 402 body: %v (body=%s)", err, rec.Body.String())
	}
	if body.Error != "insufficient-credit" || body.MissingMicro != wantMissing {
		t.Fatalf("402 body: got error=%q missing_micro=%d, want insufficient-credit %d",
			body.Error, body.MissingMicro, wantMissing)
	}
}

// expectRedeem programs the five voucher statements the checkout transaction
// runs between the customer lock and the balance read; it opens and closes no
// transaction of its own (expectCustomer, expectBalance and
// expectLockedBalance are in checkout_bss_test.go).
func expectRedeem(mock sqlmock.Sqlmock, custID, code string, credit int) {
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at",
	)).WithArgs(code).
		WillReturnRows(sqlmock.NewRows([]string{
			"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at",
		}).AddRow(credit, "OMR", true, 1, 0, nil))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM promo_redemptions")).
		WithArgs(custID, code).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO promo_redemptions")).
		WithArgs(custID, code).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE promo_codes SET times_redeemed")).
		WithArgs(code).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO credit_ledger (customer_id, amount_omr, reason)")).
		WithArgs(custID, credit, "promo:"+code).WillReturnResult(sqlmock.NewResult(0, 1))
}

// expectLockThenRedeem opens the checkout transaction with a voucher: BEGIN,
// the customer row lock, then the five voucher statements.
func expectLockThenRedeem(mock sqlmock.Sqlmock, custID, code string, credit int) {
	expectNoOrders(mock)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs(custID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(custID))
	expectNewCheckoutKey(mock)
	expectTenantPaid(mock, false)
	expectRedeem(mock, custID, code, credit)
}

// expectLockRedeemBalance is expectLockThenRedeem followed by the balance
// read under the lock, in micro-OMR (the balance includes the voucher).
func expectLockRedeemBalance(mock sqlmock.Sqlmock, custID, code string, credit int, micro int64) {
	expectLockThenRedeem(mock, custID, code, credit)
	expectBalance(mock, custID, micro)
}

// postXLCheckout posts a checkout of plan XL (13.990 OMR, 13990000 micro-OMR).
func postXLCheckout(t *testing.T, h *Handler, userID, custID, promo string) *httptest.ResponseRecorder {
	t.Helper()
	return postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: "tenant-" + custID, PromoCode: promo}, userID)
}

// TestCheckout_OneMicroShort_402WritesNothing: a standing balance one
// micro-OMR short of the total, read under the lock, answers 402 with
// missing_micro 1, rolls the transaction back and writes no order, no debit
// and no subscription — sqlmock fails on any write.
func TestCheckout_OneMicroShort_402WritesNothing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-short", "cust-short", "tenant-cust-short")
	expectLockedBalance(mock, "cust-short", 13989999)
	mock.ExpectRollback()

	assertInsufficientCredit(t, postXLCheckout(t, h, "user-short", "cust-short", ""), 1)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_BalanceEqualToTotal_PaidLeavesZero: a balance exactly equal
// to the total settles the order and leaves credit_balance 0.
func TestCheckout_BalanceEqualToTotal_PaidLeavesZero(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-equal", "cust-equal", "tenant-cust-equal")
	expectLockedBalance(mock, "cust-equal", 13990000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-equal", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(
		"INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)",
	)).WithArgs("cust-equal", int64(-13990000), "order-payment", "order-equal", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant-cust-equal", sqlmock.AnyArg())
	expectKeyKeptAndCommit(mock)

	rec := postXLCheckout(t, h, "user-equal", "cust-equal", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var resp checkoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.PaidByCredit || resp.OrderID != "order-equal" || resp.CreditBalance != 0 {
		t.Fatalf("got paid_by_credit=%v order_id=%q credit_balance=%d, want true order-equal 0",
			resp.PaidByCredit, resp.OrderID, resp.CreditBalance)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_BalanceReadFails_500RollsBackVoucher: a failed balance read
// under the lock is never taken as a zero balance; the answer is 500 with an
// error sentence and the transaction, holding the voucher redemption, rolls
// back.
func TestCheckout_BalanceReadFails_500RollsBackVoucher(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-bal", "cust-bal", "tenant-cust-bal")
	expectLockThenRedeem(mock, "cust-bal", "BALFAIL", 5)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000")).
		WithArgs("cust-bal", "OMR").WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	rec := postXLCheckout(t, h, "user-bal", "cust-bal", "BALFAIL")
	if rec.Code != http.StatusInternalServerError ||
		!strings.Contains(rec.Body.String(), "failed to complete credit-only checkout") {
		t.Fatalf("want 500 failed to complete credit-only checkout, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_SettlementFails_500RollsBackVoucher: when the order-and-debit
// transaction fails, the answer is 500 with an error sentence and the
// transaction, holding the voucher redemption, rolls back.
func TestCheckout_SettlementFails_500RollsBackVoucher(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-tx", "cust-tx", "tenant-cust-tx")
	expectLockRedeemBalance(mock, "cust-tx", "TXFAIL", 14, 14000000)
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).WillReturnError(errors.New("disk full"))
	mock.ExpectRollback()

	rec := postXLCheckout(t, h, "user-tx", "cust-tx", "TXFAIL")
	if rec.Code != http.StatusInternalServerError ||
		!strings.Contains(rec.Body.String(), "failed to complete credit-only checkout") {
		t.Fatalf("want 500 failed to complete credit-only checkout, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_StandingCreditPlusVoucherShort_402VoucherNotRedeemed: a
// wallet of 1.000 OMR and a 10.000 OMR voucher on an XL checkout of 13.990
// OMR. The balance under the lock, voucher included, is 11.000: the answer
// is 402 with the exact missing 2.990 OMR (2990000 micro-OMR), and the
// transaction that redeemed the voucher rolls back — no commit, no undo
// statement, so the wallet never holds less than its 1.000 OMR. The
// real-database twin, which reads the balance and the voucher back, is
// TestCreditOnlyCheckout_ShortWithVoucher_RollsBackRedemption in the store
// package.
func TestCheckout_StandingCreditPlusVoucherShort_402VoucherNotRedeemed(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-race", "cust-race", "tenant-cust-race")
	expectLockRedeemBalance(mock, "cust-race", "TENOFF", 10, 11000000)
	mock.ExpectRollback()

	assertInsufficientCredit(t, postXLCheckout(t, h, "user-race", "cust-race", "TENOFF"), 2990000)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckout_UsedUpVoucher_400WritesNothing: a voucher at its redemption
// limit is refused inside the checkout transaction with 400 and its reason;
// no balance is read, nothing is written, the transaction rolls back.
func TestCheckout_UsedUpVoucher_400WritesNothing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t))}

	expectCustomer(mock, "user-used", "cust-used", "tenant-cust-used")
	expectNoOrders(mock)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs("cust-used").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust-used"))
	expectNewCheckoutKey(mock)
	expectTenantPaid(mock, false)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at")).
		WithArgs("USEDUP").
		WillReturnRows(sqlmock.NewRows([]string{"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at"}).
			AddRow(10, "OMR", true, 1, 1, nil))
	mock.ExpectRollback()

	rec := postXLCheckout(t, h, "user-used", "cust-used", "USEDUP")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid promo code: promo code has reached its redemption limit") {
		t.Fatalf("want 400 naming the redemption limit, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected store interactions: %v", err)
	}
}

// TestCheckoutRateLimiter_2941 — locks the per-customer rate-limit
// contract from #2941. Same userID firing 6 quick checkouts gets the
// 6th rejected with TooManyRequests. Different userIDs are independent.
func TestCheckoutRateLimiter_2941(t *testing.T) {
	rl := &checkoutRateLimiter{
		buckets: make(map[string]*checkoutBucket),
		max:     5,
		window:  60 * time.Second,
	}
	for i := 0; i < 5; i++ {
		allowed, retryAfter := rl.Allow("user-A")
		if !allowed {
			t.Fatalf("request %d for user-A should be allowed (under cap)", i+1)
		}
		// #5634: an ALLOWED request must not advertise a wait. A limiter that
		// always hands back a window would satisfy the throttle assertions below
		// while telling every healthy customer to go away and come back.
		if retryAfter != 0 {
			t.Errorf("request %d for user-A allowed but advertised retryAfter=%d, want 0", i+1, retryAfter)
		}
	}
	// 6th request must be rejected.
	allowed, retryAfter := rl.Allow("user-A")
	if allowed {
		t.Errorf("6th request for user-A should be REJECTED (over cap)")
	}
	// #5634: and it must say how long to wait, within the real 60s window. The
	// marketplace renders this verbatim as "Wait N seconds"; when the handler
	// sent nothing the funnel guessed 10s into a 60s window, so the customer's
	// retry re-tripped this same limiter.
	if retryAfter < 55 || retryAfter > 60 {
		t.Errorf("rejected request should report the remaining 60s window, got retryAfter=%d", retryAfter)
	}
	// Different user — independent bucket, should pass.
	if allowed, _ := rl.Allow("user-B"); !allowed {
		t.Errorf("user-B should be allowed (independent bucket)")
	}
	// Empty userID — should pass (auth middleware handles 401).
	if allowed, _ := rl.Allow(""); !allowed {
		t.Errorf("empty userID should pass through (handled by auth layer)")
	}
}

// TestCheckout_RateLimited429_CarriesRetryWindow_5634 is the wire-level half of
// the #5634 (UAT row 92) guard: the throttled checkout response must carry its
// retry window in BOTH places a caller looks — the standard `Retry-After` header
// and the JSON body's `retry_after` — because `core/marketplace` renders it as
// the "wait N seconds" notice the customer acts on.
//
// Pre-fix this handler answered `respond.Error(...)`, i.e. `{"error": "..."}`
// with no window and no header, so the funnel fell back to its 10s default
// against a 60s window.
func TestCheckout_RateLimited429_CarriesRetryWindow_5634(t *testing.T) {
	const userID = "user-5634-throttled"

	// Drive the limiter straight into its rejected state so the handler
	// short-circuits before any store access.
	globalCheckoutRateLimiter.mu.Lock()
	globalCheckoutRateLimiter.buckets[userID] = &checkoutBucket{count: 99, windowStart: time.Now()}
	globalCheckoutRateLimiter.mu.Unlock()
	t.Cleanup(func() {
		globalCheckoutRateLimiter.mu.Lock()
		delete(globalCheckoutRateLimiter.buckets, userID)
		globalCheckoutRateLimiter.mu.Unlock()
	})

	h := &Handler{}
	body, _ := json.Marshal(checkoutRequest{PlanID: "plan-starter", TenantID: "tenant-5634"})
	req := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = withCustomerClaims(req, userID, "walk@t99.omani.works")

	rec := httptest.NewRecorder()
	h.Checkout(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		raw, _ := io.ReadAll(rec.Body)
		t.Fatalf("want 429, got %d (body=%s)", rec.Code, string(raw))
	}

	hdr := rec.Header().Get("Retry-After")
	if hdr == "" {
		t.Fatalf("429 carries no Retry-After header — an intermediary-agnostic client has no window to show")
	}
	hdrSec, err := strconv.Atoi(hdr)
	if err != nil {
		t.Fatalf("Retry-After header %q is not delta-seconds: %v", hdr, err)
	}
	if hdrSec < 1 || hdrSec > 60 {
		t.Errorf("Retry-After=%d outside the limiter's 60s window", hdrSec)
	}

	var payload struct {
		Error      string `json:"error"`
		RetryAfter int    `json:"retry_after"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("429 body is not JSON: %v", err)
	}
	if payload.RetryAfter != hdrSec {
		t.Errorf("body retry_after=%d disagrees with Retry-After header=%d", payload.RetryAfter, hdrSec)
	}
	if payload.Error == "" {
		t.Errorf("429 body carries no error message")
	}
}

// TestPriceOrder_TopologyReachesThePrice guards #5104 facet B: the hw255
// funnel walk proved a plan-M + active-hot-standby cart showed one price on
// /review and billed another — the topology never reached the pricing seam.
// The topology is priced server-side from the offer's dr_topology cell.
func TestPriceOrder_TopologyReachesThePrice(t *testing.T) {
	h := &Handler{Packages: offerClient(t, readOfferTree(t))}

	p, err := h.priceOrder(context.Background(), pricingRequest{PlanID: "m", Topology: topologyActiveHotStandby})
	if err != nil {
		t.Fatalf("priceOrder(active-hot-standby): %v", err)
	}
	if p.TotalBaisa != 9490 || p.TopologyBaisa != 5000 {
		t.Errorf("total %d topology %d, want 9490 / 5000 (M 4.490 + the hot-standby add-on 5.000)", p.TotalBaisa, p.TopologyBaisa)
	}

	p, err = h.priceOrder(context.Background(), pricingRequest{PlanID: "m", Topology: topologySingleRegion})
	if err != nil {
		t.Fatalf("priceOrder(single-region): %v", err)
	}
	if p.TotalBaisa != 4490 || p.TopologyBaisa != 0 {
		t.Errorf("single-region total %d topology %d, want 4490 / 0", p.TotalBaisa, p.TopologyBaisa)
	}
}

// TestNormalizeTopology covers the canonical vocabulary + fail-closed default.
func TestNormalizeTopology(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{"", topologySingleRegion, false},
		{topologySingleRegion, topologySingleRegion, false},
		{topologyActiveHotStandby, topologyActiveHotStandby, false},
		{"active_hot_standby", "", true}, // wrong dialect must NOT pass silently
		{"multi-region", "", true},
	} {
		got, err := normalizeTopology(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeTopology(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("normalizeTopology(%q) = %q,%v want %q", tc.in, got, err, tc.want)
		}
	}
}
