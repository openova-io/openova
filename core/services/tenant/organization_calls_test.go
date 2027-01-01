package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// TestOrganizationCalls_ReachTheirHandlers drives the real routes() with every
// call the per-Organization console makes about an Organization
// (core/console/src/lib/organization-calls.json; the console's functions and
// the gateway's route table are held to the same file). Without a token each
// answers 401; signed in each reaches its handler: the Handler here has no
// store, so the handler's panic reads as Recovery's 500, never the mux's 404
// or 405.
func TestOrganizationCalls_ReachTheirHandlers(t *testing.T) {
	raw, err := os.ReadFile("../../console/src/lib/organization-calls.json")
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct{ Call, Method, Path string }
	if err := json.Unmarshal(raw, &calls); err != nil {
		t.Fatal(err)
	}
	if len(calls) == 0 {
		t.Fatal("organization-calls.json lists no call")
	}

	secret := []byte("organization-calls-secret")
	bearer := "Bearer " + hs256(t, secret, "u-owner")
	var ready atomic.Bool
	ready.Store(true)
	h := &handlers.Handler{}
	served := routes(h, secret, nil, "*", &ready)
	router, ok := h.Routes().(*http.ServeMux)
	if !ok {
		t.Fatalf("handlers.Routes is a %T, want *http.ServeMux", h.Routes())
	}

	for _, c := range calls {
		t.Run(c.Call, func(t *testing.T) {
			ask := func(authorization string) int {
				req := httptest.NewRequest(c.Method, c.Path, strings.NewReader("{}"))
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				rec := httptest.NewRecorder()
				served.ServeHTTP(rec, req)
				return rec.Code
			}
			_, pattern := router.Handler(httptest.NewRequest(c.Method, c.Path, nil))
			if !strings.HasPrefix(pattern, c.Method+" /organizations") {
				t.Errorf("%s %s matches the router's pattern %q, want a %s /organizations pattern", c.Method, c.Path, pattern, c.Method)
			}
			if code := ask(""); code != http.StatusUnauthorized {
				t.Errorf("%s %s without a token answered %d, want 401", c.Method, c.Path, code)
			}
			if code := ask(bearer); code != http.StatusInternalServerError {
				t.Errorf("%s %s signed in answered %d, want 500, the empty Handler's own panic", c.Method, c.Path, code)
			}
		})
	}
}
