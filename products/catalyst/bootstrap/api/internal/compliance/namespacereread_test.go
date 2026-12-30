package compliance_test

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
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

// The sweep of the namespaces (CMP-068): the watch loop runs it once, when it
// starts, and it publishes only the namespaces whose finding changed.

const nsCluster = "region-a"

var nsGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// nsObject is a namespace of org (none when org is empty) whose label
// pod-security.kubernetes.io/enforce is level (no such label when level is
// empty).
func nsObject(name, org, level string) *unstructured.Unstructured {
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}
	labels := map[string]string{}
	if level != "" {
		labels["pod-security.kubernetes.io/enforce"] = level
	}
	if org != "" {
		labels["openova.io/organization"] = org
	}
	ns.SetLabels(labels)
	return ns
}

// nsRig is a Factory of one cluster whose namespace informer holds the
// namespaces the rig was made with, and a read model of pod security over it with
// a model whose one check is that of the namespaces. Its log has a line per
// publish of a sweep ("sweep <cluster> <names>", a withdrawn namespace with a
// leading "-").
type nsRig struct {
	f     *k8scache.Factory
	model *compliance.ReadModel
	at    time.Time
	log   []string
}

// newNSRig returns a rig whose Factory holds objs, once every Added event of
// objs went out: a consumer that subscribes now sees none of them.
func newNSRig(t *testing.T, objs ...*unstructured.Unstructured) *nsRig {
	t.Helper()
	reg := k8scache.NewRegistry()
	if err := reg.Add(k8scache.Kind{Name: "namespace", GVR: nsGVR}); err != nil {
		t.Fatal(err)
	}
	seed := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		seed = append(seed, o)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{nsGVR: "NamespaceList"}, seed...)
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: nsCluster, DynamicClient: dyn}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	var mu sync.Mutex
	var seen uint64
	probe, unsub := f.Subscribe("probe", map[string]struct{}{"namespace": {}})
	t.Cleanup(unsub)
	go func() {
		for range probe {
			mu.Lock()
			seen++
			mu.Unlock()
		}
	}()
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	nsWait(t, "the cache holds every namespace and their events went out", func() bool {
		held, _, err := f.List(nsCluster, "namespace", nil)
		mu.Lock()
		defer mu.Unlock()
		return err == nil && len(held) == len(objs) && seen+f.Dropped("probe") >= uint64(len(objs))
	})
	model := compliance.NewReadModel(func(string, ...any) {}, compliance.NewCacheResolver(f), adapters.PodSecurity{})
	if _, err := model.ApplyModel(k8scache.Event{Cluster: nsCluster, Kind: k8scache.KindComplianceModel, Type: k8scache.EventAdded, Object: nsModel()}); err != nil {
		t.Fatal(err)
	}
	return &nsRig{f: f, model: model, at: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)}
}

// nsModel is a compliance model whose one check is that of the pod security of
// the namespaces, from the evaluator.
func nsModel() *unstructured.Unstructured {
	id := adapters.CheckNamespacePodSecurityEnforced
	check := map[string]any{"id": id, "title": id, "source": string(compliance.SourceEvaluator), "axis": "all", "severity": "high",
		"ownerSide": "organization", "description": id, "remediation": "Fix what the check " + id + " names."}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": compliance.ModelAPIVersion, "kind": compliance.ModelKind,
		"metadata": map[string]any{"name": compliance.ModelObjectName},
		"spec": map[string]any{
			"version":         "0.1.0",
			"levels":          []any{map[string]any{"name": "L2", "min": int64(50)}, map[string]any{"name": "L1", "min": int64(0)}},
			"mandatoryCap":    map[string]any{"value": int64(100), "environmentTypes": []any{}},
			"severityWeights": map[string]any{"critical": int64(1), "high": int64(1), "medium": int64(1), "low": int64(1)},
			"groups":          []any{map[string]any{"id": "all", "title": "All", "weight": int64(1)}},
			"axes":            []any{map[string]any{"id": "all", "title": "All", "group": "all", "type": "checks", "naText": "Nothing in view."}},
			"checks":          []any{check},
			"exemptions":      []any{},
		},
	}}
}

// nsWait polls cond until it holds; it fails the test after five seconds. It
// waits only for the informer of the Factory, never for the sweep.
func nsWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 1000 {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// sweep runs the sweep at the instant g.at, as the watch loop does when it
// starts, and returns the number of subjects it published.
func (g *nsRig) sweep() int {
	return compliance.SweepNamespaces(g.f, g.model, adapters.PodSecurity{}, adapters.CheckNamespacePodSecurityEnforced,
		func() time.Time { return g.at }, g.published)
}

func (g *nsRig) published(cluster, kind string, current, gone []compliance.Subject) {
	if kind != compliance.ChangeKind("namespace") {
		cluster += " kind=" + kind // a change frame of another kind fails every wantLog
	}
	names := make([]string, 0, len(current)+len(gone))
	for _, s := range current {
		names = append(names, s.Key.Name)
	}
	for _, s := range gone {
		names = append(names, "-"+s.Key.Name)
	}
	slices.Sort(names)
	g.log = append(g.log, "sweep "+cluster+" "+strings.Join(names, " "))
}

func (g *nsRig) wantLog(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(g.log, want) {
		t.Fatalf("the log is\n  %q\nwant\n  %q", g.log, want)
	}
}

// finding is the result the read model shows of the namespace's pod security,
// and empty when it shows none.
func (g *nsRig) finding(name string) compliance.Result {
	v, ok := g.model.Subject(compliance.SubjectKey{Cluster: nsCluster, Kind: "Namespace", Name: name})
	if !ok {
		return ""
	}
	for _, r := range v.Results {
		if r.Check == adapters.CheckNamespacePodSecurityEnforced {
			return r.Result
		}
	}
	return ""
}

func (g *nsRig) wantResults(t *testing.T, when string, want map[string]compliance.Result) {
	t.Helper()
	for name, w := range want {
		if got := g.finding(name); got != w {
			t.Fatalf("%s the namespace %s has the result %q; want %q", when, name, got, w)
		}
	}
}

// The sweep judges the namespaces the cache held before the
// subscription, which no event shows, and withdraws the finding of a namespace
// the cache does not hold; it publishes only the namespaces whose finding
// changed: none when nothing changed, and one when only one did.
func TestSweepNamespacesPublishesOnlyChanges(t *testing.T) {
	g := newNSRig(t,
		nsObject("acme-prod", "acme", "privileged"),
		nsObject("acme-dev", "acme", "restricted"),
		nsObject("kube-system", "", "privileged"))
	g.model.Apply(k8scache.Event{Cluster: nsCluster, Kind: "namespace", Type: k8scache.EventAdded, At: g.at, Object: nsObject("acme-old", "acme", "baseline")})
	g.wantResults(t, "before the sweep", map[string]compliance.Result{"acme-old": compliance.Pass, "acme-prod": ""})

	g.sweep()
	g.wantLog(t, "sweep region-a -acme-old acme-dev acme-prod")
	g.wantResults(t, "after the sweep", map[string]compliance.Result{"acme-old": "", "acme-prod": compliance.Fail, "acme-dev": compliance.Pass, "kube-system": ""})

	g.at = g.at.Add(time.Hour) // a later sweep: the instant a finding was observed is not compared
	counts := []int{g.sweep()} // nothing changed in the cache
	// kube-system, of no Organization in the cache, is shown with a finding.
	g.model.Apply(k8scache.Event{Cluster: nsCluster, Kind: "namespace", Type: k8scache.EventModified, At: g.at, Object: nsObject("kube-system", "acme", "privileged")})
	g.wantResults(t, "after a stale event", map[string]compliance.Result{"kube-system": compliance.Fail})
	counts = append(counts, g.sweep())
	if want := []int{0, 1}; !slices.Equal(counts, want) {
		t.Fatalf("the sweeps published %v namespaces; want %v", counts, want)
	}
	g.wantLog(t, "sweep region-a -acme-old acme-dev acme-prod", "sweep region-a -kube-system")
	g.wantResults(t, "after the second sweep", map[string]compliance.Result{"kube-system": ""})
}
