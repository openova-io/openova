package main

// CTL-207: provisioning's caller check asks this service, with the caller's
// own bearer, at the two paths shared/orgroutes names. Its tests run against a
// fake that answers ONLY on those patterns, so this test holds them against
// THIS service's real routes(): a path named there that this service does not
// serve fails here, the defect the second review found (the caller asked
// /organizations/..., which routes() does not mount: 404, read as 403, so every
// owner was refused).

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// hs256 is a signed-in caller's token for secret, built by hand so the test
// adds no module dependency.
func hs256(t *testing.T, secret []byte, sub string) string {
	t.Helper()
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{"sub": sub, "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	unsigned := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(unsigned))
	return unsigned + "." + enc.EncodeToString(mac.Sum(nil))
}

// TestOrgRoutes_AreMountedByTheTenantService — for each path of
// shared/orgroutes: this service's router holds the pattern exactly; through
// routes(), without a token it answers 401 (mounted behind JWTAuth), and signed
// in it reaches the handler (the Handler here has no store, so the handler's
// panic reads as Recovery's 500, never the mux's 404 or 405). The paths the
// caller asked before are not mounted: 404 signed in.
func TestOrgRoutes_AreMountedByTheTenantService(t *testing.T) {
	secret := []byte("orgroutes-test-secret")
	bearer := "Bearer " + hs256(t, secret, "u-owner")
	var ready atomic.Bool
	ready.Store(true)
	h := &handlers.Handler{}
	served := routes(h, secret, "*", &ready)
	router, ok := h.Routes().(*http.ServeMux)
	if !ok {
		t.Fatalf("handlers.Routes is a %T, want *http.ServeMux", h.Routes())
	}
	ask := func(method, path, authorization string) int {
		req := httptest.NewRequest(method, path, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, route := range [][2]string{
		{http.MethodGet, orgroutes.Members}, {http.MethodGet, orgroutes.Organization}, {http.MethodPost, orgroutes.OrderCheck},
	} {
		method, pattern := route[0], route[1]
		path := orgroutes.Path(pattern, "org-a")
		if _, got := router.Handler(httptest.NewRequest(method, path, nil)); got != method+" "+pattern {
			t.Errorf("%s %s matches the router's pattern %q, want %q", method, path, got, method+" "+pattern)
		}
		if code := ask(method, path, ""); code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token answered %d, want 401 (mounted behind JWTAuth)", method, path, code)
		}
		if code := ask(method, path, bearer); code == http.StatusNotFound || code == http.StatusMethodNotAllowed || code == http.StatusUnauthorized {
			t.Errorf("%s %s signed in answered %d, want it to reach the handler", method, path, code)
		}
	}
	for _, path := range []string{"/organizations/org-a/members", "/organizations/org-a"} {
		if code := ask(http.MethodGet, path, bearer); code != http.StatusNotFound {
			t.Errorf("GET %s signed in answered %d, want 404: routes() does not mount it", path, code)
		}
	}
}
