package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

func TestNewReleaseRoute(t *testing.T) {
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test "}
	route := newReleaseRoute(slog.Default(), func(k string) string { return env[k] })
	if route.Git == nil || route.FQDN != "sov.example.test" {
		t.Fatalf("configured: Git %v, FQDN %q", route.Git, route.FQDN)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if route := newReleaseRoute(slog.Default(), func(k string) string { return env[k] }); route.Git != nil || route.FQDN != "sov.example.test" {
		t.Fatalf("without the OpenBao address the route has Git %v and FQDN %q, want no Git", route.Git, route.FQDN)
	}
}

// TestReleaseRouteServedFromTheEnvironment: the router serves PUT
// /api/v1/sovereign/release with the route newReleaseRoute builds from the
// process environment. With the commit library configured, the version form
// goes past its check and stops at the cluster, which a test process does not
// run in; without it, the form answers git-not-configured.
func TestReleaseRouteServedFromTheEnvironment(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("CATALYST_GITEA_URL", "http://gitea.invalid:3000")
	t.Setenv("SOVEREIGN_FQDN", "sov.example.test")
	for _, c := range []struct{ openbao, want string }{
		{"http://openbao.invalid:8200", `"cluster-unreachable"`},
		{"", `"git-not-configured"`},
	} {
		t.Setenv("CATALYST_OPENBAO_ADDR", c.openbao)
		router := buildRouter(goldenDeps())
		owner := &auth.Claims{Email: "owner@example.test", Tier: "owner"}
		req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereign/release", bytes.NewBufferString(`{"version": "1.2.3"}`))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, owner)))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("OpenBao %q: PUT answered %d %s, want 503 with %s", c.openbao, w.Code, w.Body.String(), c.want)
		}
	}
}
