package main

// SEC-620: the internal routes admit only billing's service-account token.
// Each case goes through this service's real routes() and the shared
// tokenreview package; only the API server is a fake.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

const billingAccount = "system:serviceaccount:org-services:billing"

// fakeAPIServer answers TokenReviews the way the API server does: a token is
// authenticated only for an audience it was issued for.
func fakeAPIServer(t *testing.T) *tokenreview.KubeTokenReviewer {
	t.Helper()
	tokens := map[string]struct{ user, audience string }{
		"billing":        {billingAccount, "organizations-internal"},
		"billing-wallet": {billingAccount, "billing-wallet"},
		"gateway":        {"system:serviceaccount:org-services:gateway", "organizations-internal"},
		"other-ns":       {"system:serviceaccount:acme:billing", "organizations-internal"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("review body: %v", err)
		}
		if in.Spec.Token == "review-fails" {
			http.Error(w, "etcd is away", http.StatusInternalServerError)
			return
		}
		status := map[string]any{"authenticated": false}
		if tok, ok := tokens[in.Spec.Token]; ok && slices.Contains(in.Spec.Audiences, tok.audience) {
			status = map[string]any{
				"authenticated": true,
				"user":          map[string]any{"username": tok.user},
				"audiences":     []string{tok.audience},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "status": status,
		})
	}))
	t.Cleanup(srv.Close)
	podToken := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(podToken, []byte("pod"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &tokenreview.KubeTokenReviewer{
		URL: srv.URL, TokenFile: podToken, Audience: handlers.InternalAudience, Client: srv.Client(),
	}
}

func TestInternalRoutes_AdmitOnlyBilling(t *testing.T) {
	reviewer := fakeAPIServer(t)
	now := time.Now()
	routesUnderTest := []struct{ method, path string }{
		{http.MethodGet, "/tenant/internal/tenants/t1/subdomain"},
		{http.MethodGet, "/tenant/internal/tenants/t1/app-configs"},
		{http.MethodPost, "/tenant/internal/tenants/t1/launch"},
	}
	// 500: the call reached the handler, which has no store here, and
	// Recovery answers its panic.
	const reached = http.StatusInternalServerError
	cases := []struct {
		name          string
		reviewer      tokenreview.TokenReviewer
		tokenlessTill time.Time
		authorization string
		want          int
	}{
		{"billing's token", reviewer, time.Time{}, "Bearer billing", reached},
		{"no token", reviewer, time.Time{}, "", http.StatusUnauthorized},
		{"not a bearer", reviewer, time.Time{}, "Basic billing", http.StatusUnauthorized},
		{"unknown token", reviewer, time.Time{}, "Bearer forged", http.StatusUnauthorized},
		{"billing's token of another audience", reviewer, time.Time{}, "Bearer billing-wallet", http.StatusUnauthorized},
		{"another service account", reviewer, time.Time{}, "Bearer gateway", http.StatusForbidden},
		{"an account billing of another namespace", reviewer, time.Time{}, "Bearer other-ns", http.StatusForbidden},
		{"the review cannot be made", reviewer, time.Time{}, "Bearer review-fails", http.StatusBadGateway},
		{"no reviewer", nil, time.Time{}, "Bearer billing", http.StatusUnauthorized},
		{"upgrade: no token yet", reviewer, now.Add(time.Hour), "", reached},
		{"upgrade: another service account", reviewer, now.Add(time.Hour), "Bearer gateway", http.StatusForbidden},
		{"upgrade: another audience", reviewer, now.Add(time.Hour), "Bearer billing-wallet", http.StatusUnauthorized},
		{"upgrade over: no token", reviewer, now.Add(-time.Second), "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ready atomic.Bool
			h := &handlers.Handler{InternalReviewer: tc.reviewer, InternalTokenlessUntil: tc.tokenlessTill}
			srv := routes(h, []byte("secret"), "*", &ready)
			for _, route := range routesUnderTest {
				req := httptest.NewRequest(route.method, route.path, nil)
				if tc.authorization != "" {
					req.Header.Set("Authorization", tc.authorization)
				}
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if rec.Code != tc.want {
					t.Errorf("%s %s = %d, want %d", route.method, route.path, rec.Code, tc.want)
				}
			}
		})
	}
}

// The check sits on the mount: a path below it that no route serves is refused
// before the router answers, so a route added later cannot be served without
// the check.
func TestInternalRoutes_TheMountCarriesTheCheck(t *testing.T) {
	var ready atomic.Bool
	srv := routes(&handlers.Handler{InternalReviewer: fakeAPIServer(t)}, []byte("secret"), "*", &ready)
	for authorization, want := range map[string]int{
		"": http.StatusUnauthorized, "Bearer billing": http.StatusNotFound,
	} {
		req := httptest.NewRequest(http.MethodGet, "/tenant/internal/not-a-route", nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q = %d, want %d", authorization, rec.Code, want)
		}
	}
}

func TestParseTokenlessUntil(t *testing.T) {
	if got, err := handlers.ParseTokenlessUntil(""); err != nil || !got.IsZero() {
		t.Errorf("empty = %v, %v", got, err)
	}
	if got, err := handlers.ParseTokenlessUntil("2030-01-02T03:04:05Z"); err != nil ||
		!got.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("RFC 3339 = %v, %v", got, err)
	}
	if got, err := handlers.ParseTokenlessUntil("tomorrow"); err == nil || !got.IsZero() {
		t.Errorf("not a time = %v, %v", got, err)
	}
}
