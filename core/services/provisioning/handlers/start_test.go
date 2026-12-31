package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

// billingFake is the billing service: it answers status and body for the paid
// order of org-a and 404 for every other Organization.
func billingFake(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing/tenants/{id}/paid-order", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.PathValue("id") != "org-a" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

const paidOrderOfOrgA = `{"order_id":"order-1","cart":{"plan_id":"xl","apps":["app-paid"]}}`

// TestStart_OnlyThePaidOrderOfTheCaller: /provisioning/start launches an order
// only for the owner of the Organization and only when billing says that this
// order is paid. A row of the order is already there, so an accepted call
// answers with it and starts no workflow in this test.
func TestStart_OnlyThePaidOrderOfTheCaller(t *testing.T) {
	tenant := tenantFake(t)
	order := func(change ...string) map[string]any {
		b := map[string]any{"tenant_id": "org-a", "order_id": "order-1", "plan_id": "xl", "subdomain": "acme"}
		for i := 0; i+1 < len(change); i += 2 {
			b[change[i]] = change[i+1]
		}
		return b
	}
	for _, c := range []struct {
		name, user    string
		billing       int
		body          map[string]any
		want          int
		nameTheReason string
	}{
		{"nobody", "", http.StatusOK, order(), http.StatusUnauthorized, ""},
		{"a viewer", "u-viewer", http.StatusOK, order(), http.StatusForbidden, "owner or admin role required"},
		{"another customer's Organization", "u-owner", http.StatusOK, order("tenant_id", "org-b"), http.StatusForbidden, "not a member"},
		{"another Organization's address", "u-owner", http.StatusOK, order("subdomain", "victim"), http.StatusForbidden, "another Organization"},
		{"an order that is not paid", "u-owner", http.StatusNotFound, order(), http.StatusForbidden, "not paid"},
		{"another order than the paid one", "u-owner", http.StatusOK, order("order_id", "order-2"), http.StatusForbidden, "not paid"},
		{"billing cannot answer", "u-owner", http.StatusInternalServerError, order(), http.StatusBadGateway, msgUnavailable},
		{"no order", "u-owner", http.StatusOK, order("order_id", ""), http.StatusBadRequest, ""},
		{"the owner of the paid order", "u-owner", http.StatusOK, order(), http.StatusCreated, ""},
		{"an administrator of the Organization", "u-admin", http.StatusOK, order(), http.StatusCreated, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows := newMemProvisions()
			for _, id := range []string{"org-a", "org-b"} {
				for _, order := range []string{"order-1", "order-2"} {
					rows.add(&store.Provision{TenantID: id, OrderID: order, Status: "failed", Refused: true})
				}
			}
			h := &Handler{Provisions: rows, Outbox: &memOutbox{}, Producer: &recordingPublisher{}, TenantURL: tenant.URL}
			h.BillingURL = billingFake(t, c.billing, paidOrderOfOrgA).URL
			body, _ := json.Marshal(c.body)
			req := httptest.NewRequest(http.MethodPost, "/provisioning/start", bytes.NewReader(body))
			if c.user != "" {
				req.Header.Set("Authorization", bearerOf(t, c.user))
			}
			rec := httptest.NewRecorder()
			Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.nameTheReason) {
				t.Errorf("answered %d %s, want %d %q", rec.Code, rec.Body.String(), c.want, c.nameTheReason)
			}
		})
	}
}

// TestStart_MembershipUnread: when the membership record cannot be read, the
// owner is not assumed to be one: the launch is refused and no row is written.
func TestStart_MembershipUnread(t *testing.T) {
	for name, members := range map[string]http.HandlerFunc{
		"it answers with an error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"it does not answer":       func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			// Only the membership is unread; the Organization itself is there.
			mux := http.NewServeMux()
			mux.HandleFunc("GET "+orgroutes.Members, members)
			mux.HandleFunc("GET "+orgroutes.Organization, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"id":"org-a","slug":"acme"}`))
			})
			tenant := httptest.NewServer(mux)
			t.Cleanup(tenant.Close)
			h, _, _ := apiHarness(t, http.StatusCreated, `{}`)
			h.TenantURL = tenant.URL
			h.BillingURL = billingFake(t, http.StatusOK, paidOrderOfOrgA).URL
			req := httptest.NewRequest(http.MethodPost, "/provisioning/start", strings.NewReader(
				`{"tenant_id":"org-a","order_id":"order-1","plan_id":"xl","subdomain":"acme"}`))
			req.Header.Set("Authorization", bearerOf(t, "u-owner"))
			rec := httptest.NewRecorder()
			Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
			if rec.Code != http.StatusBadGateway {
				t.Errorf("answered %d %s, want 502", rec.Code, rec.Body.String())
			}
			if got, err := h.provisions().ListProvisionsByTenant(context.Background(), "org-a"); err != nil || len(got) != 0 {
				t.Errorf("%d launches written (%v), want none", len(got), err)
			}
		})
	}
}

// TestStart_LaunchesWhatWasPaid: the plan and the applications of the launch
// are those of the paid order, whatever the request says.
func TestStart_LaunchesWhatWasPaid(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusCreated, `{}`)
	h.TenantURL = tenantFake(t).URL
	h.BillingURL = billingFake(t, http.StatusOK, paidOrderOfOrgA).URL
	req := httptest.NewRequest(http.MethodPost, "/provisioning/start", strings.NewReader(
		`{"tenant_id":"org-a","order_id":"order-1","plan_id":"larger","apps":["app-paid","app-free"]}`))
	req.Header.Set("Authorization", bearerOf(t, "u-owner"))
	rec := httptest.NewRecorder()
	Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("answered %d %s", rec.Code, rec.Body.String())
	}
	var p store.Provision
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.PlanID != "xl" || !reflect.DeepEqual(p.Apps, []string{"app-paid"}) || p.Subdomain != "acme" {
		t.Errorf("launched plan %q, applications %v at %q, want what was paid: xl, [app-paid] at acme", p.PlanID, p.Apps, p.Subdomain)
	}
}
