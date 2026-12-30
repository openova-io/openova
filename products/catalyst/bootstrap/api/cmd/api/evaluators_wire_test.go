package main

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache/evaluators"
)

// The publisher's event is what the read model's evaluator adapter reads
// (CMP-111): the row of rule B reaches it as a finding of source evaluator
// with the backup run as evidence, and a withdrawn row removes it.
func TestSyntheticEventReachesTheEvaluatorAdapter(t *testing.T) {
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	report := evaluators.SyntheticReport{
		Policy: evaluators.CheckBackupRecent, Rule: evaluators.CheckBackupRecent, Result: evaluators.ResultPass,
		Resource:   metav1.OwnerReference{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "db"},
		Namespace:  "acme",
		Message:    "the last successful run daily-1 finished at 2026-11-30T00:00:00Z; recent until 2026-12-01T12:00:00Z",
		Properties: map[string]string{"schedule": "velero schedule velero/daily"},
		Evidence:   &evaluators.ObjectRef{APIVersion: "velero.io/v1", Kind: "Backup", Namespace: "velero", Name: "daily-1"},
		NextChange: metav1.NewTime(at.Add(36 * time.Hour)),
		Time:       metav1.NewTime(at),
	}
	ev, err := syntheticEvent("c", report)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != k8scache.KindComplianceEvaluator || ev.Type != k8scache.EventModified || ev.Cluster != "c" || !ev.At.Equal(at) {
		t.Fatalf("event %s %s %s %v, want kind %s, MODIFIED, cluster c, at the report's time", ev.Kind, ev.Type, ev.Cluster, ev.At, k8scache.KindComplianceEvaluator)
	}
	r := compliance.NewCacheResolver(nil)
	fs := adapters.Evaluator{}.Apply(ev, r)
	want := compliance.ObjectRef{APIVersion: "velero.io/v1", Kind: "Backup", Namespace: "velero", Name: "daily-1"}
	if len(fs) != 1 || fs[0].Check != evaluators.CheckBackupRecent || fs[0].Source != compliance.SourceEvaluator || fs[0].Result != compliance.Pass ||
		fs[0].Subject != (compliance.SubjectKey{Cluster: "c", Namespace: "acme", Kind: "StatefulSet", Name: "db"}) || fs[0].Evidence != want ||
		fs[0].Properties["schedule"] != "velero schedule velero/daily" {
		t.Fatalf("findings %+v, want one pass of backup-recent on StatefulSet acme/db with the run daily-1 as evidence", fs)
	}
	if next, _ := ev.Object.Object["nextChange"].(string); next != "2026-12-01T12:00:00Z" {
		t.Fatalf("nextChange %q on the wire, want 2026-12-01T12:00:00Z", next)
	}
	report.Deleted = true
	gone, err := syntheticEvent("c", report)
	if err != nil {
		t.Fatal(err)
	}
	if gone.Type != k8scache.EventDeleted || (adapters.Evaluator{}).Apply(gone, r) != nil {
		t.Fatalf("a withdrawn row: type %s, want DELETED and no finding", gone.Type)
	}
	if (adapters.Evaluator{}).SourceKey(gone) != (adapters.Evaluator{}).SourceKey(ev) {
		t.Fatal("a withdrawn row must name the same source as the row it withdraws")
	}
}

// watchOpensWithin bounds the time from an informer's list to its watch on a
// fake client: no input or output lies between them, only the scheduling of
// the informer's goroutine on a loaded machine.
const watchOpensWithin = 30 * time.Second

// awaitWatch returns once the fake client whose calls are actions has the watch
// of resource in namespace open. A test that deletes an object an informer has
// read needs it: the informer lists first and watches after, and the fake,
// unlike an API server, never replays to a new watch a deletion that fell
// between the two. The fake records the watch and opens it under one lock.
func awaitWatch(t *testing.T, actions func() []k8stesting.Action, resource, namespace string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		if slices.ContainsFunc(actions(), func(a k8stesting.Action) bool {
			return a.Matches("watch", resource) && a.GetNamespace() == namespace
		}) {
			return
		}
		if time.Since(start) > watchOpensWithin {
			t.Fatalf("no watch of %s in namespace %q opened within %s", resource, namespace, watchOpensWithin)
		}
	}
}

// oneStatefulSet is a started factory whose cache holds the StatefulSet
// acme/db of the cluster c1.
func oneStatefulSet(t *testing.T) (*k8scache.Factory, *dynamicfake.FakeDynamicClient, *slog.Logger, schema.GroupVersionResource) {
	t.Helper()
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	reg := k8scache.NewRegistry()
	if err := reg.Add(k8scache.Kind{Name: "statefulset", GVR: gvr, Namespaced: true}); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSetList"}, &unstructured.UnstructuredList{})
	sts := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": map[string]any{"namespace": "acme", "name": "db"}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{gvr: "StatefulSetList"}, sts)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "c1", DynamicClient: dyn, CoreClient: kfake.NewSimpleClientset()}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if objs, _, err := f.List("c1", "statefulset", labels.Everything()); err == nil && len(objs) == 1 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the StatefulSet never reached the cache")
		}
	}
	return f, dyn, log, gvr
}

// TestEvaluatorEngineWaitsForTheAggregator: the engine sends a row once, so
// its first judgement waits for the aggregator however long that takes, and
// the wait does not hold up the caller.
func TestEvaluatorEngineWaitsForTheAggregator(t *testing.T) {
	f, _, log, _ := oneStatefulSet(t)
	rows, unsubscribe := f.Subscribe("test", map[string]struct{}{k8scache.KindComplianceEvaluator: {}})
	defer unsubscribe()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	subscribed := make(chan struct{})
	wired := make(chan error, 1)
	go func() {
		wired <- wireEvaluatorEngine(ctx, log, f, func(ctx context.Context) error {
			select {
			case <-subscribed:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case err := <-wired:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wiring holds up its caller until the aggregator has subscribed")
	}
	select {
	case ev := <-rows:
		t.Fatalf("a row went out before the aggregator had subscribed: %v", ev.Object)
	case <-time.After(300 * time.Millisecond):
	}
	close(subscribed)
	select {
	case <-rows:
	case <-time.After(10 * time.Second):
		t.Fatal("no row after the aggregator had subscribed")
	}
}

// TestEvaluatorEngineWiring starts wireEvaluatorEngine over a running cache
// of one cluster that holds the StatefulSet acme/db and no backup kind. The
// engine's first pass publishes the row of backup-schedule-declared for it,
// which needs the backup evaluator in the wired set and the cluster ids for
// the empty id; deleting the StatefulSet withdraws the row, which needs the
// cache's DELETED event to reach the engine as deleted.
func TestEvaluatorEngineWiring(t *testing.T) {
	f, dyn, log, gvr := oneStatefulSet(t)
	rows, unsubscribe := f.Subscribe("test", map[string]struct{}{k8scache.KindComplianceEvaluator: {}})
	defer unsubscribe()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if err := wireEvaluatorEngine(ctx, log, f, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	await := func(typ k8scache.EventType, failure string) {
		timeout := time.After(10 * time.Second)
		for {
			select {
			case ev := <-rows:
				policy, _, _ := unstructured.NestedString(ev.Object.Object, "policy")
				name, _, _ := unstructured.NestedString(ev.Object.Object, "resource", "name")
				if ev.Type == typ && ev.Cluster == "c1" && policy == evaluators.CheckBackupDeclared && name == "db" {
					return
				}
			case <-timeout:
				t.Fatal(failure)
			}
		}
	}
	await(k8scache.EventModified, "no row of backup-schedule-declared for acme/db after the first pass: the backup evaluator or the cluster ids are not wired")
	awaitWatch(t, dyn.Actions, "statefulsets", metav1.NamespaceAll)
	if err := dyn.Resource(gvr).Namespace("acme").Delete(context.Background(), "db", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	await(k8scache.EventDeleted, "deleting acme/db withdrew no row: the DELETED event of the cache does not reach the engine as deleted")
	// The engine reads the cache as a consumer that loses no subject: only a
	// SubscribeLatest consumer has the gauge of its waiting subjects.
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "catalyst_k8scache_latest_subjects_waiting" {
			continue
		}
		for _, m := range family.GetMetric() {
			if m.GetLabel()[0].GetValue() == "system:catalyst-evaluator" {
				return
			}
		}
	}
	t.Fatal("the engine's subscription can drop the event of a quiet object")
}

// noObjects is a snapshot of a cluster that holds nothing.
type noObjects struct{}

func (noObjects) List(string, labels.Selector) ([]*unstructured.Unstructured, error) { return nil, nil }

// TestEvaluatorSetJudgesStabilityCertificateDelivery: the wired set holds the
// evaluators of CMP-114, and their rows reach the read model on the subjects
// of the design: a Pod of the Deployment acme/web in a crash loop fails
// stable-7d on the Deployment, a Certificate that is not Ready fails
// certificate-valid on itself, a HelmRelease whose Ready is False fails
// gitops-in-sync on itself.
func TestEvaluatorSetJudgesStabilityCertificateDelivery(t *testing.T) {
	controller := true
	owned := func(o map[string]any, kind, name string) map[string]any {
		o["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": kind, "name": name, "controller": controller}}
		return o
	}
	meta := func(apiVersion, kind, ns, name string) map[string]any {
		return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"namespace": ns, "name": name}}
	}
	notReady := []any{map[string]any{"type": "Ready", "status": "False", "reason": "Failed", "message": "m"}}
	pod := owned(meta("v1", "Pod", "acme", "web-5d4-x"), "ReplicaSet", "web-5d4")
	pod["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "main", "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}
	cert, rel := meta("cert-manager.io/v1", "Certificate", "acme", "web-tls"), meta("helm.toolkit.fluxcd.io/v2", "HelmRelease", "flux-system", "web")
	cert["status"], rel["status"] = map[string]any{"conditions": notReady}, map[string]any{"conditions": notReady}

	r := compliance.NewCacheResolver(nil)
	for _, o := range []map[string]any{owned(meta("apps/v1", "ReplicaSet", "acme", "web-5d4"), "Deployment", "web"), meta("apps/v1", "Deployment", "acme", "web"), pod} {
		r.Observe(k8scache.Event{Cluster: "c", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: o}})
	}
	set := evaluatorSet(evaluators.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, c := range []struct {
		kind, check string
		obj         map[string]any
		subject     compliance.SubjectKey
	}{
		{"pod", evaluators.CheckStable, pod, compliance.SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Deployment", Name: "web"}},
		{"certificate", evaluators.CheckCertificateValid, cert, compliance.SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Certificate", Name: "web-tls"}},
		{"helmrelease", evaluators.CheckGitOpsInSync, rel, compliance.SubjectKey{Cluster: "c", Namespace: "flux-system", Kind: "HelmRelease", Name: "web"}},
	} {
		var fs []compliance.Finding
		for _, e := range set {
			if !slices.Contains(e.Kinds(), c.kind) {
				continue
			}
			for _, row := range e.Evaluate(context.Background(), noObjects{}, &unstructured.Unstructured{Object: c.obj}) {
				if row.Policy != c.check {
					continue
				}
				ev, err := syntheticEvent("c", row)
				if err != nil {
					t.Fatal(err)
				}
				fs = append(fs, adapters.Evaluator{}.Apply(ev, r)...)
			}
		}
		if len(fs) != 1 || fs[0].Result != compliance.Fail || fs[0].Source != compliance.SourceEvaluator || fs[0].Subject != c.subject {
			t.Errorf("an event of kind %s gave the findings %+v of %s, want one fail on %v", c.kind, fs, c.check, c.subject)
		}
	}
}

// continuums is a snapshot of a cluster that holds only the Continuums.
type continuums []*unstructured.Unstructured

func (c continuums) List(kind string, _ labels.Selector) ([]*unstructured.Unstructured, error) {
	if kind != "continuum" {
		return nil, nil
	}
	return c, nil
}

// TestEvaluatorSetJudgesContinuity: the wired set holds continuity-healthy
// (CMP-113), and its row reaches the read model on the Application the
// Continuum governs, with the Continuum as the evidence: a Degraded
// Continuum fails continuity-healthy on the Application acme/shop.
func TestEvaluatorSetJudgesContinuity(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]any{"namespace": "acme", "name": "shop"}}}
	cr := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "dr.openova.io/v1", "kind": "Continuum",
		"metadata": map[string]any{"namespace": "acme", "name": "shop"},
		"spec":     map[string]any{"applicationRef": "acme/shop"},
		"status":   map[string]any{"phase": "Degraded", "converged": false}}}
	r := compliance.NewCacheResolver(nil)
	var fs []compliance.Finding
	for _, e := range evaluatorSet(evaluators.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		if !slices.Contains(e.Kinds(), "application") {
			continue
		}
		for _, row := range e.Evaluate(context.Background(), continuums{cr}, app) {
			ev, err := syntheticEvent("c", row)
			if err != nil {
				t.Fatal(err)
			}
			fs = append(fs, adapters.Evaluator{}.Apply(ev, r)...)
		}
	}
	want := compliance.SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Application", Name: "shop"}
	evidence := compliance.ObjectRef{APIVersion: "dr.openova.io/v1", Kind: "Continuum", Namespace: "acme", Name: "shop"}
	if len(fs) != 1 || fs[0].Check != evaluators.CheckContinuityHealthy || fs[0].Result != compliance.Fail ||
		fs[0].Subject != want || fs[0].Evidence != evidence {
		t.Errorf("an Application over a Degraded Continuum gave the findings %+v, want one fail of %s on %v with the evidence %v",
			fs, evaluators.CheckContinuityHealthy, want, evidence)
	}
}
