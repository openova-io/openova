package handler

import (
	"context"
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
	waitFor(t, 5*time.Second, func() bool {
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

// The aggregator judges an Organization namespace on its pod security level
// (CMP-068) from what the cache holds when the watch starts, with no event:
// the namespaces were added before the aggregator subscribed. When the fanout
// drops an event of the aggregator, the watch loop re-reads the namespaces from
// the cache (compliance.NamespaceReread, whose tests hold the mechanism).
func TestCompliancePodSecurityWiring(t *testing.T) {
	const cluster = "region-a"
	f := namespaceFactory(t, cluster, 1,
		podSecurityNamespace("acme-prod", "acme", "privileged"),
		podSecurityNamespace("acme-dev", "acme", "restricted"),
		podSecurityNamespace("kube-system", "", "privileged"))
	checks := map[string]compliance.Source{adapters.CheckNamespacePodSecurityEnforced: compliance.SourceEvaluator}
	result := func(c *ComplianceHandler, name string) compliance.Result {
		r, _, _ := podSecurityFinding(c, cluster, name)
		return r
	}

	// A score written while armed holds the watch loop until release closes;
	// prodScores counts the scores of acme-prod the handler published.
	var armed atomic.Bool
	var prodScores atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f)
	loadTestModel(t, c, cluster, checks)
	c.scored = func(_ string, s Score) {
		if s.ID == "namespace//acme-prod" {
			prodScores.Add(1)
		}
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	}
	c.Start(context.Background())
	t.Cleanup(c.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]compliance.Result{"acme-prod": compliance.Fail, "acme-dev": compliance.Pass, "kube-system": ""} {
		if got := result(c, name); got != want {
			t.Fatalf("at start the namespace %s has the result %q; want %q", name, got, want)
		}
	}
	if got := prodScores.Load(); got != 1 {
		t.Fatalf("the re-read at start published %d scores of acme-prod; want 1", got)
	}

	// An event that says acme-prod is restricted holds the loop; the next two
	// overflow its buffer of one, so the first of them is dropped.
	armed.Store(true)
	f.Publish(k8scache.Event{Cluster: cluster, Kind: "namespace", Type: k8scache.EventModified, At: time.Now(), Object: podSecurityNamespace("acme-prod", "acme", "restricted")})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch loop never published the namespace acme-prod")
	}
	if got := result(c, "acme-prod"); got != compliance.Pass {
		t.Fatalf("the event left acme-prod with the result %q; want pass", got)
	}
	for range 2 {
		f.Publish(k8scache.Event{Cluster: cluster, Kind: "namespace", Type: k8scache.EventModified, At: time.Now(), Object: podSecurityNamespace("kube-system", "", "privileged")})
	}
	if f.Dropped(compliance.AggregatorSubscriber) == 0 {
		t.Fatal("the fanout dropped no event of the aggregator")
	}
	close(release)
	// The cache, which still holds acme-prod privileged, is judged again.
	waitFor(t, 5*time.Second, func() bool { return result(c, "acme-prod") == compliance.Fail })
	waitFor(t, 5*time.Second, func() bool { return prodScores.Load() == 3 }) // at start, the event, the re-read
}
