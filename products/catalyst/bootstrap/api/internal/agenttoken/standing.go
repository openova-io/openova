package agenttoken

import (
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// StandingPath is the route at which a service that accepts agent tokens (the
// knowledge service, the operations records, the catalog service, the model
// gateway) asks, at every call, whether the token still stands: it presents the agent's own token as the
// bearer, so it needs no credential of its own and learns nothing about any
// other token. The rule is Restrict's, read from the Organization's record at
// that moment, and no service holds a copy of it or of its answer.
//
//   - 200: the person the agent acts for holds admin or owner now, the roles
//     such a token is issued for; or the token acts for no person;
//   - 403 acting-person-not-admin: the person holds another role now, or is no
//     longer in the Organization;
//   - 503 organization-read-failed: the role cannot be read;
//   - 401: the token is not valid here.
//
// A service that gets any other answer than 200, or none, refuses its call.
const StandingPath = "/api/v1/org/self/agent-standing"

// HandleStanding answers GET StandingPath for a token that Restrict let through.
func HandleStanding(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil || !strings.EqualFold(strings.TrimSpace(claims.Typ), Type) {
		writeError(w, http.StatusForbidden, "agent-token-required", "only the token of an agent has a standing")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"stands": true})
}
