package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestAccessIntentRoutesFollowTheCache: the access routes read the informer cache on every
// call. Before it has started a call answers 503 intent-not-ready and nothing is kept; once
// it has started without the access kinds of bp-guacamole, 404 access-not-installed.
func TestAccessIntentRoutesFollowTheCache(t *testing.T) {
	var f *k8scache.Factory
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid", "CATALYST_SELF_DEPLOYMENT_ID": "c2"}
	rt := newAccessIntentRoutes(func() *k8scache.Factory { return f }, func(k string) string { return env[k] })
	r := chi.NewRouter()
	rt.Register(r)
	call := func() (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/access/targets", nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "admin@example.invalid", Tier: "admin"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		body := map[string]string{}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body["error"]
	}
	if _, err := rt.List("c2", k8scache.KindAccessTarget); err == nil || rt.Synced("c2", k8scache.KindAccessTarget) {
		t.Fatalf("no cache: List err %v, Synced %v; want an error and false", err, rt.Synced("c2", k8scache.KindAccessTarget))
	}
	if status, code := call(); status != http.StatusServiceUnavailable || code != "intent-not-ready" {
		t.Fatalf("no cache: %d %s, want 503 intent-not-ready", status, code)
	}
	f, _, _ = intentTestFactory(t)
	if status, code := call(); status != http.StatusNotFound || code != "access-not-installed" {
		t.Fatalf("a cache without the access kinds: %d %s, want 404 access-not-installed", status, code)
	}
}
