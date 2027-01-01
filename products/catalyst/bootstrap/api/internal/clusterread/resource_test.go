package clusterread

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// k8sResourceTestRig is the API over a started k8scache.Factory.
type k8sResourceTestRig struct {
	a    *API
	stop func()
}

// newResourceRig starts a k8scache.Factory on a fake dynamic client seeded with
// objs and returns the API over it.
func newResourceRig(t *testing.T, objs ...runtime.Object) *k8sResourceTestRig {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DeploymentList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSetList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"}, &unstructured.Unstructured{})
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}:                       "PodList",
		{Version: "v1", Resource: "configmaps"}:                 "ConfigMapList",
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "replicasets"}: "ReplicaSetList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
	core := kfake.NewSimpleClientset()

	r := k8scache.NewRegistry()
	for _, k := range []k8scache.Kind{
		{Name: "pod", GVR: schema.GroupVersionResource{Version: "v1", Resource: "pods"}, Namespaced: true},
		{Name: "configmap", GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespaced: true, Sensitive: true},
		{Name: "deployment", GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, Namespaced: true},
		{Name: "replicaset", GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}, Namespaced: true},
	} {
		_ = r.Add(k)
	}
	cfg := k8scache.Config{
		Logger:   quietLog(),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: core}},
	}
	factory, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := factory.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait briefly for the informer to sync.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _, err := factory.List("alpha", "pod", labels.Everything())
		_ = items
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	return &k8sResourceTestRig{a: newAPI(factory), stop: factory.Stop}
}

func (r *k8sResourceTestRig) router() chi.Router {
	rt := chi.NewRouter()
	rt.Get("/api/v1/sovereigns/{id}/k8s/{kind}/{ns}/{name}", r.a.Get)
	rt.Get("/api/v1/sovereigns/{id}/k8s/{kind}/{ns}/{name}/tree", r.a.Tree)
	rt.Get("/api/v1/sovereigns/{id}/k8s/metrics/{kind}/{ns}/{name}", r.a.Metrics)
	return rt
}

func newPodObj(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"namespace":       ns,
			"name":            name,
			"uid":             "uid-" + ns + "-" + name,
			"resourceVersion": "1",
			"labels":          map[string]any{"app": "wp"},
		},
		"spec": map[string]any{
			"containers": []any{},
		},
		"status": map[string]any{
			"phase": "Running",
		},
	}}
}

func newDeploymentObj(ns, name string, replicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"namespace":       ns,
			"name":            name,
			"uid":             "uid-dep-" + name,
			"resourceVersion": "1",
		},
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{
				"matchLabels": map[string]any{"app": "wp"},
			},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{"app": "wp"},
				},
			},
		},
	}}
}

func TestHandleK8sResourceGet_ReturnsLiveObject(t *testing.T) {
	pod := newPodObj("default", "wp-1")
	rig := newResourceRig(t, pod)
	defer rig.stop()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/pod/default/wp-1", nil)
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	meta := got["metadata"].(map[string]any)
	if meta["name"] != "wp-1" {
		t.Fatalf("name: got %q want %q", meta["name"], "wp-1")
	}
}

func TestHandleK8sResourceGet_404OnMissing(t *testing.T) {
	rig := newResourceRig(t)
	defer rig.stop()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/pod/default/nope", nil)
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status: got %d want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleK8sResourceGet_404OnUnknownKind(t *testing.T) {
	rig := newResourceRig(t)
	defer rig.stop()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/madeup/default/x", nil)
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status: got %d want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleK8sResourceTree_DeploymentChainWalksDown(t *testing.T) {
	dep := newDeploymentObj("default", "wp", 2)
	rs := newReplicaSetWithOwner("default", "wp-67", "Deployment", "wp", map[string]string{"app": "wp"})
	pod := newPodWithRSOwner("default", "wp-67-abc", "wp-67", map[string]string{"app": "wp"})
	rig := newResourceRig(t, dep, rs, pod)
	defer rig.stop()
	// Wait for EVERY indexer the tree walks — the deployment alone is not
	// enough: on a loaded runner the ReplicaSet and Pod informers can sync
	// after the deployment's, and the walk then finds no children (the
	// 2026-10-10 flake on #6987, "expected at least one child, got []").
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		synced := true
		for _, kind := range []string{"deployment", "replicaset", "pod"} {
			items, _, _ := rig.a.Cache.List("alpha", kind, labels.Everything())
			if len(items) != 1 {
				synced = false
				break
			}
		}
		if synced {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/deployment/default/wp/tree", nil)
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var node resourceTreeNode
	if err := json.Unmarshal(rec.Body.Bytes(), &node); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if node.Name != "wp" || node.Kind != "deployment" {
		t.Fatalf("root node mismatch: %+v", node)
	}
	if len(node.Children) == 0 {
		t.Fatalf("expected at least one child, got %v", node.Children)
	}
}

func newReplicaSetWithOwner(ns, name, ownerKind, ownerName string, matchLabels map[string]string) *unstructured.Unstructured {
	owners := []any{
		map[string]any{
			"apiVersion": "apps/v1",
			"kind":       ownerKind,
			"name":       ownerName,
			"uid":        "uid-" + ownerName,
		},
	}
	matchLabelsAny := map[string]any{}
	for k, v := range matchLabels {
		matchLabelsAny[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "ReplicaSet",
		"metadata": map[string]any{
			"namespace":       ns,
			"name":            name,
			"uid":             "uid-rs-" + name,
			"ownerReferences": owners,
			"labels":          matchLabelsAny,
		},
		"spec": map[string]any{
			"selector": map[string]any{
				"matchLabels": matchLabelsAny,
			},
		},
	}}
}

func newPodWithRSOwner(ns, name, ownerName string, lbls map[string]string) *unstructured.Unstructured {
	owners := []any{
		map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "ReplicaSet",
			"name":       ownerName,
			"uid":        "uid-rs-" + ownerName,
		},
	}
	lblsAny := map[string]any{}
	for k, v := range lbls {
		lblsAny[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"namespace":       ns,
			"name":            name,
			"uid":             "uid-pod-" + name,
			"ownerReferences": owners,
			"labels":          lblsAny,
		},
		"spec": map[string]any{},
		"status": map[string]any{
			"phase": "Running",
		},
	}}
}

func TestHandleK8sResourceMetrics_ReturnsUnavailableWhenPodMetricsAbsent(t *testing.T) {
	pod := newPodObj("default", "wp-1")
	rig := newResourceRig(t, pod)
	defer rig.stop()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/metrics/pod/default/wp-1", nil)
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp metricsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Source != "unavailable" {
		t.Fatalf("expected unavailable source on cluster without podmetrics, got %q", resp.Source)
	}
}
