package compliance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Route R7 and the mode view of R6 (CMP-072) through the real handler, the
// real commit library on an in-memory Gitea, and the region rig of CMP-150:
// regions c1 and c2 of the cache, r1 and r2 of the fleet repository.

const modeFQDN = "s.example"

var (
	owner  = &auth.Claims{Email: "a@example.org", Tier: "owner"}
	second = &auth.Claims{Email: "b@example.org", Tier: "admin"}
)

// flaky is a writer whose reads or commits fail while set.
type flaky struct {
	*fake.Writer
	read, commit error
	race         func() // runs once before the next commit: another writer's change
}

func (f *flaky) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, p string) ([]byte, string, error) {
	if f.read != nil {
		return nil, "", f.read
	}
	return f.Writer.Read(ctx, s, r, p)
}

func (f *flaky) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if race := f.race; race != nil {
		f.race = nil
		race()
	}
	if f.commit != nil {
		return gitwrite.Result{}, f.commit
	}
	return f.Writer.Commit(ctx, c)
}

type modeRig struct {
	rig
	git    *flaky
	modes  *compliance.Modes
	mux    chi.Router
	engine map[string]map[string]string // the engine's mode of each policy, by region
}

// hr is a HelmRelease of flux-system with the values given; reads: it reads
// the values document through valuesFrom, as the release of slot 27a does.
func hr(name string, values map[string]any, reads bool) map[string]any {
	spec := map[string]any{"values": map[string]any{"compliancePolicies": values}}
	if reads {
		spec["valuesFrom"] = []any{map[string]any{"kind": "ConfigMap", "name": compliance.ValuesConfigMap, "valuesKey": compliance.ValuesKey, "optional": true}}
	}
	return map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "spec": spec,
		"metadata": map[string]any{"namespace": compliance.ValuesNamespace, "name": name}}
}

var closed = map[string]any{"bootstrapMode": false}

// newModeRig is the rig of CMP-150 with c2 as the cell says, the window of
// each region as its HelmRelease's values say (nil: no HelmRelease), and both
// engines auditing probes-present.
func newModeRig(t *testing.T, c cell, win1, win2 map[string]any) *modeRig {
	t.Helper()
	g := &flaky{Writer: fake.New()}
	t.Cleanup(g.Close)
	for _, r := range []string{"r1", "r2"} {
		g.Put(compliance.FleetRepo, "clusters/"+modeFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Kustomization\n"))
	}
	mr := &modeRig{rig: newRig(t, c, time.Now().UTC().Truncate(time.Second)), git: g,
		engine: map[string]map[string]string{"c1": {"probes-present": "audit"}, "c2": {"probes-present": "audit"}}}
	for region, win := range map[string]map[string]any{"c1": win1, "c2": win2} {
		if mr.store.listed[region] != nil {
			mr.store.listed[region]["helmrelease"] = true
			mr.store.add(region, "helmrelease", hr("other", map[string]any{}, false)) // its window would be open: never read
			if win != nil {
				mr.store.add(region, "helmrelease", hr("policies", win, true))
			}
		}
	}
	mr.modes = &compliance.Modes{Git: g, FQDN: modeFQDN, May: decisions.Approver, Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: mr.model, Stream: mr.stream, Clusters: func() []string { return []string{"c1", "c2"} },
			ModesIn: func(region string) map[string]string { return mr.engine[region] }}, true
	}}
	mr.mux = chi.NewRouter()
	mr.modes.Register(mr.mux)
	return mr
}

func everyRegion() cell {
	return cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh"}
}

// put sends R7 as the session c with the If-Match etag ("" for none).
func (mr *modeRig) put(c *auth.Claims, policy, mode, etag string) (int, map[string]any) {
	req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/s1/compliance/policies/"+policy+"/mode", bytes.NewReader([]byte(`{"mode":"`+mode+`"}`)))
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c))
	}
	if etag != "" {
		req.Header.Set("If-Match", `"`+etag+`"`)
	}
	rec := httptest.NewRecorder()
	mr.mux.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (mr *modeRig) view(t *testing.T) compliance.ModeView {
	t.Helper()
	return mr.modes.View(httptest.NewRequest(http.MethodGet, "/", nil), []string{"probes-present"})["probes-present"]
}

// action is what the values document of the Git region says for probesPresent, and its change id.
func (mr *modeRig) action(t *testing.T, region string) (string, string) {
	t.Helper()
	b, _, err := mr.git.Writer.Read(context.Background(), compliance.PolicyScope(modeFQDN, nil), compliance.FleetRepo, "clusters/"+modeFQDN+"/regions/"+region+"/platform/policy/"+compliance.ValuesFile)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return "", ""
	} else if err != nil {
		t.Fatal(err)
	}
	var cm unstructured.Unstructured
	var values map[string]any
	if err := yaml.Unmarshal(b, &cm.Object); err != nil {
		t.Fatal(err)
	}
	s, _, _ := unstructured.NestedString(cm.Object, "data", compliance.ValuesKey)
	if err := yaml.Unmarshal([]byte(s), &values); err != nil {
		t.Fatal(err)
	}
	a, _, _ := unstructured.NestedString(values, "compliancePolicies", "probesPresent", "action")
	return a, cm.GetAnnotations()["catalyst.openova.io/change-id"]
}

// states is the state of each region of the view, "c1=<state> c2=<state>".
func states(v compliance.ModeView) string {
	var out []string
	for _, r := range v.Regions {
		out = append(out, r.Region+"="+r.State)
	}
	return strings.Join(out, " ")
}

// TestTheWriteReachesEveryRegionOrSaysWhichItDidNot is the table of the
// ticket: committed and applied, committed and not applied, a failed commit
// and its retry, Git unreachable, two people at once, and the session.
func TestTheWriteReachesEveryRegionOrSaysWhichItDidNot(t *testing.T) {
	t.Run("committed to every region, in force only where the engine says so", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		etag := mr.view(t).ETag
		code, out := mr.put(owner, "probes-present", "enforce", etag)
		id, _ := out["changeId"].(string)
		if code != http.StatusAccepted || id == "" || out["from"] != "default" || out["to"] != "enforce" || len(out["targets"].([]any)) != 2 {
			t.Fatalf("PUT enforce: %d %v, want 202 with a change id, from default to enforce, two targets", code, out)
		}
		for _, r := range []string{"r1", "r2"} {
			if a, cid := mr.action(t, r); a != "Enforce" || cid != id {
				t.Errorf("region %s holds action %q with change %q, want Enforce with %q", r, a, cid, id)
			}
		}
		commits := mr.git.Commits()
		last := commits[len(commits)-1]
		if last.Author.Email != owner.Email || !strings.Contains(last.Message, "From: default") || !strings.Contains(last.Message, "To: enforce") || !strings.Contains(last.Message, "Policy: probes-present") {
			t.Errorf("the commit is the audit record of who, when, from and to: author %v, message %q", last.Author, last.Message)
		}
		// Committed, applied nowhere yet: requested in both regions, never in force.
		if v := mr.view(t); states(v) != "c1=requested c2=requested" || *v.Requested != "enforce" || v.Regions[1].PendingChangeID != id {
			t.Errorf("not applied: %s, requested %v, pending %q; want requested in both with %q", states(v), v.Requested, v.Regions[1].PendingChangeID, id)
		}
		mr.engine["c1"]["probes-present"] = "enforce" // c1's engine applied it, c2's did not
		if v := mr.view(t); states(v) != "c1=in-force c2=requested" {
			t.Errorf("applied in c1 only: %s, want c1 in force and c2 requested", states(v))
		}
		mr.engine["c2"]["probes-present"] = "enforce"
		if v := mr.view(t); states(v) != "c1=in-force c2=in-force" {
			t.Errorf("applied in both: %s", states(v))
		}
	})
	t.Run("a failed commit writes no region; the retry commits once; a second retry commits nothing", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		mr.put(owner, "probes-present", "audit", "")
		before := len(mr.git.Commits())
		mr.git.commit = fmt.Errorf("%w: the Git host answered 502", gitwrite.ErrUnavailable)
		if code, out := mr.put(owner, "probes-present", "enforce", ""); code != http.StatusServiceUnavailable || out["error"] != "git-unavailable" {
			t.Errorf("failed commit: %d %v, want 503 git-unavailable", code, out)
		}
		for _, r := range []string{"r1", "r2"} {
			if a, _ := mr.action(t, r); a != "Audit" {
				t.Errorf("after the failed commit region %s holds %q, want Audit: one commit carries every region or none", r, a)
			}
		}
		mr.git.commit = nil
		if code, _ := mr.put(owner, "probes-present", "enforce", ""); code != http.StatusAccepted || len(mr.git.Commits()) != before+1 {
			t.Errorf("retry: %d with %d commits, want 202 and one more commit", code, len(mr.git.Commits())-before)
		}
		if code, out := mr.put(owner, "probes-present", "enforce", ""); code != http.StatusOK || out["noop"] != true || len(mr.git.Commits()) != before+1 {
			t.Errorf("second retry: %d %v with %d commits, want 200 noop and no second commit", code, out, len(mr.git.Commits())-before)
		}
	})
	t.Run("the Git source unreachable", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		mr.git.read = fmt.Errorf("%w: dial tcp: connection refused", gitwrite.ErrUnavailable)
		if code, out := mr.put(owner, "probes-present", "enforce", ""); code != http.StatusServiceUnavailable || out["error"] != "git-unavailable" {
			t.Errorf("PUT: %d %v, want 503 git-unavailable", code, out)
		}
		mr.engine["c1"]["probes-present"] = "enforce"
		v := mr.view(t)
		if v.Requested != nil || !strings.HasPrefix(v.RequestedReason, "The requested mode is not known: ") || states(v) != "c1=not-known c2=not-known" || *v.Regions[0].Mode != "enforce" {
			t.Errorf("view: requested %v (%q), %s, want not known in both regions with each engine's mode still shown", v.Requested, v.RequestedReason, states(v))
		}
	})
	t.Run("two people switch at once: the blob of the document decides, the second is told", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		mr.put(owner, "probes-present", "audit", "") // the document exists, as the alignment at start-up makes it
		etag := mr.view(t).ETag
		if code, _ := mr.put(owner, "probes-present", "enforce", etag); code != http.StatusAccepted || etag == "" {
			t.Fatalf("first: %d, etag %q", code, etag)
		}
		n := len(mr.git.Commits())
		if code, out := mr.put(second, "probes-present", "audit", etag); code != http.StatusConflict || out["error"] != "conflict" || len(mr.git.Commits()) != n {
			t.Errorf("second with the old etag: %d %v, want 409 conflict and no commit", code, out)
		}
		// The other writer commits between this request's read and its commit.
		mr.git.race = func() {
			if code, _ := newModeRigOn(t, mr).put(owner, "probes-present", "audit", ""); code != http.StatusAccepted {
				t.Errorf("the racing switch: %d", code)
			}
		}
		if code, out := mr.put(second, "probes-present", "audit", ""); code != http.StatusConflict || out["error"] != "conflict" {
			t.Errorf("lost race: %d %v, want 409 conflict", code, out)
		}
		if a, _ := mr.action(t, "r2"); a != "Audit" {
			t.Errorf("the winner's switch stands: %q", a)
		}
	})
	t.Run("the session and the role", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		for _, c := range []struct {
			who  *auth.Claims
			want int
		}{{nil, 401}, {&auth.Claims{Tier: "owner"}, 401}, {&auth.Claims{Email: "v@x", Tier: "viewer"}, 403}, {&auth.Claims{Email: "d@x", Tier: "developer"}, 403},
			{&auth.Claims{Email: "o@x", Tier: auth.OrgScopedTier}, 403}} {
			if code, _ := mr.put(c.who, "probes-present", "enforce", ""); code != c.want {
				t.Errorf("%+v: %d, want %d", c.who, code, c.want)
			}
		}
		if len(mr.git.Commits()) != 0 {
			t.Errorf("a refused request committed")
		}
	})
	t.Run("what the route refuses", func(t *testing.T) {
		mr := newModeRig(t, everyRegion(), closed, closed)
		for _, c := range []struct {
			policy, mode string
			code         int
			err          string
		}{
			{"probes-present", "Enforce", 400, "invalid-parameter"}, {"no-such", "enforce", 404, "policy-not-found"},
			{"forbid-nodeport-service", "audit", 409, "not-switchable"}, {"hpa-effective", "enforce", 409, "not-switchable"}} {
			if code, out := mr.put(owner, c.policy, c.mode, ""); code != c.code || out["error"] != c.err {
				t.Errorf("%s %s: %d %v, want %d %s", c.policy, c.mode, code, out, c.code, c.err)
			}
		}
		mr.modes.Git = nil
		if code, out := mr.put(owner, "probes-present", "enforce", ""); code != 503 || out["error"] != "git-unavailable" {
			t.Errorf("no commit library: %d %v", code, out)
		}
	})
}

// newModeRigOn is a second API on the same Git and cache.
func newModeRigOn(t *testing.T, mr *modeRig) *modeRig {
	other := *mr
	other.modes = &compliance.Modes{Git: mr.git.Writer, FQDN: modeFQDN, May: decisions.Approver, Target: mr.modes.Target}
	other.mux = chi.NewRouter()
	other.modes.Register(other.mux)
	return &other
}

// TestTheBootstrapWindowOfEveryRegion: every combination of the window of
// the two regions; a window not known refuses before an open one.
func TestTheBootstrapWindowOfEveryRegion(t *testing.T) {
	wins := map[string]map[string]any{"closed": closed, "local": {"sovereignConsume": "local"}, "open": {}, "unknown": nil}
	for _, w1 := range []string{"closed", "local", "open", "unknown"} {
		for _, w2 := range []string{"closed", "local", "open", "unknown"} {
			mr := newModeRig(t, everyRegion(), wins[w1], wins[w2])
			want, err := http.StatusAccepted, ""
			switch {
			case w1 == "unknown" || w2 == "unknown":
				want, err = 503, "window-not-known"
			case w1 == "open" || w2 == "open":
				want, err = 409, "bootstrap-window"
			}
			code, out := mr.put(owner, "probes-present", "enforce", "")
			if detail, _ := out["detail"].(string); code != want || (err != "" && out["error"] != err) || (w2 == "open" && err == "bootstrap-window" && !strings.Contains(detail, "c2")) {
				t.Errorf("c1 %s, c2 %s: %d %v, want %d %s", w1, w2, code, out, want, err)
			}
		}
	}
	mr := newModeRig(t, cell{}, closed, closed) // c2 not held: its window is not known
	if code, out := mr.put(owner, "probes-present", "enforce", ""); code != 503 || !strings.Contains(fmt.Sprint(out["detail"]), "Region c2") {
		t.Errorf("c2 not held: %d %v", code, out)
	}
}

// TestTheStateOfARegion: every combination of the requested mode and the
// region's engine.
func TestTheStateOfARegion(t *testing.T) {
	for _, req := range []string{"none", "enforce", "unknown"} {
		for _, eng := range []string{"audit", "enforce", "absent"} {
			mr := newModeRig(t, everyRegion(), closed, closed)
			if req == "enforce" {
				mr.put(owner, "probes-present", "enforce", "")
			}
			if req == "unknown" {
				mr.git.read = gitwrite.ErrUnavailable
			}
			mr.engine["c2"] = map[string]string{"probes-present": eng}
			if eng == "absent" {
				mr.engine["c2"] = nil
			}
			want := map[string]string{"none/audit": "default", "none/enforce": "default", "enforce/audit": "requested", "enforce/enforce": "in-force"}[req+"/"+eng]
			if want == "" {
				want = "not-known"
			}
			r := mr.view(t).Regions[1]
			if r.State != want || (eng == "absent") != (r.Mode == nil) || (eng == "absent") != strings.Contains(r.ModeReason, "region c2") || (want == "requested") != (r.PendingChangeID != "") {
				t.Errorf("requested %s, engine %s: %+v, want %s", req, eng, r, want)
			}
		}
	}
}

// TestTheImpactListComesFromEachRegion: c2 takes every cell of the region
// rig; its list is known only while its findings are delivered and its engine
// reports (or is stale), else it is not known with the reason, never zero.
func TestTheImpactListComesFromEachRegion(t *testing.T) {
	for _, c := range cells() {
		mr := newModeRig(t, c, closed, closed)
		v := mr.view(t)
		c1, c2 := v.Regions[0], v.Regions[1]
		if c1.Failing == nil || *c1.Failing != 1 || len(c1.Subjects) != 1 || c1.Subjects[0].Name != "web" {
			t.Fatalf("%v: c1 %+v, want one failing subject acme/web", c, c1)
		}
		known := c.held && c.modelListed && c.model && c.workloadListed && c.workload == "ready" && (c.reports == "fresh" || c.reports == "old")
		if known != (c2.Failing != nil) || known == (c2.FailingReason != "") || (known && (*c2.Failing != 1 || c2.Subjects[0].Name != "web")) {
			t.Errorf("%v: c2 failing %v (%q) %v, want known %v", c, c2.Failing, c2.FailingReason, c2.Subjects, known)
		}
	}
	mr := newModeRig(t, everyRegion(), closed, closed)
	for i := 0; i < compliance.MaxImpact+2; i++ {
		rep := policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "fail", time.Now())
		rep["metadata"].(map[string]any)["name"] = fmt.Sprintf("r%d", i)
		rep["results"].([]any)[0].(map[string]any)["resources"] = []any{map[string]any{"kind": "Deployment", "namespace": "acme", "name": fmt.Sprintf("w%02d", i)}}
		mr.model.Apply(k8scache.Event{Cluster: "c1", Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: rep}, At: time.Now()})
	}
	if r := mr.view(t).Regions[0]; *r.Failing != compliance.MaxImpact+3 || len(r.Subjects) != compliance.MaxImpact {
		t.Errorf("many failing: %d named %d, want %d named %d", *r.Failing, len(r.Subjects), compliance.MaxImpact+3, compliance.MaxImpact)
	}
}
