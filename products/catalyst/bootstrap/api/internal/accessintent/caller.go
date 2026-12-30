package accessintent

// Who calls a route, at which tier, and which namespaces they see. The rules
// are here and nowhere else in the package; the table of doc.go points at
// them by line.

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// The levels of the five catalog tiers; a copy, as three other places of
// catalyst-api hold (the found file of ACC-121 names them).
var levels = map[string]int{"viewer": 10, "developer": 20, "operator": 30, "admin": 40, "owner": 50}

// emailRE is the pattern of spec.subject.email and spec.approvals[].by.
var emailRE = regexp.MustCompile(`^[a-z0-9._%+-]+@[a-z0-9.-]+$`)

// The labels that name the Organization of a namespace, in the order the
// compliance resolver reads them.
var orgLabels = []string{"catalyst.openova.io/organization", "openova.io/organization"}

// caller is the person of a request.
type caller struct {
	email string // in lower case
	level int    // the level of the tier; 0 for no known tier
	org   string // the Organization of an Organization session; "" for a Sovereign session
}

// callerOf is the caller of a session, or the refusal of it (the table of
// doc.go). An Organization session (claim org, or tier org-admin, counted as
// admin as ops-records reads it) is at its tier; a Sovereign session at the
// highest of its tier and its realm roles catalyst-<tier>.
func callerOf(cl *auth.Claims) (caller, *refusal) {
	if cl == nil || strings.TrimSpace(cl.Email) == "" {
		return caller{}, &refusal{http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required"}
	}
	if strings.EqualFold(strings.TrimSpace(cl.Typ), "agent") {
		return caller{}, &refusal{http.StatusForbidden, "agent-refused", "an agent token may not request, decide or manage access; a person does"}
	}
	c := caller{email: strings.ToLower(strings.TrimSpace(cl.Email))}
	tier := strings.ToLower(strings.TrimSpace(cl.Tier))
	if tier == auth.OrgScopedTier || strings.TrimSpace(cl.Org) != "" {
		c.org = strings.ToLower(strings.TrimSpace(cl.Org))
		if c.org == "" {
			return caller{}, &refusal{http.StatusForbidden, "organization-unknown", "an Organization session that names no Organization sees no access target"}
		}
		if tier == auth.OrgScopedTier {
			tier = "admin"
		}
		c.level = levels[tier]
		return c, nil
	}
	c.level = levels[tier]
	for name, l := range levels {
		if l > c.level && cl.HasRealmRole("catalyst-"+name) {
			c.level = l
		}
	}
	return c, nil
}

// tierName is the name of a level, for the text of a refusal.
func tierName(level int) string {
	for name, l := range levels {
		if l == level {
			return name
		}
	}
	return "none"
}

// atLeast refuses a caller below tier min: 403 tier-too-low. An unknown min
// is admin, the default of the definition.
func (c caller) atLeast(min, what string) *refusal {
	need, ok := levels[strings.ToLower(strings.TrimSpace(min))]
	if !ok {
		need, min = levels["admin"], "admin"
	}
	if c.level >= need {
		return nil
	}
	return &refusal{http.StatusForbidden, "tier-too-low", what + " needs tier " + min + " or higher; the session has tier " + tierName(c.level)}
}

// sovereign refuses an Organization session: 403 organization-session. An
// Organization never decides on access to itself (ADR-0033 A6 (c)) and never
// manages targets.
func (c caller) sovereign(what string) *refusal {
	if c.org == "" {
		return nil
	}
	return &refusal{http.StatusForbidden, "organization-session", what + " is for a session of the Sovereign; an Organization session may only request and withdraw its own grants"}
}

// sees reports whether the caller sees a namespace: a Sovereign session every
// one, an Organization session those labelled with its Organization.
func (c caller) sees(nsLabels map[string]string, exists bool) bool {
	if c.org == "" {
		return true
	}
	if !exists {
		return false
	}
	for _, k := range orgLabels {
		if v := strings.ToLower(strings.TrimSpace(nsLabels[k])); v != "" {
			return v == c.org
		}
	}
	return false
}
