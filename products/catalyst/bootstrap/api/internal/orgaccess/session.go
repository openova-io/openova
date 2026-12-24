package orgaccess

import (
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// IsSovereignAdmin reports whether the session may act on every
// Organization of this Sovereign. An agent token never may. A sovereign-admin
// who signed in on an Organization's host has the authority in SovereignTier.
func IsSovereignAdmin(claims *auth.Claims) bool {
	if claims == nil || strings.EqualFold(strings.TrimSpace(claims.Typ), "agent") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(claims.SovereignTier)) {
	case "admin", "owner":
		return true
	}
	return HasAdminRole(claims)
}

// HasAdminRole reports whether the session has the sovereign-admin role (or is
// the owner), in the role vocabulary of the Sovereign console.
func HasAdminRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	if strings.EqualFold(claims.Tier, "owner") {
		return true
	}
	for _, role := range claims.RealmAccess.Roles {
		switch strings.ToLower(role) {
		case "sovereign-admin", "sovereign-admins", "catalyst-admin", "catalyst-owner":
			return true
		}
	}
	return false
}

// IsIdentityPath: a refused person still learns who is signed in and signs out.
func IsIdentityPath(p string) bool {
	return p == "/api/v1/whoami" || p == "/api/v1/tenant/discover" || strings.HasPrefix(p, "/api/v1/auth/")
}

// viewerWrites are the changes a viewer may ask for: to request and withdraw
// access for himself, and to answer a review he is named for. The access routes
// compare the person with the grant or the reviewer groups themselves.
var viewerWrites = regexp.MustCompile(`^(POST /api/v1/sovereigns/[^/]+/access/grants` +
	`|DELETE /api/v1/sovereigns/[^/]+/access/grants/[^/]+/[^/]+` +
	`|POST /api/v1/sovereigns/[^/]+/access/sessions/[^/]+/[^/]+/findings/[^/]+/disposition)$`)

// writingRoles are the realm roles that may change something on a Sovereign.
// Which one a change needs stays the decision of its route.
var writingRoles = map[string]bool{
	"catalyst-developer": true, "catalyst-operator": true, "catalyst-admin": true, "catalyst-owner": true,
	"application-admin": true, "sovereign-admin": true, "sovereign-admins": true,
}

// MayWrite reports whether a session that is of no Organization may send a
// changing request at all. Every mailbox gets a viewer's session on the
// Sovereign's own host, so a viewer's change is refused here and not only by
// the routes that remember to check.
func MayWrite(r *http.Request, claims *auth.Claims) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return true
	}
	if claims == nil || IsSovereignAdmin(claims) || IsIdentityPath(r.URL.Path) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(claims.Tier)) {
	case "developer", "operator", "admin", "owner":
		return true
	}
	for _, role := range claims.RealmAccess.Roles {
		if writingRoles[strings.ToLower(strings.TrimSpace(role))] {
			return true
		}
	}
	if viewerWrites.MatchString(r.Method + " " + r.URL.Path) {
		return true
	}
	// On the provisioning installation any signed-in person creates a
	// deployment and manages his own; its handlers compare him with the owner.
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		return false
	}
	for _, root := range []string{"/api/v1/deployments", "/api/v1/registrar"} {
		if r.URL.Path == root || strings.HasPrefix(r.URL.Path, root+"/") {
			return true
		}
	}
	return false
}
