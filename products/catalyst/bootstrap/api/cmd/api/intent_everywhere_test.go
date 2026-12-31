package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

func everywhereObject(apiVersion, kind, ns, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kind}}
	o.SetNamespace(ns)
	o.SetName(name)
	return o
}

// everywhereFactory is a started cache over the cluster c1, its region c1-r2 and another Sovereign c2, each with one
// ConfigMap named after it; definitions are the clusters that hold the definition of ObjectBucket.
func everywhereFactory(t *testing.T, definitions ...string) *k8scache.Factory {
	t.Helper()
	crds := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	cms := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	r := k8scache.NewRegistry()
	lists := map[schema.GroupVersionResource]string{}
	for _, k := range k8scache.DefaultKinds {
		if k.Name != "configmap" && k.Name != k8scache.KindCustomResourceDefinition && k.Name != k8scache.KindObjectBucket {
			continue
		}
		if err := r.Add(k); err != nil {
			t.Fatal(err)
		}
		lists[k.GVR] = k.Name + "List"
	}
	if len(lists) != 3 {
		t.Fatalf("the default kinds hold %v", lists)
	}
	var refs []k8scache.ClusterRef
	for _, id := range []string{"c1", "c1-r2", "c2"} {
		c := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists)
		if _, err := c.Resource(cms).Namespace("shared").Create(context.Background(), everywhereObject("v1", "ConfigMap", "shared", "of-"+id), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, d := range definitions {
			if d != id {
				continue
			}
			// Without spec.group the cache starts no informer for it: a kind that is defined and not synced.
			crd := everywhereObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "objectbuckets.compose.openova.io")
			if _, err := c.Resource(crds).Create(context.Background(), crd, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		refs = append(refs, k8scache.ClusterRef{ID: id, DynamicClient: c, CoreClient: kfake.NewSimpleClientset()})
	}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: r, Clusters: refs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n := 0
		for _, kinds := range f.Synced() {
			if kinds["configmap"] && kinds[k8scache.KindCustomResourceDefinition] {
				n++
			}
		}
		if n == len(refs) {
			return f
		}
		if time.Now().After(end) {
			t.Fatalf("the cache did not sync: %v", f.Synced())
		}
	}
}

// TestNewIntentDeps_ReadsWhatEveryRegionHolds: the dependencies of the Organization routes read the shared instances
// of the Sovereign's own cluster and of its regions, and of no other. Without that reader a removal would be reported
// done, and a name given again, while a bucket or a database of the former Organization stands.
func TestNewIntentDeps_ReadsWhatEveryRegionHolds(t *testing.T) {
	f := everywhereFactory(t)
	read := everywhere(f, "c1")
	got, err := read("configmap", "shared")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range got {
		names = append(names, o.GetName())
	}
	if strings.Join(names, " ") != "of-c1 of-c1-r2" {
		t.Fatalf("read %v; want the ConfigMaps of c1 and c1-r2", names)
	}
	if got, err := read("configmap", "elsewhere"); err != nil || len(got) != 0 {
		t.Fatalf("another namespace: %v, %v; want none", got, err)
	}
	if got, err := read(k8scache.KindObjectBucket, "shared"); err != nil || len(got) != 0 {
		t.Fatalf("a kind no cluster defines: %v, %v; want none and no error", got, err)
	}
	if _, err := everywhere(f, "c9")("configmap", "shared"); err == nil {
		t.Fatal("a cluster the cache does not hold answered: nothing is known of it")
	}
}

// TestNewIntentDeps_ADefinedKindThatIsNotSyncedIsNotEmpty: a region that defines the kind and has not synced it is an
// error, never "holds none".
func TestNewIntentDeps_ADefinedKindThatIsNotSyncedIsNotEmpty(t *testing.T) {
	f := everywhereFactory(t, "c1-r2")
	if got, err := everywhere(f, "c1")(k8scache.KindObjectBucket, "shared"); err == nil || !strings.Contains(err.Error(), "c1-r2") {
		t.Fatalf("%v, %v; want an error that names c1-r2", got, err)
	}
}
