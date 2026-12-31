package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// The storefront reads the committed offer before anyone signs in, so
// GET /api/billing/offer passes the gateway without a token and reaches
// billing as /billing/offer; the rest of /api/billing/ still needs one.
func TestRouteTable_BillingOfferIsPublic(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer billing.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a billing path reached another service: %s", r.URL.Path)
	}))
	defer other.Close()

	u := upstreams{
		auth: other.URL, catalog: other.URL, tenant: other.URL, provisioning: other.URL,
		billing: billing.URL, domain: other.URL, notification: other.URL,
	}
	mux := newMux(NewProxyHandler(apiRoutes(u), []byte("route-table-secret"), nil, nil), http.NotFoundHandler(), NewRateLimiter(nil, 1, 1, 1, nil), "*")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/billing/offer", http.StatusOK},
		{"/api/billing/orders", http.StatusUnauthorized},
		{"/api/billing/customers/me", http.StatusUnauthorized},
		// No card-processor callback: the former public webhook path needs a token.
		{"/api/billing/webhook", http.StatusUnauthorized},
	} {
		res, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("GET %s without a token: got %d, want %d", tc.path, res.StatusCode, tc.status)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reached) != 1 || reached[0] != "/billing/offer" {
		t.Errorf("billing was reached at %v, want only /billing/offer", reached)
	}
}

// Plans and add-ons are no longer lists any service serves: prices come from
// the offer. The gateway therefore has no public route for them; a catalog
// plan or add-on path matches nothing, and a billing one falls to the
// authenticated catch-all, as does a catalog admin one. The kept public
// catalog paths are the control that the catalog is still reached without a
// token.
func TestRouteTable_NoPlanOrAddOnRoutes(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	catalog := httptest.NewServer(record)
	defer catalog.Close()
	billing := httptest.NewServer(record)
	defer billing.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a catalog or billing path reached another service: %s", r.URL.Path)
	}))
	defer other.Close()

	u := upstreams{
		auth: other.URL, catalog: catalog.URL, tenant: other.URL, provisioning: other.URL,
		billing: billing.URL, domain: other.URL, notification: other.URL,
	}
	mux := newMux(NewProxyHandler(apiRoutes(u), []byte("route-table-secret"), nil, nil), http.NotFoundHandler(), NewRateLimiter(nil, 1, 1, 1, nil), "*")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/catalog/apps", http.StatusOK},
		{"/api/catalog/industries", http.StatusOK},
		{"/api/catalog/bundles", http.StatusOK},
		{"/api/catalog/regions", http.StatusOK},
		{"/api/catalog/plans", http.StatusNotFound},
		{"/api/catalog/plans?product=x", http.StatusNotFound},
		{"/api/catalog/addons", http.StatusNotFound},
		{"/api/catalog/admin/plans", http.StatusUnauthorized},
		{"/api/catalog/admin/addons", http.StatusUnauthorized},
		{"/api/billing/plans", http.StatusUnauthorized},
		{"/api/billing/addons", http.StatusUnauthorized},
	} {
		res, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("GET %s without a token: got %d, want %d", tc.path, res.StatusCode, tc.status)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/catalog/apps", "/catalog/industries", "/catalog/bundles", "/catalog/regions"}
	if !slices.Equal(reached, want) {
		t.Errorf("catalog or billing was reached at %v, want only %v", reached, want)
	}
}
