package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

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

// TestEvaluatorEngineWiring starts wireEvaluatorEngine over a running cache
// of one cluster that holds the StatefulSet acme/db and no backup kind. The
// engine's first pass publishes the row of backup-schedule-declared for it,
// which needs the backup evaluator in the wired set and the cluster ids for
// the empty id; deleting the StatefulSet withdraws the row, which needs the
// cache's DELETED event to reach the engine as deleted.
func TestEvaluatorEngineWiring(t *testing.T) {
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
	if err := dyn.Resource(gvr).Namespace("acme").Delete(context.Background(), "db", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	await(k8scache.EventDeleted, "deleting acme/db withdrew no row: the DELETED event of the cache does not reach the engine as deleted")
}
