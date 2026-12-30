package orgaccess

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// GrantRoles are the realm roles that may hand out access: the tier roles and
// the older application-admin role.
var GrantRoles = []string{"catalyst-admin", "catalyst-owner", "application-admin"}

// HasGrantRole reports whether the claims hold a role or a tier that may hand
// out access. A claim shape it does not know is refused.
func HasGrantRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	for _, role := range GrantRoles {
		if claims.HasRealmRole(role) {
			return true
		}
	}
	switch tierOf(claims.Tier) {
	case "admin", "owner":
		return true
	}
	return false
}

// MayManageGrants reports whether the session may read and change who has
// access to this Sovereign. A grant is Sovereign-wide, so an Organization's
// session may not, whatever its role there, and an agent's never.
func MayManageGrants(claims *auth.Claims) bool {
	if IsSovereignAdmin(claims) {
		return true
	}
	if claims == nil || tierOf(claims.Typ) == "agent" || tierOf(claims.Tier) == auth.OrgScopedTier || claims.Org != "" {
		return false
	}
	return HasGrantRole(claims)
}

// RequireGrantAdmin stands in front of every route that lists or changes the
// grants of a Sovereign. Without claims no sign-in is configured and the
// request passes, as at the other checks of the session group. A read on the
// provisioning installation (no SOVEREIGN_FQDN) passes to its handler, which
// asks for the owner of the deployment.
func RequireGrantAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		ownerDecides := r.Method == http.MethodGet && strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) == ""
		if claims != nil && !ownerDecides && !MayManageGrants(claims) {
			forbid(w, "grant-admin-required", "only an administrator of this Sovereign may read or change who has access to it")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// MayGrant reports whether the caller may hand out the tier: never one above
// his own. Everyone who may hand out access is at least an admin, so owner is
// the one tier that can be above him.
func MayGrant(claims *auth.Claims, tier string) bool {
	return claims == nil || tierOf(tier) != "owner" ||
		tierOf(claims.Tier) == "owner" || tierOf(claims.SovereignTier) == "owner" || claims.HasRealmRole("catalyst-owner")
}

// RefusesTier answers 403 and returns true when the request hands out a tier
// above its caller's.
func RefusesTier(w http.ResponseWriter, r *http.Request, tier string) bool {
	if MayGrant(auth.ClaimsFromContext(r.Context()), tier) {
		return false
	}
	forbid(w, "tier-above-caller", TierAboveCaller)
	return true
}

// TierAboveCaller is the detail of a refused tier.
const TierAboveCaller = "a grant cannot hand out a tier above the caller's own"

func tierOf(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func forbid(w http.ResponseWriter, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}
