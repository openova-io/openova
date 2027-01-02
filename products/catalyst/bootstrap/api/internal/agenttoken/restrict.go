package agenttoken

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
)

// ProjectRule says what an entry of MutationsAllowed is to a token that is
// limited to a project (the claim project). The zero value keeps a limited
// token out, so an entry added without a thought for the limit stays shut.
type ProjectRule int

const (
	// NotLimited: only a token without the claim project.
	NotLimited ProjectRule = iota
	// AlsoLimited: a token without the claim, and one limited to a project;
	// the route itself keeps the change inside the project.
	AlsoLimited
	// OnlyLimited: only a token limited to a project; the route itself keeps
	// the change inside the project.
	OnlyLimited
)

// admits reports whether a token with this limit may use an entry of rule r.
// A limit that names no project (empty, malformed) admits nothing.
func (r ProjectRule) admits(limit auth.ProjectLimit) bool {
	if !limit.Set {
		return r != OnlyLimited
	}
	return limit.Valid() && r != NotLimited
}

// Mutation is one request that changes state and that an agent token of at
// least MinTier may make.
type Mutation struct {
	Method  string
	Path    *regexp.Regexp // matched against the whole request path; anchor it
	MinTier string         // viewer or developer
	// Acting: only a token whose claim acting_person names a person of tier
	// admin (ActsForAdmin) may make the request. An entry without Acting is
	// only for a token that acts for no person: one that carries the claim
	// acting_person makes only the requests of the Acting entries.
	Acting bool
	// Project: what a token limited to a project may do here.
	Project ProjectRule
}

// MutationsAllowed is every request other than GET, HEAD and OPTIONS that
// an agent token may make at catalyst-api. It has four entries: an agent that
// acts for a person of tier admin in its Organization installs an
// Application there (the tool create_application); such an agent whose token
// is limited to a project also changes an Application of that project (the
// tool update_application) and removes one that it staged there itself (the
// tool remove_staged_application), and package agentproject refuses the three
// requests outside the project and any other removal; an agent token of tier
// developer or above proposes a change to its Organization's Applications as
// a pull request a person merges (the tool propose_change,
// internal/changeproposal), or requests a test of machines under a
// TestScope of its Organization, a run that waits until a person approves it
// (the tool request_machine_test, internal/machines/routes/testruns.go). The
// approval, the cancellation and the kill of a test run are never an agent's:
// no entry names them. Nor is any other uninstall of an Application: it cannot
// be taken back, and a change proposal has no deletion a person could approve.
// Any other request of an agent token changes nothing.
// The package that needs another mutation adds its one entry.
var MutationsAllowed = []Mutation{
	{Method: http.MethodPost, Path: regexp.MustCompile(`^/api/v1/org/applications$`), MinTier: "viewer", Acting: true, Project: AlsoLimited},
	{Method: http.MethodPut, Path: regexp.MustCompile(`^/api/v1/org/applications/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`), MinTier: "viewer", Acting: true, Project: OnlyLimited},
	{Method: http.MethodDelete, Path: regexp.MustCompile(`^/api/v1/org/applications/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`), MinTier: "viewer", Acting: true, Project: OnlyLimited},
	{Method: http.MethodPost, Path: regexp.MustCompile(`^/api/v1/org/(change-proposals|machine-test-runs)$`), MinTier: "developer"},
}

// ActsForAdmin reports whether the claims carry the claim acting_person of a
// person of tier admin: an email and the tier ActingTier.
func ActsForAdmin(claims *auth.Claims) bool {
	return claims != nil && claims.ActingPerson != nil && claims.ActingPerson.Tier == ActingTier &&
		strings.TrimSpace(claims.ActingPerson.Email) != ""
}

// Operation is the name of the audited operation of a change that Restrict
// records itself: the audit type is operation-agent-change.
const Operation = "agent-change"

// Restrict is the middleware of the session route group that runs after
// the Organization scope guard. It does nothing for a request whose
// session claims are not those of an agent token (typ is not "agent").
// For an agent token:
//
//  1. an audience without catalyst-api: 401 agent-token-wrong-audience;
//  2. a token that acts for a person has, at every request, no more than that
//     person has at that moment: orgs reads the role anew, and nothing of it
//     is kept. A person the Organization does not list, or an Organization
//     that is gone: 403 acting-person-not-admin, a read too. A role that
//     cannot be read: 503 organization-read-failed;
//  3. a change, or the question of StandingPath, for a person who no longer
//     holds admin or owner: 403 acting-person-not-admin;
//  4. GET, HEAD and OPTIONS pass;
//  5. any other method passes only when an entry of MutationsAllowed
//     matches the method, the path and the tier, and, for an entry with
//     Acting, the token acts for a person of tier admin, and, for an entry
//     without Acting, the token carries no claim acting_person, and the
//     entry's Project admits the token's limit; otherwise
//     403 agent-token-forbidden.
//
// Each refusal of this middleware is one line in log: the code, the agent, the
// person, the identifier of the token and the request, never the token.
//
// Every audit event of the request names the agent, the person and the
// token (audit.WithAgent). A change is in the audit trail of bus before it is
// made, else 503 audit-unavailable: that of a token limited to a project by
// package agentproject, which knows its Application, any other here. cluster
// names the deployment of that event.
//
// The Organization scope guard has already confined the token to the
// Organization of its claim org_id (claimsAreOrgScoped in
// internal/handler/org_scope.go).
func Restrict(orgs Organizations, bus *audit.Bus, cluster func(*http.Request) string, log *slog.Logger) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := auth.ClaimsFromContext(r.Context())
			if claims == nil || !strings.EqualFold(strings.TrimSpace(claims.Typ), Type) {
				next.ServeHTTP(w, r)
				return
			}
			agent := audit.Agent{Name: claims.Sub, TokenID: claims.TokenID, Environment: claims.Environment}
			if claims.ActingPerson != nil {
				agent.ActingPerson = claims.ActingPerson.Email
			}
			refuse := func(status int, code, detail string) {
				log.Warn("agent token refused", "code", code, "status", status, "agent", agent.Name, "actingPerson", agent.ActingPerson,
					"tokenId", agent.TokenID, "organization", claims.Org, "method", r.Method, "path", r.URL.Path)
				writeError(w, status, code, detail)
			}
			if !slices.Contains(claims.Audience, AudienceAPI) {
				refuse(http.StatusUnauthorized, "agent-token-wrong-audience", "the audience of this agent token does not hold "+AudienceAPI)
				return
			}
			personRole := ""
			if claims.ActingPerson != nil {
				var err error
				if personRole, err = roleIn(r.Context(), orgs, claims.Org, claims.ActingPerson.Email); err != nil {
					refuse(http.StatusServiceUnavailable, "organization-read-failed", err.Error())
					return
				}
				if personRole == "" {
					refuse(http.StatusForbidden, "acting-person-not-admin", fmt.Sprintf("the person this agent acts for is not in Organization %s", claims.Org))
					return
				}
			}
			r = r.WithContext(audit.WithAgent(r.Context(), agent))
			reads := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
			if claims.ActingPerson != nil && !actingRoles[personRole] && (!reads || r.URL.Path == StandingPath) {
				refuse(http.StatusForbidden, "acting-person-not-admin", fmt.Sprintf("the person this agent acts for now holds %q in Organization %s, not admin or owner, so the agent changes nothing", personRole, claims.Org))
				return
			}
			if reads {
				next.ServeHTTP(w, r)
				return
			}
			if !allowed(claims, r) {
				detail := "an agent token may not " + r.Method + " " + r.URL.Path
				if claims.Project.Set {
					detail += fmt.Sprintf("; this one is limited to project %q: acting for an admin it creates Applications of that project, changes them and removes those it staged itself, and nothing else", claims.Project.Name)
				}
				refuse(http.StatusForbidden, "agent-token-forbidden", detail)
				return
			}
			if claims.Project.Set {
				next.ServeHTTP(w, r)
				return
			}
			finish, recorded := clusterwrite.Operation(w, r, bus, clusterwrite.Op{Cluster: cluster(r), Name: Operation,
				Target: fmt.Sprintf("%s %s organization=%s", r.Method, r.URL.Path, claims.Org)})
			if !recorded {
				return
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)
			var err error
			if status := ww.Status(); status >= http.StatusMultipleChoices {
				err = fmt.Errorf("answered %d", status)
			}
			// The change stands also when the caller has gone; so does its record.
			finish(context.WithoutCancel(r.Context()), err)
		})
	}
}

// allowed reports whether an entry of MutationsAllowed admits the request r of
// the agent token with these claims.
func allowed(claims *auth.Claims, r *http.Request) bool {
	for _, m := range MutationsAllowed {
		if (m.Acting && !ActsForAdmin(claims)) || (!m.Acting && claims.ActingPerson != nil) || !m.Project.admits(claims.Project) {
			continue
		}
		if m.Method == r.Method && m.Path.MatchString(r.URL.Path) && tierRank[claims.Tier] >= tierRank[m.MinTier] && tierRank[m.MinTier] > 0 {
			return true
		}
	}
	return false
}
