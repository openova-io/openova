// continuum_optional_test.go — the Continuum kind is optional (CMP-113).
//
// The Continuum definition ships with bp-continuum, not with the catalyst
// chart, so a Sovereign without bp-continuum does not serve it. There a List
// of the kind must answer an error, which the continuity check and the
// Resilience tab name unread; an empty list would read as "no Continuum
// governs this Application". The test takes the kind from DefaultKinds, so it
// fails when the entry loses Optional: true (the informer of a non-optional
// kind registers unserved and lists empty, with no error).
package k8scache

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
)

// continuumFactory builds a factory whose registry holds the Continuum kind
// of DefaultKinds, on a cluster whose discovery serves the given lists.
func continuumFactory(t *testing.T, served []*metav1.APIResourceList) *Factory {
	t.Helper()
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if k.Name == "continuum" {
			if err := r.Add(k); err != nil {
				t.Fatalf("registry: %v", err)
			}
		}
	}
	if _, ok := r.Get("continuum"); !ok {
		t.Fatal("DefaultKinds has no kind continuum")
	}
	core := kfake.NewSimpleClientset()
	core.Resources = served
	f, err := NewFactory(Config{
		Logger:   quietLogger(),
		Registry: r,
		Clusters: []ClusterRef{{ID: "alpha", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	return f
}

// TestContinuumKindUnservedListsUnread: a cluster that does not serve
// dr.openova.io/v1 continuums answers the List with an error, not an empty
// list; a cluster that serves it answers an empty list and no error.
func TestContinuumKindUnservedListsUnread(t *testing.T) {
	unserved := continuumFactory(t, []*metav1.APIResourceList{
		{GroupVersion: "dr.openova.io/v1", APIResources: []metav1.APIResource{{Name: "cnpgpairs", Namespaced: true, Kind: "CNPGPair"}}},
	})
	if got, _, err := unserved.List("alpha", "continuum", labels.Everything()); err == nil {
		t.Fatalf("unserved Continuum kind: List answered %d objects and no error; it must answer unread", len(got))
	}

	served := continuumFactory(t, []*metav1.APIResourceList{
		{GroupVersion: "dr.openova.io/v1", APIResources: []metav1.APIResource{{Name: "continuums", Namespaced: true, Kind: "Continuum"}}},
	})
	got, _, err := served.List("alpha", "continuum", labels.Everything())
	if err != nil {
		t.Fatalf("served Continuum kind: List: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("served Continuum kind: List answered %d objects, want 0", len(got))
	}
}
