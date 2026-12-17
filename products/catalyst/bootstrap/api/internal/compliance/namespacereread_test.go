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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The re-read of the namespaces (CMP-068): a drop only makes a re-read owed;
// it runs once the watch loop is idle, or NamespaceRereadBound after the first
// drop it covers, on the injected clock; it publishes only the namespaces whose
// finding changed. The tests drive the watch loop themselves, one event at a
// time, so that every step is decided by the test and none waits on real time.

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
// namespaces the rig was made with, a read model of pod security over it with a
// model whose one check is that of the namespaces, the channel of
// AggregatorSubscriber, and the re-read with a clock the test sets. Its log has
// a line per event the loop handled ("event <name>") and per publish of a
// re-read ("reread <names>", a withdrawn namespace with a leading "-").
type nsRig struct {
	f     *k8scache.Factory
	dyn   *dynamicfake.FakeDynamicClient
	model *compliance.ReadModel
	ch    <-chan k8scache.Event
	r     *compliance.NamespaceReread
	start time.Time
	at    time.Time
	log   []string
	// onPublish, when set, runs at each publish of a re-read, before it is logged.
	onPublish func()
	// beforeStart, when set, runs between the subscription and the start of the
	// re-read.
	beforeStart func()
}

// newNSRig returns a rig whose Factory holds objs and has a buffer of buffer
// events per subscriber; it returns once every Added event of objs went out,
// so the aggregator, which subscribes at start, sees none of them.
func newNSRig(t *testing.T, buffer int, objs ...*unstructured.Unstructured) *nsRig {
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
		Registry: reg, EventBufferSize: buffer,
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
	start := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	return &nsRig{f: f, dyn: dyn, model: model, start: start, at: start}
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
// waits only for the informer of the Factory, never for the re-read.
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

// subscribe subscribes as the aggregator and starts the re-read, as the watch
// loop does.
func (g *nsRig) subscribe(t *testing.T) {
	t.Helper()
	ch, unsub := g.f.Subscribe(compliance.AggregatorSubscriber, map[string]struct{}{"namespace": {}})
	t.Cleanup(unsub)
	g.ch = ch
	if g.beforeStart != nil {
		g.beforeStart()
	}
	g.r = compliance.StartNamespaceReread(g.f, g.model, adapters.PodSecurity{}, adapters.CheckNamespacePodSecurityEnforced,
		func() time.Time { return g.at }, g.published)
}

func (g *nsRig) published(cluster, kind string, current, gone []compliance.Subject) {
	if g.onPublish != nil {
		g.onPublish()
	}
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
	g.log = append(g.log, "reread "+cluster+" "+strings.Join(names, " "))
}

// publish sends an event of the namespace to the subscribers, as the informer
// does; the fanout runs before it returns.
func (g *nsRig) publish(name, org, level string) {
	g.f.Publish(k8scache.Event{Cluster: nsCluster, Kind: "namespace", Type: k8scache.EventModified, At: g.at, Object: nsObject(name, org, level)})
}

// next handles one event of the channel as the watch loop does, then has the
// re-read observe the backlog; it reports whether a re-read ran.
func (g *nsRig) next(t *testing.T) bool {
	t.Helper()
	if len(g.ch) == 0 {
		t.Fatal("no event waits in the channel of the aggregator")
	}
	ev := <-g.ch
	g.model.Apply(ev)
	g.log = append(g.log, "event "+ev.Object.GetName())
	return g.r.Observe(len(g.ch))
}

func (g *nsRig) wantDropped(t *testing.T, want uint64) {
	t.Helper()
	if got := g.f.Dropped(compliance.AggregatorSubscriber); got != want {
		t.Fatalf("the fanout dropped %d events of the aggregator; want %d", got, want)
	}
}

func (g *nsRig) wantLog(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(g.log, want) {
		t.Fatalf("the log is\n  %q\nwant\n  %q", g.log, want)
	}
}

// finding is the result and message the read model shows of the namespace's
// pod security, and empty when it shows none.
func (g *nsRig) finding(name string) (compliance.Result, string) {
	v, ok := g.model.Subject(compliance.SubjectKey{Cluster: nsCluster, Kind: "Namespace", Name: name})
	if !ok {
		return "", ""
	}
	for _, r := range v.Results {
		if r.Check == adapters.CheckNamespacePodSecurityEnforced {
			return r.Result, r.Finding.Message
		}
	}
	return "", ""
}

func (g *nsRig) wantResults(t *testing.T, when string, want map[string]compliance.Result) {
	t.Helper()
	for name, w := range want {
		if got, _ := g.finding(name); got != w {
			t.Fatalf("%s the namespace %s has the result %q; want %q", when, name, got, w)
		}
	}
}

// The re-read at start judges the namespaces the cache held before the
// subscription, which no event shows, and withdraws the finding of a namespace
// the cache does not hold; a re-read publishes only the namespaces whose finding
// changed: none when nothing changed, and one when only one did.
func TestNamespaceRereadPublishesOnlyChanges(t *testing.T) {
	g := newNSRig(t, 4,
		nsObject("acme-prod", "acme", "privileged"),
		nsObject("acme-dev", "acme", "restricted"),
		nsObject("kube-system", "", "privileged"))
	g.model.Apply(k8scache.Event{Cluster: nsCluster, Kind: "namespace", Type: k8scache.EventAdded, At: g.at, Object: nsObject("acme-old", "acme", "baseline")})
	g.wantResults(t, "before the start", map[string]compliance.Result{"acme-old": compliance.Pass, "acme-prod": ""})

	g.subscribe(t)
	g.wantLog(t, "reread region-a -acme-old acme-dev acme-prod")
	g.wantResults(t, "after the start", map[string]compliance.Result{"acme-old": "", "acme-prod": compliance.Fail, "acme-dev": compliance.Pass, "kube-system": ""})

	g.at = g.at.Add(time.Hour)   // a later re-read: the instant a finding was observed is not compared
	counts := []int{g.r.Sweep()} // nothing changed in the cache
	// kube-system, of no Organization in the cache, is shown with a finding.
	g.model.Apply(k8scache.Event{Cluster: nsCluster, Kind: "namespace", Type: k8scache.EventModified, At: g.at, Object: nsObject("kube-system", "acme", "privileged")})
	g.wantResults(t, "after a stale event", map[string]compliance.Result{"kube-system": compliance.Fail})
	counts = append(counts, g.r.Sweep())
	if want := []int{0, 1}; !slices.Equal(counts, want) {
		t.Fatalf("the re-reads published %v namespaces; want %v", counts, want)
	}
	g.wantLog(t, "reread region-a -acme-old acme-dev acme-prod", "reread region-a -kube-system")
	g.wantResults(t, "after the re-read", map[string]compliance.Result{"kube-system": ""})
}

// A burst of events with drops causes exactly one re-read, once the loop is
// idle after the burst; it publishes only acme-prod, which lost its label during
// the burst in an event the fanout dropped, and reports it after the burst.
func TestNamespaceRereadBurstOneReread(t *testing.T) {
	g := newNSRig(t, 2,
		nsObject("acme-prod", "acme", "restricted"),
		nsObject("acme-dev", "acme", "restricted"),
		nsObject("kube-system", "", "privileged"))
	g.subscribe(t)
	g.wantLog(t, "reread region-a acme-dev acme-prod")

	unlabelled := nsObject("acme-prod", "acme", "")
	if _, err := g.dyn.Resource(nsGVR).Update(context.Background(), unlabelled, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	nsWait(t, "the event of the lost label waits in the channel", func() bool {
		held, _, err := g.f.List(nsCluster, "namespace", nil)
		labelled := slices.ContainsFunc(held, func(o *unstructured.Unstructured) bool {
			_, ok := o.GetLabels()["pod-security.kubernetes.io/enforce"]
			return o.GetName() == "acme-prod" && ok
		})
		return err == nil && !labelled && len(g.ch) == 1
	})
	g.publish("acme-dev", "acme", "privileged")
	g.publish("acme-dev", "acme", "restricted") // the event of the lost label is dropped
	g.wantDropped(t, 1)
	var reread []bool
	reread = append(reread, g.next(t))
	g.publish("acme-dev", "acme", "privileged")
	g.publish("acme-dev", "acme", "restricted") // a second drop, during the burst
	g.wantDropped(t, 2)
	reread = append(reread, g.next(t), g.next(t))

	if want := []bool{false, false, true}; !slices.Equal(reread, want) {
		t.Fatalf("the burst re-read at its events %v; want %v: once, at its end", reread, want)
	}
	g.wantLog(t, "reread region-a acme-dev acme-prod", "event acme-dev", "event acme-dev", "event acme-dev", "reread region-a acme-prod")
	r, msg := g.finding("acme-prod")
	if want := "the namespace has no label pod-security.kubernetes.io/enforce: a privileged Pod is admitted"; r != compliance.Fail || msg != want {
		t.Fatalf("after the burst acme-prod has %q %q; want fail %q", r, msg, want)
	}
}

// Under a stream that never lets the loop be idle, an owed re-read waits at
// most NamespaceRereadBound on the injected clock from the first drop; a later
// drop does not move the bound, and the re-read runs before the queued events.
func TestNamespaceRereadBound(t *testing.T) {
	g := newNSRig(t, 2,
		nsObject("acme-prod", "acme", "privileged"),
		nsObject("acme-dev", "acme", "restricted"),
		nsObject("kube-system", "", "privileged"))
	g.subscribe(t)
	g.publish("acme-dev", "acme", "privileged")
	g.publish("acme-dev", "acme", "restricted")
	g.publish("acme-dev", "acme", "privileged") // the first drop, at the start of the clock
	g.wantDropped(t, 1)
	var reread []bool
	reread = append(reread, g.next(t))
	g.at = g.start.Add(compliance.NamespaceRereadBound - time.Second)
	g.publish("acme-dev", "acme", "restricted")
	g.publish("acme-dev", "acme", "privileged") // a second drop does not move the bound
	g.wantDropped(t, 2)
	reread = append(reread, g.next(t))
	g.at = g.start.Add(compliance.NamespaceRereadBound)
	g.publish("acme-prod", "acme", "privileged") // queued behind the event the loop handles at the bound
	reread = append(reread, g.next(t), g.next(t))

	if want := []bool{false, false, true, false}; !slices.Equal(reread, want) {
		t.Fatalf("the stream re-read at its events %v; want %v: once, at the bound", reread, want)
	}
	g.wantLog(t, "reread region-a acme-dev acme-prod", "event acme-dev", "event acme-dev", "event acme-dev", "reread region-a acme-dev", "event acme-prod")
	g.wantResults(t, "after the stream", map[string]compliance.Result{"acme-dev": compliance.Pass, "acme-prod": compliance.Fail})
}

// An event dropped while a re-read runs makes another re-read owed: the count of
// drops is read before the re-read, never after it.
func TestNamespaceRereadDropDuringReread(t *testing.T) {
	g := newNSRig(t, 2,
		nsObject("acme-prod", "acme", "privileged"),
		nsObject("acme-dev", "acme", "restricted"),
		nsObject("kube-system", "", "privileged"))
	g.subscribe(t)
	g.onPublish = func() {
		g.onPublish = nil
		for range 3 { // the first of them is dropped
			g.publish("acme-dev", "acme", "privileged")
		}
	}
	for range 3 { // the first of them is dropped
		g.publish("acme-prod", "acme", "restricted")
	}
	g.wantDropped(t, 1)
	reread := []bool{g.next(t), g.next(t)}
	g.wantDropped(t, 2)
	reread = append(reread, g.next(t), g.next(t))

	if want := []bool{false, true, false, true}; !slices.Equal(reread, want) {
		t.Fatalf("the events re-read at %v; want %v: a second re-read for the drop during the first", reread, want)
	}
	g.wantLog(t, "reread region-a acme-dev acme-prod", "event acme-prod", "event acme-prod", "reread region-a acme-prod",
		"event acme-dev", "event acme-dev", "reread region-a acme-dev")
	g.wantResults(t, "after the second re-read", map[string]compliance.Result{"acme-dev": compliance.Pass, "acme-prod": compliance.Fail})
}

// An event dropped before the start makes no re-read owed: the re-read at start
// covers it, and the count of drops is read at the start.
func TestNamespaceRereadDropBeforeStart(t *testing.T) {
	g := newNSRig(t, 2, nsObject("acme-prod", "acme", "privileged"))
	g.beforeStart = func() {
		for range 3 { // the first of them is dropped
			g.publish("acme-prod", "acme", "restricted")
		}
	}
	g.subscribe(t)
	g.wantDropped(t, 1)
	if reread := []bool{g.next(t), g.next(t)}; !slices.Equal(reread, []bool{false, false}) {
		t.Fatalf("the events re-read at %v; want none: the start covered the drop", reread)
	}
	g.wantLog(t, "reread region-a acme-prod", "event acme-prod", "event acme-prod")
}
