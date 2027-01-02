package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/envgate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

// What a changing route of an Organization does, for the roles below owner and
// admin.
const (
	changesMore        = "changes the Organization" // owner and admin alone
	changesApplication = "changes an Application"   // also a developer, in the Environments of the record
	previews           = "previews"                 // everyone who may read
)

// organizationChanges is every route with another method than GET and HEAD that
// a session of an Organization may reach. A route without a line here is red.
var organizationChanges = map[string]string{
	"POST /api/v1/org/applications":                           changesApplication,
	"PUT /api/v1/org/applications/{name}":                     changesApplication,
	"DELETE /api/v1/org/applications/{name}":                  changesApplication,
	"POST /api/v1/org/applications/{name}/upgrade/preview":    previews,
	"POST /api/v1/org/applications/{name}/topology/preview":   previews,
	"POST /api/v1/org/users":                                  changesMore,
	"DELETE /api/v1/org/users/{uuid}":                         changesMore,
	"PUT /api/v1/org/settings":                                changesMore,
	"POST /api/v1/org/change-proposals":                       changesMore,
	"POST /api/v1/org/machine-test-runs":                      changesMore,
	"POST /api/v1/org/compliance/decisions":                   changesMore,
	"POST /api/v1/org/compliance/decisions/{name}/revocation": changesMore,
	"PATCH /api/v1/sovereign/apps/{slug}/publish":             changesMore,
	"PUT /api/v1/catalog/policy":                              changesMore,
	"PUT /api/v1/catalog/{name}/iac":                          changesMore,
	"POST /catalyst/v1/apps/instances":                        changesApplication,
}

// TestOrganizationRoutesAskForTheRole walks the router of the binary and calls
// every route that a session of an Organization may reach. A route that is
// added later is walked with the others: one that a change reaches without the
// role check of the guard fails here, wherever it is mounted. Expected are the
// roles written down here, not those of the table under test.
func TestOrganizationRoutesAskForTheRole(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	all := map[string]bool{changesMore: true, changesApplication: true, previews: true}
	reads := map[string]bool{previews: true}
	// The person of each entry may do the kinds of changes it names.
	changes := map[string]map[string]bool{"owner": all, "admin": all, "developer": reads, "viewer": reads,
		"builder": {previews: true, changesApplication: true}, "looker": reads}
	var owners []any
	for _, role := range []string{"owner", "admin", "developer", "viewer"} {
		owners = append(owners, map[string]any{"email": role + "@acme.example", "role": role})
	}
	owners = append(owners,
		map[string]any{"email": "builder@acme.example", "role": "developer", "environments": []any{"acme-dev"}},
		map[string]any{"email": "looker@acme.example", "role": "viewer", "environments": []any{"acme-dev"}},
		map[string]any{"email": "unknown@acme.example", "role": "superuser"},
		map[string]any{"email": "empty@acme.example", "role": ""})
	d := acmeDeps(owners...)
	router := buildRouter(d)
	past := d.h.OrgScopeGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	ask := func(to http.Handler, method, path, person string, body ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(strings.Join(append(body, "{}")[:1], "")))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-Host", acmeConsole)
		r.Header.Set("X-Tenant-Host", acmeConsole)
		w := httptest.NewRecorder()
		claims := &auth.Claims{Email: person + "@acme.example", Tier: "org-admin", Org: "acme"}
		to.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
		return w
	}
	changing, reading, seen := 0, 0, map[string]bool{}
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
		kind := organizationChanges[method+" "+route]
		seen[method+" "+route] = true
		if !read && kind == "" {
			t.Errorf("%s %s changes something in an Organization and has no case: say in organizationChanges who may", method, route)
			return nil
		}
		for role, mayChange := range changes {
			if read || mayChange[kind] {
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
	for route := range organizationChanges {
		if !seen[route] {
			t.Errorf("organizationChanges has %s, which the router does not serve an Organization", route)
		}
	}
	// Through the router a developer's change meets the gate of the Environments.
	if w := ask(router, http.MethodPost, orgaccess.ApplicationsPath, "builder", `{"environmentRef":"acme-prod"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "outside-environment") {
		t.Errorf("an install into another Environment: %d %s", w.Code, w.Body)
	}
	if w := ask(router, http.MethodPost, orgaccess.InstancesPath, "builder", `{"environment":"acme-prod"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "outside-environment") {
		t.Errorf("an instance in another Environment: %d %s", w.Code, w.Body)
	}
	routes := orgApplicationRoutes(d.h, agentProjectGate(d), envgate.New(nil, nil, nil))
	for method, h := range map[string]http.HandlerFunc{http.MethodPut: routes.Update, http.MethodDelete: routes.Delete} {
		// The gate asks for the Organization's files before the handler behind it
		// asks for anything, and this one is given none.
		if w := ask(d.h.OrgScopeGuard(h), method, orgaccess.ApplicationsPath+"/shop", "builder"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "intent-not-configured") {
			t.Errorf("%s of a developer does not meet the gate: %d %s", method, w.Code, w.Body)
		}
	}
	// The console learns from whoami which buttons to offer.
	for person, want := range map[string]string{
		"owner": `{"all":true,"environments":[]}`, "admin": `{"all":true,"environments":[]}`,
		"builder": `{"all":false,"environments":["acme-dev"]}`, "developer": `{"all":false,"environments":[]}`,
		"looker": `{"all":false,"environments":[]}`, "stranger": `{"all":false,"environments":[]}`,
	} {
		var said struct{ Applications json.RawMessage }
		if w := ask(router, http.MethodGet, "/api/v1/whoami", person); json.Unmarshal(w.Body.Bytes(), &said) != nil || string(said.Applications) != want {
			t.Errorf("whoami of %s: %d %s, want applications %s", person, w.Code, w.Body, want)
		}
	}
	if changing < 10 || reading < 10 {
		t.Fatalf("walked %d changing and %d reading routes of an Organization", changing, reading)
	}
}
