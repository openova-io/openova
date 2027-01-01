package handlers

// A checkout is only for an Organization the caller is owner or admin of. The
// tenant service decides, asked with the caller's own bearer, before the first
// write: sqlmock fails a refused case on any statement, and the producer and
// the stand-in's launch count prove that no Organization is started.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

// bearerOf is the stand-in for a customer's sign-in: the tenant stand-ins read
// the caller from it, as the real service reads it from the token.
func bearerOf(userID string) string { return "Bearer caller-" + userID }

// ownsTenant makes userID the owner of tenantID for the request r: r carries
// the caller's bearer, and a handler without a tenant service gets a stand-in
// that knows this one Organization.
func ownsTenant(t *testing.T, h *Handler, r *http.Request, userID, tenantID string) {
	t.Helper()
	r.Header.Set("Authorization", bearerOf(userID))
	if h.TenantURL != "" {
		return
	}
	srv, _ := tenantStandIn(t, map[string]map[string]string{tenantID: {userID: "owner"}})
	h.TenantURL = srv.URL
}

// tenantStandIn answers like core/services/tenant: ListMembers gives the
// members to a member and the same 403 for a foreign and an unknown
// Organization. launches counts the settlement launches.
func tenantStandIn(t *testing.T, orgs map[string]map[string]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	launches := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/launch") {
			launches.Add(1)
			_, _ = w.Write([]byte(`{"launched":true}`))
			return
		}
		// The internal address question (mayBePaid): an Organization it
		// knows waits for its payment, any other is unknown.
		if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/tenant/internal/tenants/"), "/subdomain"); ok && r.Method == http.MethodGet {
			if _, known := orgs[id]; !known {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"tenant not found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "subdomain": id, "status": "pending_payment",
				"address_refusal": "", "payment_refusal": ""})
			return
		}
		id, isMembers := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/tenant/orgs/"), "/members")
		if !isMembers || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		caller := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer caller-")
		if caller == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if orgs[id][caller] == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		list := []map[string]string{}
		for user, role := range orgs[id] {
			list = append(list, map[string]string{"user_id": user, "role": role})
		}
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(srv.Close)
	return srv, launches
}

// checkoutAs posts an XL order for tenantID through the served route.
func checkoutAs(h *Handler, path, userID, bearer, tenantID string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(atShownTotal(h, checkoutRequest{PlanID: "xl", TenantID: tenantID, PromoCode: "MUST-NOT-BE-REDEEMED"}))
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", bearer)
	}
	if userID != "" {
		r = withCustomerClaims(r, userID, userID+"@example.test")
	}
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /billing/checkout", h.Checkout)
	mux.HandleFunc("POST /billing/purchase", h.Checkout)
	mux.ServeHTTP(rec, r)
	return rec
}

func TestCheckout_OwnerAndAdminAreDebitedOnce(t *testing.T) {
	for _, role := range []string{"owner", "admin"} {
		t.Run(role, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			user := "co-pass-" + role
			srv, launches := tenantStandIn(t, map[string]map[string]string{"org-own": {"someone": "viewer", user: role}})
			prod := &capturingProducer{}
			h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t)), Producer: prod, TenantURL: srv.URL}

			expectCustomer(mock, user, "cust-own", "org-own")
			expectLockedBalance(mock, "cust-own", 200000000)
			mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO orders")).
				WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-own", time.Now()))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO credit_ledger")).
				WithArgs("cust-own", int64(-13990000), "order-payment", "order-own").
				WillReturnResult(sqlmock.NewResult(0, 1))
			expectKeyKeptAndCommit(mock)

			rec := postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: "org-own"}, user)
			if rec.Code != http.StatusOK {
				t.Fatalf("want 200, got %d (body=%s)", rec.Code, rec.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("one order, one debit: %v", err)
			}
			if got := prod.types(); len(got) != 1 || got[0] != "order.placed" {
				t.Errorf("published = %v, want one order.placed", got)
			}
			if n := launches.Load(); n != 1 {
				t.Errorf("launches = %d, want 1", n)
			}
		})
	}
}

func TestCheckout_RefusedCallerWritesAndStartsNothing(t *testing.T) {
	orgs := map[string]map[string]string{
		"org-victim": {"victim": "owner", "co-viewer": "viewer", "co-member": "member"},
		"org-mine":   {"co-stranger": "owner"},
	}
	answers := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	cases := []struct {
		name, path, user, bearer, tenant string
		service                          http.HandlerFunc // nil: the stand-in over orgs
		down                             bool
		status                           int
		msg                              string
	}{
		{name: "stranger", user: "co-stranger", tenant: "org-victim", status: 403, msg: msgNotMember},
		{name: "stranger through the purchase alias", path: "/billing/purchase", user: "co-alias", tenant: "org-victim", status: 403, msg: msgNotMember},
		{name: "nonexistent answers like foreign", user: "co-none", tenant: "org-none", status: 403, msg: msgNotMember},
		{name: "nonexistent by a 404", user: "co-404", tenant: "org-none", service: answers(404, `{}`), status: 403, msg: msgNotMember},
		{name: "list without the caller", user: "co-list", tenant: "org-victim", service: answers(200, `[{"user_id":"victim","role":"owner"}]`), status: 403, msg: msgNotMember},
		{name: "path in the id", user: "co-stranger-path", tenant: "../orgs/org-mine", status: 403, msg: msgNotMember},
		{name: "viewer", user: "co-viewer", tenant: "org-victim", status: 403, msg: "owner or admin role required"},
		{name: "member", user: "co-member", tenant: "org-victim", status: 403, msg: "owner or admin role required"},
		{name: "no identity", user: "", tenant: "org-victim", status: 401, msg: "missing user identity"},
		{name: "bearer not accepted", user: "co-401", tenant: "org-victim", service: answers(401, `{}`), status: 401, msg: "the sign-in was not accepted; please sign in again"},
		{name: "tenant service down", user: "co-down", tenant: "org-victim", down: true, status: 502, msg: msgTenantUnavailable},
		{name: "tenant service error", user: "co-500", tenant: "org-victim", service: answers(500, `{}`), status: 502, msg: msgTenantUnavailable},
		{name: "tenant service answer not read", user: "co-bad", tenant: "org-victim", service: answers(200, `<html>`), status: 502, msg: msgTenantUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New() // no statement is expected
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			srv, launches := tenantStandIn(t, orgs)
			url := srv.URL
			if tc.service != nil {
				own := httptest.NewServer(tc.service)
				defer own.Close()
				url = own.URL
			}
			if tc.down {
				url = deadBSS(t)
			}
			prod := &capturingProducer{}
			h := &Handler{Store: store.New(db), Packages: offerClient(t, readOfferTree(t)), Producer: prod, TenantURL: url}
			path := tc.path
			if path == "" {
				path = "/billing/checkout"
			}
			rec := checkoutAs(h, path, tc.user, bearerOf(tc.user), tc.tenant)

			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != tc.status || body["error"] != tc.msg {
				t.Errorf("got %d %s, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.msg)
			}
			if strings.Contains(rec.Body.String(), "://") || strings.Contains(rec.Body.String(), strings.TrimPrefix(url, "http://")) {
				t.Errorf("the answer carries an internal address: %s", rec.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("store: %v", err)
			}
			if got := prod.types(); len(got) != 0 {
				t.Errorf("published %v for a refused checkout", got)
			}
			if n := launches.Load(); n != 0 {
				t.Errorf("launched %d times for a refused checkout", n)
			}
		})
	}
}
