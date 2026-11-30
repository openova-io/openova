package decisions

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const rtFQDN = "t2.example.org"

var (
	userA  = &auth.Claims{Email: "a@example.org", PreferredName: "User A", Tier: "owner"}
	userB  = &auth.Claims{Email: "b@example.org", PreferredName: "User B", Tier: "admin"}
	viewer = &auth.Claims{Email: "v@example.org", PreferredName: "Viewer", Tier: "viewer"}
)

// rig is a Sovereign of two regions, r1 and r2, whose API reads cluster c1.
type rig struct {
	t     *testing.T
	git   *fake.Writer
	st    store
	now   time.Time
	route *Routes
	mux   chi.Router
}

func newRig(t *testing.T, w gitwrite.Writer) *rig {
	t.Helper()
	g := fake.New()
	t.Cleanup(g.Close)
	for _, r := range []string{"r1", "r2"} {
		g.Put(compliance.FleetRepo, "clusters/"+rtFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Kustomization\n"))
	}
	if w == nil {
		w = g
	}
	rg := &rig{t: t, git: g, st: store{}, now: t0}
	rg.st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	rg.st.put("c1", k8scache.KindComplianceDecision)
	rg.st.put("c1", "namespace", object(t, "kind: Namespace\nmetadata: {name: acme, labels: {catalyst.openova.io/organization: acme}}\n"))
	bad := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "cmp-bad"}
	rm := compliance.NewReadModel(nil, &clock{now: t0}, report{{Check: "multi-replica-drainability", Source: compliance.SourceKyverno, Subject: bad, Result: compliance.Fail}})
	rm.Apply(k8scache.Event{Cluster: "c1", Kind: "testreport", Object: object(t, "kind: TestReport\nmetadata: {name: r, namespace: acme}\n")})
	src := NewSource(rg.st)
	rg.route = &Routes{Git: w, FQDN: rtFQDN, Source: src, Clusters: func() []string { return []string{"c1"} }, OrgOf: src.OrgOf,
		Target: func(*http.Request) (compliance.Target, bool) {
			return compliance.Target{Cluster: "c1", Model: rm}, true
		},
		Now: func() time.Time { return rg.now }}
	rg.mux = chi.NewRouter()
	rg.route.Register(rg.mux)
	return rg
}

// call sends one request as the session c (nil: none) and decodes the answer.
func (rg *rig) call(c *auth.Claims, method, path string, body any) (int, map[string]any) {
	rg.t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/api/v1/sovereigns/s1/compliance/decisions"+path, bytes.NewReader(b))
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c))
	}
	rec := httptest.NewRecorder()
	rg.mux.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (rg *rig) file(region, name string) (Decision, string) {
	rg.t.Helper()
	b, _, err := rg.git.Read(context.Background(), compliance.PolicyScope(rtFQDN, nil), compliance.FleetRepo, rg.route.path(region, name))
	if err != nil {
		rg.t.Fatalf("read %s of %s: %v", name, region, err)
	}
	obj, err := parseFile(b)
	if err != nil {
		rg.t.Fatal(err)
	}
	d, err := Parse(obj)
	if err != nil {
		rg.t.Fatal(err)
	}
	return d, string(b)
}

// apply puts the file of the first region into the cache, as Flux would.
func (rg *rig) apply(name string) {
	rg.t.Helper()
	d, _ := rg.file("r1", name)
	rg.st.put("c1", k8scache.KindComplianceDecision, decisionObject(rg.t, d.Name, d.Spec))
}

func request(check string, expires time.Time) map[string]any {
	return map[string]any{"decision": "waive", "organization": "",
		"target":    map[string]any{"check": check, "namespace": "acme", "kind": "Deployment", "name": "cmp-bad"},
		"reason":    map[string]any{"code": "fix-scheduled", "text": "The second replica ships with the next release."},
		"expiresAt": expires.Format(time.RFC3339)}
}

func (rg *rig) create(c *auth.Claims) string {
	rg.t.Helper()
	code, out := rg.call(c, http.MethodPost, "", request("multi-replica-drainability", t0.Add(4*time.Minute)))
	targets, _ := out["targets"].([]any)
	if code != http.StatusAccepted || len(targets) != 2 {
		rg.t.Fatalf("R9 = %d %v, want 202 with one file per region", code, out)
	}
	return targets[0].(map[string]any)["name"].(string)
}

// TestRequestThenSecondPerson is the flow of check CMP-G09 on the routes: A
// requests, A's own approval is refused, a viewer's too, B approves, and the
// waiver is active; the same file is in both regions in every commit.
func TestRequestThenSecondPerson(t *testing.T) {
	rg := newRig(t, nil)
	name := rg.create(userA)
	d1, b1 := rg.file("r1", name)
	_, b2 := rg.file("r2", name)
	if b1 != b2 || !strings.HasPrefix(name, NamePrefix) || d1.Spec.RequestedBy.Email != userA.Email || !d1.Spec.RequestedAt.Equal(t0) || d1.Spec.Organization != "acme" {
		t.Fatalf("the files differ or are not A's request, of the Organization the Namespace's label names:\n%s\n%s", b1, b2)
	}
	if !strings.Contains(b1, "kustomize.toolkit.fluxcd.io/substitute: disabled") || !strings.Contains(b1, "app.kubernetes.io/managed-by: flux") {
		t.Fatalf("the file lacks the annotation or the label of a policy file:\n%s", b1)
	}
	commits := rg.git.Commits()
	if last := commits[len(commits)-1]; last.Author.Email != userA.Email || len(last.Paths) != 2 {
		t.Fatalf("the request commit: %+v, want A as author and one file per region", last)
	}
	rg.apply(name)
	if code, out := rg.call(userA, http.MethodGet, "?toDecide=true", nil); code != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("R8 toDecide for the requester = %d %v, want no item", code, out)
	}
	for who, c := range map[string]struct {
		claims *auth.Claims
		want   string
	}{"the requester": {userA, "self-approval"}, "a viewer": {viewer, "not-approver"}} {
		if code, out := rg.call(c.claims, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve"}); code != http.StatusForbidden || out["error"] != c.want {
			t.Fatalf("approval by %s = %d %v, want 403 %s", who, code, out, c.want)
		}
	}
	code, out := rg.call(userB, http.MethodGet, "?toDecide=true", nil)
	if items := out["items"].([]any); code != 200 || len(items) != 1 || items[0].(map[string]any)["state"] != StatePending || items[0].(map[string]any)["subjectsCovered"] != float64(1) {
		t.Fatalf("R8 toDecide for B = %d %v, want the pending waiver covering one subject", code, out)
	}
	rg.now = t0.Add(time.Minute)
	if code, out := rg.call(userB, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve", "note": "ok"}); code != http.StatusAccepted {
		t.Fatalf("approval by B = %d %v, want 202", code, out)
	}
	d, b1 := rg.file("r1", name)
	if _, b2 := rg.file("r2", name); b1 != b2 || len(d.Spec.Approvals) != 1 || d.Spec.Approvals[0].By.Email != userB.Email {
		t.Fatalf("after B's approval:\n%s\n%s", b1, b2)
	}
	rg.apply(name)
	if code, out := rg.call(userB, http.MethodGet, "?state=active", nil); code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("R8 state=active = %d %v, want the waiver", code, out)
	}
	if code, out := rg.call(userB, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve"}); code != http.StatusConflict || out["error"] != "not-pending" || out["state"] != StateActive {
		t.Fatalf("a second approval = %d %v, want 409 not-pending, state active", code, out)
	}
	rg.now = t0.Add(4 * time.Minute)
	if code, out := rg.call(userB, http.MethodGet, "?state=expired", nil); code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("R8 state=expired at expiresAt = %d %v, want the waiver", code, out)
	}
}

// with is the request of check multi-replica-drainability with each field kv[i]
// set to kv[i+1].
func with(kv ...any) map[string]any {
	b := request("multi-replica-drainability", t0.Add(time.Hour))
	for i := 0; i+1 < len(kv); i += 2 {
		b[kv[i].(string)] = kv[i+1]
	}
	return b
}

// TestRequestRefused: each refusal of R9, and the 503 of R8 to R11 without
// the aggregator, a model or its waivers block (State would then read an
// approved waiver as pending).
func TestRequestRefused(t *testing.T) {
	rg := newRig(t, nil)
	name := rg.create(userA)
	rg.apply(name)
	beta := &auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "beta"}
	for label, c := range map[string]struct {
		claims *auth.Claims
		body   map[string]any
		status int
		code   string
		param  string
	}{
		"no session":                      {nil, request("multi-replica-drainability", t0.Add(time.Hour)), 401, "unauthorized", ""},
		"not waive":                       {userA, with("decision", "accept"), 400, "invalid-parameter", "decision"},
		"not waivable":                    {userA, request("probes-present", t0.Add(time.Hour)), 422, "check-not-waivable", ""},
		"unknown check":                   {userA, request("no-such-check", t0.Add(time.Hour)), 400, "invalid-parameter", "target.check"},
		"organization without namespace":  {userA, with("organization", "acme", "target", map[string]any{"check": "multi-replica-drainability"}), 400, "invalid-parameter", "target.namespace"},
		"kind without name":               {userA, with("target", map[string]any{"check": "multi-replica-drainability", "namespace": "acme", "kind": "Deployment"}), 400, "invalid-parameter", "target.name"},
		"too far":                         {userA, request("multi-replica-drainability", t0.Add(91*24*time.Hour)), 422, "expiry-too-far", ""},
		"in the past":                     {userA, request("multi-replica-drainability", t0.Add(-time.Hour)), 400, "invalid-parameter", "expiresAt"},
		"same target, its organization":   {userB, with("organization", "acme"), 409, "duplicate", ""},
		"same target, no organization":    {userB, request("multi-replica-drainability", t0.Add(time.Hour)), 409, "duplicate", ""},
		"same target, other organization": {userB, with("organization", "beta"), 409, "duplicate", ""},
		"same target, kind in lower case": {userB, with("target", map[string]any{"check": "multi-replica-drainability", "namespace": "acme", "kind": "deployment", "name": "cmp-bad"}), 409, "duplicate", ""},
		"unknown reason":                  {userA, with("reason", map[string]any{"code": "because", "text": "A reason code the model does not list."}), 422, "reason-code-unknown", ""},
		"reason too short":                {userA, with("reason", map[string]any{"code": "fix-scheduled", "text": "Nineteen characters"}), 400, "invalid-parameter", "reason.text"},
		"reason too long":                 {userA, with("reason", map[string]any{"code": "fix-scheduled", "text": strings.Repeat("r", 2001)}), 400, "invalid-parameter", "reason.text"},
		"org user, other org":             {beta, with("organization", "acme"), 403, "forbidden-scope", ""},
		"org user, namespace of another":  {beta, with("organization", "beta", "target", map[string]any{"check": "multi-replica-drainability", "namespace": "acme"}), 403, "forbidden-scope", ""}, // its own, on a Namespace labelled acme
	} {
		code, out := rg.call(c.claims, http.MethodPost, "", c.body)
		if code != c.status || out["error"] != c.code || (c.param != "" && out["parameter"] != c.param) {
			t.Errorf("%s: %d %v, want %d %s %s", label, code, out, c.status, c.code, c.param)
		}
	}
	unwired := func(*http.Request) (compliance.Target, bool) { return compliance.Target{}, false }
	bare := object(t, strings.Replace(modelYAML, "  waivers: {requiredApprovals: 1, maxDays: 90, reasonCodes: [fix-scheduled, accepted-risk]}\n", "", 1))
	for code, unset := range map[string]func(*rig){
		"not-wired":              func(u *rig) { u.route.Target = unwired },
		"model-not-loaded":       func(u *rig) { u.st.put("c1", k8scache.KindComplianceModel) },
		"waivers-not-configured": func(u *rig) { u.st.put("c1", k8scache.KindComplianceModel, bare) },
	} {
		u := newRig(t, nil)
		active := u.create(viewer) // approved by B: without the model State reads it as pending
		if status, out := u.call(userB, http.MethodPost, "/"+active+"/approvals", map[string]any{"verdict": "approve"}); status != http.StatusAccepted {
			t.Fatalf("B's approval = %d %v, want 202", status, out)
		}
		u.apply(active)
		commits := len(u.git.Commits())
		unset(u)
		for _, call := range []struct {
			claims       *auth.Claims
			method, path string
			body         any
		}{
			{userB, http.MethodGet, "?state=pending", nil},
			{userB, http.MethodPost, "", with("target", map[string]any{"check": "multi-replica-drainability", "namespace": "acme"})},
			{userA, http.MethodPost, "/" + active + "/approvals", map[string]any{"verdict": "approve"}},
			{viewer, http.MethodPost, "/" + active + "/revocation", map[string]any{}},
		} {
			if status, out := u.call(call.claims, call.method, call.path, call.body); status != http.StatusServiceUnavailable || out["error"] != code {
				t.Errorf("%s %s with %s: %d %v, want 503 %s", call.method, call.path, code, status, out, code)
			}
		}
		if n := len(u.git.Commits()); n != commits {
			t.Errorf("with %s the routes committed %d times, want none", code, n-commits)
		}
	}
	if _, out := rg.call(userA, http.MethodPost, "", request("multi-replica-drainability", t0.Add(91*24*time.Hour))); out["maxDays"] != float64(90) {
		t.Errorf("expiry-too-far names maxDays: %v", out)
	}
	rg.now = t0.Add(4 * time.Minute) // the pending waiver is expired now, so its target may be asked for again
	if code, out := rg.call(userB, http.MethodPost, "", request("multi-replica-drainability", t0.Add(time.Hour))); code != http.StatusAccepted {
		t.Errorf("a request once the pending waiver expired: %d %v, want 202", code, out)
	}
	acme := &auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "acme"}
	if code, out := rg.call(acme, http.MethodPost, "", with("organization", "acme")); code != http.StatusAccepted {
		t.Errorf("an Organization user inside its own Organization (the label of the Namespace): %d %v, want 202", code, out)
	}
	none := newRig(t, nil)
	none.route.Git = nil
	if code, out := none.call(userA, http.MethodPost, "", request("multi-replica-drainability", t0.Add(time.Hour))); code != 503 || out["error"] != "git-unavailable" {
		t.Errorf("no commit library: %d %v, want 503 git-unavailable", code, out)
	}
}

// racer is a writer on which another approver wins the first commit.
type racer struct {
	*fake.Writer
	path  string
	won   []byte
	raced bool
}

func (r *racer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if !r.raced && len(c.Files) > 0 && c.Files[0].Path == r.path {
		r.raced = true
		r.Put(compliance.FleetRepo, r.path, r.won)
	}
	return r.Writer.Commit(ctx, c)
}

// TestTwoApproversNeverOverwrite: another approver's commit lands between
// B's read and B's commit; the compare-and-swap on the first region's blob
// refuses B's commit, the regions are aligned, and B is told the waiver is no
// longer pending. No approval is lost.
func TestTwoApproversNeverOverwrite(t *testing.T) {
	rg := newRig(t, nil)
	name := rg.create(userA)
	cur, _ := rg.file("r1", name)
	won := cur
	won.Spec.Approvals = []Approval{{By: lina, At: t0.Add(30 * time.Second), Verdict: VerdictApprove}}
	obj, _ := won.Object()
	content, err := compliance.Serialize(obj, "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A")
	if err != nil {
		t.Fatal(err)
	}
	race := &racer{Writer: rg.git, path: rg.route.path("r1", name), won: content}
	rg.route.Git = race
	code, out := rg.call(userB, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve"})
	if !race.raced || code != http.StatusConflict || out["error"] != "not-pending" {
		t.Fatalf("B's approval after a lost race = %d %v (raced %v), want 409 not-pending", code, out, race.raced)
	}
	d1, b1 := rg.file("r1", name)
	_, b2 := rg.file("r2", name)
	if len(d1.Spec.Approvals) != 1 || d1.Spec.Approvals[0].By.Email != lina.Email || b1 != b2 {
		t.Fatalf("the winner's approval is not in both regions:\n%s\n%s", b1, b2)
	}
}

// TestRevocation: the requester withdraws a pending waiver; then it is final.
// A viewer cannot revoke; an approver revokes an active one.
func TestRevocation(t *testing.T) {
	rg := newRig(t, nil)
	name := rg.create(userA)
	if code, out := rg.call(viewer, http.MethodPost, "/"+name+"/revocation", map[string]any{}); code != 403 || out["error"] != "not-approver" {
		t.Fatalf("a viewer's revocation = %d %v, want 403 not-approver", code, out)
	}
	if code, out := rg.call(userA, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "not needed"}); code != 202 {
		t.Fatalf("the requester's withdrawal = %d %v, want 202", code, out)
	}
	if d, _ := rg.file("r2", name); d.Spec.Revoked == nil || d.Spec.Revoked.By.Email != userA.Email {
		t.Fatalf("revoked: %+v", d.Spec.Revoked)
	}
	if code, out := rg.call(userB, http.MethodPost, "/"+name+"/revocation", map[string]any{}); code != 409 || out["error"] != "already-final" || out["state"] != StateRevoked {
		t.Fatalf("a second revocation = %d %v, want 409 already-final, state revoked", code, out)
	}
	if code, out := rg.call(userB, http.MethodPost, "/cd-01jcdz7k9m3q4t5v6w7x8y9z0a/revocation", map[string]any{}); code != 404 || out["error"] != "decision-not-found" {
		t.Fatalf("an unknown decision = %d %v, want 404", code, out)
	}
}

// TestListOncePerDecision: a decision cached in two clusters is listed once,
// from the first cluster in name order; mine keeps the caller's requests.
func TestListOncePerDecision(t *testing.T) {
	rg := newRig(t, nil)
	rg.route.Clusters = func() []string { return []string{"c2", "c1"} }
	mine := waiver()
	mine.RequestedBy = Identity{Email: userA.Email}
	rg.st.put("c2", k8scache.KindComplianceModel, object(t, modelYAML))
	rg.st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-both", mine), decisionObject(t, "cd-c1", waiver()))
	rg.st.put("c2", k8scache.KindComplianceDecision, decisionObject(t, "cd-both", mine))
	_, out := rg.call(userB, http.MethodGet, "", nil)
	items := out["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "cd-both" || items[0].(map[string]any)["cluster"] != "c1" {
		t.Fatalf("R8 = %v, want cd-both once from c1, and cd-c1", items)
	}
	if _, out := rg.call(userA, http.MethodGet, "?mine=true", nil); len(out["items"].([]any)) != 1 {
		t.Fatalf("R8 mine=true for A = %v, want A's request only", out["items"])
	}
	if code, out := rg.call(userA, http.MethodGet, "?state=done", nil); code != 400 || out["parameter"] != "state" {
		t.Fatalf("R8 state=done = %d %v, want 400 on state", code, out)
	}
}

// TestPostureRoutesWaived: through routes R1, R2 and R5 of package compliance,
// an active waiver gives the check its waived count and no fail, the axis
// its value without the waived check (num 4 of den 4, was 4 of 6), and the
// subject its decision rows and, on the waived finding, the decision and its state.
func TestPostureRoutesWaived(t *testing.T) {
	web := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "web"}
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	st.put("c1", k8scache.KindComplianceDecision)
	rm := compliance.NewReadModel(nil, &clock{now: t0.Add(time.Minute)}, report{
		{Check: "multi-replica-drainability", Source: compliance.SourceKyverno, Subject: web, Result: compliance.Fail},
		{Check: "probes-present", Source: compliance.SourceKyverno, Subject: web, Result: compliance.Pass},
	}).ReadModelsFrom(st).WaiversFrom(NewSource(st))
	rm.Apply(k8scache.Event{Cluster: "c1", Kind: "testreport", Object: object(t, "kind: TestReport\nmetadata: {name: r, namespace: acme}\n")})
	mux := chi.NewRouter()
	compliance.Register(mux, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm, Stream: compliance.NewStream(1)}, true
	}})
	read := func(want string) (waived, fail, num, den int, decision string, rows int) {
		var checks struct {
			Items []struct {
				ID     string
				Counts map[string]int
			}
		} // the field names match the keys without regard to case
		var posture struct{ Axes []struct{ Num, Den int } }
		var subject struct{ Findings, Decisions []map[string]any }
		for path, v := range map[string]any{"/checks": &checks, "/posture": &posture, "/subjects/c1/acme/Deployment/web": &subject} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance"+path, nil))
			if err := json.Unmarshal(rec.Body.Bytes(), v); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("%s: GET %s = %d %s", want, path, rec.Code, rec.Body)
			}
		}
		for _, c := range checks.Items {
			if c.ID == "multi-replica-drainability" {
				waived, fail = c.Counts["waived"], c.Counts["fail"]
			}
		}
		for _, f := range subject.Findings {
			if f["check"] == "multi-replica-drainability" && f["result"] == want {
				name, _ := f["decision"].(string)
				state, _ := f["decisionState"].(string)
				decision = name + "/" + state
			}
		}
		return waived, fail, posture.Axes[0].Num, posture.Axes[0].Den, decision, len(subject.Decisions)
	}
	if waived, fail, num, den, decision, rows := read("fail"); waived != 0 || fail != 1 || num != 4 || den != 6 || decision != "/" || rows != 0 {
		t.Fatalf("with no decision: waived %d fail %d axis %d/%d decision %q decisions %d; want 0, 1, 4/6, none, 0", waived, fail, num, den, decision, rows)
	}
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-test", waiver(approve(omar))))
	if waived, fail, num, den, decision, rows := read("waived"); waived != 1 || fail != 0 || num != 4 || den != 4 || decision != "cd-test/active" || rows != 1 {
		t.Fatalf("with an active waiver: waived %d fail %d axis %d/%d decision %q decisions %d; want 1, 0, 4/4, cd-test/active, 1", waived, fail, num, den, decision, rows)
	}
}
