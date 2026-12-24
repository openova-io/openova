package auth

import "strings"

// IsSovereignAdmin reports whether claims carry the sovereign-admin tier: the
// realm role catalyst-admin or catalyst-owner, or the tier admin or owner that
// the PIN sign-in and RequireSession stamp. A parent asks it before it uses its
// own credentials for a caller, or opens a deployment record nobody owns.
//
// It fails closed: no claims (no session, or a server without a sign-in) is not
// a sovereign-admin, and neither is a session confined to one Organization
// (ClaimsAreOrgScoped), whatever roles it carries.
func IsSovereignAdmin(claims *Claims) bool {
	if claims == nil || ClaimsAreOrgScoped(claims) {
		return false
	}
	if claims.HasRealmRole("catalyst-admin") || claims.HasRealmRole("catalyst-owner") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(claims.Tier)) {
	case "admin", "owner":
		return true
	}
	return false
}
