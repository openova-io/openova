package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

// TestOrganizationRoutesAskForTheRole walks the router of the binary and calls
// every route that a session of an Organization may reach. A route that is
// added later is walked with the others: one that a change reaches without the
// role check of the guard fails here, wherever it is mounted. Expected are the
// roles written down here, not those of the table under test.
func TestOrganizationRoutesAskForTheRole(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	changes := map[string]bool{"owner": true, "admin": true, "developer": false, "viewer": false}
	var owners []any
	for role := range changes {
		owners = append(owners, map[string]any{"email": role + "@acme.example", "role": role})
	}
	owners = append(owners,
		map[string]any{"email": "unknown@acme.example", "role": "superuser"},
		map[string]any{"email": "empty@acme.example", "role": ""})
	d := acmeDeps(owners...)
	router := buildRouter(d)
	past := d.h.OrgScopeGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	ask := func(to http.Handler, method, path, person string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-Host", acmeConsole)
		r.Header.Set("X-Tenant-Host", acmeConsole)
		w := httptest.NewRecorder()
		claims := &auth.Claims{Email: person + "@acme.example", Tier: "org-admin", Org: "acme"}
		to.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
		return w
	}
	changing, reading := 0, 0
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := strings.ReplaceAll(pathParam.ReplaceAllString(route, "x1"), "*", "x1")
		if method == http.MethodOptions || !orgaccess.RequestIsOrgSafe(method, path) || orgaccess.IsIdentityPath(path) {
			return nil
		}
		read := method == http.MethodGet || method == http.MethodHead
		if read {
			reading++
		} else {
			changing++
		}
		for role, mayChange := range changes {
			if read || mayChange {
				if w := ask(past, method, path, role); w.Code != http.StatusTeapot {
					t.Errorf("%s %s: the guard answers a person of role %s %d %s", method, route, role, w.Code, w.Body)
				}
				continue
			}
			if w := ask(router, method, path, role); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "org-admin-required") {
				t.Errorf("%s %s: a person of role %s got %d %s, want 403 org-admin-required", method, route, role, w.Code, w.Body)
			}
		}
		for _, nobody := range []string{"unknown", "empty"} {
			if w := ask(past, method, path, nobody); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "org-membership-required") {
				t.Errorf("%s %s: a person of an %s role got %d %s", method, route, nobody, w.Code, w.Body)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if changing < 10 || reading < 10 {
		t.Fatalf("walked %d changing and %d reading routes of an Organization", changing, reading)
	}
}
