package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestBaisaToOMR_And_OMRToBaisa checks the conversion helpers produce the
// expected millibaisa-precision results used at the API boundary.
func TestBaisaToOMR_And_OMRToBaisa(t *testing.T) {
	cases := []struct {
		baisa int64
		omr   float64
	}{
		{0, 0.0},
		{1, 0.001},
		{500, 0.5},
		{1000, 1.0},
		{5750, 5.75},
		{50000, 50.0},
	}
	for _, c := range cases {
		if got := BaisaToOMR(c.baisa); got != c.omr {
			t.Errorf("BaisaToOMR(%d) = %v, want %v", c.baisa, got, c.omr)
		}
	}

	if got := OMRToBaisa(50); got != 50000 {
		t.Errorf("OMRToBaisa(50) = %d, want 50000", got)
	}
	if got := OMRToBaisa(0); got != 0 {
		t.Errorf("OMRToBaisa(0) = %d, want 0", got)
	}
}

// TestCreateOrder_DerivesBaisaFromOMR ensures the existing credit-settled
// checkout path (which uses whole-OMR ints) still writes a correct
// amount_baisa column value, so downstream baisa-aware consumers see the
// right number.
func TestCreateOrder_DerivesBaisaFromOMR(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()

	s := New(db)
	rows := sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-uuid", time.Now())
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WithArgs(
			"cust", "tenant", "plan",
			sqlmock.AnyArg(), sqlmock.AnyArg(),
			"single-region", // topology (default when unset)
			42,              // amount_omr
			int64(42000),    // amount_baisa
			"pending",
			sqlmock.AnyArg(), // stripe_session_id
			sqlmock.AnyArg(), // promo_code (#91)
			sqlmock.AnyArg(), // package_sku (#6971)
			"offer:7",        // price_source — the committed offer the price came from
			sqlmock.AnyArg(), // addon_lines (#6971)
			"capped",         // overage_mode — defaulted when the caller sets none
			nil,              // grow_ceiling — NULL when capped
			nil,              // spend_limit_month — NULL when unset
			int64(0),         // prepaid_baisa — 0 when the caller sets none (#6971)
			int64(7),         // offer_version
			nil,              // org_change: NULL unless the order changes a running Organization
		).
		WillReturnRows(rows)

	o := &Order{
		CustomerID: "cust", TenantID: "tenant", PlanID: "plan",
		AmountOMR: 42, Status: "pending", PriceSource: "offer:7", OfferVersion: 7,
	}
	if err := s.CreateOrder(context.Background(), o); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	if o.AmountBaisa != 42000 {
		t.Errorf("AmountBaisa: got %d, want 42000", o.AmountBaisa)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestOrderWrites_RefuseAnEmptyPriceSource: an order that does not say which
// committed offer priced it is refused before any SQL runs, on both write
// paths, with a sentence naming the missing field.
func TestOrderWrites_RefuseAnEmptyPriceSource(t *testing.T) {
	for _, source := range []string{"", "   "} {
		for name, write := range map[string]func(*Store, *Order) error{
			"create order": func(s *Store, o *Order) error { return s.CreateOrder(context.Background(), o) },
			"credit-only checkout": func(s *Store, o *Order) error {
				_, err := s.CreditOnlyCheckout(context.Background(), o, nil)
				return err
			},
		} {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock new: %v", err)
			}
			o := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "m", AmountOMR: 5, Status: "completed", PriceSource: source}
			err = write(New(db), o)
			if !errors.Is(err, errNoPriceSource) || !strings.Contains(err.Error(), "price_source is required") {
				t.Errorf("%s with price_source %q: want the price_source refusal, got %v", name, source, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			_ = db.Close()
		}
	}
}

// TestDeletePromoCode_SoftDelete is the regression for #91.
//
// The previous implementation ran DELETE on promo_codes AND promo_redemptions
// in a single tx, which destroyed the audit trail of who had redeemed the
// code. After the fix, DeletePromoCode must:
//   - issue a single UPDATE that sets deleted_at = now() and active = false
//   - NOT touch promo_redemptions (so past redemptions stay visible)
//   - NOT issue DELETE against promo_codes
//   - return sql.ErrNoRows when the code is missing or already deleted
func TestDeletePromoCode_SoftDelete(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE promo_codes SET deleted_at = now(), active = false, revoked_by = $2
		 WHERE code = $1 AND deleted_at IS NULL`)).
		WithArgs("WELCOME-2026", "admin@example.test").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.DeletePromoCode(context.Background(), "WELCOME-2026", "admin@example.test"); err != nil {
		t.Fatalf("DeletePromoCode: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestDeletePromoCode_AlreadyGoneReturnsNoRows ensures deleting a non-existent
// or already-soft-deleted code returns sql.ErrNoRows so the HTTP handler can
// map it to 404, matching the legacy hard-delete contract.
func TestDeletePromoCode_AlreadyGoneReturnsNoRows(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	mock.ExpectExec(regexp.QuoteMeta(`UPDATE promo_codes SET deleted_at`)).
		WithArgs("NEVER-EXISTED", "admin@example.test").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = s.DeletePromoCode(context.Background(), "NEVER-EXISTED", "admin@example.test")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	// Caller checks errors.Is(err, sql.ErrNoRows) via the existing handler
	// code path. Compare directly since DeletePromoCode returns the sentinel.
	if err.Error() != "sql: no rows in result set" {
		t.Errorf("want sql.ErrNoRows, got %q", err.Error())
	}
}

// TestRedeemPromoCode_SoftDeletedRejected locks in the #91 contract on the
// redemption side: a code whose deleted_at is set must behave as if it does
// not exist, returning "promo code not found" and NOT incrementing
// times_redeemed.
func TestRedeemPromoCode_SoftDeletedRejected(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	expectRedeemBegins(mock, "cust-id")
	deletedAt := time.Now().Add(-time.Hour)
	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at
		 FROM promo_codes WHERE code = $1 FOR UPDATE`)).
		WithArgs("RETIRED").
		WillReturnRows(sqlmock.NewRows([]string{"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at"}).
			AddRow(10, "OMR", true, 100, 5, deletedAt))
	// The UPDATE incrementing times_redeemed must NOT happen.
	mock.ExpectRollback()

	credit, err := s.RedeemPromoCode(context.Background(), "cust-id", "RETIRED")
	if err == nil {
		t.Fatal("expected error for soft-deleted promo, got nil")
	}
	if credit != 0 {
		t.Errorf("want credit=0 on rejection, got %d", credit)
	}
	if err.Error() != "promo code not found" {
		t.Errorf("want 'promo code not found' (parity with non-existent codes), got %q", err.Error())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// expectCustomerLock opens a CreditOnlyCheckout transaction: BEGIN, the
// customer row lock, then the balance read under it, in micro-OMR.
func expectCustomerLock(mock sqlmock.Sqlmock, custID string, balance int64) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs(custID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(custID))
	expectTenantPaid(mock, false)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000`)).
		WithArgs(custID, "OMR").WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(balance))
}

// TestCreditOnlyCheckout_ShortUnderLockWritesNothing: the balance judged is the
// one read after the customer row lock. A concurrent spend left 0.010 for this
// 13.990 order: the answer is *InsufficientCreditError missing exactly
// 13980000 micro-OMR, the transaction rolls back and nothing is inserted.
func TestCreditOnlyCheckout_ShortUnderLockWritesNothing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()

	expectCustomerLock(mock, "cust", 10000)
	mock.ExpectRollback()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0"}
	_, err = New(db).CreditOnlyCheckout(context.Background(), order, nil)
	var short *InsufficientCreditError
	if !errors.As(err, &short) || short.MissingMicro != 13980000 || !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("want *InsufficientCreditError missing 13980000, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_CommitsOrderAndDebit is the happy-path regression
// for #92: the two DB writes (order, ledger debit) run inside one transaction
// and commit together. No subscription row is written: sqlmock fails the
// test on any statement it was not told to expect.
func TestCreditOnlyCheckout_CommitsOrderAndDebit(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	expectCustomerLock(mock, "cust", 9000000)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WithArgs(
			"cust", "tenant", "plan",
			sqlmock.AnyArg(), sqlmock.AnyArg(), // apps, addons
			sqlmock.AnyArg(), // topology
			9, int64(9000),   // amount_omr, amount_baisa
			"completed",
			sqlmock.AnyArg(), sqlmock.AnyArg(), // stripe_session_id (nil), promo_code (nil)
			sqlmock.AnyArg(), "offer:0", sqlmock.AnyArg(), // package_sku, price_source, addon_lines (#6971)
			"capped", nil, nil, // overage_mode, grow_ceiling, spend_limit_month
			int64(0), // prepaid_baisa (#6971)
			int64(0), // offer_version
			nil,      // org_change
			"OMR",
		).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-id", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)`)).
		WithArgs("cust", int64(-9000000), "order-payment", "order-id", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "plan", AmountOMR: 9, Status: "completed", PriceSource: "offer:0"}
	after, err := s.CreditOnlyCheckout(context.Background(), order, nil)
	if err != nil {
		t.Fatalf("CreditOnlyCheckout: %v", err)
	}
	if after != 0 {
		t.Errorf("balance after: got %d micro-OMR, want 0 (9.000 locked, 9.000 debited)", after)
	}
	if order.ID != "order-id" {
		t.Errorf("order.ID: got %q, want order-id", order.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_RollsBackOnLedgerFailure is the core of #92: if the
// ledger debit fails, the order insert is rolled back with it, so no order
// stands without its debit and no debit without its order.
func TestCreditOnlyCheckout_RollsBackOnLedgerFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	expectCustomerLock(mock, "cust", 12000000)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-id", time.Now()))
	// The second write fails — the transaction must roll back.
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger`)).
		WillReturnError(fmt.Errorf("simulated constraint violation"))
	mock.ExpectRollback()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "plan", AmountOMR: 12, Status: "completed", PriceSource: "offer:0"}
	_, err = s.CreditOnlyCheckout(context.Background(), order, nil)
	if err == nil || err.Error() != "store: credit-only spend credit: simulated constraint violation" {
		t.Fatalf("want the ledger failure, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_ZeroTotalSkipsLedger ensures a fully-discounted
// order (e.g. promo covers a free-tier plan) does not insert a ledger row
// with amount 0, matching SpendCredit's own no-op behaviour.
func TestCreditOnlyCheckout_ZeroTotalSkipsLedger(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	expectCustomerLock(mock, "cust", 0)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-id", time.Now()))
	// No ledger insert expected for a zero total (AmountBaisa = 0).
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "plan", AmountOMR: 0, Status: "completed", PriceSource: "offer:0"}
	if _, err := s.CreditOnlyCheckout(context.Background(), order, nil); err != nil {
		t.Fatalf("CreditOnlyCheckout: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_DebitsExactTotal: an order of 10.500 (whole-OMR view
// 11) debits exactly 10.500 — amount_omr 0, amount_micro_omr -10500000 — not
// the whole-unit 11.
func TestCreditOnlyCheckout_DebitsExactTotal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := New(db)

	expectCustomerLock(mock, "cust", 10500000)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-m", time.Now()))
	mock.ExpectExec(`INSERT INTO credit_ledger \(customer_id, amount_omr, amount_micro_omr, reason, order_id, currency\)\s+VALUES \(\$1, 0, \$2, \$3, \$4, \$5\)`).
		WithArgs("cust", int64(-10500000), "order-payment", "order-m", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "m", AmountOMR: 11, AmountBaisa: 10500, Status: "completed", PriceSource: "offer:0"}
	if _, err := s.CreditOnlyCheckout(context.Background(), order, nil); err != nil {
		t.Fatalf("CreditOnlyCheckout: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// expectRedeemInTx programs the five voucher statements CreditOnlyCheckout
// runs between the customer lock and the balance read, inside its own
// transaction (no BEGIN or COMMIT of their own).
func expectRedeemInTx(mock sqlmock.Sqlmock, custID, code string, credit int) {
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at FROM promo_codes WHERE code = $1 FOR UPDATE`)).
		WithArgs(code).
		WillReturnRows(sqlmock.NewRows([]string{"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at"}).
			AddRow(credit, "OMR", true, 1, 0, nil))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*) FROM promo_redemptions`)).
		WithArgs(custID, code).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO promo_redemptions`)).
		WithArgs(custID, code).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE promo_codes SET times_redeemed`)).
		WithArgs(code).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, reason)`)).
		WithArgs(custID, credit, "promo:"+code).WillReturnResult(sqlmock.NewResult(0, 1))
}

// TestCreditOnlyCheckout_VoucherShort_RedeemsInTxAndRollsBack: the voucher is
// redeemed AFTER the customer lock and BEFORE the balance read, in the one
// transaction; a total the balance does not cover returns the shortfall and
// the transaction rolls back — no COMMIT runs, so the redemption is undone by
// the database. sqlmock fails on a commit or on any undo statement.
func TestCreditOnlyCheckout_VoucherShort_RedeemsInTxAndRollsBack(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, false)
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000`)).
		WithArgs("cust", "OMR").WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(int64(11000000)))
	mock.ExpectRollback()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	after, err := New(db).CreditOnlyCheckout(context.Background(), order, nil)
	var short *InsufficientCreditError
	if !errors.As(err, &short) || short.MissingMicro != 2990000 || after != 0 {
		t.Fatalf("want *InsufficientCreditError missing 2990000 and balance-after 0, got %v, %d", err, after)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_VoucherCovers_ReturnsBalanceAfter: the voucher
// credit counts in the balance read under the lock, and the balance returned
// is that balance less the exact debit.
func TestCreditOnlyCheckout_VoucherCovers_ReturnsBalanceAfter(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, false)
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000`)).
		WithArgs("cust", "OMR").WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(int64(15000000)))
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-v", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)`)).
		WithArgs("cust", int64(-13990000), "order-payment", "order-v", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectWalletCredited(mock, "cust", []string{"order-v"}, WalletCredited{
		OrderIDs: []string{"order-v"}, AmountMicro: 10000000, BalanceAfterMicro: 1010000, Cause: "voucher",
	})
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	after, err := New(db).CreditOnlyCheckout(context.Background(), order, nil)
	if err != nil || after != 1010000 {
		t.Fatalf("want balance-after 1010000 micro-OMR, got %d, %v", after, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_InvalidVoucher_PromoCodeErrorRollsBack: a voucher
// that cannot be redeemed returns *PromoCodeError with its reason, reads no
// balance and writes nothing; the transaction rolls back.
func TestCreditOnlyCheckout_InvalidVoucher_PromoCodeErrorRollsBack(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, false)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at FROM promo_codes WHERE code = $1 FOR UPDATE`)).
		WithArgs("USED").
		WillReturnRows(sqlmock.NewRows([]string{"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at"}).
			AddRow(10, "OMR", true, 1, 1, nil))
	mock.ExpectRollback()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "USED"}
	_, err = New(db).CreditOnlyCheckout(context.Background(), order, nil)
	var pe *PromoCodeError
	if !errors.As(err, &pe) || pe.Reason != "promo code has reached its redemption limit" {
		t.Fatalf("want *PromoCodeError redemption limit, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestCreditOnlyCheckout_LockOrBalanceReadFails_RollsBack reaches the error
// branches of the customer lock and of the balance read under it: each
// returns a wrapped error naming the step, never a zero balance or a
// shortfall, and the transaction rolls back with nothing written.
func TestCreditOnlyCheckout_LockOrBalanceReadFails_RollsBack(t *testing.T) {
	cases := map[string]struct {
		program func(sqlmock.Sqlmock)
		want    string
	}{
		"lock": {
			program: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
					WithArgs("cust").WillReturnError(sql.ErrNoRows)
			},
			want: "store: credit-only lock customer: sql: no rows in result set",
		},
		"balance": {
			program: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
					WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
				expectTenantPaid(mock, false)
				mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000`)).
					WithArgs("cust", "OMR").WillReturnError(fmt.Errorf("connection reset"))
			},
			want: "store: credit-only checkout: store: wallet balance: connection reset",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock new: %v", err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectBegin()
			tc.program(mock)
			mock.ExpectRollback()

			order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0"}
			_, err = New(db).CreditOnlyCheckout(context.Background(), order, nil)
			var short *InsufficientCreditError
			if err == nil || err.Error() != tc.want || errors.As(err, &short) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sqlmock expectations: %v", err)
			}
		})
	}
}

// TestSpendCredit_DebitsExactAmount: SpendCredit books the exact amount in
// amount_micro_omr and nothing in amount_omr; a zero amount writes nothing.
func TestSpendCredit_DebitsExactAmount(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := New(db)

	mock.ExpectExec(`INSERT INTO credit_ledger \(customer_id, amount_omr, amount_micro_omr, reason, order_id\)\s+VALUES \(\$1, 0, \$2, \$3, \$4\)`).
		WithArgs("cust", int64(-4490000), "order-payment", "order-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := s.SpendCredit(context.Background(), "cust", "order-1", 4490); err != nil {
		t.Fatalf("SpendCredit: %v", err)
	}
	if err := s.SpendCredit(context.Background(), "cust", "order-2", 0); err != nil {
		t.Fatalf("SpendCredit zero: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestFloorDiv: the whole and baisa views of an exact balance round down, also
// below zero, where Go's integer division rounds toward zero.
func TestFloorDiv(t *testing.T) {
	for _, c := range []struct{ a, b, want int64 }{
		{500000, MicroPerOMR, 0},
		{500000, MicroPerBaisa, 500},
		{11000000, MicroPerOMR, 11},
		{10999999, MicroPerOMR, 10},
		{-234, MicroPerBaisa, -1},
		{-10500000, MicroPerOMR, -11},
		{-10500000, MicroPerBaisa, -10500},
		{0, MicroPerOMR, 0},
	} {
		if got := FloorDiv(c.a, c.b); got != c.want {
			t.Errorf("FloorDiv(%d, %d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestListPromoCodes_ExcludesSoftDeleted checks the read side of #91: the
// admin listing hides tombstones so "delete" in the UI appears to work.
func TestListPromoCodes_ExcludesSoftDeleted(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer db.Close()
	s := New(db)

	// The query must filter WHERE deleted_at IS NULL.
	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT code, credit_omr, currency, description, plan_tier, active, max_redemptions, times_redeemed, created_at, deleted_at, revoked_by
		 FROM promo_codes WHERE deleted_at IS NULL ORDER BY created_at DESC`)).
		WillReturnRows(sqlmock.NewRows([]string{
			"code", "credit_omr", "currency", "description", "plan_tier", "active",
			"max_redemptions", "times_redeemed", "created_at", "deleted_at", "revoked_by",
		}).AddRow("LIVE", 10, "OMR", "", "", true, 100, 5, time.Now(), nil, ""))

	out, err := s.ListPromoCodes(context.Background())
	if err != nil {
		t.Fatalf("ListPromoCodes: %v", err)
	}
	if len(out) != 1 || out[0].Code != "LIVE" {
		t.Fatalf("unexpected list: %+v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

const (
	revenueMRRSQL    = `SELECT COALESCE(SUM(amount_omr), 0) FROM orders WHERE status = 'completed' AND currency = $1`
	revenueCustSQL   = `SELECT COUNT(*) FROM customers`
	revenueNewSQL    = `SELECT COUNT(*) FROM customers WHERE created_at >= date_trunc('month', now())`
	revenueActiveSQL = `SELECT COUNT(DISTINCT tenant_id) FROM orders WHERE status = 'completed'`
)

func expectRevenueRead(mock sqlmock.Sqlmock, query string, value int) {
	mock.ExpectQuery(`^` + regexp.QuoteMeta(query) + `$`).
		WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(value))
}

// The revenue summary is read from the completed orders: the paid total, and
// the Organizations that hold a completed order. No subscription row is read.
func TestGetRevenueSummary_ReadsTheCompletedOrders(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := New(db)

	expectRevenueRead(mock, revenueMRRSQL, 30)
	expectRevenueRead(mock, revenueCustSQL, 4)
	expectRevenueRead(mock, revenueNewSQL, 1)
	expectRevenueRead(mock, revenueActiveSQL, 2)

	rs, err := s.GetRevenueSummary(context.Background())
	if err != nil {
		t.Fatalf("GetRevenueSummary: %v", err)
	}
	want := RevenueSummary{TotalMRR: 30, TotalCustomers: 4, NewThisMonth: 1, ActiveSubscriptions: 2}
	if *rs != want {
		t.Errorf("revenue summary = %+v, want %+v", *rs, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// A failed read is an error naming the figure, never a zero in the summary.
func TestGetRevenueSummary_FailedReadIsAnError(t *testing.T) {
	reads := []string{revenueMRRSQL, revenueCustSQL, revenueNewSQL, revenueActiveSQL}
	wantErr := []string{
		"store: revenue summary mrr: connection reset",
		"store: revenue summary customers: connection reset",
		"store: revenue summary new this month: connection reset",
		"store: revenue summary active subs: connection reset",
	}
	for failAt := range reads {
		t.Run(wantErr[failAt], func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock new: %v", err)
			}
			defer func() { _ = db.Close() }()
			s := New(db)
			for i := 0; i < failAt; i++ {
				expectRevenueRead(mock, reads[i], 1)
			}
			mock.ExpectQuery(`^` + regexp.QuoteMeta(reads[failAt]) + `$`).
				WillReturnError(errors.New("connection reset"))

			rs, err := s.GetRevenueSummary(context.Background())
			if rs != nil {
				t.Errorf("a failed read returned a summary %+v", *rs)
			}
			if err == nil || err.Error() != wantErr[failAt] {
				t.Fatalf("error = %v, want %q", err, wantErr[failAt])
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sqlmock expectations: %v", err)
			}
		})
	}
}
