package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// TestAgentProjectGateIsWired: the two routes a limited agent may change state
// on run behind the project gate. The golden route table shows the gate on the
// install; the update hides behind appmanage.Confine there, so it is asked
// here. A claim that names no project gets the gate's own refusal, which no
// handler behind it writes.
func TestAgentProjectGateIsWired(t *testing.T) {
	d := goldenDeps()
	router := chi.NewRouter()
	registerSessionOrg(router, d)
	claims := &auth.Claims{Typ: "agent", Org: "acme", Agent: "agenity", Project: auth.ProjectLimit{Set: true}}
	for name, c := range map[string]struct {
		method string
		h      http.Handler
	}{
		"install": {http.MethodPost, router},
		"update":  {http.MethodPut, orgApplicationRoutes(d.h, agentProjectGate(d), environmentGate(d)).Update},
	} {
		req := httptest.NewRequest(c.method, "/api/v1/org/applications", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		c.h.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"outside-project"`) {
			t.Errorf("%s: %d %s, want the gate's 403 outside-project", name, rec.Code, rec.Body)
		}
	}
}
