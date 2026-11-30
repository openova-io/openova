package intent

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// ProbeLabel is the label of the placeholder intent-root that the probe
// sets to the change identifier of its commit.
const ProbeLabel = "catalyst.openova.io/probe"

// probeSummary is the first line of the probe's commit message.
const probeSummary = "intent: probe the push path (journey J6)"

// ProbePath is the repository path of the placeholder of the fleet intent
// path of one Sovereign (contract C4, docs/contracts/
// C4-git-layout-and-commit-library.md): clusters/<fqdn>/intent/
// intent-root.yaml, which the organization-controller commits at its start-up
// (core/controllers/organization/internal/intentroot, which this module
// cannot import) and the Kustomization sovereign-intent applies.
func ProbePath(sovereignFQDN string) string {
	return "clusters/" + sovereignFQDN + "/intent/intent-root.yaml"
}

// Probe is the owner-only route POST /api/v1/sovereigns/{id}/intent/probe
// (CTL-130, write class git, contract C9). It commits one change of the
// label ProbeLabel of the placeholder intent-root to the fleet repository and
// answers at once with the commit, so journey J6 can time how long the
// commit takes to reach the writer cluster's source. It does not wait for
// the cluster: a wait would end only after the source had fetched it.
type Probe struct {
	Git  gitwrite.Writer // nil: every call answers 503
	Repo gitwrite.Repo   // the fleet repository
	FQDN string          // this Sovereign's FQDN; "": every call answers 503
	Now  func() time.Time
}

// ProbeAnswer is the body of a 200 answer.
type ProbeAnswer struct {
	Commit      string `json:"commit"`      // the SHA of the probe's commit
	ChangeID    string `json:"changeId"`    // the value the label now holds
	Path        string `json:"path"`        // the file the commit changed
	CommittedAt string `json:"committedAt"` // RFC 3339, the API's clock just before the commit call
	AnsweredAt  string `json:"answeredAt"`  // RFC 3339, the API's clock once the commit returned
}

// probeOwner reports whether a session may probe: tier owner or the realm
// role catalyst-owner, never an Organization-scoped session.
func probeOwner(c *auth.Claims) bool {
	if c == nil || auth.ClaimsAreOrgScoped(c) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.Tier), "owner") || c.HasRealmRole("catalyst-owner")
}

// ServeHTTP answers 401 without a session with an e-mail address, 403 for
// a session that is not the owner, 503 when the commit library or the
// Sovereign's FQDN is not configured, 409 when the placeholder is absent,
// unreadable or changed under the call, 502 when Git fails, and 200 with a
// ProbeAnswer once the commit is in the branch.
func (p *Probe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := auth.ClaimsFromContext(r.Context())
	if c == nil || strings.TrimSpace(c.Email) == "" {
		probeRefuse(w, http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required")
		return
	}
	if !probeOwner(c) {
		probeRefuse(w, http.StatusForbidden, "not-owner", "the probe is for the owner of the Sovereign")
		return
	}
	if p.Git == nil || p.FQDN == "" {
		probeRefuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured")
		return
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	scope, path := gitwrite.FleetIntent(p.FQDN), ProbePath(p.FQDN)
	content, sha, err := p.Git.Read(r.Context(), scope, p.Repo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		probeRefuse(w, http.StatusConflict, "placeholder-missing", path+" is not in the repository yet")
		return
	}
	if err != nil {
		probeRefuse(w, http.StatusBadGateway, "git-failed", err.Error())
		return
	}
	obj, ok := parseFile(content)
	if !ok {
		probeRefuse(w, http.StatusConflict, "placeholder-unreadable", path+" holds no object")
		return
	}
	changeID := gitwrite.NewChangeID()
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ProbeLabel] = changeID
	obj.SetLabels(labels)
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[ChangeIDAnnotation] = changeID
	obj.SetAnnotations(ann)
	out, err := Serialize(obj)
	if err != nil {
		probeRefuse(w, http.StatusConflict, "placeholder-unreadable", err.Error())
		return
	}
	name := strings.TrimSpace(c.PreferredName)
	if name == "" {
		name = c.Email
	}
	committedAt := now().UTC()
	res, err := p.Git.Commit(r.Context(), gitwrite.Change{
		Scope:    scope,
		Repo:     p.Repo,
		Files:    []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha}},
		Summary:  probeSummary,
		Author:   gitwrite.Identity{Name: name, Email: strings.TrimSpace(c.Email)},
		ChangeID: changeID,
		Via:      gitwrite.ViaAPI,
	})
	if gitwrite.IsConflict(err) {
		probeRefuse(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		probeRefuse(w, http.StatusBadGateway, "git-failed", err.Error())
		return
	}
	if !res.Committed || res.Commit == "" {
		probeRefuse(w, http.StatusBadGateway, "not-committed", "the commit library made no commit")
		return
	}
	answeredAt := now().UTC()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(ProbeAnswer{
		Commit:      res.Commit,
		ChangeID:    changeID,
		Path:        path,
		CommittedAt: committedAt.Format(time.RFC3339Nano),
		AnsweredAt:  answeredAt.Format(time.RFC3339Nano),
	})
}

func probeRefuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": message})
}
