package store

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// expectTenantPaid is the question under the locks: does the order's tenant
// have a paid order already?
func expectTenantPaid(mock sqlmock.Sqlmock, paid bool) {
	mock.ExpectExec(regexp.QuoteMeta("SELECT pg_advisory_xact_lock(")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT EXISTS (SELECT 1 FROM orders WHERE tenant_id = $1 AND status = 'completed')")).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(paid))
}

// TestCreditOnlyCheckout_TenantHasAPaidOrder: nothing is redeemed, written or
// debited; the transaction is undone.
func TestCreditOnlyCheckout_TenantHasAPaidOrder(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM customers WHERE id = $1 FOR UPDATE")).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, true)
	mock.ExpectRollback()
	if _, err := New(db).CreditOnlyCheckout(context.Background(), voucherCheckout(), nil); !errors.Is(err, ErrOrderAlreadyPaid) {
		t.Fatalf("want ErrOrderAlreadyPaid, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
