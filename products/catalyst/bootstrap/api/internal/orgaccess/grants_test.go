package orgaccess

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

func session(tier string, roles ...string) *auth.Claims {
	c := &auth.Claims{Email: "person@example.org", Tier: tier}
	c.RealmAccess.Roles = roles
	return c
}

func TestGrantAuthority(t *testing.T) {
	org := session(auth.OrgScopedTier, "catalyst-admin-of-acme")
	org.Org = "acme"
	orgWithTier := session("admin")
	orgWithTier.Org = "acme"
	onOrgHost := session(auth.OrgScopedTier)
	onOrgHost.Org, onOrgHost.SovereignTier = "acme", "admin"
	agent := session("owner", "catalyst-owner")
	agent.Typ = "agent"
	for _, c := range []struct {
		name                 string
		claims               *auth.Claims
		manages, grantsOwner bool
	}{
		{"viewer", session("viewer", "openova-user"), false, false},
		{"developer", session("developer", "catalyst-developer"), false, false},
		{"operator", session("operator", "catalyst-operator"), false, false},
		{"admin by tier", session("Admin"), true, false},
		{"admin by role", session("", "catalyst-admin"), true, false},
		{"application-admin", session("", "application-admin"), true, false},
		{"owner by tier", session("owner"), true, true},
		{"owner by role", session("", "catalyst-owner"), true, true},
		{"an Organization's administrator", org, false, false},
		{"an Organization's session with an admin tier", orgWithTier, false, false},
		{"a sovereign-admin on an Organization's host", onOrgHost, true, false},
		{"an agent", agent, false, true},
	} {
		if got := MayManageGrants(c.claims); got != c.manages {
			t.Errorf("%s: MayManageGrants = %v, want %v", c.name, got, c.manages)
		}
		if got := MayGrant(c.claims, " Owner "); got != c.grantsOwner {
			t.Errorf("%s: MayGrant(owner) = %v, want %v", c.name, got, c.grantsOwner)
		}
		if !MayGrant(c.claims, "admin") {
			t.Errorf("%s: MayGrant(admin) = false", c.name)
		}
	}
}

// On the provisioning installation the owner check of the handler decides on a
// read; a change still needs the administrator.
func TestRequireGrantAdminOnTheProvisioningInstallation(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	h := RequireGrantAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	for method, want := range map[string]int{http.MethodGet: http.StatusTeapot, http.MethodPost: http.StatusForbidden, http.MethodDelete: http.StatusForbidden} {
		r := httptest.NewRequest(method, "/", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, session("viewer"))))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", method, w.Code, want)
		}
	}
}
