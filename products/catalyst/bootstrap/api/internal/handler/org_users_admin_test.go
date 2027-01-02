package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// usersHandler serves the Organization acme, whose record gives one person each
// role it knows; added@acme.example and second@acme.example were added as users.
func usersHandler(t *testing.T) *Handler {
	t.Helper()
	h := membershipHandler(t)
	org := orgCR("org-acme", "omani.homes", "", "")
	owners := []any{}
	for _, role := range []string{"owner", "admin", "developer", "viewer"} {
		owners = append(owners, map[string]any{"email": role + "@acme.example", "role": role})
	}
	if err := unstructured.SetNestedSlice(org.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	h.SetSovereignDepsFactory(orgCRDepsFactory(org))
	for uuid, email := range map[string]string{"u-1": "added@acme.example", "u-2": "second@acme.example"} {
		if err := h.orgDeps.UserProvisionStore.Put(store.UserProvisionRecord{
			OrgUserUUID: uuid, OrganizationID: "tenant-acme", Email: email, State: store.UPSDone,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// askUsers sends one request through the guard and the routes of the binary.
func askUsers(h *Handler, method, path, body string, claims *auth.Claims) *httptest.ResponseRecorder {
	mux := chi.NewRouter()
	mux.Use(h.OrgScopeGuard)
	mux.Post("/api/v1/org/users", h.HandleCreateOrgUser)
	mux.Get("/api/v1/org/users", h.HandleListOrgUsers)
	mux.Delete("/api/v1/org/users/{uuid}", h.HandleDeleteOrgUser)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Forwarded-Host", acmeHost)
	r.Header.Set("X-Tenant-Host", acmeHost)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
	return w
}

// TestOrgUsers_OnlyAnAdministratorManages: the role in the Organization's own
// record decides who adds, removes and lists its users, in the API itself.
func TestOrgUsers_OnlyAnAdministratorManages(t *testing.T) {
	agentOf := func(email string) *auth.Claims {
		c := acmeSession(email)
		c.Typ, c.SovereignTier = "agent", "admin"
		return c
	}
	sovereignAdmin := acmeSession("root@otech.example")
	sovereignAdmin.SovereignTier = "admin"

	for _, c := range []struct {
		name    string
		claims  *auth.Claims
		manages bool
	}{
		{"owner", acmeSession("Owner@acme.example"), true},
		{"admin", acmeSession("admin@acme.example"), true},
		{"sovereign-admin", sovereignAdmin, true},
		{"agent of the owner", agentOf("owner@acme.example"), true},
		{"developer", acmeSession("developer@acme.example"), false},
		{"viewer", acmeSession("viewer@acme.example"), false},
		{"added member", acmeSession("Added@acme.example"), false},
		{"agent of a viewer", agentOf("viewer@acme.example"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := usersHandler(t)
			users := h.orgDeps.UserProvisionStore

			w := askUsers(h, http.MethodGet, "/api/v1/org/users", "", c.claims)
			var list struct {
				Owners    []struct{ Email string }
				Items     []struct{ Email string }
				CanManage *bool
			}
			if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK {
				t.Fatalf("list: %d %s %v", w.Code, w.Body.String(), err)
			}
			if list.CanManage == nil || *list.CanManage != c.manages {
				t.Errorf("list: canManage is not %v: %s", c.manages, w.Body.String())
			}
			seen := append(list.Owners, list.Items...)
			if c.manages && len(seen) != 6 {
				t.Errorf("an administrator sees %d of 6 people", len(seen))
			}
			if !c.manages && (len(seen) != 1 || !strings.EqualFold(seen[0].Email, c.claims.Email)) {
				t.Errorf("a member sees more or less than their own entry: %s", w.Body.String())
			}

			add := askUsers(h, http.MethodPost, "/api/v1/org/users", `{"email":"new@acme.example"}`, c.claims)
			remove := askUsers(h, http.MethodDelete, "/api/v1/org/users/u-2", "", c.claims)
			second, _ := users.Get("tenant-acme", "u-2")
			if c.manages {
				wantAnswer(t, add, http.StatusAccepted, "new@acme.example")
				wantAnswer(t, remove, http.StatusNoContent, "")
				if second.State != store.UPSDeleted {
					t.Errorf("the deleted user is %q", second.State)
				}
				return
			}
			for _, refused := range []*httptest.ResponseRecorder{add, remove} {
				wantAnswer(t, refused, http.StatusForbidden, "org-admin-required")
				if c.claims.Typ == "agent" {
					wantAnswer(t, refused, http.StatusForbidden, "only an administrator of this Organization may add or remove its users")
				}
			}
			if n := len(users.List("tenant-acme")); n != 2 || second.State != store.UPSDone {
				t.Errorf("a refused request changed the record: %d users, the second is %q", n, second.State)
			}
		})
	}
}

// TestOrgUsers_UnreadableRecordChangesNothing: a role that cannot be read is no
// role. The caller was added as a user, so the guard lets them in.
func TestOrgUsers_UnreadableRecordChangesNothing(t *testing.T) {
	h := usersHandler(t)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return nil, errors.New("no cluster") })
	list := askUsers(h, http.MethodGet, "/api/v1/org/users", "", acmeSession("added@acme.example"))
	wantAnswer(t, list, http.StatusServiceUnavailable, "org-membership-unavailable")
	for _, w := range []*httptest.ResponseRecorder{
		askUsers(h, http.MethodPost, "/api/v1/org/users", `{"email":"new@acme.example"}`, acmeSession("added@acme.example")),
		askUsers(h, http.MethodDelete, "/api/v1/org/users/u-2", "", acmeSession("added@acme.example")),
	} {
		wantAnswer(t, w, http.StatusServiceUnavailable, "org-membership-unavailable")
		if w.Header().Get("Retry-After") == "" {
			t.Error("a refused change without Retry-After")
		}
	}
	if u, _ := h.orgDeps.UserProvisionStore.Get("tenant-acme", "u-2"); u.State != store.UPSDone {
		t.Errorf("the user is %q", u.State)
	}
}
