package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

// Both revoke routes record the person of the verified token, whatever the
// request says.
func TestRevokeVoucher_RecordsThePersonOfTheToken(t *testing.T) {
	routes := map[string]struct {
		path string
		call func(*Handler) http.HandlerFunc
	}{
		"voucher": {"/billing/vouchers/revoke/WELCOME2026X", func(h *Handler) http.HandlerFunc { return h.RevokeVoucher }},
		"promo":   {"/billing/admin/promos/WELCOME2026X", func(h *Handler) http.HandlerFunc { return h.AdminDeletePromo }},
	}
	tokens := map[string]struct {
		claims jwt.MapClaims
		want   string
	}{
		"email":    {jwt.MapClaims{"sub": "operator-1", "email": "admin@example.test", "role": "superadmin"}, "admin@example.test"},
		"no email": {jwt.MapClaims{"sub": "operator-1", "role": "superadmin"}, "operator-1"},
		"blank":    {jwt.MapClaims{"sub": "operator-1", "email": " ", "role": "superadmin"}, "operator-1"},
	}
	for routeName, route := range routes {
		for tokenName, token := range tokens {
			t.Run(routeName+"/"+tokenName, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer func() { _ = db.Close() }()
				mock.ExpectExec(regexp.QuoteMeta(`UPDATE promo_codes SET deleted_at = now(), active = false, revoked_by = $2`)).
					WithArgs("WELCOME2026X", token.want).
					WillReturnResult(sqlmock.NewResult(0, 1))

				r := httptest.NewRequest(http.MethodDelete, route.path+"?revoked_by=forged",
					bytes.NewReader([]byte(`{"revoked_by":"forged"}`)))
				r.SetPathValue("code", "WELCOME2026X")
				r = r.WithContext(middleware.WithClaims(r.Context(), token.claims))
				w := httptest.NewRecorder()
				route.call(&Handler{Store: store.New(db)})(w, r)

				if w.Code >= 300 {
					t.Fatalf("got %d (body=%s)", w.Code, w.Body.String())
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("sqlmock unmet: %v", err)
				}
			})
		}
	}
}

// The voucher list answers a revoked voucher with its time and its person.
func TestListVouchers_KeepsRevoked(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	at := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM promo_codes ORDER BY created_at DESC$`).
		WillReturnRows(sqlmock.NewRows([]string{
			"code", "credit_omr", "currency", "description", "plan_tier", "active",
			"max_redemptions", "times_redeemed", "created_at", "deleted_at", "revoked_by",
		}).
			AddRow("LIVE", 10, "OMR", "", "", true, 0, 0, at, nil, "").
			AddRow("GONE", 10, "OMR", "", "", false, 0, 0, at, at, "admin@example.test"))

	w := httptest.NewRecorder()
	(&Handler{Store: store.New(db)}).ListVouchers(w, withSuperadmin(httptest.NewRequest(http.MethodGet, "/billing/vouchers/list", nil)))

	var got []map[string]any
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || len(got) != 2 {
		t.Fatalf("got %d, %d vouchers, err %v", w.Code, len(got), err)
	}
	if got[1]["deleted_at"] != "2026-12-01T10:30:00Z" || got[1]["revoked_by"] != "admin@example.test" {
		t.Errorf("revoked voucher: %v", got[1])
	}
	for _, k := range []string{"deleted_at", "revoked_by"} {
		if _, ok := got[0][k]; ok {
			t.Errorf("live voucher carries %s: %v", k, got[0])
		}
	}
}

// Issuing answers the row as it is stored: live, whatever the body claimed.
func TestIssueVoucher_IgnoresRevokedFieldsOfTheBody(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery(`INSERT INTO promo_codes`).WillReturnRows(sqlmock.NewRows([]string{"currency"}).AddRow("OMR"))

	r := withSuperadmin(httptest.NewRequest(http.MethodPost, "/billing/vouchers/issue", bytes.NewReader([]byte(
		`{"code":"WELCOME2026X","credit_omr":5,"active":true,"deleted_at":"2026-12-01T10:30:00Z","revoked_by":"forged"}`))))
	w := httptest.NewRecorder()
	(&Handler{Store: store.New(db)}).IssueVoucher(w, r)

	var got map[string]any
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("got %d, err %v", w.Code, err)
	}
	if got["deleted_at"] != nil || got["revoked_by"] != nil {
		t.Errorf("the answer carries the revoked fields of the body: %v", got)
	}
}
