// Package treemaptest holds the fake clusters of the tests of the treemaps: of
// the package treemap itself and of the handlers that serve it.
package treemaptest

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// PodSpec describes a Pod with the labels + resource limits the treemaps
// read; Pod makes it.
type PodSpec struct {
	Namespace   string
	Name        string
	Application string
	Family      string
	CPURequest  string
	MemRequest  string
	CPULimit    string
	MemLimit    string
	Ready       bool
	Created     time.Time
	PVCs        []string
}

// Pod makes the Pod p describes.
func Pod(p PodSpec) *unstructured.Unstructured {
	resources := map[string]any{}
	if p.CPURequest != "" || p.MemRequest != "" {
		req := map[string]any{}
		if p.CPURequest != "" {
			req["cpu"] = p.CPURequest
		}
		if p.MemRequest != "" {
			req["memory"] = p.MemRequest
		}
		resources["requests"] = req
	}
	if p.CPULimit != "" || p.MemLimit != "" {
		lim := map[string]any{}
		if p.CPULimit != "" {
			lim["cpu"] = p.CPULimit
		}
		if p.MemLimit != "" {
			lim["memory"] = p.MemLimit
		}
		resources["limits"] = lim
	}
	containers := []any{
		map[string]any{
			"name":      "main",
			"image":     "ghcr.io/openova-io/test:1",
			"resources": resources,
		},
	}
	volumes := make([]any, 0, len(p.PVCs))
	for _, pvc := range p.PVCs {
		volumes = append(volumes, map[string]any{
			"name": "v-" + pvc,
			"persistentVolumeClaim": map[string]any{
				"claimName": pvc,
			},
		})
	}
	readyStatus := "False"
	if p.Ready {
		readyStatus = "True"
	}
	created := p.Created
	if created.IsZero() {
		created = time.Now().Add(-1 * time.Hour)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"namespace":         p.Namespace,
			"name":              p.Name,
			"creationTimestamp": created.UTC().Format(time.RFC3339),
			"resourceVersion":   "1",
			"labels": map[string]any{
				"app.kubernetes.io/instance": p.Application,
				"catalyst.openova.io/family": p.Family,
			},
		},
		"spec": map[string]any{
			"containers": containers,
			"volumes":    volumes,
		},
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "Ready", "status": readyStatus},
			},
		},
	}}
}

// PodOnNode is like Pod but ALSO stamps spec.nodeName so
// node-label enrichment can resolve. The pod's own labels are left
// EMPTY for vcluster-role + family so we exercise the namespace-join
// path — this matches reality where charts don't stamp these labels
// on pods, only on the host Namespace.
func PodOnNode(ns, name, app, nodeName string) *unstructured.Unstructured {
	p := Pod(PodSpec{
		Namespace: ns, Name: name, Application: app, Family: "",
		CPURequest: "100m", Ready: true,
	})
	_ = unstructured.SetNestedField(p.Object, nodeName, "spec", "nodeName")
	// Drop the family label that Pod always sets so the empty-
	// string path exercises the namespace-join correctly.
	delete(p.Object["metadata"].(map[string]any)["labels"].(map[string]any),
		"catalyst.openova.io/family")
	return p
}

// NamespaceOrg produces an unstructured Namespace carrying the
// canonical `openova.io/organization` label the treemap's organization
// grouping (and the per-Org showback) read. Empty `org` omits the label
// so the host/control-plane (no-org) fallback can be exercised.
func NamespaceOrg(name, org string) *unstructured.Unstructured {
	labels := map[string]any{}
	if org != "" {
		labels["openova.io/organization"] = org
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":            name,
			"resourceVersion": "1",
			"labels":          labels,
		},
	}}
}

// Clients returns the fake clients the k8scache.Factory talks to, with objs
// in them.
func Clients(objs ...runtime.Object) (*dynamicfake.FakeDynamicClient, *kfake.Clientset) {
	scheme := runtime.NewScheme()
	gvks := []struct {
		gvk schema.GroupVersionKind
	}{
		{schema.GroupVersionKind{Version: "v1", Kind: "Pod"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "PodList"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaimList"}},
		{schema.GroupVersionKind{Group: "metrics.k8s.io", Version: "v1beta1", Kind: "PodMetrics"}},
		{schema.GroupVersionKind{Group: "metrics.k8s.io", Version: "v1beta1", Kind: "PodMetricsList"}},
		// Wave 2 Family D: Namespaces + Nodes are joined onto Pods for
		// family/vcluster/region enrichment. Register both so tests that
		// seed them can exercise the join.
		{schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "NamespaceList"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "Node"}},
		{schema.GroupVersionKind{Version: "v1", Kind: "NodeList"}},
		// #5485: ReplicaSets are the Deployment→Pod ownerRef hop the
		// treemap walks to name an application after its Deployment
		// rather than the hash-suffixed ReplicaSet.
		{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"}},
		{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSetList"}},
		{schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRouteList"}}, // read by /sovereign/cloud
	}
	for _, g := range gvks {
		if strings.HasSuffix(g.gvk.Kind, "List") {
			scheme.AddKnownTypeWithName(g.gvk, &unstructured.UnstructuredList{})
		} else {
			scheme.AddKnownTypeWithName(g.gvk, &unstructured.Unstructured{})
		}
	}
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}:                                           "PodList",
		{Version: "v1", Resource: "persistentvolumeclaims"}:                         "PersistentVolumeClaimList",
		{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}:             "PodMetricsList",
		{Version: "v1", Resource: "namespaces"}:                                     "NamespaceList",
		{Version: "v1", Resource: "nodes"}:                                          "NodeList",
		{Group: "apps", Version: "v1", Resource: "replicasets"}:                     "ReplicaSetList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}: "HTTPRouteList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
	core := kfake.NewSimpleClientset()
	return dyn, core
}

// Cache starts a k8scache factory with the one cluster clusterID that holds
// objs, and waits until every one of them can be read.
func Cache(t *testing.T, clusterID string, objs ...*unstructured.Unstructured) *k8scache.Factory {
	t.Helper()
	rtObjs := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		rtObjs = append(rtObjs, o)
	}
	dyn, core := Clients(rtObjs...)
	// Minimal registry — the dashboard handler only reads pod, PVC,
	// and (optionally) podmetrics. A full DefaultKinds registry would
	// require every GVR to be wired into the fake scheme.
	r := k8scache.NewRegistry()
	_ = r.Add(k8scache.Kind{
		Name:       "pod",
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Namespaced: true,
	})
	_ = r.Add(k8scache.Kind{
		Name:       "persistentvolumeclaim",
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"},
		Namespaced: true,
	})
	_ = r.Add(k8scache.Kind{
		Name:       "podmetrics",
		GVR:        schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"},
		Namespaced: true,
	})
	// Wave 2 Family D: namespace + node are joined onto pods for
	// family/vcluster-role/region enrichment. Register both so the
	// informer surface has them and the dashboard handler's per-cluster
	// Cache.List("namespace"|"node") returns the seeded fixtures.
	_ = r.Add(k8scache.Kind{
		Name:       "namespace",
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "namespaces"},
		Namespaced: false,
	})
	_ = r.Add(k8scache.Kind{
		Name:       "node",
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
		Namespaced: false,
	})
	// #5485 defect B: the Deployment→Pod ownerRef hop. Registered so the
	// handler's Cache.List(cid, "replicaset", …) returns the seeded
	// fixtures and applicationKey can resolve past the ReplicaSet.
	_ = r.Add(k8scache.Kind{
		Name:       "replicaset",
		GVR:        schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"},
		Namespaced: true,
	})
	cfg := k8scache.Config{
		Logger:   slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Registry: r,
		Clusters: []k8scache.ClusterRef{
			{ID: clusterID, DynamicClient: dyn, CoreClient: core},
		},
	}
	f, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	// An informer tells its subscribers of an object after the object is in the
	// index, so the event of an object means that it can be read.
	seeded := map[string]bool{}
	for _, o := range objs {
		switch o.GetKind() {
		case "Pod", "PersistentVolumeClaim", "Namespace", "Node", "ReplicaSet":
			seeded[objectKey(o)] = true
		}
	}
	events, unsubscribe := f.Subscribe("", nil)
	defer unsubscribe()
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)
	deadline := time.After(10 * time.Second)
	for len(seeded) > 0 {
		select {
		case ev := <-events:
			delete(seeded, objectKey(ev.Object))
		case <-deadline:
			t.Fatalf("not in the cache after 10 s: %v", seeded)
		}
	}
	return f
}

func objectKey(o *unstructured.Unstructured) string {
	return o.GetKind() + "/" + o.GetNamespace() + "/" + o.GetName()
}
