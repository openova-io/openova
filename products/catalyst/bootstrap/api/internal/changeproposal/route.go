// Package changeproposal is the route POST /api/v1/org/change-proposals: an
// agent's fix, or a person's, to the Applications of an Organization becomes
// a pull request on a branch change/<id> of the Organization's tenant
// repository, which a person merges. The route never writes main.
//
// The answers, in the order the checks run (the first that matches answers;
// nothing is written to Git before the last):
//
//	401 unauthorized          no session claims
//	403 organization-required the session names no Organization
//	403 tier-forbidden        an agent token or a person below tier developer
//	400 invalid-body          not one JSON object of the known fields; a title
//	                          that is empty, over 72 characters or more than
//	                          one line; a description over 2000 characters;
//	                          no file or more than MaxFiles
//	422 invalid-path          a path other than intent/applications/<name>.yaml,
//	                          or the same path twice
//	422 invalid-application   a file that is not one Application of this
//	                          Organization named by its path, one the
//	                          platform owns, or a retired product
//	403 outside-environment   an agent's file is for another Environment than
//	                          the one its token names, as proposed, live or in
//	                          main
//	503 intent-not-*          the Application cache or Git is not wired or
//	                          not synced (intent.Ready)
//	422 invalid-application   the Application of a path is the platform's as
//	                          it stands now: live, or in main (a proposal that
//	                          leaves the label out takes nothing over); main
//	                          that cannot be read answers its intent refusal;
//	                          or an agent's file puts an Application into a
//	                          project (agentproject.Label) that main does not
//	422 schema-invalid        the Application or its parameters break the
//	                          schema, or the Blueprint is missing
//	502 blueprint-schema-     the Blueprint's configSchema is not a schema
//	    malformed
//	503 git-unavailable       the open pull requests cannot be listed: a
//	                          failed read is never "none is open"
//	409 proposal-open         an open pull request from a change/ branch
//	                          already changes one of the paths
//	4xx/5xx                   Git refuses or fails the commit: the intent
//	                          refusal (intent.WriteRefusal)
//	422 no-change             the files equal what main holds
//	202                       {changeId, pullRequestURL, branch, state}
package changeproposal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	// MaxFiles is the most files one proposal changes.
	MaxFiles = 5
	// MaxTitle is the most characters of a title: the first line of the commit.
	MaxTitle = 72
	// MaxDescription is the most characters of a description.
	MaxDescription = 2000
	// maxBody is the most bytes of a request body.
	maxBody = 1 << 20
	// agentType is the claim typ of an agent token (agenttoken.Type).
	agentType = "agent"
	// minTier is the lowest tier that proposes a change.
	minTier = "developer"
)

// levels are the five catalog tiers; a copy, as accessintent holds one.
var levels = map[string]int{"viewer": 10, "developer": 20, "operator": 30, "admin": 40, "owner": 50}

// pathRE is the one form of a path a proposal may change.
var pathRE = regexp.MustCompile(`^intent/applications/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.yaml$`)

// Request is the body of the route.
type Request struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Files       []File `json:"files"`
}

// File is one intent file of a proposal: its path and its whole content.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Response is the answer 202.
type Response struct {
	ChangeID       string `json:"changeId"`
	PullRequestURL string `json:"pullRequestURL"`
	Branch         string `json:"branch"`
	State          string `json:"state"`
}

// Route serves the route.
type Route struct {
	log       *slog.Logger
	deps      intent.DepsFunc
	proposals OpenProposals
}

// New returns the route. deps gives the Organization's intent dependencies
// (nil answers 503 intent-not-configured); proposals lists the open pull
// requests (nil answers 503 git-unavailable).
func New(log *slog.Logger, deps intent.DepsFunc, proposals OpenProposals) *Route {
	if log == nil {
		log = slog.Default()
	}
	return &Route{log: log, deps: deps, proposals: proposals}
}

// HandleCreate is POST /api/v1/org/change-proposals.
func (rt *Route) HandleCreate(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "a session is required")
		return
	}
	org := strings.ToLower(strings.TrimSpace(claims.Org))
	if org == "" {
		writeError(w, http.StatusForbidden, "organization-required", "a change is proposed by a session of one Organization")
		return
	}
	if !mayPropose(claims) {
		writeError(w, http.StatusForbidden, "tier-forbidden", "proposing a change needs tier "+minTier+" or higher")
		return
	}
	req, msg := decode(w, r)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "invalid-body", msg)
		return
	}
	if msg := checkPaths(req.Files); msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "invalid-path", msg)
		return
	}
	objs, msg := applications(org, req.Files)
	if msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "invalid-application", msg)
		return
	}
	agent := (*auth.Claims)(nil)
	if strings.EqualFold(strings.TrimSpace(claims.Typ), agentType) {
		agent = claims
	}
	if msg := outside(agent, objs...); msg != "" {
		rt.refuseEnvironment(w, agent, msg)
		return
	}
	d, err := intent.Ready(r.Context(), rt.deps, org)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if msg, err := refusedNow(r.Context(), d, org, objs, agent); errors.Is(err, errEnvironment) {
		rt.refuseEnvironment(w, agent, msg)
		return
	} else if err != nil {
		intent.WriteRefusal(w, err)
		return
	} else if msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "invalid-application", msg)
		return
	}
	for _, obj := range objs {
		if errs := intent.Validate(obj); len(errs) > 0 {
			intent.WriteRefusal(w, &intent.SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs})
			return
		}
		stored, _, err := intent.ReadApplication(r.Context(), d, org, obj.GetName())
		if errors.Is(err, gitwrite.ErrNotFound) {
			stored, err = nil, nil
		}
		if err == nil {
			err = intent.CheckParameters(d, obj, stored)
		}
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
	}
	if rt.proposals == nil {
		intent.WriteRefusal(w, gitwrite.ErrUnavailable)
		return
	}
	open, err := rt.proposals.Open(r.Context(), org)
	if err != nil {
		rt.log.Warn("change proposal: list the open pull requests", "org", org, "err", err)
		if !errors.Is(err, gitwrite.ErrUnavailable) {
			err = fmt.Errorf("%w: %v", gitwrite.ErrUnavailable, err)
		}
		intent.WriteRefusal(w, err)
		return
	}
	if p, ok := overlapping(open, req.Files); ok {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "proposal-open",
			"message": "an open pull request already changes one of these files; it is merged or closed first",
			"url":     p.URL,
		})
		return
	}
	if err := intent.StampOrganization(r.Context(), d, org, objs); err != nil {
		rt.log.Warn("change proposal: read the Organization", "org", org, "err", err)
		intent.WriteRefusal(w, err)
		return
	}
	trailers := map[string]string{"Proposed-By": proposer(claims)}
	if desc := oneLine(req.Description); desc != "" {
		trailers["Proposal-Description"] = desc
	}
	out, err := intent.Submit(r.Context(), d, gitwrite.OrgIntent(org), intent.TenantRepo(org), objs, nil,
		func(o *unstructured.Unstructured) string { return intent.ApplicationPath(o.GetName()) },
		req.Title, intent.Author(personEmail(claims)), gitwrite.ViaAPI, "", trailers, gitwrite.ModePullRequest)
	if err != nil {
		rt.log.Warn("change proposal: submit", "org", org, "err", err)
		intent.WriteRefusal(w, err)
		return
	}
	if out.Noop || out.PullRequestURL == "" {
		writeError(w, http.StatusUnprocessableEntity, "no-change", "the files equal what main holds; there is nothing to propose")
		return
	}
	w.Header().Set("Catalyst-Change-Id", out.ChangeID)
	writeJSON(w, http.StatusAccepted, Response{
		ChangeID:       out.ChangeID,
		PullRequestURL: out.PullRequestURL,
		Branch:         gitwrite.ChangeBranch(out.ChangeID),
		State:          intent.StateAwaitingApproval,
	})
}

// mayPropose reports whether the claims are at tier developer or above. An
// agent token is at its claim tier. A person of an Organization session is
// at the highest of the claim tier (org-admin counts as admin) and the
// realm roles catalyst-<tier>.
func mayPropose(cl *auth.Claims) bool {
	tier := strings.ToLower(strings.TrimSpace(cl.Tier))
	if strings.EqualFold(strings.TrimSpace(cl.Typ), agentType) {
		return levels[tier] >= levels[minTier]
	}
	if tier == auth.OrgScopedTier {
		tier = "admin"
	}
	level := levels[tier]
	for name, l := range levels {
		if l > level && cl.HasRealmRole("catalyst-"+name) {
			level = l
		}
	}
	return level >= levels[minTier]
}

// proposer names who proposed the change: agent <name> for an agent token,
// otherwise the person's e-mail, or the subject when there is none.
func proposer(cl *auth.Claims) string {
	if strings.EqualFold(strings.TrimSpace(cl.Typ), agentType) {
		if name := oneLine(cl.Agent); name != "" {
			return "agent " + name
		}
		return "agent"
	}
	if e := oneLine(cl.Email); e != "" {
		return e
	}
	if s := oneLine(cl.Sub); s != "" {
		return s
	}
	return "unknown"
}

// personEmail is the commit author's e-mail: the person's, or "" (the robot)
// for an agent token.
func personEmail(cl *auth.Claims) string {
	if strings.EqualFold(strings.TrimSpace(cl.Typ), agentType) {
		return ""
	}
	return oneLine(cl.Email)
}

// oneLine folds every run of white space, line breaks included, to one
// space and trims the ends.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// decode reads the body: one JSON object of the known fields within maxBody.
// It returns the reason of a refusal, or "".
func decode(w http.ResponseWriter, r *http.Request) (Request, string) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return Request{}, "the body cannot be read or is over 1 MiB"
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return Request{}, "the body is not a proposal: " + err.Error()
	}
	if dec.More() {
		return Request{}, "the body holds more than one JSON value"
	}
	if n := utf8.RuneCountInString(req.Title); strings.TrimSpace(req.Title) == "" || n > MaxTitle || strings.ContainsAny(req.Title, "\r\n") {
		return Request{}, "the title must be one line of 1 to 72 characters"
	}
	if utf8.RuneCountInString(req.Description) > MaxDescription {
		return Request{}, "the description is over 2000 characters"
	}
	if len(req.Files) == 0 || len(req.Files) > MaxFiles {
		return Request{}, "a proposal changes 1 to 5 files"
	}
	return req, ""
}

// checkPaths refuses a path other than intent/applications/<name>.yaml and
// a path given twice. It returns the reason, or "".
func checkPaths(files []File) string {
	seen := map[string]bool{}
	for _, f := range files {
		if !pathRE.MatchString(f.Path) {
			return "path " + quote(f.Path) + " is not intent/applications/<name>.yaml"
		}
		if seen[f.Path] {
			return "path " + f.Path + " is given twice"
		}
		seen[f.Path] = true
	}
	return ""
}

// applications parses each file as exactly one Application of Organization
// org named by its path, whose proposed content the platform does not own and
// that is not a retired product. It returns the objects, or the reason of a
// refusal. The Application as it stands now is checked once the intent
// dependencies are ready (refusedNow).
func applications(org string, files []File) ([]*unstructured.Unstructured, string) {
	out := make([]*unstructured.Unstructured, 0, len(files))
	for _, f := range files {
		obj, msg := application(f)
		if msg != "" {
			return nil, f.Path + ": " + msg
		}
		name := strings.TrimSuffix(path.Base(f.Path), ".yaml")
		switch {
		case obj.GetName() != name:
			return nil, f.Path + ": metadata.name must be " + name
		case obj.GetNamespace() != org:
			return nil, f.Path + ": metadata.namespace must be the Organization " + org
		case intent.PlatformOwned(obj):
			return nil, f.Path + ": " + platformOwnedSentence
		case intent.IsRetiring(name):
			return nil, f.Path + ": " + intent.RetiredSentence
		}
		out = append(out, obj)
	}
	return out, ""
}

// platformOwnedSentence is the refusal of a file whose Application the
// platform owns.
const platformOwnedSentence = "the platform owns this Application; a proposal does not change it"

// refusedNow refuses a file whose Application the platform owns as it
// stands now, whatever the proposed content says: the Application live in the
// cluster, or its file in main (intent.PlatformOwned of either). A proposal
// of an agent is also refused when it sets a project's mark that the file in
// main does not carry (agentproject.Forged). It returns the reason of a
// refusal, or "", or the error of a read of main that is not "no such file".
// An Application that stands in another Environment than the one the agent's
// token names is refused with errEnvironment. agent is nil for a person.
func refusedNow(ctx context.Context, d intent.Deps, org string, objs []*unstructured.Unstructured, agent *auth.Claims) (string, error) {
	for _, obj := range objs {
		name := obj.GetName()
		p := intent.ApplicationPath(name)
		live := d.Cache.Get(d.ClusterID, "application", org, name)
		if live != nil && intent.PlatformOwned(live) {
			return p + ": " + platformOwnedSentence, nil
		}
		content, _, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), intent.TenantRepo(org), p)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			return "", err
		}
		main := &unstructured.Unstructured{Object: map[string]any{}}
		if err == nil {
			m := map[string]any{}
			if yaml.Unmarshal(content, &m) == nil && m != nil {
				main.Object = m
			}
		}
		if intent.PlatformOwned(main) {
			return p + ": " + platformOwnedSentence, nil
		}
		if msg := outside(agent, live, main); msg != "" {
			return msg, errEnvironment
		}
		if agent != nil && agentproject.Forged(obj, main) {
			return p + ": the label " + agentproject.Label + " says which project an Application belongs to; a person sets it, not an agent", nil
		}
	}
	return "", nil
}

// errEnvironment marks a refusal of refusedNow as one of outside.
var errEnvironment = errors.New("another Environment")

// outside says why the agent proposes nothing for one of these Applications:
// it is of another Environment than the one the agent's token names. An
// Application that is not there (nil, or one without a spec) is of none.
func outside(agent *auth.Claims, objs ...*unstructured.Unstructured) string {
	if agent == nil {
		return ""
	}
	for _, obj := range objs {
		if obj == nil || obj.Object["spec"] == nil {
			continue
		}
		environment, _, _ := unstructured.NestedString(obj.Object, "spec", "environmentRef")
		if msg := agentproject.OutsideEnvironment(agent, environment); msg != "" {
			return msg
		}
	}
	return ""
}

// refuseEnvironment answers a refusal of outside and logs it with the
// identifier of the token.
func (rt *Route) refuseEnvironment(w http.ResponseWriter, agent *auth.Claims, msg string) {
	rt.log.Warn("change proposal: refused", "code", "outside-environment", "organization", agent.Org, "agent", agent.Agent,
		"tokenId", agent.TokenID, "environment", agent.Environment)
	writeError(w, http.StatusForbidden, "outside-environment", msg)
}

// application parses the content of f as one YAML document holding an
// Application of apps.openova.io/v1.
func application(f File) (*unstructured.Unstructured, string) {
	docs := documents(f.Content)
	if len(docs) != 1 {
		return nil, "the content must be exactly one YAML document"
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte(docs[0]), &m); err != nil || m == nil {
		return nil, "the content is not a YAML object"
	}
	obj := &unstructured.Unstructured{Object: m}
	if obj.GetAPIVersion() != "apps.openova.io/v1" || obj.GetKind() != "Application" {
		return nil, "the content must be an Application of apps.openova.io/v1"
	}
	return obj, ""
}

// documents splits YAML text at its document separators and drops the
// documents that hold nothing but white space and comments.
func documents(s string) []string {
	var out []string
	var cur []string
	flush := func() {
		doc := strings.Join(cur, "\n")
		if hasContent(doc) {
			out = append(out, doc)
		}
		cur = nil
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimRight(line, " \t\r") == "---" || strings.HasPrefix(line, "--- ") {
			flush()
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return out
}

// hasContent reports whether a document holds a line that is not blank and
// not a comment.
func hasContent(doc string) bool {
	for _, line := range strings.Split(doc, "\n") {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") {
			return true
		}
	}
	return false
}

// overlapping returns the first open proposal that changes one of the files.
func overlapping(open []Proposal, files []File) (Proposal, bool) {
	want := map[string]bool{}
	for _, f := range files {
		want[f.Path] = true
	}
	for _, p := range open {
		for _, changed := range p.Paths {
			if want[changed] {
				return p, true
			}
		}
	}
	return Proposal{}, false
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
