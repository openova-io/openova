package auth

import "testing"

func TestIsSovereignAdmin(t *testing.T) {
	for _, c := range []struct {
		name   string
		claims *Claims
		want   bool
	}{
		{"no session", nil, false},
		{"no tier", &Claims{Email: "a@example.com"}, false},
		{"viewer", &Claims{Tier: "viewer"}, false},
		{"operator", &Claims{Tier: "operator"}, false},
		{"admin", &Claims{Tier: "admin"}, true},
		{"owner", &Claims{Tier: "owner"}, true},
		{"realm role catalyst-admin", &Claims{RealmAccess: RealmAccess{Roles: []string{"catalyst-admin"}}}, true},
		{"realm role catalyst-owner", &Claims{RealmAccess: RealmAccess{Roles: []string{"catalyst-owner"}}}, true},
		{"another realm role", &Claims{RealmAccess: RealmAccess{Roles: []string{"catalyst-viewer"}}}, false},
		{"owner of one Organization", &Claims{Tier: OrgScopedTier, Org: "example"}, false},
	} {
		if got := IsSovereignAdmin(c.claims); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
