package compliance_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The answers of regions and producers (CMP-150), through the real routes
// and the real report adapter. A Sovereign of two regions: c1, always held,
// listed, modelled and reporting, and c2, which takes every combination of
// the facts its answers are decided from.

// regionStore is the cache of several clusters: the objects of each kind,
// and the kinds each cluster's informers have listed. A cluster it does not
// hold, or a kind it does not watch, answers an error, as the Factory does.
type regionStore struct {
	objs   map[string]map[string][]*unstructured.Unstructured
	listed map[string]map[string]bool
}

func (s *regionStore) add(cluster, kind string, o map[string]any) {
	if s.objs[cluster] == nil {
		s.objs[cluster] = map[string][]*unstructured.Unstructured{}
	}
	s.objs[cluster][kind] = append(s.objs[cluster][kind], &unstructured.Unstructured{Object: o})
}

func (s *regionStore) List(cluster, kind string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	kinds, held := s.listed[cluster]
	if _, watched := kinds[kind]; !held || !watched {
		return nil, 0, errors.New("not registered")
	}
	var out []*unstructured.Unstructured
	for _, o := range s.objs[cluster][kind] {
		if sel == nil || sel.Matches(labels.Set(o.GetLabels())) {
			out = append(out, o)
		}
	}
	return out, 0, nil
}

func (s *regionStore) Synced() map[string]map[string]bool { return s.listed }

// sensorSource is the source of rule R: the detections of one region.
type sensorSource struct {
	cluster, unknown string
	last             time.Time
}

func (s sensorSource) Cluster() string                       { return s.cluster }
func (s sensorSource) Findings() []compliance.RuntimeFinding { return []compliance.RuntimeFinding{} }
func (s sensorSource) LastEvent() time.Time                  { return s.last }
func (s sensorSource) Unknown() string                       { return s.unknown }

// cell is one combination of the facts of region c2.
type cell struct {
	held           bool   // the API holds the cache of c2
	modelListed    bool   // its cache has listed the model kind
	model          bool   // it holds the model object default
	workloadListed bool   // its cache has listed the producers' workload kinds
	workload       string // absent, not-ready or ready
	reports        string // none, fresh, old or not-listed (the sensor: the stream is not read)
	own            bool   // the runtime detections that reach the API are c2's, not c1's
}

type plainCell cell

func (c cell) String() string { return fmt.Sprintf("%+v", plainCell(c)) }

// Every cell.
func cells() []cell {
	var out []cell
	ws, rs := []string{"absent", "not-ready", "ready"}, []string{"none", "fresh", "old", "not-listed"}
	for i := 0; i < 2*2*2*2*len(ws)*len(rs)*2; i++ {
		n := i
		pick := func(k int) int { v := n % k; n /= k; return v }
		out = append(out, cell{pick(2) == 1, pick(2) == 1, pick(2) == 1, pick(2) == 1, ws[pick(len(ws))], rs[pick(len(rs))], pick(2) == 1})
	}
	return out
}

// The decision tables of the ticket, as data: the first row whose condition
// holds decides; a cell no row decides is not known.
type decision struct {
	when   func(c cell, p string) bool
	state  string
	reason func(p string) string
}

var titles = map[string]string{"engine": "The policy engine", "scanner": "The scanner", "sensor": "The runtime sensor", "backup": "The backup tool", "machines": "The machine controller"}
var workloadKinds = map[string]string{"engine": "deployment", "scanner": "deployment", "sensor": "daemonset", "backup": "deployment", "machines": "deployment"}
var reportKinds = map[string]string{"engine": "clusterpolicyreport, policyreport", "scanner": "configauditreport, exposedsecretreport, vulnerabilityreport", "backup": "velerobackup", "machines": "policyreport"}

func fixed(s string) func(string) string { return func(string) string { return s } }

var producerTable = []decision{
	{func(c cell, _ string) bool { return !c.held }, "not-known", fixed("The API holds no cache of this region: its data is not delivered")},
	{func(c cell, _ string) bool { return !c.workloadListed }, "not-known", func(p string) string { return "The cache of this region has not listed: " + workloadKinds[p] }},
	{func(c cell, _ string) bool { return c.workload == "absent" }, "not-reporting", func(p string) string { return titles[p] + " is not installed in this region" }},
	{func(c cell, _ string) bool { return c.workload == "not-ready" }, "not-reporting", func(p string) string { return titles[p] + " is not ready: 0 of 1 ready" }},
	{func(c cell, p string) bool { return p == "sensor" && !c.own }, "not-known", fixed("Runtime detections are not delivered from this region")},
	{func(c cell, p string) bool { return p == "sensor" && c.reports == "not-listed" }, "not-known", fixed("Runtime detections are not known now: the stream is not read")},
	{func(c cell, _ string) bool { return c.reports == "not-listed" }, "not-known", func(p string) string { return "The cache of this region has not listed: " + reportKinds[p] }},
	{func(c cell, _ string) bool { return c.reports == "none" }, "not-reporting", func(p string) string { return titles[p] + " has never reported in this region" }},
	// the machine controller reports once a day: its last report, 30.5 hours old, is not silence before 36 hours
	{func(c cell, p string) bool { return c.reports == "old" && p == "machines" }, "reporting", fixed("")},
	{func(c cell, _ string) bool { return c.reports == "old" }, "stale", func(p string) string { return titles[p] + " has not reported in 24 hours" }},
	{func(c cell, _ string) bool { return c.reports == "fresh" }, "reporting", fixed("")},
}

var regionTable = []decision{
	{func(c cell, _ string) bool { return !c.held }, "not-delivered", fixed("The API holds no cache of this region: its data is not delivered")},
	{func(c cell, _ string) bool { return !c.modelListed || c.reports == "not-listed" }, "not-known", func(string) string { return "" }}, // the reason names the kinds: notListedReason
	{func(c cell, _ string) bool { return !c.model }, "not-known", fixed("model not loaded")},
	{func(cell, string) bool { return true }, "delivered", fixed("")},
}

var conformanceTable = []decision{
	{func(c cell, _ string) bool { return !c.held }, "not-known", fixed("The API holds no cache of this region: its data is not delivered")},
	{func(c cell, _ string) bool { return c.reports == "not-listed" }, "not-known", fixed("The cache of this region has not listed: clusterpolicyreport")},
	{func(c cell, _ string) bool { return c.reports == "none" }, "not-reporting", fixed("No conformance run has reported in this region")},
	{func(c cell, _ string) bool { return c.reports == "fresh" || c.reports == "old" }, "reporting", fixed("")},
}

func decide(table []decision, c cell, p string) (string, string) {
	for _, d := range table {
		if d.when(c, p) {
			return d.state, d.reason(p)
		}
	}
	return "not-known", ""
}

// notListedReason is the reason of a region whose cache has not listed the kinds of the findings.
func notListedReason(c cell) string {
	var kinds []string
	if !c.modelListed {
		kinds = append(kinds, "compliancemodel")
	}
	if c.reports == "not-listed" {
		kinds = append(kinds, "clusterpolicyreport", "policyreport")
	}
	sort.Strings(kinds)
	return "The cache of this region has not listed: " + strings.Join(kinds, ", ")
}

func sampleModel(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/model-sample.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var o map[string]any
	if err := yaml.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

var producerLabels = map[string]string{"engine": "kyverno-admission-controller", "scanner": "trivy-operator", "sensor": "falco", "backup": "velero", "machines": "bp-machine-operations"}

// workloadNames are the names of the workloads that are not named as their
// label: the machine controller's report writer, labelled as its chart labels
// every Deployment of it.
var workloadNames = map[string]string{"machines": "machine-controller-operations"}

// workloadComponents are the app.kubernetes.io/component labels of the
// workloads whose chart sets one: the machine controller's report writer is
// its operations component, its inventory Deployment the inventory one.
var workloadComponents = map[string]string{"machines": "operations"}

// images are the images of the producers' workloads and the versions R18 reads.
var images = map[string][2]string{"engine": {"harbor.example:5000/proxy/engine:v1.2.3@sha256:0123", "v1.2.3"}, "sensor": {"harbor.example:5000/proxy/sensor", "latest"},
	"scanner": {"harbor.example:5000/proxy/scanner@sha256:0123456789abcdef0123", "pinned by digest 0123456789ab"}, "backup": {"harbor.example:5000/proxy/backup:v1.4.0", "v1.4.0"},
	"machines": {"harbor.example:5000/proxy/machines:v0.4.0", "v0.4.0"}}

// machineLag is how much older the machine controller's last report is than
// the engine's: the two producers read the same kind, each its own reports.
const machineLag = 30 * time.Minute

// machineReport is a report of the machine controller on Machine acme/m1: labelled
// as its own, never managed by the engine, its one advisory row at the time.
func machineReport(name string, at time.Time) map[string]any {
	return map[string]any{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "PolicyReport",
		"metadata": map[string]any{"namespace": "acme", "name": name, "labels": map[string]any{"machines.openova.io/report": "vulnerability"}},
		"scope":    map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "namespace": "acme", "name": "m1"},
		"results": []any{map[string]any{"policy": "CVE-2026-0001", "rule": "openssl", "result": "fail", "severity": "critical", "source": "machine-vulnerability",
			"timestamp": map[string]any{"seconds": at.Unix(), "nanos": int64(0)}}}}
}

// workload is the workload of a producer: one replica wanted, ready or not.
func workload(p string, ready bool) map[string]any {
	n := int64(0)
	if ready {
		n = 1
	}
	name := producerLabels[p]
	if w, ok := workloadNames[p]; ok {
		name = w
	}
	ls := map[string]any{"app.kubernetes.io/name": producerLabels[p]}
	if c, ok := workloadComponents[p]; ok {
		ls["app.kubernetes.io/component"] = c
	}
	o := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"namespace": p, "name": name, "labels": ls},
		"spec":     map[string]any{"replicas": int64(1), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": p, "image": images[p][0]}}}}},
		"status":   map[string]any{"readyReplicas": n}}
	if workloadKinds[p] == "daemonset" {
		o["kind"], o["spec"].(map[string]any)["replicas"] = "DaemonSet", nil
		delete(o["spec"].(map[string]any), "replicas")
		o["status"] = map[string]any{"desiredNumberScheduled": int64(1), "numberReady": n}
	}
	return o
}

// policyReport is a report of the engine (managed by kyverno) or of the
// conformance suite on Deployment acme/web, its one result at the time.
func policyReport(kind, managedBy, source, check, result string, at time.Time) map[string]any {
	r := map[string]any{"policy": check, "rule": check, "result": result, "source": source, "message": check + " " + result,
		"timestamp": map[string]any{"seconds": at.Unix(), "nanos": int64(0)}}
	if managedBy == "kyverno" {
		r["resources"] = []any{map[string]any{"kind": "Deployment", "namespace": "acme", "name": "web"}}
	}
	md := map[string]any{"name": managedBy + "-" + check, "labels": map[string]any{"app.kubernetes.io/managed-by": managedBy}}
	if kind == "PolicyReport" {
		md["namespace"] = "acme"
	}
	return map[string]any{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": kind, "metadata": md, "results": []any{r}}
}

// named is the report o renamed.
func named(o map[string]any, name string) map[string]any {
	o["metadata"].(map[string]any)["name"] = name
	return o
}

// suiteRun is the report of one run of the suite: check, result, time (zero: none).
func suiteRun(name string, created time.Time, results ...[3]any) map[string]any {
	var rs []any
	for _, x := range results {
		r := map[string]any{"policy": x[0], "rule": x[0], "result": x[1], "source": "catalyst-conformance", "message": x[0].(string) + " " + x[1].(string), "severity": "high"}
		if at := x[2].(time.Time); !at.IsZero() {
			r["timestamp"] = map[string]any{"seconds": at.Unix(), "nanos": int64(0)}
		}
		rs = append(rs, r)
	}
	return map[string]any{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "ClusterPolicyReport", "results": rs,
		"metadata": map[string]any{"name": name, "creationTimestamp": created.Format(time.RFC3339), "labels": map[string]any{"app.kubernetes.io/managed-by": "catalyst-conformance"}}}
}

// result is a conformance result of the rig's newest run, the report "conformance".
func result(check, res string, at time.Time) map[string]any {
	return map[string]any{"check": check, "result": res, "severity": "high", "message": check + " " + res, "report": "conformance", "observedAt": at.Format(time.RFC3339)}
}

// rig is the read model and the routes of the two regions with c2 as the cell says.
type rig struct {
	router http.Handler
	store  *regionStore
	stream *compliance.Stream
	model  *compliance.ReadModel
}

func newRig(t *testing.T, c cell, now time.Time) rig {
	t.Helper()
	s := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{}}
	kinds := []string{"compliancemodel", "policyreport", "clusterpolicyreport", "deployment", "daemonset", "vulnerabilityreport", "configauditreport", "exposedsecretreport", "velerobackup"}
	setup := func(cluster string, c cell) {
		listed := map[string]bool{}
		for _, k := range kinds {
			listed[k] = true
		}
		listed["compliancemodel"] = c.modelListed
		listed["deployment"], listed["daemonset"] = c.workloadListed, c.workloadListed
		if c.reports == "not-listed" {
			for _, k := range []string{"policyreport", "clusterpolicyreport", "vulnerabilityreport", "configauditreport", "exposedsecretreport", "velerobackup"} {
				listed[k] = false
			}
		}
		if !c.held {
			return
		}
		s.listed[cluster] = listed
		if c.model {
			s.add(cluster, "compliancemodel", sampleModel(t))
		}
		if c.workload != "absent" {
			for p := range producerLabels {
				s.add(cluster, workloadKinds[p], workload(p, c.workload == "ready"))
			}
		}
		at := map[string]time.Time{"fresh": now.Add(-time.Hour), "old": now.Add(-30 * time.Hour)}[c.reports]
		if at.IsZero() {
			return
		}
		// The last report of each producer is at, the machine controller's half an hour
		// before (each producer reads only its own reports); each has an older one beside it.
		s.add(cluster, "policyreport", policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "fail", at))
		s.add(cluster, "policyreport", named(policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "hpa-effective", "pass", at.Add(-2*time.Hour)), "older"))
		s.add(cluster, "policyreport", machineReport("machine-m1-vulnerability", at.Add(-machineLag)))
		s.add(cluster, "policyreport", machineReport("machine-m0-vulnerability", at.Add(-2*time.Hour)))
		s.add(cluster, "policyreport", named(policyReport("PolicyReport", "someone-else", "machine-vulnerability", "CVE-2026-0002", "fail", now), "unlabelled")) // neither the engine's nor the machine controller's: not read
		s.add(cluster, "clusterpolicyreport", policyReport("ClusterPolicyReport", "kyverno", "KyvernoValidatingPolicy", "forbid-nodeport-service", "pass", at.Add(-3*time.Hour)))
		s.add(cluster, "vulnerabilityreport", map[string]any{"metadata": map[string]any{"namespace": "acme", "name": "v"}, "report": map[string]any{"updateTimestamp": at.Format(time.RFC3339)}})
		s.add(cluster, "configauditreport", map[string]any{"metadata": map[string]any{"namespace": "acme", "name": "c"}, "report": map[string]any{"updateTimestamp": at.Add(-2 * time.Hour).Format(time.RFC3339)}})
		s.add(cluster, "velerobackup", map[string]any{"metadata": map[string]any{"namespace": "velero", "name": "b"}, "status": map[string]any{"completionTimestamp": at.Format(time.RFC3339)}})
		s.add(cluster, "velerobackup", map[string]any{"metadata": map[string]any{"namespace": "velero", "name": "a"}, "status": map[string]any{"startTimestamp": at.Add(-2 * time.Hour).Format(time.RFC3339)}})
		// The suite's runs (not the engine's): applied again now; created later, run earlier; a tie.
		s.add(cluster, "clusterpolicyreport", suiteRun("conformance", now.Add(-72*time.Hour), [3]any{"FND-G01", "pass", now.Add(-time.Hour)}, [3]any{"FND-G02", "pass", time.Time{}}, [3]any{"FND-G01", "fail", now}))
		s.add(cluster, "clusterpolicyreport", suiteRun("conformance-run-1", now.Add(-3*time.Hour), [3]any{"FND-G01", "pass", now.Add(-3 * time.Hour)}, [3]any{"FND-G03", "fail", now.Add(-3 * time.Hour)}))
		s.add(cluster, "clusterpolicyreport", suiteRun("a-run", now.Add(-5*time.Hour), [3]any{"FND-G09", "fail", now}))
		s.add(cluster, "clusterpolicyreport", policyReport("ClusterPolicyReport", "someone-else", "catalyst-conformance", "FND-G03", "pass", now)) // not the suite's report: not read
	}
	setup("c1", cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh", own: true})
	setup("c2", c)
	src := sensorSource{cluster: "c1", last: map[string]time.Time{"fresh": now.Add(-time.Hour), "old": now.Add(-30 * time.Hour)}[c.reports]}
	if c.own {
		src.cluster = "c2"
	}
	if c.reports == "not-listed" {
		src.unknown = "the stream is not read"
	}
	resolver := compliance.NewCacheResolver(s)
	rm := compliance.NewReadModel(nil, resolver, adapters.PolicyReport{}).ReadModelsFrom(s).RuntimeFrom(src)
	resolver.ModelsFrom(rm.Model)             // as the handler wires it: the machine reports' deadlines read the region's model
	for _, cl := range []string{"c1", "c2"} { // the events reach the read model whatever the cache: c2's finding is left out, never lost
		rep := policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "fail", now)
		rm.Apply(k8scache.Event{Cluster: cl, Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: rep}, At: now})
	}
	stream := compliance.NewStream(8)
	enforce := map[string]string{"signed-images": "enforce", "sbom-attached": "enforce"} // c1's engine: every policy in enforce, those only c2's model names too
	for _, ch := range sampleModel(t)["spec"].(map[string]any)["checks"].([]any) {
		enforce[ch.(map[string]any)["id"].(string)] = "enforce"
	}
	r := chi.NewRouter()
	compliance.Register(r, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm, Stream: stream, Clusters: func() []string { return []string{"c1", "c2"} },
			Modes: func() map[string]string { return enforce }}, true
	}})
	return rig{router: r, store: s, stream: stream, model: rm}
}

func (g rig) get(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	g.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance"+path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: HTTP %d, body %q: %v", path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

// row returns the item of a list whose field has the value.
func row(items any, field, value string) map[string]any {
	list, _ := items.([]any)
	for _, it := range list {
		if m, _ := it.(map[string]any); m[field] == value {
			return m
		}
	}
	return nil
}

// TestEveryAnswerOfRegionsAndProducers runs every cell through route R18 and
// routes R1 to R5, unfiltered and filtered to c2, and holds each answer to
// the decision tables: a region or a producer is a value only when its facts
// are, and a region left out of the figures is named with its reason, never
// counted as empty.
func TestEveryAnswerOfRegionsAndProducers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second) // a report holds whole seconds
	for _, c := range cells() {
		g := newRig(t, c, now)
		regionState, regionReason := decide(regionTable, c, "")
		if regionState == "not-known" && regionReason == "" {
			regionReason = notListedReason(c)
		}
		code, body := g.get(t, "/clusters")
		r2 := row(body["items"], "cluster", "c2")
		if code != http.StatusOK || r2 == nil {
			t.Fatalf("%s: R18 HTTP %d %v", c, code, body)
		}
		if r2["state"] != regionState || r2["reason"] != regionReason {
			t.Errorf("%s: R18 region %q %q, want %q %q", c, r2["state"], r2["reason"], regionState, regionReason)
		}
		for _, p := range []string{"engine", "scanner", "sensor", "backup", "machines"} {
			pr := row(r2["producers"], "producer", p)
			state, reason := decide(producerTable, c, p)
			if pr["state"] != state || pr["reason"] != reason {
				t.Errorf("%s: %s %q %q, want %q %q", c, p, pr["state"], pr["reason"], state, reason)
			}
			read := c.held && c.workloadListed && c.workload != "absent"
			wantVersion, wantReady := "", any(nil)
			if read {
				wantVersion, wantReady = images[p][1], c.workload == "ready"
			}
			if pr["version"] != wantVersion || pr["ready"] != wantReady {
				t.Errorf("%s: %s version %v ready %v, want %q %v", c, p, pr["version"], pr["ready"], wantVersion, wantReady)
			}
			// The last report: the newest report of the producer (the sensor: its newest event), by value.
			wantLast := any(nil)
			if at, ok := map[string]time.Time{"fresh": now.Add(-time.Hour), "old": now.Add(-30 * time.Hour)}[c.reports]; ok && c.held && (p != "sensor" || c.own) {
				if p == "machines" {
					at = at.Add(-machineLag)
				}
				wantLast = at.Format(time.RFC3339)
			}
			if pr["lastReport"] != wantLast {
				t.Errorf("%s: %s lastReport %v, want %v", c, p, pr["lastReport"], wantLast)
			}
		}
		conf, _ := r2["conformance"].(map[string]any)
		state, reason := decide(conformanceTable, c, "")
		if conf["state"] != state || conf["reason"] != reason || conf["group"] != "Platform conformance" {
			t.Errorf("%s: conformance %q %q %v, want %q %q", c, conf["state"], conf["reason"], conf["group"], state, reason)
		}
		wantCounts, wantResults := any(nil), any(nil)
		if state == "reporting" {
			wantCounts = map[string]any{"pass": 1.0, "fail": 1.0, "warn": 0.0, "na": 0.0, "waived": 0.0, "exempt": 0.0, "notMeasured": 0.0}
			wantResults = []any{result("FND-G01", "fail", now), result("FND-G02", "pass", now.Add(-72*time.Hour))} // newest run, worst first, FND-G02 dated by its report
		}
		if !reflect.DeepEqual(conf["counts"], wantCounts) || !reflect.DeepEqual(conf["results"], wantResults) {
			t.Errorf("%s: conformance counts %v results %v, want %v %v", c, conf["counts"], conf["results"], wantCounts, wantResults)
		}
		if r2["lockViolations"] != nil || r2["lockReason"] != compliance.ReasonLockNotPublished {
			t.Errorf("%s: lock violations %v %q, want null and the reason", c, r2["lockViolations"], r2["lockReason"])
		}
		wantExemptions := any(nil) // the model's one exemption, by value, only with a model in a listed cache
		if regionState == "delivered" {
			wantExemptions = []any{map[string]any{"namespace": "kube-system", "checks": []any{"*"}, "reason": "Cluster system namespace owned by the Kubernetes distribution.", "owner": "sovereign-admin"}}
		}
		if !reflect.DeepEqual(r2["exemptions"], wantExemptions) {
			t.Errorf("%s: exemptions %v, want %v", c, r2["exemptions"], wantExemptions)
		}

		// Routes R1 to R5. Unfiltered: the figures of c1 and, when delivered, c2; c2 named with its answer.
		wantRegions := []any{map[string]any{"cluster": "c1", "state": "delivered", "reason": ""}, map[string]any{"cluster": "c2", "state": regionState, "reason": regionReason}}
		delivered := regionState == "delivered"
		for _, path := range []string{"/posture", "/checks", "/findings", "/subjects"} {
			code, body := g.get(t, path)
			if code != http.StatusOK || !reflect.DeepEqual(body["regions"], wantRegions) {
				t.Errorf("%s: GET %s HTTP %d regions %v, want 200 and %v", c, path, code, body["regions"], wantRegions)
			}
		}
		// R2's mode is read from the request cluster's engine only (c1, every policy in enforce): a row of c2,
		// or one that sums a subject of c2, has none, with the reason; a workload of c1 keeps c1's.
		for path, want := range map[string]any{"/checks?region=c1": "enforce", "/checks?scope=workload&scopeId=c1/acme/Deployment/web": "enforce",
			"/checks": map[bool]any{false: "enforce"}[delivered], "/checks?region=c2": nil} {
			code, body := g.get(t, path)
			items, _ := body["items"].([]any)
			if code == http.StatusOK && len(items) == 0 {
				t.Errorf("%s: GET %s lists no check", c, path)
			}
			for _, it := range items {
				m := it.(map[string]any)
				if reason := map[bool]any{true: "the mode of the engine of region c2 is not read here"}[want == nil]; m["mode"] != want || m["modeReason"] != reason {
					t.Errorf("%s: GET %s %s mode %v %v, want %v %v", c, path, m["id"], m["mode"], m["modeReason"], want, reason)
				}
			}
		}
		_, posture := g.get(t, "/posture")
		if want := 1.0 + map[bool]float64{true: 1}[delivered]; posture["subjects"] != want {
			t.Errorf("%s: R1 subjects %v, want %v", c, posture["subjects"], want)
		}
		_, subjects := g.get(t, "/subjects")
		if items, _ := subjects["items"].([]any); float64(len(items)) != posture["subjects"] {
			t.Errorf("%s: R4 lists %d subjects, want c2's only when delivered", c, len(items))
		}
		// Filtered to c2, and R5 on c2: its figures, or 503 with the reason.
		wantCode, wantError := http.StatusOK, ""
		switch {
		case regionState == "not-delivered":
			wantCode, wantError = http.StatusServiceUnavailable, "region-not-delivered"
		case regionReason == "model not loaded":
			wantCode, wantError = http.StatusServiceUnavailable, "model-not-loaded"
		case regionState == "not-known":
			wantCode, wantError = http.StatusServiceUnavailable, "region-not-known"
		}
		for _, path := range []string{"/posture?region=c2", "/checks?region=c2", "/findings?region=c2", "/subjects?region=c2", "/subjects/c2/acme/Deployment/web", "/subjects?scope=namespace&scopeId=c2/acme"} {
			code, body := g.get(t, path)
			if code != wantCode || body["error"] != map[bool]any{true: wantError}[wantError != ""] { // no error field on 200, the exact code on 503
				t.Errorf("%s: GET %s HTTP %d %v, want %d %q", c, path, code, body, wantCode, wantError)
			}
			if wantError != "" && wantError != "model-not-loaded" && body["detail"] != "Region c2: "+regionReason {
				t.Errorf("%s: GET %s detail %q, want the region's reason", c, path, body["detail"])
			}
		}
		// A namespace names its cluster: one of c1 that holds no subject is not found whatever c2's answer.
		if code, body := g.get(t, "/subjects?scope=namespace&scopeId=c1/absent"); code != http.StatusNotFound || body["error"] != "scope-not-found" {
			t.Errorf("%s: a namespace of c1 without a subject: HTTP %d %v, want 404", c, code, body)
		}
	}
}

// laterModel is the sample model at 1.1.0, as in a staggered upgrade, with two
// checks more: signed-images on the axis reliability, which both hold, and
// sbom-attached on the axis supply, in the group supply, which only it holds.
func laterModel(t *testing.T) map[string]any {
	later := sampleModel(t)
	later["metadata"].(map[string]any)["resourceVersion"] = "2"
	spec := later["spec"].(map[string]any)
	spec["version"] = "1.1.0"
	spec["groups"] = append(spec["groups"].([]any), map[string]any{"id": "supply", "title": "Supply chain", "weight": 2})
	spec["axes"] = append(spec["axes"].([]any), map[string]any{"id": "supply", "title": "Supply chain", "group": "supply", "type": "checks", "naText": "No image in view."})
	for _, c := range [][2]string{{"signed-images", "reliability"}, {"sbom-attached", "supply"}} {
		spec["checks"] = append(spec["checks"].([]any), map[string]any{"id": c[0], "title": c[0], "source": "kyverno", "axis": c[1], "severity": "high",
			"ownerSide": "organization", "valuesKey": c[0], "description": c[0], "remediation": "Make " + c[0] + " hold for every workload."})
	}
	return later
}

// machineModel is the sample model with the axis vulnerabilities and the two
// checks of the machine reports, as the chart's model lists them: the read
// model keeps a machine finding only when its region's model has its source.
func machineModel(t *testing.T) map[string]any {
	m := sampleModel(t)
	m["metadata"].(map[string]any)["resourceVersion"] = "3" // the read model loads each resourceVersion once
	spec := m["spec"].(map[string]any)
	spec["axes"] = append(spec["axes"].([]any), map[string]any{"id": "vulnerabilities", "title": "Vulnerabilities", "group": "security", "type": "checks", "naText": "No Machine in view."})
	for id, severity := range map[string]string{compliance.CheckMachineVulnerabilityCritical: "critical", compliance.CheckMachineVulnerabilityHigh: "high"} {
		spec["checks"] = append(spec["checks"].([]any), map[string]any{"id": id, "title": id, "source": "machine-vulnerability", "axis": "vulnerabilities", "severity": severity,
			"ownerSide": "organization", "description": id, "remediation": "Upgrade the package."})
	}
	return m
}

// useMachineModel stores machineModel as c1's model and applies it.
func (g *rig) useMachineModel(t *testing.T, at time.Time) {
	o := &unstructured.Unstructured{Object: machineModel(t)}
	if _, err := compliance.LoadModel(o); err != nil {
		t.Fatal(err)
	}
	g.store.objs["c1"]["compliancemodel"] = []*unstructured.Unstructured{o}
	g.model.Apply(k8scache.Event{Cluster: "c1", Kind: k8scache.KindComplianceModel, Type: k8scache.EventModified, Object: o, At: at})
}

// resultKeys are the keys of a count of route R1 or R2 by the result of a finding row.
var resultKeys = map[string]string{"pass": "pass", "fail": "fail", "warn": "warn", "na": "na", "waived": "waived", "exempt": "exempt", "not-measured": "notMeasured"}

// TestRegionFiguresSumToTheSovereign — the figures of check CMP-G24 through
// the real routes, for two regions on one model and for two regions on
// different models (c1 on 1.0.0; c2 on 1.1.0, which holds signed-images and
// sbom-attached more): the Sovereign's view is the union of its regions'
// models. For each axis, num and den of R1 with region= of each region sum to
// the unfiltered ones, as do R1's counts and, for every check, R2's counts,
// R3's rows and R5's findings over R4's subjects, which R4's rows sum too. A
// check or an axis only c2's model holds is a row of the unfiltered view that
// speaks for one region of two, c1's figure not known with its reason; the
// filter of c1 refuses it and that of c2 reads it. The comparison of R1 is
// the Sovereign's whatever the filter.
func TestRegionFiguresSumToTheSovereign(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name  string
		later bool
	}{{"one model", false}, {"two models", true}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t, cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh", own: true}, now)
			apply := func(o map[string]any) {
				g.model.Apply(k8scache.Event{Cluster: "c2", Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: o}, At: now})
			}
			more := named(policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "forbid-nodeport-service", "pass", now), "other")
			more["results"].([]any)[0].(map[string]any)["resources"] = []any{map[string]any{"kind": "Deployment", "namespace": "shop", "name": "cart"}}
			apply(more)
			if tc.later {
				g.store.objs["c2"]["compliancemodel"] = []*unstructured.Unstructured{{Object: laterModel(t)}}
				for _, c := range []string{"signed-images", "sbom-attached"} {
					apply(named(policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", c, "fail", now), c))
				}
			}
			get := func(path string, want int) map[string]any {
				code, body := g.get(t, path)
				if code != want {
					t.Fatalf("GET %s: HTTP %d %v, want %d", path, code, body, want)
				}
				return body
			}
			add := func(sum map[string]float64, m any) {
				for k, v := range m.(map[string]any) {
					sum[k] += v.(float64)
				}
			}
			// The speaksFor of a check or an axis only c2's model holds; nil when both hold it.
			speaks := func(holdsC1, holdsC2 bool, what string) any {
				if holdsC1 && holdsC2 {
					return nil
				}
				return map[string]any{"regions": 1.0, "of": 2.0, "notHeld": []any{map[string]any{"cluster": "c1", "state": "not-known",
					"reason": "this region's model (version 1.0.0) does not hold this " + what}}}
			}

			// R1: num, den, subjects and not measured of every axis, and the counts.
			axes := func(body map[string]any) map[string][4]float64 {
				out := map[string][4]float64{}
				for _, a := range body["axes"].([]any) {
					m := a.(map[string]any)
					out[m["id"].(string)] = [4]float64{m["num"].(float64), m["den"].(float64), m["subjects"].(float64), m["notMeasured"].(float64)}
				}
				return out
			}
			whole := get("/posture", http.StatusOK)
			sumAxes, sumCounts, regionAxes := map[string][4]float64{}, map[string]float64{}, map[string]map[string][4]float64{}
			for _, region := range []string{"c1", "c2"} {
				part := get("/posture?region="+region, http.StatusOK)
				if part["cluster"] != region || !reflect.DeepEqual(part["comparison"], whole["comparison"]) {
					t.Errorf("R1 region=%s: cluster %v comparison %v, want %s and the Sovereign's %v", region, part["cluster"], part["comparison"], region, whole["comparison"])
				}
				regionAxes[region] = axes(part)
				for id, a := range regionAxes[region] {
					sumAxes[id] = [4]float64{sumAxes[id][0] + a[0], sumAxes[id][1] + a[1], sumAxes[id][2] + a[2], sumAxes[id][3] + a[3]}
				}
				add(sumCounts, part["counts"])
			}
			wholeCounts := map[string]float64{}
			add(wholeCounts, whole["counts"])
			if got := axes(whole); !reflect.DeepEqual(got, sumAxes) || got["exposure"][1] == 0 || got["reliability"][1] == 0 || !reflect.DeepEqual(wholeCounts, sumCounts) {
				t.Errorf("R1 unfiltered axes %v counts %v; the regions sum to %v and %v; want equal, both regions counted", got, wholeCounts, sumAxes, sumCounts)
			}
			for _, a := range whole["axes"].([]any) {
				m := a.(map[string]any)
				_, c1 := regionAxes["c1"][m["id"].(string)]
				if _, c2 := regionAxes["c2"][m["id"].(string)]; !reflect.DeepEqual(m["speaksFor"], speaks(c1, c2, "axis")) {
					t.Errorf("R1 axis %s speaks for %v, want %v", m["id"], m["speaksFor"], speaks(c1, c2, "axis"))
				}
			}

			// R2: the counts of every check; R3's rows and R5's findings by check.
			checks := func(path string) (map[string]map[string]any, []string) {
				out, ids := map[string]map[string]any{}, []string{}
				for _, it := range get(path, http.StatusOK)["items"].([]any) {
					m := it.(map[string]any)
					out[m["id"].(string)], ids = m, append(ids, m["id"].(string))
				}
				return out, ids
			}
			all, ids := checks("/checks")
			c1, _ := checks("/checks?region=c1")
			c2, _ := checks("/checks?region=c2")
			// R3's rows by check, and R5's findings of every subject of R4 by check and result.
			byCheck := func(path string) map[string]float64 {
				out := map[string]float64{}
				for _, it := range get(path, http.StatusOK)["items"].([]any) {
					out[it.(map[string]any)["check"].(string)]++
				}
				return out
			}
			f, f1, f2 := byCheck("/findings?limit=500"), byCheck("/findings?limit=500&region=c1"), byCheck("/findings?limit=500&region=c2")
			tally := map[string]map[string]float64{}
			subjects := get("/subjects?limit=500", http.StatusOK)["items"].([]any)
			for _, it := range subjects {
				s := it.(map[string]any)["subject"].(map[string]any)
				ns := map[bool]string{true: "_", false: s["namespace"].(string)}[s["namespace"] == ""]
				for _, x := range get("/subjects/"+s["cluster"].(string)+"/"+ns+"/"+s["kind"].(string)+"/"+s["name"].(string), http.StatusOK)["findings"].([]any) {
					m := x.(map[string]any)
					if tally[m["check"].(string)] == nil {
						tally[m["check"].(string)] = map[string]float64{}
					}
					tally[m["check"].(string)][resultKeys[m["result"].(string)]]++
				}
			}
			for id, row := range all {
				got, sum, five := map[string]float64{}, map[string]float64{}, map[string]float64{}
				add(got, row["counts"])
				for _, region := range []map[string]map[string]any{c1, c2} {
					if r := region[id]; r != nil {
						add(sum, r["counts"])
						if r["speaksFor"] != nil {
							t.Errorf("R2 filtered to one region: the check %s speaks for %v, want null", id, r["speaksFor"])
						}
					}
				}
				for k := range got {
					five[k] = tally[id][k]
				}
				if !reflect.DeepEqual(got, sum) || !reflect.DeepEqual(got, five) || f[id] == 0 || f[id] != f1[id]+f2[id] {
					t.Errorf("R2 check %s: counts %v; the regions sum to %v, R5 tallies %v; R3 rows %v, the regions' %v and %v; want equal", id, got, sum, five, f[id], f1[id], f2[id])
				}
				if want := speaks(c1[id] != nil, c2[id] != nil, "check"); !reflect.DeepEqual(row["speaksFor"], want) {
					t.Errorf("R2 check %s speaks for %v, want %v", id, row["speaksFor"], want)
				}
			}
			if a, b, w := len(get("/subjects?limit=500&region=c1", http.StatusOK)["items"].([]any)), len(get("/subjects?limit=500&region=c2", http.StatusOK)["items"].([]any)), len(subjects); a+b != w || a == 0 || b == 0 {
				t.Errorf("R4: the regions give %d and %d subjects, unfiltered %d", a, b, w)
			}
			if !tc.later {
				// One order over both regions, paged, by name descending (region, kind, namespace, name): c2 shop/cart, c2 acme/web, c1 acme/web.
				var order []string
				for cursor, n := "", 0; n < 4; n++ {
					page := get("/subjects?sort=-name&limit=1&cursor="+cursor, http.StatusOK)
					for _, it := range page["items"].([]any) {
						s := it.(map[string]any)["subject"].(map[string]any)
						order = append(order, s["cluster"].(string)+"/"+s["name"].(string))
					}
					if cursor = page["nextCursor"].(string); cursor == "" {
						break
					}
				}
				if want := []string{"c2/cart", "c2/web", "c1/web"}; !reflect.DeepEqual(order, want) {
					t.Errorf("R4 by name descending, a page of one at a time: %v, want %v", order, want)
				}
				if body := get("/posture?region=c3", http.StatusBadRequest); body["parameter"] != "region" {
					t.Errorf("a region of no cluster of the request: %v, want 400 on region", body)
				}
				return
			}
			// The checks and the axis only c2's model holds: rows of the Sovereign after c1's, in c2's order.
			if whole["modelVersion"] != "1.0.0,1.1.0" || len(ids) < 2 || ids[len(ids)-2] != "signed-images" || ids[len(ids)-1] != "sbom-attached" ||
				all["sbom-attached"]["counts"].(map[string]any)["fail"] != 1.0 || axes(whole)["supply"][1] == 0 {
				t.Errorf("model %v, R2 in the order %v, sbom-attached %v, supply %v: want 1.0.0,1.1.0, c2's two checks last, each one fail, the axis supply counted",
					whole["modelVersion"], ids, all["sbom-attached"]["counts"], axes(whole)["supply"])
			}
			// Rule 5 over the union of the groups: the group supply, of weight 2, only c2's model holds.
			total, n := map[string]float64{}, map[string]float64{}
			for _, a := range whole["axes"].([]any) {
				if m := a.(map[string]any); m["value"] != nil {
					total[m["group"].(string)], n[m["group"].(string)] = total[m["group"].(string)]+m["value"].(float64), n[m["group"].(string)]+1
				}
			}
			sum, weights := 0.0, 0.0
			for g, w := range map[string]float64{"run": 1, "security": 1, "supply": 2} {
				if n[g] > 0 {
					sum, weights = sum+w*total[g]/n[g], weights+w
				}
			}
			if n["supply"] == 0 || whole["overall"] != math.Round(sum/weights) {
				t.Errorf("R1 overall %v over the axes, want %v: every group of the union weighed", whole["overall"], math.Round(sum/weights))
			}
			if _, ids := checks("/checks?axis=supply"); !reflect.DeepEqual(ids, []string{"sbom-attached"}) {
				t.Errorf("R2 on the axis only c2's model holds: %v, want [sbom-attached]", ids)
			}
			for _, path := range []string{"/findings?limit=500&check=sbom-attached", "/findings?limit=500&axis=supply"} {
				if body := get(path, http.StatusOK); float64(len(body["items"].([]any))) != f2["sbom-attached"] {
					t.Errorf("GET %s: %v, want c2's rows of sbom-attached", path, body)
				}
			}
			for path, param := range map[string]string{"/checks?region=c1&axis=supply": "axis", "/findings?region=c1&axis=supply": "axis", "/findings?region=c1&check=sbom-attached": "check"} {
				if body := get(path, http.StatusBadRequest); body["parameter"] != param {
					t.Errorf("GET %s: %v, want 400 on %s", path, body, param)
				}
			}
		})
	}
}

// TestAMeasureAxisMeasuresOnlyTheRegionsWhoseModelHoldsIt — a region whose
// model does not hold an axis of type measure gives the measure none of its
// subjects: its figure is not known (speaksFor), never measured.
func TestAMeasureAxisMeasuresOnlyTheRegionsWhoseModelHoldsIt(t *testing.T) {
	runtime := compliance.Axis{ID: "runtime", Group: "security", Type: compliance.AxisTypeMeasure, Measure: compliance.MeasureRuntimeClean}
	holds, lacks := &compliance.Model{Version: "1.1.0", Axes: []compliance.Axis{runtime}}, &compliance.Model{Version: "1.0.0"}
	web := compliance.Subject{Key: compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "web"}}
	cart := compliance.Subject{Key: compliance.SubjectKey{Cluster: "c2", Namespace: "shop", Kind: "Deployment", Name: "cart"}}
	var measured []compliance.Subject
	parts := []compliance.ScorePart{{Model: lacks, Subjects: []compliance.Subject{web}}, {Model: holds, Subjects: []compliance.Subject{cart}}}
	compliance.ScopePostureOver(holds, compliance.ScopeSovereign, "", "c1", parts, func(_ string, ss []compliance.Subject) compliance.MeasureValue {
		measured = ss
		return compliance.MeasureValue{}
	})
	if !reflect.DeepEqual(measured, []compliance.Subject{cart}) {
		t.Errorf("the measure of the axis runtime got %v, want only c2's %v: c1's model does not hold the axis", measured, cart)
	}
}

// TestAStaleProducerIsPushed — R18 sets the stream to send one change frame of
// kind producer naming the Sovereign at the instant a producer turns stale and
// not before; it moves an instant an earlier read set and drops that of a
// region where no producer reports (a producer stale already sets nothing).
func TestAStaleProducerIsPushed(t *testing.T) {
	now := time.Now().UTC()
	g := newRig(t, cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "old", own: false}, now)
	frames, stop := g.stream.Subscribe("c1", "c2")
	defer stop()
	// The engine of c1 last reported 24 hours ago less 1.5 seconds (a report time has whole
	// seconds: 0.5 to 1.5 seconds before it turns stale); its other producers an hour ago;
	// every producer of c2 30 hours ago, and c2 holds no machine report (the machine
	// controller is silent only after 36 hours: a report 30 hours old would keep it reporting).
	g.store.objs["c1"]["policyreport"], g.store.objs["c1"]["clusterpolicyreport"] = nil, nil
	var kept []*unstructured.Unstructured
	for _, o := range g.store.objs["c2"]["policyreport"] {
		if !strings.HasPrefix(o.GetName(), "machine-") {
			kept = append(kept, o)
		}
	}
	g.store.objs["c2"]["policyreport"] = kept
	g.store.add("c1", "policyreport", policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "pass", now.Add(-compliance.ProducerSilentAfter+1500*time.Millisecond)))
	// The instants an earlier read set, before the producers reported again: 0.3 seconds from now.
	soon := time.Now().Add(300 * time.Millisecond)
	g.stream.Wake("c1", soon, time.Now())
	g.stream.Wake("c2", soon, time.Now())
	read := time.Now()
	if code, _ := g.get(t, "/clusters"); code != http.StatusOK {
		t.Fatalf("R18: HTTP %d", code)
	}
	var got []string
	var first time.Duration
	wait := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case f := <-frames:
			if len(got) == 0 {
				first, wait = time.Since(read), time.After(time.Second) // one more second for any other frame
			}
			got = append(got, string(f.Data[strings.Index(string(f.Data), ",")+1:])) // without the sequence number
			continue
		case <-wait:
		}
		break
	}
	want := []string{`"cluster":"c1","scopes":[{"scope":"sovereign","id":""}],"kinds":["producer"]}`}
	if !reflect.DeepEqual(got, want) || first < 500*time.Millisecond {
		t.Fatalf("frames %q, the first after %s; want only one of kind producer for c1, when its engine turned stale (0.5 s or later), none at the instants R18 moved or dropped", got, first)
	}
}

// TestTheMachineProducerIsItsReportWriter holds the producer of the machine
// controller to the Deployment that writes its reports. The inventory
// Deployment carries the same app.kubernetes.io/name label (its component is
// inventory, not operations), sorts before it and is not ready: it decides
// neither the state, the readiness nor the version of the producer. The last
// report is the newest report of the controller in either case.
func TestTheMachineProducerIsItsReportWriter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	all := cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh", own: true}
	for _, tc := range []struct {
		name          string
		writer        bool
		state, reason string
		version       string
		ready         any
	}{
		{"the writer ready, the inventory not", true, "reporting", "", "v0.4.0", true},
		{"only the inventory", false, "not-reporting", "The machine controller is not installed in this region", "", nil},
	} {
		g := newRig(t, all, now)
		if !tc.writer {
			var kept []*unstructured.Unstructured
			for _, o := range g.store.objs["c2"]["deployment"] {
				if o.GetName() != "machine-controller-operations" {
					kept = append(kept, o)
				}
			}
			g.store.objs["c2"]["deployment"] = kept
		}
		inventory := workload("machines", false)
		inventory["metadata"].(map[string]any)["name"] = "machine-controller-inventory"
		inventory["metadata"].(map[string]any)["labels"] = map[string]any{"app.kubernetes.io/name": "bp-machine-operations", "app.kubernetes.io/component": "inventory"}
		inventory["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["image"] = "harbor.example:5000/proxy/machines:v9.9.9"
		g.store.add("c2", "deployment", inventory)
		code, body := g.get(t, "/clusters")
		pr := row(row(body["items"], "cluster", "c2")["producers"], "producer", "machines")
		if code != http.StatusOK || pr == nil {
			t.Fatalf("%s: R18 HTTP %d %v", tc.name, code, body)
		}
		if pr["state"] != tc.state || pr["reason"] != tc.reason || pr["version"] != tc.version || pr["ready"] != tc.ready {
			t.Errorf("%s: machines %q %q version %v ready %v, want %q %q %q %v", tc.name, pr["state"], pr["reason"], pr["version"], pr["ready"], tc.state, tc.reason, tc.version, tc.ready)
		}
		if want := now.Add(-time.Hour - machineLag).Format(time.RFC3339); pr["lastReport"] != want {
			t.Errorf("%s: machines lastReport %v, want %v", tc.name, pr["lastReport"], want)
		}
	}
}

// TestTheMachinesProducerIsStaleAfter36Hours holds the silence of the machine
// controller, which reports once a day: a last report 25 hours old is not
// silence (the other producers' 24 hours would call it so), 37 hours is.
func TestTheMachinesProducerIsStaleAfter36Hours(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		age           time.Duration
		state, reason string
	}{
		{25 * time.Hour, "reporting", ""},
		{37 * time.Hour, "stale", "The machine controller has not reported in 36 hours"},
	} {
		g := newRig(t, cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "none", own: true}, now)
		g.store.add("c2", "policyreport", machineReport("machine-m1-vulnerability", now.Add(-tc.age)))
		code, body := g.get(t, "/clusters")
		pr := row(row(body["items"], "cluster", "c2")["producers"], "producer", "machines")
		if code != http.StatusOK || pr == nil {
			t.Fatalf("%s: R18 HTTP %d %v", tc.age, code, body)
		}
		if want := now.Add(-tc.age).Format(time.RFC3339); pr["state"] != tc.state || pr["reason"] != tc.reason || pr["lastReport"] != want {
			t.Errorf("%s: machines %q %q lastReport %v, want %q %q %v", tc.age, pr["state"], pr["reason"], pr["lastReport"], tc.state, tc.reason, want)
		}
	}
}

// vulnRow is one vulnerability result fail of a machine report, fixable,
// published at published, with the exposure it names ("" names none).
func vulnRow(id, severity, exposure string, published, at time.Time) any {
	p := map[string]any{"installedVersion": "1", "fixedVersion": "2", "publishedAt": published.Format(time.RFC3339)}
	if exposure != "" {
		p["exposure"] = exposure
	}
	return map[string]any{"policy": id, "rule": "openssl", "result": "fail", "severity": severity, "source": "machine-vulnerability",
		"properties": p, "timestamp": map[string]any{"seconds": at.Unix(), "nanos": int64(0)}}
}

// TestAMachineReportReachesItsRow sends machine reports through the read model
// to the rows of their Machines (route R5). Rule E gives a Machine the exposure
// other; m3's report names production (m1 is the Machine of the rig's stored
// report), which its row shows, and rule V counts
// its results by value. m2's result names no exposure: it is judged by the
// internet deadline (7 days: 10 days old is overdue, by other's 30 it is not)
// and its row keeps other.
func TestAMachineReportReachesItsRow(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	g := newRig(t, cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "none", own: true}, now)
	g.useMachineModel(t, now)
	at, days := now.Add(-2*time.Hour), func(n int) time.Time { return now.AddDate(0, 0, -n) }
	for machine, rows := range map[string][]any{
		"m3": {vulnRow("CVE-2026-0001", "critical", "production", days(20), at), vulnRow("CVE-2026-0002", "high", "other", days(10), at)},
		"m2": {vulnRow("CVE-2026-0003", "critical", "", days(10), at)},
	} {
		rep := machineReport("machine-"+machine+"-vulnerability", at)
		rep["scope"].(map[string]any)["name"], rep["results"] = machine, rows
		g.model.Apply(k8scache.Event{Cluster: "c1", Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: rep}, At: now})
	}
	for _, tc := range []struct {
		machine, exposure string
		vulns             map[string]any
	}{
		{"m3", "production", map[string]any{"critical": 1.0, "high": 1.0, "criticalOverdue": 1.0, "fixable": 2.0, "scanned": true}},
		{"m2", "other", map[string]any{"critical": 1.0, "high": 0.0, "criticalOverdue": 1.0, "fixable": 1.0, "scanned": true}},
	} {
		code, body := g.get(t, "/subjects/c1/acme/Machine/"+tc.machine)
		s, _ := body["subject"].(map[string]any)
		if code != http.StatusOK || s == nil {
			t.Fatalf("%s: R5 HTTP %d %v", tc.machine, code, body)
		}
		if s["exposure"] != tc.exposure || !reflect.DeepEqual(s["vulnerabilities"], tc.vulns) {
			t.Errorf("%s: exposure %v vulnerabilities %v, want %s %v", tc.machine, s["exposure"], s["vulnerabilities"], tc.exposure, tc.vulns)
		}
	}
}

// TestAModelEventKeepsWhenAMachineWasObserved applies a machine report, then
// a model event an hour later, which applies the report again from the store:
// the Machine's findings keep the time of the report's results, never the
// time an event carries.
func TestAModelEventKeepsWhenAMachineWasObserved(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	g := newRig(t, cell{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "none", own: true}, now)
	g.useMachineModel(t, now)
	observed := now.Add(-time.Hour - machineLag)
	rep := &unstructured.Unstructured{Object: machineReport("machine-m1-vulnerability", observed)}
	g.store.objs["c1"]["policyreport"] = append(g.store.objs["c1"]["policyreport"], rep)
	k := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Machine", Name: "m1"}
	for _, ev := range []k8scache.Event{
		{Cluster: "c1", Kind: "policyreport", Type: k8scache.EventAdded, Object: rep, At: now},
		{Cluster: "c1", Kind: k8scache.KindComplianceModel, Type: k8scache.EventModified, Object: g.store.objs["c1"]["compliancemodel"][0], At: now.Add(time.Hour)},
	} {
		g.model.Apply(ev)
		if sv, ok := g.model.Subject(k); !ok || !sv.UpdatedAt.Equal(observed) {
			t.Errorf("after the %s event: Machine m1 held %v, observed at %v, want %v", ev.Kind, ok, sv.UpdatedAt, observed)
		}
	}
}

// TestTheChartNamesTheMachineReportWriter reads the Deployment of the machine
// controller's operations controllers, which write the reports of the
// Machines, from its chart: the producer finds it by that name.
func TestTheChartNamesTheMachineReportWriter(t *testing.T) {
	b, err := os.ReadFile("../../../../../../platform/machine-operations/chart/templates/deployment-operations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var name string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "  name: ") {
			name = strings.TrimPrefix(line, "  name: ")
			break
		}
	}
	if name != compliance.MachineReportWriter || !strings.Contains(string(b), "- --controllers=operations\n") {
		t.Fatalf("the chart's operations Deployment is named %q (want %q) or does not run the operations controllers", name, compliance.MachineReportWriter)
	}
}

// TestTheChartModelListsTheMachineChecks ties the five checks of the machine
// reports in the chart's model to the ids and sources the adapter writes: a
// renamed id or source on either side leaves the findings dropped.
func TestTheChartModelListsTheMachineChecks(t *testing.T) {
	b, err := os.ReadFile("../../../../../../platform/kyverno-policies/chart/model/checks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Checks []struct {
			ID     string `json:"id"`
			Source string `json:"source"`
		} `json:"checks"`
	}
	if err := yaml.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range file.Checks {
		if strings.HasPrefix(c.Source, "machine-") {
			got[c.ID] = c.Source
		}
	}
	want := map[string]string{
		compliance.CheckMachineHardening:             string(compliance.SourceMachineHardening),
		compliance.CheckMachineVulnerabilityCritical: string(compliance.SourceMachineVulnerability),
		compliance.CheckMachineVulnerabilityHigh:     string(compliance.SourceMachineVulnerability),
		compliance.CheckMachinePatch:                 string(compliance.SourceMachinePatch),
		compliance.CheckMachineTest:                  string(compliance.SourceMachineTest),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the chart's model lists the machine checks %v, the adapter writes %v", got, want)
	}
}
