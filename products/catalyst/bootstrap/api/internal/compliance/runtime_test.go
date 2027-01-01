package compliance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The tests of rule R and route R13 (CMP-101).

var runtimeNow = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// runtimeClock is factsResolver with a clock.
type runtimeClock struct{ factsResolver }

func (runtimeClock) Now() time.Time { return runtimeNow }

// fakeRuntime is a RuntimeSource of cluster.
type fakeRuntime struct {
	cluster  string
	findings []RuntimeFinding
	last     time.Time
	unknown  string
}

func (f fakeRuntime) Cluster() string            { return f.cluster }
func (f fakeRuntime) Findings() []RuntimeFinding { return f.findings }
func (f fakeRuntime) LastEvent() time.Time       { return f.last }
func (f fakeRuntime) Unknown() string            { return f.unknown }

// waiveRuntime is a Waivers whose one active waiver covers the check runtime/<rule> on web.
type waiveRuntime struct{ rule string }

func (w waiveRuntime) Covers(string, time.Time) Covers {
	return func(k SubjectKey, check string) Result {
		if k == wl("acme", "web") && check == RuntimeCheckPrefix+w.rule {
			return Waived
		}
		return ""
	}
}

func (waiveRuntime) About(string, SubjectKey, []Subject, time.Time) []DecisionRef { return nil }

func rf(k SubjectKey, rule, priority string, events int, last time.Time) RuntimeFinding {
	return RuntimeFinding{Subject: k, Rule: rule, Priority: priority, RunsAs: "root", Events: events, FirstSeen: last.Add(-time.Hour), LastSeen: last,
		Last: []RuntimeEventRow{{Time: last, ProcName: "sh", EvtType: "execve", FdName: ""}}}
}

// runtimeFixture is cluster c with web and db of the Organization acme,
// coredns of kube-system and prom of monitoring (all Deployments), scored
// with testModel and its runtime block, and the runtime source src.
func runtimeFixture(t *testing.T, src RuntimeSource) *ReadModel {
	t.Helper()
	web, db := wl("acme", "web"), wl("acme", "db")
	org := func(k SubjectKey, app string) Subject {
		return Subject{Key: k, Organization: "acme", Environment: "acme-prod", EnvironmentType: "prod", Application: app, Exposure: "production"}
	}
	f := func(k SubjectKey) Finding {
		return Finding{Check: "replicas", Source: SourceKyverno, Subject: k, Result: Pass, ObservedAt: runtimeNow}
	}
	by := map[string][]Finding{"r": {f(web), f(db), f(wl("kube-system", "coredns")), f(wl("monitoring", "prom"))}}
	rm := NewReadModel(nil, runtimeClock{factsResolver{web: org(web, "web"), db: org(db, "db")}}, fakeAdapter{by: by})
	m := testModel()
	m.Runtime = &RuntimeRules{MinPriority: "warning", OpenDays: 7}
	rm.models["c"] = m
	rm.Apply(report("r", k8scache.EventAdded))
	if src != nil {
		rm.RuntimeFrom(src)
	}
	return rm
}

// serveRuntime answers one GET of the routes with the clusters c and c2.
func serveRuntime(t *testing.T, rm *ReadModel, path string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c", Model: rm, Stream: NewStream(4), Clusters: func() []string { return []string{"c2", "c"} }}, true
	}})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, strings.Replace(BaseSovereign, "{id}", "s1", 1)+path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: HTTP %d, body %q: %v", path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

// keysOf returns the sorted keys of a JSON object.
func keysOf(v any) []string {
	var out []string
	for k := range v.(map[string]any) {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// shell: an open warning on web, a critical on db that is closed (8 days
// with no event), a notice on db below the minimum priority, an open
// critical on prom, and an open error on a Pod of cluster c.
func shellSource() fakeRuntime {
	pod := SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Pod", Name: "debug"}
	return fakeRuntime{cluster: "c", last: runtimeNow.Add(-time.Hour), findings: []RuntimeFinding{
		rf(wl("acme", "web"), "Terminal shell in container", "warning", 12, runtimeNow.Add(-2*time.Hour)),
		rf(wl("acme", "db"), "Launch privileged container", "critical", 1, runtimeNow.AddDate(0, 0, -8)),
		rf(wl("acme", "db"), "Contact K8S API server from container", "notice", 3, runtimeNow.Add(-time.Minute)),
		rf(wl("monitoring", "prom"), "Drop and execute new binary in container", "critical", 2, runtimeNow.Add(-3*time.Hour)),
		rf(pod, "Read sensitive file untrusted", "error", 1, runtimeNow.Add(-time.Minute)),
	}}
}

func TestRuntimeRouteListsOpenFindingsWithTheRowKeysOnly(t *testing.T) {
	code, body := serveRuntime(t, runtimeFixture(t, shellSource()), "/runtime")
	if code != http.StatusOK {
		t.Fatalf("HTTP %d: %v", code, body)
	}
	got := pick(body["items"], "rule", "priority", "subject.kind", "subject.name", "organization", "events", "state")
	want := []string{
		"Drop and execute new binary in container|critical|Deployment|prom||2|open",
		"Read sensitive file untrusted|error|Pod|debug||1|open",
		"Terminal shell in container|warning|Deployment|web|acme|12|open",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n%s\nwant (highest priority first; the closed one and the one below warning left out)\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	rowKeys := []string{"events", "firstSeen", "last", "lastSeen", "organization", "priority", "rule", "runsAs", "state", "subject", "unattributed"}
	for _, it := range body["items"].([]any) {
		if k := keysOf(it); !reflect.DeepEqual(k, rowKeys) {
			t.Errorf("row keys %v, want %v", k, rowKeys)
		}
		for _, e := range it.(map[string]any)["last"].([]any) {
			if k := keysOf(e); !reflect.DeepEqual(k, []string{"evtType", "fdName", "procName", "time"}) {
				t.Errorf("event keys %v", k)
			}
		}
	}
	if s := body["sensor"].(map[string]any); s["reporting"] != true || s["lastEvent"] != "2026-11-20T11:00:00Z" {
		t.Errorf("sensor %v, want reporting since 2026-11-20T11:00:00Z", s)
	}
	if nd := body["notDelivered"]; !reflect.DeepEqual(nd, []any{"c2"}) {
		t.Errorf("notDelivered %v, want the other cluster c2", nd)
	}
	if k := keysOf(body); !reflect.DeepEqual(k, []string{"items", "known", "notDelivered", "reason", "sensor"}) || body["known"] != true || body["reason"] != "" {
		t.Errorf("answer keys %v, known %v %q; want the findings known", k, body["known"], body["reason"])
	}
}

func TestRuntimeRouteStateScopeAndRefusals(t *testing.T) {
	rm := runtimeFixture(t, shellSource())
	rm.WaiversFrom(waiveRuntime{rule: "Terminal shell in container"})
	_, body := serveRuntime(t, rm, "/runtime?state=expected")
	if got := pick(body["items"], "rule", "subject.name", "state"); !reflect.DeepEqual(got, []string{"Terminal shell in container|web|expected"}) {
		t.Errorf("state=expected: %v, want the waived shell on web", got)
	}
	_, body = serveRuntime(t, rm, "/runtime?state=open")
	if got := pick(body["items"], "subject.name"); !reflect.DeepEqual(got, []string{"prom", "debug"}) {
		t.Errorf("state=open: %v", got)
	}
	_, body = serveRuntime(t, runtimeFixture(t, shellSource()), "/runtime?scope=organization&scopeId=acme")
	if got := pick(body["items"], "subject.name"); !reflect.DeepEqual(got, []string{"web"}) {
		t.Errorf("scope organization acme: %v, want web only", got)
	}
	for _, q := range []string{"?state=closed", "?region=c2", "?scope=namespace&scopeId=c"} {
		if code, body := serveRuntime(t, rm, "/runtime"+q); code != http.StatusBadRequest || body["error"] != "invalid-parameter" {
			t.Errorf("%s: HTTP %d %v, want 400 invalid-parameter", q, code, body)
		}
	}
}

func TestRuntimeRouteWithNoSourceDeliversNoCluster(t *testing.T) {
	code, body := serveRuntime(t, runtimeFixture(t, nil), "/runtime")
	if code != http.StatusOK || len(body["items"].([]any)) != 0 || !reflect.DeepEqual(body["notDelivered"], []any{"c", "c2"}) {
		t.Fatalf("HTTP %d %v: want no row and both clusters not delivered", code, body)
	}
	if s := body["sensor"].(map[string]any); s["reporting"] != false || s["lastEvent"] != nil {
		t.Errorf("sensor %v, want not reporting and no last event", s)
	}
	rm := runtimeFixture(t, shellSource())
	rm.models["c"].Runtime = nil
	if code, body := serveRuntime(t, rm, "/runtime"); code != http.StatusServiceUnavailable || body["error"] != "model-not-loaded" {
		t.Errorf("a model with no runtime block: HTTP %d %v, want 503 model-not-loaded", code, body)
	}
}

// runtimeAxis returns the value and the reason of the axis runtime of R1 at the query.
func runtimeAxis(t *testing.T, rm *ReadModel, query string) (any, any) {
	t.Helper()
	code, body := serveRuntime(t, rm, "/posture"+query)
	if code != http.StatusOK {
		t.Fatalf("GET /posture%s: HTTP %d %v", query, code, body)
	}
	for _, a := range body["axes"].([]any) {
		if a := a.(map[string]any); a["id"] == "runtime" {
			return a["value"], a["reason"]
		}
	}
	t.Fatal("no axis runtime")
	return nil, nil
}

func TestRuntimeCleanMeasure(t *testing.T) {
	// web and prom have an open finding: 2 of the 4 workloads are clean.
	if v, reason := runtimeAxis(t, runtimeFixture(t, shellSource()), ""); v != float64(50) || reason != "" {
		t.Errorf("Sovereign: %v %q, want 50", v, reason)
	}
	// acme: web open, db clean (its finding is closed, its other one is below warning).
	if v, _ := runtimeAxis(t, runtimeFixture(t, shellSource()), "?scope=organization&scopeId=acme"); v != float64(50) {
		t.Errorf("acme: %v, want 50", v)
	}
	waived := runtimeFixture(t, shellSource())
	waived.WaiversFrom(waiveRuntime{rule: "Terminal shell in container"})
	if v, _ := runtimeAxis(t, waived, "?scope=organization&scopeId=acme"); v != float64(100) {
		t.Errorf("acme with the shell expected: %v, want 100", v)
	}
	silent := shellSource()
	silent.last = runtimeNow.Add(-25 * time.Hour)
	if v, reason := runtimeAxis(t, runtimeFixture(t, silent), ""); v != nil || reason != ReasonRuntimeSilent {
		t.Errorf("sensor silent for 25 hours: %v %q, want null with %q", v, reason, ReasonRuntimeSilent)
	}
	other := shellSource()
	other.cluster = "c2" // the detections that reach the API are of another cluster: none of c's workloads is counted
	for _, rm := range []*ReadModel{runtimeFixture(t, other), runtimeFixture(t, nil)} {
		if v, reason := runtimeAxis(t, rm, ""); v != nil || reason != ReasonRuntimeNotDelivered {
			t.Errorf("no workload of the delivered cluster: %v %q, want null with %q", v, reason, ReasonRuntimeNotDelivered)
		}
	}
}

func TestSubjectsRouteCountsOpenRuntimeFindings(t *testing.T) {
	sorted := func(xs []string) []string { sort.Strings(xs); return xs }
	_, body := serveRuntime(t, runtimeFixture(t, shellSource()), "/subjects")
	if got := sorted(pick(body["items"], "subject.name", "runtimeOpen")); !reflect.DeepEqual(got, []string{"coredns|0", "db|0", "prom|1", "web|1"}) {
		t.Errorf("runtimeOpen %v", got)
	}
	other := shellSource()
	other.cluster = "c2"
	_, body = serveRuntime(t, runtimeFixture(t, other), "/subjects")
	if got := sorted(pick(body["items"], "subject.name", "runtimeOpen")); !reflect.DeepEqual(got, []string{"coredns|null", "db|null", "prom|null", "web|null"}) {
		t.Errorf("a cluster not delivered: runtimeOpen %v, want null", got)
	}
}

func TestRuntimeStateByRuleR(t *testing.T) {
	rules := &RuntimeRules{MinPriority: "warning", OpenDays: 7}
	for _, c := range []struct {
		priority string
		age      time.Duration
		covers   Covers
		want     string
	}{
		{"warning", time.Hour, nil, RuntimeOpen},
		{"emergency", time.Hour, nil, RuntimeOpen},
		{"notice", time.Hour, nil, ""},
		{"unknown", time.Hour, nil, ""},
		{"critical", 7 * 24 * time.Hour, nil, ""},
		{"critical", 7*24*time.Hour - time.Second, nil, RuntimeOpen},
		{"critical", time.Hour, func(SubjectKey, string) Result { return Waived }, RuntimeExpected},
		{"critical", time.Hour, func(SubjectKey, string) Result { return Fail }, RuntimeOpen},
	} {
		f := RuntimeFinding{Subject: wl("acme", "web"), Rule: "r", Priority: c.priority, LastSeen: runtimeNow.Add(-c.age)}
		if got := RuntimeState(f, rules, c.covers, runtimeNow); got != c.want {
			t.Errorf("priority %s, %s old: %q, want %q", c.priority, c.age, got, c.want)
		}
	}
}

func TestRuntimeNotKnownIsNeverANumber(t *testing.T) {
	lost := shellSource()
	lost.unknown = "the runtime detections are not read: nats: connection closed"
	rm := runtimeFixture(t, lost)
	_, body := serveRuntime(t, rm, "/runtime")
	if body["known"] != false || body["reason"] != lost.unknown || len(body["items"].([]any)) != 3 {
		t.Errorf("R13 while not known: known %v %q, %d rows; want not known with the reason and the three findings known last", body["known"], body["reason"], len(body["items"].([]any)))
	}
	want := ReasonRuntimeNotKnown + ": " + lost.unknown
	if v, reason := runtimeAxis(t, rm, ""); v != nil || reason != want {
		t.Errorf("the measure while not known: %v %q, want null with %q", v, reason, want)
	}
	_, body = serveRuntime(t, rm, "/subjects")
	for _, it := range body["items"].([]any) {
		if r := it.(map[string]any); r["runtimeOpen"] != nil || r["runtimeReason"] != want {
			t.Errorf("subject %v: runtimeOpen %v %q, want null with %q", r["subject"], r["runtimeOpen"], r["runtimeReason"], want)
		}
	}
	never := fakeRuntime{cluster: "c", unknown: "the cluster cache has not synced"}
	if _, body := serveRuntime(t, runtimeFixture(t, never), "/runtime"); body["items"] != nil || body["known"] != false {
		t.Errorf("R13 before anything is known: items %v known %v; want items null, never an empty list", body["items"], body["known"])
	}
}

func TestRuntimeUnattributedFindingIsNotKnownForItsNamespace(t *testing.T) {
	src := shellSource()
	gone := rf(SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Pod", Name: "web-7d9f-x2"}, "Read sensitive file untrusted", "warning", 1, runtimeNow.Add(-time.Hour))
	gone.Unattributed = true
	closed := rf(SubjectKey{Cluster: "c", Namespace: "monitoring", Kind: "Pod", Name: "prom-0"}, "Read sensitive file untrusted", "warning", 1, runtimeNow.AddDate(0, 0, -8))
	closed.Unattributed = true
	src.findings = append(src.findings, gone, closed)
	rm := runtimeFixture(t, src)
	_, body := serveRuntime(t, rm, "/runtime?scope=namespace&scopeId=c/acme")
	if got := pick(body["items"], "subject.name", "unattributed"); !reflect.DeepEqual(got, []string{"debug|false", "web-7d9f-x2|true", "web|false"}) {
		t.Errorf("R13 of namespace acme: %v, want the finding of the Pod the cache does not hold marked unattributed", got)
	}
	// What makes a scope not known is in its own R13: the unattributed finding, in every scope holding a workload of acme.
	for q, want := range map[string]string{"organization&scopeId=acme": "[web-7d9f-x2|true web|false]", "workload&scopeId=c/acme/Deployment/db": "[web-7d9f-x2|true]", "namespace&scopeId=c/monitoring": "[prom|false]"} {
		if _, body := serveRuntime(t, rm, "/runtime?scope="+q); fmt.Sprint(pick(body["items"], "subject.name", "unattributed")) != want {
			t.Errorf("R13 of %s: %v, want %s", q, pick(body["items"], "subject.name", "unattributed"), want)
		}
	}
	// web, db (acme) are not known; prom (monitoring, its unattributed finding closed) and coredns are.
	for q, want := range map[string]any{"": nil, "?scope=organization&scopeId=acme": nil, "?scope=namespace&scopeId=c/monitoring": float64(0), "?scope=namespace&scopeId=c/kube-system": float64(100)} {
		v, reason := runtimeAxis(t, rm, q)
		if v != want || (want == nil) != (reason == ReasonRuntimeUnattributed) {
			t.Errorf("runtime of %q: %v %q, want %v (no number in acme, never clean)", q, v, reason, want)
		}
	}
	_, body = serveRuntime(t, rm, "/subjects")
	sorted := pick(body["items"], "subject.name", "runtimeOpen")
	sort.Strings(sorted)
	if !reflect.DeepEqual(sorted, []string{"coredns|0", "db|null", "prom|1", "web|null"}) {
		t.Errorf("runtimeOpen %v: the workloads of acme are not known", sorted)
	}
}
