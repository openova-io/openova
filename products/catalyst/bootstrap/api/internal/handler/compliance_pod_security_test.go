package handler

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// podSecurityGVR is the resource the namespace informer of the tests watches.
var podSecurityGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// hangLimit ends a wait of these tests for something that never comes. It is no
// measure of speed: a loaded machine takes many times as long as an idle one.
const hangLimit = 2 * time.Minute

// podSecurityNamespace is a namespace of org (none when org is empty) whose
// label pod-security.kubernetes.io/enforce is level.
func podSecurityNamespace(name, org, level string) *unstructured.Unstructured {
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}
	labels := map[string]string{"pod-security.kubernetes.io/enforce": level}
	if org != "" {
		labels["openova.io/organization"] = org
	}
	ns.SetLabels(labels)
	return ns
}

// namespaceFactory is a Factory of one cluster, with a buffer of buffer events
// per subscriber, whose namespace informer holds objs; it returns once every
// Added event of objs went out, so a subscriber that comes after sees none of
// them.
func namespaceFactory(t *testing.T, cluster string, buffer int, objs ...*unstructured.Unstructured) *k8scache.Factory {
	t.Helper()
	reg := k8scache.NewRegistry()
	if err := reg.Add(k8scache.Kind{Name: "namespace", GVR: podSecurityGVR}); err != nil {
		t.Fatal(err)
	}
	seed := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		seed = append(seed, o)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podSecurityGVR: "NamespaceList"}, seed...)
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger: quietComplianceLogger(), Registry: reg, EventBufferSize: buffer,
		Clusters: []k8scache.ClusterRef{{ID: cluster, DynamicClient: dyn}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	var mu sync.Mutex
	var seen uint64
	ch, unsub := f.Subscribe("probe", map[string]struct{}{"namespace": {}})
	t.Cleanup(unsub)
	go func() {
		for range ch {
			mu.Lock()
			seen++
			mu.Unlock()
		}
	}()
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, hangLimit, func() bool {
		held, _, err := f.List(cluster, "namespace", nil)
		mu.Lock()
		defer mu.Unlock()
		return err == nil && len(held) == len(objs) && seen+f.Dropped("probe") >= uint64(len(objs))
	})
	return f
}

// podSecurityFinding is the finding of pod security the read model of c shows
// of the namespace name, and false when it shows none.
func podSecurityFinding(c *ComplianceHandler, cluster, name string) (compliance.Result, string, bool) {
	v, ok := c.model.Subject(compliance.SubjectKey{Cluster: cluster, Kind: "Namespace", Name: name})
	if !ok {
		return "", "", false
	}
	for _, r := range v.Results {
		if r.Check == adapters.CheckNamespacePodSecurityEnforced {
			return r.Result, r.Finding.Message, true
		}
	}
	return "", "", false
}

// holdWatchLoop makes the next score the handler publishes after armed is set
// hold the watch loop until release closes; entered closes when it is held.
func holdWatchLoop(c *ComplianceHandler, seen func(Score)) (armed *atomic.Bool, entered, release chan struct{}) {
	armed, entered, release = new(atomic.Bool), make(chan struct{}), make(chan struct{})
	c.scored = func(_ string, s Score) {
		if seen != nil {
			seen(s)
		}
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	}
	return armed, entered, release
}

// startAndWait starts the aggregator and returns once it subscribed.
func startAndWait(t *testing.T, c *ComplianceHandler) {
	t.Helper()
	c.Start(context.Background())
	t.Cleanup(c.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), hangLimit)
	defer cancel()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
}

// The aggregator judges an Organization namespace on its pod security level
// (CMP-068) from what the cache holds when the watch starts, with no event:
// the namespaces were added before the aggregator subscribed
// (compliance.SweepNamespaces, whose tests hold the mechanism).
func TestCompliancePodSecurityWiring(t *testing.T) {
	const cluster = "region-a"
	f := namespaceFactory(t, cluster, 1,
		podSecurityNamespace("acme-prod", "acme", "privileged"),
		podSecurityNamespace("acme-dev", "acme", "restricted"),
		podSecurityNamespace("kube-system", "", "privileged"))
	var prodScores atomic.Int32
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f)
	loadTestModel(t, c, cluster, map[string]compliance.Source{adapters.CheckNamespacePodSecurityEnforced: compliance.SourceEvaluator})
	c.scored = func(_ string, s Score) {
		if s.ID == "namespace//acme-prod" {
			prodScores.Add(1)
		}
	}
	startAndWait(t, c)
	for name, want := range map[string]compliance.Result{"acme-prod": compliance.Fail, "acme-dev": compliance.Pass, "kube-system": ""} {
		if got, _, _ := podSecurityFinding(c, cluster, name); got != want {
			t.Fatalf("at start the namespace %s has the result %q; want %q", name, got, want)
		}
	}
	if got := prodScores.Load(); got != 1 {
		t.Fatalf("the sweep at start published %d scores of acme-prod; want 1", got)
	}
}

// While the watch loop is busy, a burst larger than any buffer arrives, as at
// the start of a new installation, when the evaluators publish every row once.
// Nothing of it may be lost: the evaluator row of an Application that no later
// event touches is shown, the deletion of a namespace closes its runtime
// finding (CMP-101) also when the namespace came back at once, and the newest
// of several events of one subject is the one that stays. Subjects arrive in the
// order of their first event, so once the score of the last one is published
// all the others were judged, or were lost: the test waits for that score.
func TestComplianceWatchLosesNoSubjectOfABurst(t *testing.T) {
	const cluster, check, burst = "region-a", "flux-managed", 200
	t.Setenv("SOVEREIGN_FQDN", "t99.omani.works")
	f := namespaceFactory(t, cluster, 4,
		podSecurityNamespace("acme-prod", "acme", "privileged"),
		podSecurityNamespace("acme-dev", "acme", "restricted"))
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f)
	loadTestModel(t, c, cluster, map[string]compliance.Source{
		adapters.CheckNamespacePodSecurityEnforced: compliance.SourceEvaluator, check: compliance.SourceEvaluator})
	c.runtime.Rules = func(string) *compliance.RuntimeRules {
		return &compliance.RuntimeRules{MinPriority: "warning", OpenDays: 7}
	}
	c.runtime.Synced = func() bool { return true }
	last, judged := "busy-"+strconv.Itoa(burst-1), make(chan struct{})
	lastJudged := sync.OnceFunc(func() { close(judged) })
	armed, entered, release := holdWatchLoop(c, func(s Score) {
		if s.ID == "deployment/acme-prod/"+last {
			lastJudged()
		}
	})
	startAndWait(t, c)
	c.runtime.Add(adapters.RuntimeEvent{Rule: "Read sensitive file untrusted", Priority: "warning", Time: time.Now(), Namespace: "acme-dev", Pod: "reader"})
	if fs := c.runtime.Findings(); len(fs) != 1 {
		t.Fatalf("runtime findings %+v; want one", fs)
	}
	namespace := func(typ k8scache.EventType, o *unstructured.Unstructured) {
		f.Publish(k8scache.Event{Cluster: cluster, Kind: "namespace", Type: typ, At: time.Now(), Object: o})
	}
	row := func(result, name string) {
		f.Publish(k8scache.Event{Cluster: cluster, Kind: k8scache.KindComplianceEvaluator, Type: k8scache.EventModified, At: time.Now(),
			Object: mkSyntheticReport(check, result, "Deployment", "acme-prod", name)})
	}
	rowOf := func(name string) compliance.Result {
		v, _ := c.model.Subject(compliance.SubjectKey{Cluster: cluster, Namespace: "acme-prod", Kind: "Deployment", Name: name})
		for _, r := range v.Results {
			if r.Check == check {
				return r.Result
			}
		}
		return ""
	}

	armed.Store(true)
	namespace(k8scache.EventModified, podSecurityNamespace("acme-prod", "acme", "restricted"))
	select {
	case <-entered:
	case <-time.After(hangLimit):
		t.Fatal("the watch loop never published the namespace acme-prod")
	}
	row("fail", "quiet")
	row("fail", "twice")
	namespace(k8scache.EventDeleted, podSecurityNamespace("acme-dev", "acme", "restricted"))
	namespace(k8scache.EventAdded, podSecurityNamespace("acme-dev", "acme", "restricted"))
	row("pass", "twice")
	for i := range burst {
		row("pass", "busy-"+strconv.Itoa(i))
	}
	close(release)

	select {
	case <-judged:
	case <-time.After(hangLimit):
		t.Errorf("the watch loop never published %s, the last subject of the burst", last)
	}
	if got := rowOf("quiet"); got != compliance.Fail {
		t.Errorf("the row of the quiet Application has the result %q after the burst; want fail", got)
	}
	if got := rowOf("twice"); got != compliance.Pass {
		t.Errorf("the Application judged twice has the result %q; want pass, the newest", got)
	}
	for i := range burst {
		if got := rowOf("busy-" + strconv.Itoa(i)); got != compliance.Pass {
			t.Errorf("the row of busy-%d has the result %q; want pass", i, got)
			break
		}
	}
	if fs := c.runtime.Findings(); len(fs) != 0 {
		t.Errorf("runtime findings %+v; the deletion of the namespace closes them", fs)
	}
	if got, _, _ := podSecurityFinding(c, cluster, "acme-dev"); got != compliance.Pass {
		t.Errorf("the namespace that came back has the result %q; want pass", got)
	}
	if got := f.Dropped(compliance.AggregatorSubscriber); got != 0 {
		t.Errorf("the fan-out dropped %d events of the aggregator; want none", got)
	}
}
