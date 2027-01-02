package handlers

// revenue_test.go — the revenue rollup reads the completed orders; a failed
// read answers an error, never a summary of zeros.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

func expectRevenueValue(mock sqlmock.Sqlmock, query string, value int) {
	mock.ExpectQuery(`^` + regexp.QuoteMeta(query) + `$`).
		WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(value))
}

func getRevenue(t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	r := withSuperadmin(httptest.NewRequest(http.MethodGet, "/billing/admin/revenue", nil))
	w := httptest.NewRecorder()
	h.AdminRevenue(w, r)
	return w
}

func TestAdminRevenue_ServesTheCompletedOrderFigures(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	expectRevenueValue(mock, `SELECT COALESCE(SUM(amount_omr), 0) FROM orders WHERE status = 'completed' AND currency = $1`, 30)
	expectRevenueValue(mock, `SELECT COUNT(*) FROM customers`, 4)
	expectRevenueValue(mock, `SELECT COUNT(*) FROM customers WHERE created_at >= date_trunc('month', now())`, 1)
	expectRevenueValue(mock, `SELECT COUNT(DISTINCT tenant_id) FROM orders WHERE status = 'completed'`, 2)

	w := getRevenue(t, &Handler{Store: store.New(db)})
	wantStatusBody(t, w, http.StatusOK,
		`{"active_subscriptions":2,"new_this_month":1,"total_customers":4,"total_mrr":30,"total_mrr_baisa":30000}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock unmet: %v", err)
	}
}

func TestAdminRevenue_FailedReadIs500(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(SUM(amount_omr), 0) FROM orders`)).
		WillReturnError(errors.New("connection reset"))

	w := getRevenue(t, &Handler{Store: store.New(db)})
	wantStatusBody(t, w, http.StatusInternalServerError, `{"error":"failed to get revenue summary"}`)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock unmet: %v", err)
	}
}
