package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

// TestPaidOrder: billing's word on an Organization's paid order goes to the
// customer who paid and to a superadmin. Nobody else learns that one exists,
// and a read that failed is never answered as "not paid".
func TestPaidOrder(t *testing.T) {
	const paid, none, broken = "paid", "none", "broken"
	for name, tc := range map[string]struct {
		user, role, order string
		code              int
	}{
		"the customer who paid":        {"user-a", "customer", paid, http.StatusOK},
		"a superadmin":                 {"admin", "superadmin", paid, http.StatusOK},
		"another customer":             {"user-b", "customer", paid, http.StatusNotFound},
		"nothing paid, the customer":   {"user-a", "customer", none, http.StatusNotFound},
		"nothing paid, a superadmin":   {"admin", "superadmin", none, http.StatusNotFound},
		"the orders cannot be read":    {"admin", "superadmin", broken, http.StatusInternalServerError},
		"a caller who never was asked": {"", "", paid, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			find := mock.ExpectQuery(regexp.QuoteMeta("SELECT o.id FROM orders o WHERE o.tenant_id = $1 AND o.status = 'completed' AND NOT EXISTS (SELECT 1 FROM order_pay_backs")).WithArgs("org-a")
			switch tc.order {
			case broken:
				find.WillReturnError(errors.New("connection lost"))
			case none:
				find.WillReturnRows(sqlmock.NewRows([]string{"id"}))
			default:
				find.WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("order-1"))
				mock.ExpectQuery(regexp.QuoteMeta("FROM orders o")).WithArgs("order-1").WillReturnRows(
					sqlmock.NewRows([]string{"id", "customer_id", "tenant_id", "plan_id", "apps", "addons", "topology",
						"amount_omr", "amount_baisa", "status", "stripe_session_id", "created_at", "promo_code", "deleted_at",
						"package_sku", "price_source", "addon_lines", "overage_mode", "grow_ceiling", "spend_limit_month",
						"prepaid_baisa", "offer_version", "org_change"}).
						AddRow("order-1", "cust-a", "org-a", "xl", []byte(`["wordpress"]`), []byte(`[]`), "",
							0, 13990, "completed", nil, time.Now(), nil, nil,
							nil, "offer:0", []byte(`[]`), "", nil, nil, 0, 0, nil))
			}
			customer := mock.ExpectQuery(regexp.QuoteMeta("SELECT id, user_id, tenant_id, stripe_customer_id, email, created_at")).WithArgs(tc.user)
			rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "stripe_customer_id", "email", "created_at"})
			if tc.user == "user-a" {
				rows.AddRow("cust-a", "user-a", "org-a", nil, "a@acme.test", time.Now())
			}
			if tc.user == "user-b" {
				rows.AddRow("cust-b", "user-b", "org-b", nil, "b@acme.test", time.Now())
			}
			customer.WillReturnRows(rows)

			mux := http.NewServeMux()
			mux.HandleFunc("GET /billing/tenants/{id}/paid-order", (&Handler{Store: store.New(db)}).PaidOrder)
			r := httptest.NewRequest(http.MethodGet, "/billing/tenants/org-a/paid-order", nil)
			r = r.WithContext(middleware.WithClaims(r.Context(), jwt.MapClaims{"sub": tc.user, "role": tc.role}))
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("answer %d %s, want %d", w.Code, w.Body, tc.code)
			}
			says := strings.Contains(w.Body.String(), "order-1")
			if says != (tc.code == http.StatusOK) {
				t.Errorf("order named in %d: %s", w.Code, w.Body)
			}
			if says && !strings.Contains(w.Body.String(), `"plan_id":"xl"`) {
				t.Errorf("what was bought is missing: %s", w.Body)
			}
		})
	}
}
