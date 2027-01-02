package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// TestAgentProjectGateIsWired: the three routes a limited agent may change state
// on run behind the project gate. The golden route table shows the gate on the
// install; the other two hide behind appmanage.Confine there, so they are asked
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
		"remove":  {http.MethodDelete, orgApplicationRoutes(d.h, agentProjectGate(d), environmentGate(d)).Delete},
	} {
		req := httptest.NewRequest(c.method, "/api/v1/org/applications", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		c.h.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"outside-project"`) {
			t.Errorf("%s: %d %s, want the gate's 403 outside-project", name, rec.Code, rec.Body)
		}
	}
}

// TestOwnRegistry: the registry of the images that an agent stages is the
// Sovereign's own by its variables document. The parent's is not, and what
// cannot be read is an error, never none.
func TestOwnRegistry(t *testing.T) {
	broken := errors.New("no answer")
	for name, c := range map[string]struct {
		own, parent       string
		ownErr, parentErr error
		want              string
		fails             bool
	}{
		"its own":                 {own: "registry.example.test", parent: "registry.parent.example.test", want: "registry.example.test"},
		"its own, no parent":      {own: "Registry.example.test:8443", want: "registry.example.test:8443"},
		"none":                    {parent: "registry.parent.example.test"},
		"the parent's":            {own: "registry.example.test", parent: "Registry.example.test"},
		"not read":                {ownErr: broken, fails: true},
		"the parent's is unknown": {own: "registry.example.test", parentErr: broken, fails: true},
	} {
		got, err := ownRegistryOf(func(key string) (string, bool, error) {
			switch key {
			case "LOCAL_REGISTRY_HOST":
				return c.own, c.own != "", c.ownErr
			case "ORIGIN_REGISTRY_HOST":
				return c.parent, c.parent != "", c.parentErr
			}
			t.Errorf("%s: %s was read", name, key)
			return "", false, nil
		})
		if got != c.want || (err != nil) != c.fails {
			t.Errorf("%s: %q, %v; want %q", name, got, err, c.want)
		}
	}
}

// TestARemovalIsHeldToItsFile: the Application handlers write through
// agentproject.HoldFile, without which a removal by an agent would not be tied
// to the file its marks were read from. Nothing else tells of a lost wrapper,
// and the wiring needs a cluster, so the source is read.
func TestARemovalIsHeldToItsFile(t *testing.T) {
	src, err := os.ReadFile("network_registry_wire.go")
	if err != nil {
		t.Fatal(err)
	}
	if n, held := strings.Count(string(src), "h.SetApplicationIntent("), strings.Count(string(src), "h.SetApplicationIntent(agentproject.HoldFile("); n != 1 || held != 1 {
		t.Errorf("%d calls of SetApplicationIntent, %d of them held; want one, and it held", n, held)
	}
}
