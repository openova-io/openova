package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// SOV-331: the zone create of the Day-2 add of a parent domain reads no login
// of the pool-domain manager. The handler serves a child Sovereign too, and a
// child carries no such login: even when the Pod's environment holds one (a
// Sovereign installed before the change), the request leaves without an
// Authorization header. The table covers the login set, half set and unset.
func TestTheZoneCreateOfTheDayTwoAddSendsNoLoginOfThePoolDomainManager(t *testing.T) {
	for _, tc := range []struct{ name, user, pass string }{
		{"login set", "pool-user", "pool pass: $1 {x}"},
		{"only the user set", "pool-user", ""},
		{"no login", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				paths []string
				auths []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				paths = append(paths, r.Method+" "+r.URL.Path)
				auths = append(auths, r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusCreated)
			}))
			defer srv.Close()
			t.Setenv("CATALYST_PDM_ZONES_ENABLED", "true")
			t.Setenv("POOL_DOMAIN_MANAGER_URL", srv.URL)
			t.Setenv("CATALYST_PDM_BASIC_AUTH_USER", tc.user)
			t.Setenv("CATALYST_PDM_BASIC_AUTH_PASS", tc.pass)

			if err := newTestHandler(t).pdmCreatePowerDNSZone(context.Background(), "acme.invalid"); err != nil {
				t.Fatalf("zone create: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(paths) != 1 || paths[0] != "POST /api/v1/zones" {
				t.Fatalf("requests %q, want exactly one POST /api/v1/zones", paths)
			}
			if auths[0] != "" {
				t.Fatalf("the zone create sent Authorization %q, want none", auths[0])
			}
		})
	}
}
