// externalsecret_optional_sec262_test.go — SEC-262: the ExternalSecret
// informer of the console's cache starts only when the cluster serves
// external-secrets.io/v1.
//
// External Secrets 0.10.7 serves ExternalSecrets only as v1beta1; 0.16.2
// serves v1 too. An informer on an unserved version lists zero (#3987) and
// hot-loops its watch retries until the pod is OOM-killed (#5352). So the
// externalsecret kind of DefaultKinds is Optional: with only v1beta1
// served, no informer is built and nothing retries; the definition event of
// the roll to 0.16.2, which serves v1, starts it.
package k8scache

import (
	"context"
	"log/slog"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
)

const esCRDName = "externalsecrets.external-secrets.io"

var esV1GVR = schema.GroupVersionResource{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}

// esCRD is the ExternalSecret definition: v1beta1 only, as release 0.10.7
// installs it, or v1 (storage) and v1beta1, as release 0.16.2 does.
func esCRD(withV1 bool, rv string) *unstructured.Unstructured {
	versions := []any{map[string]any{"name": "v1beta1", "served": true, "storage": !withV1}}
	if withV1 {
		versions = append(versions, map[string]any{"name": "v1", "served": true, "storage": true})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": esCRDName, "resourceVersion": rv},
		"spec": map[string]any{
			"group":    "external-secrets.io",
			"names":    map[string]any{"plural": "externalsecrets", "kind": "ExternalSecret"},
			"scope":    "Namespaced",
			"versions": versions,
		},
	}}
}

// esActions counts the dynamic client's calls on externalsecrets, of any
// version: a list or a watch here comes from an ExternalSecret informer.
func esActions(dyn *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range dyn.Actions() {
		if a.GetResource().Resource == "externalsecrets" {
			n++
		}
	}
	return n
}

// esProbes counts the discovery calls of the core client: one per probe of
// an Optional GroupVersion.
func esProbes(core *kfake.Clientset) int {
	n := 0
	for _, a := range core.Actions() {
		if a.GetVerb() == "get" && a.GetResource().Resource == "resource" {
			n++
		}
	}
	return n
}

// TestExternalSecretStartsOnlyWhenV1IsServed: on a cluster that serves
// ExternalSecrets only as v1beta1, the externalsecret kind of DefaultKinds
// gets no informer, no call reaches externalsecrets and discovery is asked
// once; the definition event that adds v1 starts the informer, which lists
// the v1 object.
func TestExternalSecretStartsOnlyWhenV1IsServed(t *testing.T) {
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if k.Name == KindCustomResourceDefinition || k.Name == "externalsecret" {
			if err := r.Add(k); err != nil {
				t.Fatalf("registry: %v", err)
			}
		}
	}
	if k, ok := r.Get("externalsecret"); !ok || k.GVR != esV1GVR {
		t.Fatalf("DefaultKinds externalsecret: %v %+v, want GVR %v", ok, k, esV1GVR)
	}

	es := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ExternalSecret",
		"metadata":   map[string]any{"namespace": "ns-a", "name": "es-a"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		optCRDGVR: "CustomResourceDefinitionList",
		esV1GVR:   "ExternalSecretList",
	}, esCRD(false, "1"), es)
	core := kfake.NewSimpleClientset()
	core.Resources = []*metav1.APIResourceList{{
		GroupVersion: "external-secrets.io/v1beta1",
		APIResources: []metav1.APIResource{{Name: "externalsecrets", Namespaced: true, Kind: "ExternalSecret"}},
	}}

	logs := &optLogBuffer{}
	f, err := NewFactory(Config{
		Logger:   slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		Registry: r,
		Clusters: []ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	ch, unsub := f.Subscribe("console", map[string]struct{}{KindCustomResourceDefinition: {}, "externalsecret": {}})
	t.Cleanup(unsub)
	evs := &optEvents{ch: ch}
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// The 0.10.7 definition arrives: dispatch handles it before it fans
	// the event out, so after the event nothing more can start.
	optWaitEvent(t, evs, KindCustomResourceDefinition, EventAdded, esCRDName)
	if optHas(f, "externalsecret") {
		t.Fatalf("externalsecret has an informer while the cluster serves only v1beta1")
	}
	if _, _, err := f.List("alpha", "externalsecret", labels.Everything()); err == nil {
		t.Fatalf("List(alpha, externalsecret) succeeded while v1 is not served, want an error (#3987: never an empty list)")
	}
	if n := esActions(dyn); n != 0 {
		t.Fatalf("%d calls reached externalsecrets while v1 is not served, want 0 (#5352: nothing retries)", n)
	}
	if n := esProbes(core); n != 1 {
		t.Fatalf("discovery asked %d times, want 1 (one probe at AddCluster, no retry)", n)
	}
	if n := logs.count(optStartedLine); n != 0 {
		t.Fatalf("log line %q printed %d times before v1 was served, want 0", optStartedLine, n)
	}

	// The roll to 0.16.2 adds v1 to the definition.
	if _, err := dyn.Resource(optCRDGVR).Update(context.Background(), esCRD(true, "2"), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update definition: %v", err)
	}
	optWaitEvent(t, evs, KindCustomResourceDefinition, EventModified, esCRDName)
	if !optHas(f, "externalsecret") {
		t.Fatalf("externalsecret has no informer after the definition began to serve v1")
	}
	optWaitEvent(t, evs, "externalsecret", EventAdded, "es-a")
	items, _, err := f.List("alpha", "externalsecret", labels.Everything())
	if err != nil || len(items) != 1 || items[0].GetAPIVersion() != "external-secrets.io/v1" {
		t.Fatalf("List(alpha, externalsecret): %d items, err %v, want the one v1 object", len(items), err)
	}
	if n := esProbes(core); n != 1 {
		t.Fatalf("discovery asked %d times, want 1: the start on the definition event makes no call of its own", n)
	}
	if n := logs.count(optStartedLine); n != 1 {
		t.Fatalf("log line %q printed %d times, want 1", optStartedLine, n)
	}
}
