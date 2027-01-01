package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/regions"
)

func TestNewPoolsRoute(t *testing.T) {
	env := map[string]string{
		"CATALYST_GITEA_URL":       "http://gitea.invalid:3000",
		"CATALYST_OPENBAO_ADDR":    "http://openbao.invalid:8200",
		"SOVEREIGN_FQDN":           " sov.example.test ",
		"CLOUD_PROVIDER":           " huawei ",
		"SOVEREIGN_PRIMARY_REGION": "hw-a",
		"SOVEREIGN_REPLICA_REGION": "hw-b",
	}
	getenv := func(k string) string { return env[k] }
	t.Cleanup(regions.SetEnvSource(getenv))
	route := newPoolsRoute(slog.Default(), getenv)
	if client, ok := route.Git.(*gitwrite.Client); !ok || client == nil || route.FQDN != "sov.example.test" || route.Pack != "huawei" || route.Clients == nil {
		t.Fatalf("configured: Git %v, FQDN %q, Pack %q, a client of the cluster %t", route.Git, route.FQDN, route.Pack, route.Clients != nil)
	}
	if id, ok := route.Primary(); id != "hw-a" || !ok {
		t.Fatalf("primary %q %v, want hw-a", id, ok)
	}
	delete(env, "SOVEREIGN_PRIMARY_REGION")
	delete(env, "SOVEREIGN_REPLICA_REGION")
	if id, ok := route.Primary(); ok {
		t.Fatalf("without regions the primary is %q", id)
	}
	// Without the Sovereign's name the route has neither the commit library
	// (whose robot domain needs the name) nor a folder of the fleet
	// repository: it answers 503, never 500.
	delete(env, "SOVEREIGN_FQDN")
	unnamed := newPoolsRoute(slog.Default(), getenv)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/pools", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "owner@example.test", Tier: "owner"}))
	rec := httptest.NewRecorder()
	unnamed.List(rec, req)
	if unnamed.Git != nil || unnamed.FQDN != "" || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without SOVEREIGN_FQDN: Git %v, FQDN %q, status %d, body %s", unnamed.Git, unnamed.FQDN, rec.Code, rec.Body)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if route := newPoolsRoute(slog.Default(), getenv); route.Git != nil {
		t.Fatalf("without the OpenBao address the route has Git %v, want none", route.Git)
	}
}
