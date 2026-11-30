package decisions

// Routes R8 to R11 of the compliance plane, under compliance.BaseSovereign
// (Register). R8 reads the informer cache: each decision once, from the first
// cluster in name order that holds it. R9 to R11 commit the same file to every
// region (write) and nothing to the cluster; R10 and R11 change the file of
// the first region with compare-and-swap (change), so two approvers never
// overwrite each other. The approval that makes a waiver active on an
// enforcing policy adds its engine exception in the same commit, and the
// revocation deletes it (render.go). A write answers 202 with the commit and
// the files.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

const maxBody = 64 << 10

// nameRE is a decision name: NamePrefix and a lower-cased change identifier.
var nameRE = regexp.MustCompile(`^cd-[0-9a-z]{10,40}$`)

// Routes serves R8 to R11. With Git nil (the commit library is not
// configured) a write that passes its own checks answers 503.
type Routes struct {
	Git      gitwrite.Writer
	FQDN     string // this Sovereign's FQDN, the folder clusters/<fqdn>/ of the fleet repository
	Source   *Source
	Clusters func() []string                                 // the clusters the cache holds
	Target   func(r *http.Request) (compliance.Target, bool) // the cluster and the read model of the request, as for R1 to R5; nil or false: 503
	OrgOf    func(cluster, namespace string) string          // the Organization of a namespace (Source.OrgOf); nil: none
	Now      func() time.Time                                // time.Now when nil
	Log      *slog.Logger                                    // the sweep's log (expiry.go); slog.Default() when nil

	sweep sweeper                                 // the sweep of the exception files (expiry.go)
	after func(time.Duration, func()) func() bool // time.AfterFunc when nil; returns the timer's Stop
}

// Register registers R8 to R11.
func (rt *Routes) Register(r chi.Router) {
	base := compliance.BaseSovereign + "/decisions"
	r.Get(base, rt.list)
	r.Post(base, rt.create)
	r.Post(base+"/{name}/approvals", rt.approve)
	r.Post(base+"/{name}/revocation", rt.revoke)
}

// target is the cluster of the request and the subjects of each cluster in
// the read model (none without one), or false after it answered 503
// not-wired, as R1 to R5 do when the compliance aggregator is not wired.
func (rt *Routes) target(w http.ResponseWriter, r *http.Request) (string, func(string) []compliance.Subject, bool) {
	var t compliance.Target
	ok := rt.Target != nil
	if ok {
		t, ok = rt.Target(r)
	}
	if !ok {
		refuse(w, http.StatusServiceUnavailable, "not-wired", "the compliance aggregator is not wired", nil)
		return "", nil, false
	}
	return t.Cluster, func(cluster string) []compliance.Subject {
		if t.Model == nil {
			return nil
		}
		return t.Model.Current(cluster)
	}, true
}

// usable reports whether p gives the state of a waiver, or answers 503:
// without a loaded model, or without its waivers block, State reads an
// approved waiver as pending.
func usable(w http.ResponseWriter, p Policy) bool {
	switch {
	case !p.Loaded:
		refuse(w, http.StatusServiceUnavailable, "model-not-loaded", compliance.ReasonModelNotLoaded, nil)
		return false
	case !p.Configured:
		refuse(w, http.StatusServiceUnavailable, "waivers-not-configured", "the model of the cluster has no waivers block", nil)
		return false
	}
	return true
}

// policy is the cluster of the request and its policy, or false after a 503.
func (rt *Routes) policy(w http.ResponseWriter, r *http.Request) (string, Policy, bool) {
	cluster, _, ok := rt.target(w, r)
	if !ok {
		return "", Policy{}, false
	}
	p := rt.Source.Policy(cluster)
	return cluster, p, usable(w, p)
}

func (rt *Routes) now() time.Time { return rt.instant().Truncate(time.Second) }

// instant is the time now, not truncated: the sweep compares it with the end
// of a waiver.
func (rt *Routes) instant() time.Time {
	if rt.Now != nil {
		return rt.Now().UTC()
	}
	return time.Now().UTC()
}

// refuse writes {"error": code, "message": text} with the extra fields.
func refuse(w http.ResponseWriter, status int, code, message string, extra map[string]any) {
	body := map[string]any{"error": code, "message": message}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// identityOf is the person of a session.
func identityOf(c *auth.Claims) Identity {
	name := strings.TrimSpace(c.PreferredName)
	if name == "" {
		name = c.Email
	}
	return Identity{Email: strings.TrimSpace(c.Email), Name: name}
}

// Approver reports whether a session may approve, reject or revoke: a
// sovereign-admin of tier admin or owner, never an Organization-scoped one.
func Approver(c *auth.Claims) bool {
	if c == nil || auth.ClaimsAreOrgScoped(c) {
		return false
	}
	tier := strings.ToLower(strings.TrimSpace(c.Tier))
	return tier == "admin" || tier == "owner" || c.HasRealmRole("catalyst-admin") || c.HasRealmRole("catalyst-owner")
}

// session returns the claims of the request, or answers 401.
func session(w http.ResponseWriter, r *http.Request) (*auth.Claims, bool) {
	c := auth.ClaimsFromContext(r.Context())
	if c == nil || strings.TrimSpace(c.Email) == "" {
		refuse(w, http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required", nil)
		return nil, false
	}
	return c, true
}

func sameEmail(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// row is a DecisionRow.
type row struct {
	Name            string      `json:"name"`
	Decision        string      `json:"decision"`
	State           string      `json:"state"`
	Organization    string      `json:"organization"`
	Target          Target      `json:"target"`
	Reason          Reason      `json:"reason"`
	RequestedBy     Identity    `json:"requestedBy"`
	RequestedAt     time.Time   `json:"requestedAt"`
	ExpiresAt       *time.Time  `json:"expiresAt"`
	Approvals       []Approval  `json:"approvals"`
	Revoked         *Revocation `json:"revoked"`
	SubjectsCovered int         `json:"subjectsCovered"`
	ChangeID        string      `json:"changeId"`
	Cluster         string      `json:"cluster"`
}

var states = map[string]bool{StatePending: true, StateRejected: true, StateActive: true, StateExpired: true, StateRevoked: true}

// R8 GET /decisions?state=&mine=true&toDecide=true
func (rt *Routes) list(w http.ResponseWriter, r *http.Request) {
	c, ok := session(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state != "" && !states[state] {
		refuse(w, http.StatusBadRequest, "invalid-parameter", "state is one of pending, rejected, active, expired, revoked", map[string]any{"parameter": "state"})
		return
	}
	mine, toDecide := q.Get("mine") == "true", q.Get("toDecide") == "true"
	_, subjectsOf, ok := rt.target(w, r)
	if !ok {
		return
	}
	var clusters []string
	if rt.Clusters != nil {
		clusters = append(clusters, rt.Clusters()...)
	}
	sort.Strings(clusters)
	now := rt.now()
	seen := map[string]bool{}
	items := []row{}
	for _, cl := range clusters {
		p := rt.Source.Policy(cl)
		subjects := subjectsOf(cl)
		for _, d := range rt.Source.Decisions(cl) {
			if seen[d.Name] {
				continue
			}
			if !usable(w, p) { // the state of d needs the model of its cluster
				return
			}
			seen[d.Name] = true
			st := State(d.Spec, p, now)
			switch {
			case state != "" && st != state:
				continue
			case mine && !sameEmail(d.Spec.RequestedBy.Email, c.Email):
				continue
			case toDecide && (st != StatePending || !Approver(c) || sameEmail(d.Spec.RequestedBy.Email, c.Email) || decidedBy(d.Spec, c.Email)):
				continue
			}
			items = append(items, rowOf(d, st, subjects, cl))
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// rowOf is the DecisionRow of d, of state st, read from the cluster; its
// subjectsCovered counts the subjects inside its target.
func rowOf(d Decision, st string, subjects []compliance.Subject, cluster string) row {
	covered := 0
	for _, s := range subjects {
		if d.Spec.Covers(s.Key, d.Spec.Target.Check) {
			covered++
		}
	}
	approvals := d.Spec.Approvals
	if approvals == nil {
		approvals = []Approval{}
	}
	return row{Name: d.Name, Decision: d.Spec.Decision, State: st, Organization: d.Spec.Organization, Target: d.Spec.Target,
		Reason: d.Spec.Reason, RequestedBy: d.Spec.RequestedBy, RequestedAt: d.Spec.RequestedAt, ExpiresAt: d.Spec.ExpiresAt,
		Approvals: approvals, Revoked: d.Spec.Revoked, SubjectsCovered: covered, ChangeID: d.ChangeID, Cluster: cluster}
}

// About is the compliance.Waivers lookup of route R5: the decisions of the
// cluster whose target holds k, for any check, in name order, each with its
// state at now and its DecisionRow.
func (s *Source) About(cluster string, k compliance.SubjectKey, all []compliance.Subject, now time.Time) []compliance.DecisionRef {
	p := s.Policy(cluster)
	var out []compliance.DecisionRef
	for _, d := range s.Decisions(cluster) {
		if d.Spec.Covers(k, d.Spec.Target.Check) {
			st := State(d.Spec, p, now)
			out = append(out, compliance.DecisionRef{Check: d.Spec.Target.Check, Name: d.Name, State: st, Row: rowOf(d, st, all, cluster)})
		}
	}
	return out
}

// decidedBy reports whether email gave a verdict on the decision.
func decidedBy(s Spec, email string) bool {
	for _, a := range s.Approvals {
		if sameEmail(a.By.Email, email) {
			return true
		}
	}
	return false
}

// createRequest is the body of R9.
type createRequest struct {
	Decision     string     `json:"decision"`
	Organization string     `json:"organization"`
	Target       Target     `json:"target"`
	Reason       Reason     `json:"reason"`
	ExpiresAt    *time.Time `json:"expiresAt"`
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not the JSON this route takes: "+err.Error(), nil)
		return false
	}
	return true
}

func badParameter(w http.ResponseWriter, parameter, message string) {
	refuse(w, http.StatusBadRequest, "invalid-parameter", message, map[string]any{"parameter": parameter})
}

// R9 POST /decisions
func (rt *Routes) create(w http.ResponseWriter, r *http.Request) {
	c, ok := session(w, r)
	if !ok {
		return
	}
	var in createRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Decision != Waive {
		badParameter(w, "decision", "decision is waive")
		return
	}
	cluster, p, ok := rt.policy(w, r)
	if !ok {
		return
	}
	now := rt.now()
	t := in.Target
	org := "" // the label of the target's Namespace, never the text of the request
	if t.Namespace != "" && rt.OrgOf != nil {
		org = rt.OrgOf(cluster, t.Namespace)
	}
	rule, known := p.Checks[t.Check]
	switch {
	case !known:
		badParameter(w, "target.check", "no check of the model has the id "+t.Check)
		return
	case !rule.Waivable:
		refuse(w, http.StatusUnprocessableEntity, "check-not-waivable", "the check "+t.Check+" is not waivable", nil)
		return
	case t.Namespace == "" && in.Organization != "":
		badParameter(w, "target.namespace", "a decision of an Organization names a namespace")
		return
	case (t.Kind == "") != (t.Name == ""):
		badParameter(w, "target.name", "kind and name are given together or not at all")
		return
	case auth.ClaimsAreOrgScoped(c) && (in.Organization != c.Org || org != c.Org):
		refuse(w, http.StatusForbidden, "forbidden-scope", "an Organization user requests a waiver inside its own Organization only", nil)
		return
	case !slices.Contains(p.ReasonCodes, in.Reason.Code):
		refuse(w, http.StatusUnprocessableEntity, "reason-code-unknown", "the reason code is one of "+strings.Join(p.ReasonCodes, ", "), nil)
		return
	case utf8.RuneCountInString(in.Reason.Text) < 20 || utf8.RuneCountInString(in.Reason.Text) > 2000:
		badParameter(w, "reason.text", "the reason has 20 to 2000 characters")
		return
	case in.ExpiresAt == nil || !in.ExpiresAt.After(now):
		badParameter(w, "expiresAt", "expiresAt is later than now")
		return
	case in.ExpiresAt.Sub(now) > time.Duration(p.MaxDays)*24*time.Hour:
		refuse(w, http.StatusUnprocessableEntity, "expiry-too-far", "a waiver ends at most maxDays after its request", map[string]any{"maxDays": p.MaxDays})
		return
	}
	changeID := gitwrite.NewChangeID()
	expires := in.ExpiresAt.UTC().Truncate(time.Second)
	d := Decision{Name: NamePrefix + strings.ToLower(changeID), Spec: Spec{Decision: Waive, Organization: org, Target: t,
		Reason: in.Reason, RequestedBy: identityOf(c), RequestedAt: now, ExpiresAt: &expires, Approvals: []Approval{}}}
	for _, live := range rt.Source.Decisions(cluster) {
		if st := State(live.Spec, p, now); (st == StatePending || st == StateActive) && live.Spec.sameSubjects(d.Spec) {
			refuse(w, http.StatusConflict, "duplicate", "a "+st+" waiver holds the same subjects", map[string]any{"existing": live.Name})
			return
		}
	}
	if err := Admit(nil, d.Spec); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "invalid-decision", err.Error(), nil)
		return
	}
	rt.write(w, r, changeID, "Request waiver "+d.Name, identityOf(c), func(context.Context) (Decision, string, []policyFile, error) {
		return d, gitwrite.AbsentSHA, nil, nil
	})
}

// refusal is a 4xx answer that a change step decided.
type refusal struct {
	status int
	code   string
	extra  map[string]any
	msg    string
}

func (e *refusal) Error() string { return e.msg }

// verdictRequest is the body of R10.
type verdictRequest struct {
	Verdict string `json:"verdict"`
	Note    string `json:"note"`
}

// open reads the session and the body in of R10 or R11, refuses a note of
// more than 500 characters and reads the cluster of the request and its
// policy; false after it answered.
func (rt *Routes) open(w http.ResponseWriter, r *http.Request, in any, note *string) (*auth.Claims, string, Policy, bool) {
	c, ok := session(w, r)
	if !ok || !decode(w, r, in) {
		return nil, "", Policy{}, false
	}
	if utf8.RuneCountInString(*note) > 500 {
		badParameter(w, "note", "the note has at most 500 characters")
		return nil, "", Policy{}, false
	}
	cluster, p, ok := rt.policy(w, r)
	return c, cluster, p, ok
}

// R10 POST /decisions/{name}/approvals
func (rt *Routes) approve(w http.ResponseWriter, r *http.Request) {
	var in verdictRequest
	c, cluster, p, ok := rt.open(w, r, &in, &in.Note)
	switch {
	case !ok:
		return
	case in.Verdict != VerdictApprove && in.Verdict != VerdictReject:
		badParameter(w, "verdict", "verdict is approve or reject")
		return
	case !Approver(c):
		refuse(w, http.StatusForbidden, "not-approver", "a verdict is given by a sovereign-admin of tier admin or owner", nil)
		return
	}
	me := identityOf(c)
	summary := "Approve waiver "
	if in.Verdict == VerdictReject {
		summary = "Reject waiver "
	}
	name := chi.URLParam(r, "name")
	rt.change(w, r, name, summary+name, me, func(_ context.Context, cur Decision) (Decision, []policyFile, error) {
		now := rt.now()
		switch st := State(cur.Spec, p, now); {
		case sameEmail(cur.Spec.RequestedBy.Email, me.Email):
			return cur, nil, &refusal{status: http.StatusForbidden, code: "self-approval", msg: "the requester of a waiver never gives its verdict"}
		case st != StatePending:
			return cur, nil, &refusal{status: http.StatusConflict, code: "not-pending", msg: "the waiver is " + st, extra: map[string]any{"state": st}}
		case decidedBy(cur.Spec, me.Email):
			return cur, nil, &refusal{status: http.StatusConflict, code: "already-decided", msg: "this person gave a verdict on the waiver already"}
		}
		next := cur
		next.Spec.Approvals = append(append([]Approval{}, cur.Spec.Approvals...), Approval{By: me, At: now, Verdict: in.Verdict, Note: in.Note})
		files, err := rt.approvalException(cluster, next, p, now) // the waiver becomes active on an enforcing policy
		return next, files, err
	})
}

// revocationRequest is the body of R11.
type revocationRequest struct {
	Note string `json:"note"`
}

// R11 POST /decisions/{name}/revocation
func (rt *Routes) revoke(w http.ResponseWriter, r *http.Request) {
	var in revocationRequest
	c, _, p, ok := rt.open(w, r, &in, &in.Note)
	if !ok {
		return
	}
	me := identityOf(c)
	name := chi.URLParam(r, "name")
	rt.change(w, r, name, "Revoke waiver "+name, me, func(ctx context.Context, cur Decision) (Decision, []policyFile, error) {
		now := rt.now()
		st := State(cur.Spec, p, now)
		requester := sameEmail(cur.Spec.RequestedBy.Email, me.Email)
		switch {
		case Final(st):
			return cur, nil, &refusal{status: http.StatusConflict, code: "already-final", msg: "the waiver is " + st, extra: map[string]any{"state": st}}
		case !Approver(c) && (!requester || st != StatePending):
			return cur, nil, &refusal{status: http.StatusForbidden, code: "not-approver", msg: "the requester withdraws a pending waiver; an approver revokes one in any state"}
		}
		next := cur
		next.Spec.Revoked = &Revocation{By: me, At: now, Note: in.Note}
		files, err := rt.revocationException(ctx, name) // the same commit deletes the engine exception
		return next, files, err
	})
}

// change reads the decision file from the first region, applies step, checks
// the four admission rules and writes the result, and the files step adds,
// with compare-and-swap.
func (rt *Routes) change(w http.ResponseWriter, r *http.Request, name, summary string, author Identity, step func(context.Context, Decision) (Decision, []policyFile, error)) {
	if !nameRE.MatchString(name) {
		refuse(w, http.StatusNotFound, "decision-not-found", "no decision has the name "+name, nil)
		return
	}
	rt.write(w, r, gitwrite.NewChangeID(), summary, author, func(ctx context.Context) (Decision, string, []policyFile, error) {
		cur, sha, err := rt.read(ctx, name)
		if err != nil {
			return Decision{}, "", nil, err
		}
		next, files, err := step(ctx, cur)
		if err != nil {
			return Decision{}, "", nil, err
		}
		if err := Admit(&cur.Spec, next.Spec); err != nil {
			return Decision{}, "", nil, &refusal{status: http.StatusUnprocessableEntity, code: "invalid-decision", msg: err.Error()}
		}
		return next, sha, files, nil
	})
}

// path is the decision file in the policy folder of one region.
func (rt *Routes) path(region, name string) string {
	return rt.regionFile(region, Dir+name+".yaml")
}

// regionFile is the file rel of the policy folder of one region.
func (rt *Routes) regionFile(region, rel string) string {
	return "clusters/" + rt.FQDN + "/regions/" + region + "/" + policyDir + rel
}

// policyFile is one more file of a decision's commit: rel below the policy
// folder, the object it holds (nil: the file is deleted) and the
// compare-and-swap value of its copy in the first region ("" for none).
type policyFile struct {
	rel     string
	obj     *unstructured.Unstructured
	ifMatch string
}

// commit writes files, each a path below the policy folder, to every region
// of the Sovereign in one commit: compliance.WriteAll for several files. The
// compare-and-swap value of a file applies to the first region's copy.
func (rt *Routes) commit(ctx context.Context, files []gitwrite.FileChange, c gitwrite.Change) (gitwrite.Result, error) {
	regions, err := compliance.Regions(ctx, rt.Git, rt.FQDN)
	if err != nil {
		return gitwrite.Result{}, err
	}
	c.Scope, c.Repo, c.Files = compliance.PolicyScope(rt.FQDN, regions), compliance.FleetRepo, make([]gitwrite.FileChange, 0, len(files))
	for _, f := range files {
		f.Path = policyDir + f.Path
		c.Files = append(c.Files, f)
	}
	return gitwrite.WriteAllRegions(ctx, rt.Git, rt.FQDN, regions, c)
}

// read returns the decision file of the first region by name and its blob.
func (rt *Routes) read(ctx context.Context, name string) (Decision, string, error) {
	regions, err := compliance.Regions(ctx, rt.Git, rt.FQDN)
	if err != nil {
		return Decision{}, "", err
	}
	b, sha, err := rt.Git.Read(ctx, compliance.PolicyScope(rt.FQDN, regions), compliance.FleetRepo, rt.path(regions[0], name))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return Decision{}, "", &refusal{status: http.StatusNotFound, code: "decision-not-found", msg: "no decision has the name " + name}
	}
	if err != nil {
		return Decision{}, "", err
	}
	obj, err := parseFile(b)
	if err == nil {
		var d Decision
		if d, err = Parse(obj); err == nil {
			return d, sha, nil
		}
	}
	return Decision{}, "", errors.New("decisions: the file of " + name + " does not parse: " + err.Error())
}

// write aligns the regions, builds the decision and commits it, with the
// files the build adds, to every region; on a conflict it aligns again,
// builds again and commits once more. A commit that adds an engine
// exception moves the sweep's timer to the end of the waiver (expiry.go).
func (rt *Routes) write(w http.ResponseWriter, r *http.Request, changeID, summary string, author Identity, build func(context.Context) (Decision, string, []policyFile, error)) {
	if rt.Git == nil || rt.FQDN == "" {
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured", nil)
		return
	}
	ctx := r.Context()
	var res gitwrite.Result
	var d Decision
	var extra []policyFile
	err := errors.New("not tried")
	for try := 0; try < 2; try++ {
		if _, err = compliance.EnsurePolicyFiles(ctx, rt.Git, rt.FQDN); err != nil && !gitwrite.IsConflict(err) {
			break
		}
		var ifMatch string
		var files []gitwrite.FileChange
		if d, ifMatch, extra, err = build(ctx); err != nil {
			break
		}
		obj, oerr := d.Object()
		if oerr == nil {
			files, oerr = serializeAll(changeID, append([]policyFile{{rel: Dir + d.Name + ".yaml", obj: obj, ifMatch: ifMatch}}, extra...))
		}
		if err = oerr; err != nil {
			break
		}
		res, err = rt.commit(ctx, files, gitwrite.Change{
			Summary: summary, ChangeID: changeID, Via: gitwrite.ViaAPI,
			Author: gitwrite.Identity{Name: author.Name, Email: author.Email}, Trailers: map[string]string{"Decision": d.Name}})
		if !gitwrite.IsConflict(err) {
			break
		}
	}
	if err == nil && d.Spec.ExpiresAt != nil && slices.ContainsFunc(extra, func(f policyFile) bool { return f.obj != nil }) {
		rt.armSweep(*d.Spec.ExpiresAt)
	}
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		refuse(w, ref.status, ref.code, ref.msg, ref.extra)
		return
	case gitwrite.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", "the decision changed while it was written; read it again", nil)
		return
	case errors.Is(err, gitwrite.ErrUnavailable), errors.Is(err, compliance.ErrNoRegion):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error(), nil)
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	targets := make([]map[string]string, 0, len(res.Files))
	etag := ""
	for _, f := range res.Files {
		t := map[string]string{"apiVersion": APIVersion, "kind": Kind, "namespace": "", "name": d.Name, "path": f.Path, "op": string(gitwrite.OpUpsert)}
		switch {
		case strings.Contains(f.Path, "/"+policyDir+ExceptionDir):
			t["apiVersion"], t["kind"], t["namespace"] = ExceptionAPIVersion, ExceptionKind, ExceptionNamespace
		case etag == "":
			etag = f.BlobSHA // the decision file of the first region
		}
		if f.BlobSHA == "" {
			t["op"] = string(gitwrite.OpDelete)
		}
		targets = append(targets, t)
	}
	w.Header().Set("Catalyst-Change-Id", changeID)
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"changeId": changeID, "commit": res.Commit, "noop": !res.Committed, "state": "committed",
		"repo": compliance.FleetRepo.Owner + "/" + compliance.FleetRepo.Name, "targets": targets})
}

// serializeAll returns the file changes of files: a file with an object
// holds it as compliance.Serialize writes it with changeID, a file without
// one is deleted.
func serializeAll(changeID string, files []policyFile) ([]gitwrite.FileChange, error) {
	out := make([]gitwrite.FileChange, 0, len(files))
	for _, f := range files {
		c := gitwrite.FileChange{Path: f.rel, Op: gitwrite.OpDelete, IfMatch: f.ifMatch}
		if f.obj != nil {
			b, err := compliance.Serialize(f.obj, changeID)
			if err != nil {
				return nil, err
			}
			c.Op, c.Content = gitwrite.OpUpsert, b
		}
		out = append(out, c)
	}
	return out, nil
}

// parseFile reads the object of a policy file.
func parseFile(b []byte) (*unstructured.Unstructured, error) {
	m := map[string]interface{}{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}
