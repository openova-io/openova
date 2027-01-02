package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

// rolesHandler is usersHandler whose record also names a person of a role that
// nobody knows, one of an empty role and one whose role is written differently.
func rolesHandler(t *testing.T) *Handler {
	t.Helper()
	h := usersHandler(t)
	org := orgCR("org-acme", "omani.homes", "", "")
	owners := []any{}
	for person, role := range map[string]string{
		"owner": "owner", "admin": "admin", "developer": "developer", "viewer": "viewer",
		"spelled": " Admin ", "unknown": "superuser", "empty": "", "org-admin": "org-admin",
	} {
		owners = append(owners, map[string]any{"email": person + "@acme.example", "role": role})
	}
	if err := unstructured.SetNestedSlice(org.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	h.SetSovereignDepsFactory(orgCRDepsFactory(org))
	return h
}

// TestOrgScopeGuard_TheRoleDecides: what each role of an Organization's record
// may do on its routes. The last path has no handler anywhere: a route added
// later is behind the same check.
func TestOrgScopeGuard_TheRoleDecides(t *testing.T) {
	h := rolesHandler(t)
	const change, read, nothing = 2, 1, 0
	codes := map[string]int{"org-admin-required": read, "org-membership-required": nothing}
	for person, may := range map[string]int{
		"owner": change, "admin": change, "spelled": change,
		"developer": read, "viewer": read, "added": read,
		"unknown": nothing, "empty": nothing, "org-admin": nothing, "stranger": nothing,
	} {
		for _, path := range []string{
			"/api/v1/org/applications", "/api/v1/org/applications/wiki", "/api/v1/org/users/u-2",
			"/catalyst/v1/apps/instances", "/api/v1/org/applications/wiki/added/later",
		} {
			for method, needed := range map[string]int{
				http.MethodGet: read, http.MethodHead: read,
				http.MethodPost: change, http.MethodPut: change, http.MethodPatch: change, http.MethodDelete: change, "PURGE": change,
			} {
				w := guarded(h, orgScopeGuardTestHandler, method, path, acmeHost, acmeSession(person+"@acme.example"))
				if may >= needed {
					if w.Code != http.StatusOK {
						t.Errorf("%s: %s %s got %d %s, want 200", person, method, path, w.Code, w.Body)
					}
					continue
				}
				got := -1
				for code, level := range codes {
					if strings.Contains(w.Body.String(), code) {
						got = level
					}
				}
				if w.Code != http.StatusForbidden || got != may {
					t.Errorf("%s: %s %s got %d %s, want 403", person, method, path, w.Code, w.Body)
				}
			}
		}
	}
}

// TestOrgScopeGuard_TheRoleDecidesWithoutTheHost: the same session, sent to the
// Sovereign's own host, is held by the Organization it names.
func TestOrgScopeGuard_TheRoleDecidesWithoutTheHost(t *testing.T) {
	h := rolesHandler(t)
	const path = "/api/v1/org/applications/wiki"
	wantAnswer(t, guarded(h, orgScopeGuardTestHandler, http.MethodDelete, path, sovereignHost, acmeSession("viewer@acme.example")), http.StatusForbidden, "org-admin-required")
	wantAnswer(t, guarded(h, orgScopeGuardTestHandler, http.MethodGet, path, sovereignHost, acmeSession("viewer@acme.example")), http.StatusOK, "ok")
	wantAnswer(t, guarded(h, orgScopeGuardTestHandler, http.MethodDelete, path, sovereignHost, acmeSession("owner@acme.example")), http.StatusOK, "ok")
}

// TestOrgScopeGuard_ReadersKeepTheirOwnSession: signing out is for everybody,
// whatever their role.
func TestOrgScopeGuard_ReadersKeepTheirOwnSession(t *testing.T) {
	h := rolesHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		wantAnswer(t, guarded(h, orgScopeGuardTestHandler, method, "/api/v1/auth/session", acmeHost, acmeSession("viewer@acme.example")), http.StatusOK, "ok")
	}
}

// TestOrgScopeGuard_AgentTokenKeepsItsOwnRule: an agent token is bound by its
// signature and held by agenttoken.Restrict, as before.
func TestOrgScopeGuard_AgentTokenKeepsItsOwnRule(t *testing.T) {
	agent := acmeSession("developer@acme.example")
	agent.Typ = "agent"
	wantAnswer(t, guarded(rolesHandler(t), orgScopeGuardTestHandler, http.MethodPost, "/api/v1/org/change-proposals", acmeHost, agent), http.StatusOK, "ok")
}

// TestOrgScopeGuard_ChangeWithAnUnreadableRecord: a person added as a user may
// have a higher role in the half that cannot be read, so the answer is "try
// again", never a refusal for good and never a change.
func TestOrgScopeGuard_ChangeWithAnUnreadableRecord(t *testing.T) {
	h := rolesHandler(t)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return nil, errors.New("no cluster") })
	added := acmeSession("added@acme.example")
	wantAnswer(t, guarded(h, orgScopeGuardTestHandler, http.MethodGet, "/api/v1/org/applications", acmeHost, added), http.StatusOK, "ok")
	w := guarded(h, orgScopeGuardTestHandler, http.MethodDelete, "/api/v1/org/applications/wiki", acmeHost, added)
	wantAnswer(t, w, http.StatusServiceUnavailable, "org-membership-unavailable")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
}

// TestAdmitToOrg_EveryKnownRole: signing in needs a role that the record's
// table knows; what the person may change is asked at each request.
func TestAdmitToOrg_EveryKnownRole(t *testing.T) {
	h := rolesHandler(t)
	scope := orgaccess.Scope{Org: "acme", TenantID: "tenant-acme", Namespace: "org-acme"}
	for person, enters := range map[string]bool{
		"owner": true, "admin": true, "developer": true, "viewer": true, "added": true,
		"unknown": false, "empty": false, "stranger": false,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/verify", nil)
		r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, (*auth.Claims)(nil)))
		w := httptest.NewRecorder()
		if got := admitToOrg(h, w, r, scope, person+"@acme.example"); got != enters {
			t.Errorf("%s: admitted %v, want %v (%d %s)", person, got, enters, w.Code, w.Body)
		}
	}
}
