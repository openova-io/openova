package decisions

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// live is an adapter whose every event gives the findings the test holds
// now: the test changes them and applies an event, as a report would.
type live struct{ f *[]compliance.Finding }

func (live) Kinds() []string { return []string{"testreport"} }
func (l live) Apply(ev k8scache.Event, _ compliance.Resolver) []compliance.Finding {
	out := append([]compliance.Finding{}, (*l.f)...)
	for i := range out {
		out[i].Subject.Cluster = ev.Cluster
	}
	return out
}

// fixRig is the rig of the routes whose read model measures region c1: its
// model is loaded, so the findings of c1 are delivered, and the finding of
// the workload cmp-bad is what the test sets (report).
type fixRig struct {
	*rig
	findings *[]compliance.Finding
	model    *compliance.ReadModel
	posture  chi.Router
}

var bad = compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "cmp-bad"}

func newFixRig(t *testing.T) *fixRig {
	t.Helper()
	rg := newRig(t, nil)
	f := &[]compliance.Finding{
		{Check: "multi-replica-drainability", Source: compliance.SourceKyverno, Subject: bad, Result: compliance.Fail},
		{Check: "probes-present", Source: compliance.SourceKyverno, Subject: bad, Result: compliance.Fail},
	}
	ck := &clock{now: t0}
	rm := rg.route.Source.Into(compliance.NewReadModel(nil, ck, live{f}).ReadModelsFrom(rg.st)) // as the handler wires it
	rg.route.Target = func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm}, true
	}
	fr := &fixRig{rig: rg, findings: f, model: rm, posture: chi.NewRouter()}
	compliance.Register(fr.posture, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm, Stream: compliance.NewStream(1)}, true
	}})
	fr.report(compliance.Fail)
	return fr
}

// report sets the result of check multi-replica-drainability on cmp-bad
// ("" removes the workload's findings: the workload was deleted) and
// applies a report event, as the engine's next report would.
func (fr *fixRig) report(r compliance.Result) {
	fr.t.Helper()
	var out []compliance.Finding
	if r != "" {
		out = []compliance.Finding{{Check: "multi-replica-drainability", Source: compliance.SourceKyverno, Subject: bad, Result: r},
			{Check: "probes-present", Source: compliance.SourceKyverno, Subject: bad, Result: compliance.Fail}}
	}
	*fr.findings = out
	fr.model.Apply(k8scache.Event{Cluster: "c1", Kind: "testreport", Object: object(fr.t, "kind: TestReport\nmetadata: {name: r, namespace: acme}\n")})
}

func fix(check string, due time.Time) map[string]any {
	return map[string]any{"decision": "remediate", "organization": "acme",
		"target": map[string]any{"check": check, "namespace": "acme", "kind": "Deployment", "name": "cmp-bad"},
		"reason": map[string]any{"code": RemediationReason, "text": "Set spec.replicas to two or more before the release."},
		"dueAt":  due.Format(time.RFC3339)}
}

func fixWith(kv ...any) map[string]any {
	b := fix("multi-replica-drainability", t0.Add(2*time.Hour))
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == nil {
			delete(b, kv[i].(string))
			continue
		}
		b[kv[i].(string)] = kv[i+1]
	}
	return b
}

// request sends R9 as c and returns the name of the request.
func (fr *fixRig) request(c *auth.Claims, body map[string]any) string {
	fr.t.Helper()
	code, out := fr.call(c, http.MethodPost, "", body)
	targets, _ := out["targets"].([]any)
	if code != http.StatusAccepted || len(targets) != 2 {
		fr.t.Fatalf("R9 remediate = %d %v, want 202 with one file per region", code, out)
	}
	name := targets[0].(map[string]any)["name"].(string)
	fr.apply(name)
	return name
}

// stateOf is the state route R8 lists the decision name in.
func (fr *fixRig) stateOf(name string) string {
	fr.t.Helper()
	code, out := fr.call(userB, http.MethodGet, "", nil)
	if code != http.StatusOK {
		fr.t.Fatalf("R8 = %d %v", code, out)
	}
	for _, it := range out["items"].([]any) {
		if m := it.(map[string]any); m["name"] == name {
			return m["state"].(string)
		}
	}
	return ""
}

// subject reads route R5 of cmp-bad: the result of the finding of check
// multi-replica-drainability, the decision the finding names, and the state
// of the request among the subject's decisions.
func (fr *fixRig) subject(name string) (result, findingDecision, state string) {
	fr.t.Helper()
	rec := httptest.NewRecorder()
	fr.posture.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance/subjects/c1/acme/Deployment/cmp-bad", nil))
	var v struct{ Findings, Decisions []map[string]any }
	if err := json.Unmarshal(rec.Body.Bytes(), &v); rec.Code != http.StatusOK || err != nil {
		fr.t.Fatalf("R5 = %d %s", rec.Code, rec.Body)
	}
	for _, f := range v.Findings {
		if f["check"] == "multi-replica-drainability" {
			result, _ = f["result"].(string)
			findingDecision, _ = f["decision"].(string)
		}
	}
	for _, d := range v.Decisions {
		if d["name"] == name {
			state, _ = d["state"].(string)
		}
	}
	return result, findingDecision, state
}

// TestRemediationLifecycle walks the one table of a request on the routes:
// open, overdue at dueAt on the server's clock, resolved when the region
// measures the finding gone, open again (the same request) when it returns,
// and resolved for good by a person with a stated reason; then a new
// request is needed.
func TestRemediationLifecycle(t *testing.T) {
	fr := newFixRig(t)
	name := fr.request(userB, fix("multi-replica-drainability", t0.Add(2*time.Hour)))
	d1, b1 := fr.file("r1", name)
	_, b2 := fr.file("r2", name)
	if b1 != b2 || d1.Spec.Decision != Remediate || d1.Spec.DueAt == nil || !d1.Spec.DueAt.Equal(t0.Add(2*time.Hour)) || d1.Spec.ExpiresAt != nil ||
		len(d1.Spec.Approvals) != 0 || d1.Spec.Organization != "acme" || d1.Spec.RequestedBy.Email != userB.Email {
		t.Fatalf("the request files differ or are not B's request due at t0+2h:\n%s\n%s", b1, b2)
	}
	if last := fr.git.Commits()[len(fr.git.Commits())-1]; !strings.HasPrefix(last.Message, "Request remediation "+name) {
		t.Fatalf("the commit message = %q", last.Message)
	}
	if st := fr.stateOf(name); st != StateOpen {
		t.Fatalf("after the request: %q, want open", st)
	}
	if code, out := fr.call(userA, http.MethodGet, "?toDecide=true", nil); code != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("R8 toDecide = %v, want no item: a request takes no verdict", out)
	}
	if r, named, st := fr.subject(name); r != "fail" || named != "" || st != StateOpen {
		t.Fatalf("R5: result %q, the finding names %q, the request %q; want fail, no waiver named, open", r, named, st)
	}
	if code, out := fr.call(userA, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve"}); code != http.StatusConflict || out["error"] != "no-approval" {
		t.Fatalf("an approval of a request = %d %v, want 409 no-approval", code, out)
	}
	if code, out := fr.call(userA, http.MethodPost, "", fix("multi-replica-drainability", t0.Add(3*time.Hour))); code != http.StatusConflict || out["error"] != "duplicate" || out["existing"] != name {
		t.Fatalf("a second request of the same subjects = %d %v, want 409 duplicate", code, out)
	}
	if got := fr.route.Source.NextChange("c1", fr.now); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("NextChange = %v, want the dueAt: the one timer of Expiry sends its change frame", got)
	}

	fr.now = t0.Add(time.Hour)
	fr.report(compliance.Pass) // the workload is fixed: the engine reports pass
	if st := fr.stateOf(name); st != StateResolved {
		t.Fatalf("the finding measured gone: %q, want resolved", st)
	}
	if _, _, st := fr.subject(name); st != StateResolved {
		t.Fatalf("R5 after the fix: %q, want resolved", st)
	}
	fr.report(compliance.Fail) // the finding returns before the due date
	if st := fr.stateOf(name); st != StateOpen {
		t.Fatalf("the finding returned: %q, want the same request open again", st)
	}
	fr.now = t0.Add(2 * time.Hour)
	if st := fr.stateOf(name); st != StateOverdue {
		t.Fatalf("at dueAt: %q, want overdue", st)
	}
	if code, out := fr.call(userB, http.MethodGet, "?state=overdue", nil); code != 200 || len(out["items"].([]any)) != 1 || out["items"].([]any)[0].(map[string]any)["dueAt"] != t0.Add(2*time.Hour).Format(time.RFC3339) {
		t.Fatalf("R8 state=overdue = %d %v, want the request with its dueAt", code, out)
	}
	if code, out := fr.call(userA, http.MethodPost, "", fix("multi-replica-drainability", t0.Add(3*time.Hour))); code != http.StatusConflict || out["error"] != "duplicate" || out["existing"] != name ||
		!strings.Contains(out["message"].(string), "an overdue remediation request") {
		t.Fatalf("a new request beside an overdue one = %d %v, want 409 duplicate", code, out)
	}
	fr.report("") // the workload is deleted: no subject inside the target is left
	if st := fr.stateOf(name); st != StateResolved {
		t.Fatalf("the workload deleted: %q, want resolved", st)
	}
	fr.report(compliance.Fail)

	for _, c := range []struct {
		who    *auth.Claims
		note   string
		status int
		code   string
	}{
		{viewer, "The workload is retired this week.", 403, "not-resolver"},
		{&auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "acme"}, "The workload is retired this week.", 403, "not-resolver"},
		{userA, "", 400, "invalid-parameter"},
		{userA, "too short", 400, "invalid-parameter"},
		{userA, strings.Repeat("n", 501), 400, "invalid-parameter"},
	} {
		if code, out := fr.call(c.who, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": c.note}); code != c.status || out["error"] != c.code {
			t.Errorf("resolve by %s with note %q = %d %v, want %d %s", c.who.Email, c.note, code, out, c.status, c.code)
		}
	}
	commits := len(fr.git.Commits())
	if code, out := fr.call(userA, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "The workload is retired this week."}); code != http.StatusAccepted {
		t.Fatalf("A resolves by hand = %d %v, want 202", code, out)
	}
	d, b1 := fr.file("r1", name)
	if _, b2 := fr.file("r2", name); b1 != b2 || d.Spec.Revoked == nil || d.Spec.Revoked.By.Email != userA.Email || d.Spec.Revoked.Note != "The workload is retired this week." {
		t.Fatalf("the resolution is not recorded in both regions:\n%s\n%s", b1, b2)
	}
	if c := fr.git.Commits(); len(c) != commits+1 || !strings.HasPrefix(c[len(c)-1].Message, "Resolve remediation request "+name) || len(c[len(c)-1].Paths) != 2 {
		t.Fatalf("the resolution commit: %+v, want one commit of the two request files", c[len(c)-1])
	}
	fr.apply(name)
	if st := fr.stateOf(name); st != StateResolved {
		t.Fatalf("resolved by hand with the finding still failing: %q, want resolved", st)
	}
	if code, out := fr.call(userB, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "The workload is retired this week."}); code != 409 || out["error"] != "already-final" || out["state"] != StateResolved {
		t.Fatalf("a second resolution = %d %v, want 409 already-final", code, out)
	}
	again := fr.request(userA, fix("multi-replica-drainability", t0.Add(5*time.Hour)))
	if again == name || fr.stateOf(again) != StateOpen {
		t.Fatalf("the finding returned after a resolution by hand: a new request %q, want open", again)
	}
	requester := fr.request(&auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "acme"}, fix("probes-present", t0.Add(5*time.Hour)))
	if code, out := fr.call(&auth.Claims{Email: "O@example.org", Tier: auth.OrgScopedTier, Org: "acme"}, http.MethodPost, "/"+requester+"/revocation",
		map[string]any{"note": "The probe ships in the chart we just merged."}); code != http.StatusAccepted {
		t.Fatalf("the requester resolves its own request = %d %v, want 202", code, out)
	}
}

// TestRemediationRefused: one case per refusal of a remediation request,
// each with its sentence, and no commit for any of them.
func TestRemediationRefused(t *testing.T) {
	fr := newFixRig(t)
	beta := &auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "beta"}
	agent := &auth.Claims{Email: "agent@example.org", Tier: "admin", Typ: "agent", Org: "acme"}
	developer := &auth.Claims{Email: "d@example.org", Tier: "developer"}
	commits := len(fr.git.Commits())
	for label, c := range map[string]struct {
		claims *auth.Claims
		body   map[string]any
		status int
		code   string
		param  string
		says   string
	}{
		"no dueAt":                       {userA, fixWith("dueAt", nil), 400, "invalid-parameter", "dueAt", "needs dueAt"},
		"dueAt in the past":              {userA, fix("multi-replica-drainability", t0.Add(-time.Hour)), 400, "invalid-parameter", "dueAt", "server's clock, UTC"},
		"dueAt now":                      {userA, fix("multi-replica-drainability", t0), 400, "invalid-parameter", "dueAt", "later than now"},
		"dueAt within the second of now": {userA, fixWith("dueAt", t0.Add(500*time.Millisecond).Format(time.RFC3339Nano)), 400, "invalid-parameter", "dueAt", "later than now"},
		"expiresAt on a request":         {userA, fixWith("expiresAt", t0.Add(time.Hour).Format(time.RFC3339)), 400, "invalid-parameter", "expiresAt", "never expiresAt"},
		"dueAt on a waiver":              {userA, with("dueAt", t0.Add(time.Hour).Format(time.RFC3339)), 400, "invalid-parameter", "dueAt", "only a remediation request"},
		"a viewer":                       {viewer, fix("multi-replica-drainability", t0.Add(time.Hour)), 403, "not-requester", "", "Organization admin"},
		"a developer":                    {developer, fix("multi-replica-drainability", t0.Add(time.Hour)), 403, "not-requester", "", "sovereign-admin"},
		"an agent token of tier admin":   {agent, fix("multi-replica-drainability", t0.Add(time.Hour)), 403, "not-requester", "", "sovereign-admin"},
		"org admin of no Organization":   {&auth.Claims{Email: "n@example.org", Tier: auth.OrgScopedTier}, fix("multi-replica-drainability", t0.Add(time.Hour)), 403, "not-requester", "", "inside its own Organization"},
		"org admin, another org":         {beta, fixWith("organization", "beta"), 403, "forbidden-scope", "", "inside its own Organization"},
		"org admin, a subject of acme":   {beta, fixWith("organization", "acme"), 403, "forbidden-scope", "", "inside its own Organization"},
		"a reason code of a waiver":      {userA, fixWith("reason", map[string]any{"code": "fix-scheduled", "text": "Set spec.replicas to two or more."}), 422, "reason-code-unknown", "", "remediation"},
		"reason too short":               {userA, fixWith("reason", map[string]any{"code": RemediationReason, "text": "Nineteen characters"}), 400, "invalid-parameter", "reason.text", "20 to 2000"},
		"unknown check":                  {userA, fix("no-such-check", t0.Add(time.Hour)), 400, "invalid-parameter", "target.check", "no check"},
		"nothing failing there":          {userA, fixWith("target", map[string]any{"check": "multi-replica-drainability", "namespace": "acme", "kind": "Deployment", "name": "cmp-good"}), 422, "nothing-to-remediate", "", "fails or warns"},
		"decision of another kind":       {userA, fixWith("decision", "accept"), 400, "invalid-parameter", "decision", "waive or remediate"},
	} {
		code, out := fr.call(c.claims, http.MethodPost, "", c.body)
		if code != c.status || out["error"] != c.code || (c.param != "" && out["parameter"] != c.param) || !strings.Contains(out["message"].(string), c.says) {
			t.Errorf("%s: %d %v, want %d %s %s saying %q", label, code, out, c.status, c.code, c.param, c.says)
		}
	}
	if n := len(fr.git.Commits()); n != commits {
		t.Errorf("the refusals committed %d times, want none", n-commits)
	}
	// A check that is not waivable may still be asked to be fixed.
	fr.request(userA, fix("probes-present", t0.Add(time.Hour)))

	// The findings of the region are not known (its model is not loaded in
	// the read model): no request is made of a finding nobody measured.
	none := newRig(t, nil)
	if code, out := none.call(userA, http.MethodPost, "", fix("multi-replica-drainability", t0.Add(time.Hour))); code != 503 || out["error"] != "region-not-known" || !strings.Contains(out["message"].(string), compliance.ReasonModelNotLoaded) {
		t.Errorf("a region not known: %d %v, want 503 region-not-known with its reason", code, out)
	}
	none.st.put("c1", k8scache.KindComplianceModel)
	if code, out := none.call(userA, http.MethodPost, "", fix("multi-replica-drainability", t0.Add(time.Hour))); code != 503 || out["error"] != "model-not-loaded" {
		t.Errorf("no model: %d %v, want 503 model-not-loaded", code, out)
	}
	// A model with no waivers block takes requests: they need none.
	bare := newFixRig(t)
	bare.st.put("c1", k8scache.KindComplianceModel, object(t, strings.Replace(modelYAML, "  waivers: {requiredApprovals: 1, maxDays: 90, reasonCodes: [fix-scheduled, accepted-risk]}\n", "", 1)))
	name := bare.request(userA, fix("multi-replica-drainability", t0.Add(time.Hour)))
	if st := bare.stateOf(name); st != StateOpen {
		t.Errorf("a model with no waivers block: %q, want open", st)
	}
	if code, out := bare.call(userA, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "The workload is retired this week."}); code != http.StatusAccepted {
		t.Errorf("resolve with no waivers block: %d %v, want 202", code, out)
	}
}

// TestRemediationReadInTheRegionOfTheRequest: on a Sovereign of several
// regions R8 measures a request in the cluster of the request, the one R9
// measured its finding failing in and R5 reads, and names it on the row;
// never a secondary, whose name (<deployment id>-<region>) sorts before
// sovereign-<fqdn>. A secondary that is delivered and holds no subject of
// the target does not resolve the request, and one not delivered does not
// keep it open once the region of the request measures the finding gone.
func TestRemediationReadInTheRegionOfTheRequest(t *testing.T) {
	const secondary = "0a1b2c3d4e5f6a7b-r2" // sorts before c1, as a secondary before sovereign-<fqdn>
	for _, delivered := range []bool{true, false} {
		fr := newFixRig(t)
		fr.route.Clusters = func() []string { return []string{"c1", secondary} }
		if delivered {
			fr.st.put(secondary, k8scache.KindComplianceModel, object(t, modelYAML))
		} else {
			fr.st.put(secondary, k8scache.KindComplianceModel)
		}
		name := fr.request(userB, fix("multi-replica-drainability", t0.Add(2*time.Hour)))
		d, _ := fr.file("r2", name)
		fr.st.put(secondary, k8scache.KindComplianceDecision, decisionObject(t, d.Name, d.Spec))
		listed := func() (state, cluster string) {
			code, out := fr.call(userB, http.MethodGet, "", nil)
			if code != http.StatusOK {
				t.Fatalf("R8 = %d %v", code, out)
			}
			for _, it := range out["items"].([]any) {
				if m := it.(map[string]any); m["name"] == name {
					state, _ = m["state"].(string)
					cluster, _ = m["cluster"].(string)
				}
			}
			return state, cluster
		}
		for _, step := range []struct {
			result compliance.Result
			want   string
		}{{compliance.Fail, StateOpen}, {compliance.Pass, StateResolved}, {compliance.Fail, StateOpen}} {
			fr.report(step.result)
			st, cl := listed()
			if _, _, about := fr.subject(name); st != step.want || cl != "c1" || about != step.want {
				t.Errorf("secondary delivered %v, the finding %s in c1: R8 lists %q read from %q and R5 %q, want %q from c1 on both", delivered, step.result, st, cl, about, step.want)
			}
		}
		// The region of the request applied the resolution by hand and the
		// secondary not yet: R8 reads the file of the region of the request.
		if code, out := fr.call(userA, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "The workload is retired this week."}); code != http.StatusAccepted {
			t.Fatalf("A resolves by hand = %d %v, want 202", code, out)
		}
		fr.apply(name)
		if st, cl := listed(); st != StateResolved || cl != "c1" {
			t.Errorf("secondary delivered %v, resolved by hand in c1 only: R8 lists %q read from %q, want resolved from c1", delivered, st, cl)
		}
	}
}
