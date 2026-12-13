package main

import (
	"net/http"
	"net/http/httptest"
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
	mux := newMux(NewProxyHandler(apiRoutes(u), []byte("route-table-secret"), nil), http.NotFoundHandler(), NewRateLimiter(nil, 1, 1, 1, nil), "*")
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
