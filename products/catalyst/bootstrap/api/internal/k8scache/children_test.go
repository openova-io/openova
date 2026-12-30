package k8scache

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
)

// TestScopeKeepsAChildsClustersApart: a Sovereign that is itself a parent
// reads its own clusters, and a child's only under the child's id.
func TestScopeKeepsAChildsClustersApart(t *testing.T) {
	var refs []ClusterRef
	all := []string{"child1", "child1-region-b", "child10", "own-region-b", "sovereign-parent.example.test"}
	for _, id := range all {
		refs = append(refs, ClusterRef{ID: id, DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset()})
	}
	f, err := NewFactory(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: NewRegistry(), Clusters: refs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if got := f.Scope("").Clusters(); !slices.Equal(got, all) {
		t.Errorf("no child is known: scope %v, want every cluster", got)
	}

	children := []string{"child1", "", "child2"} // an empty id matches nothing
	f.SetChildren(func() []string { return children })
	own := []string{"child10", "own-region-b", "sovereign-parent.example.test"}
	for id, want := range map[string][]string{
		"":                              own,
		"own":                           own,
		"sovereign-parent.example.test": own,
		"child1":                        {"child1", "child1-region-b"},
		"child1-region-b":               {"child1-region-b"},
		"child2":                        {}, // its kubeconfig has not arrived
	} {
		if got := f.Scope(id).Clusters(); !slices.Equal(got, want) {
			t.Errorf("Scope(%q) = %v, want %v", id, got, want)
		}
	}
	for id, want := range map[string]bool{"child1": true, "child1-region-b": true, "child2": true, "child10": false, "own": false, "": false} {
		if got := f.IsChild(id); got != want {
			t.Errorf("IsChild(%q) = %t", id, got)
		}
	}
	if got, want := f.OwnFirst(), append(slices.Clone(own), "child1", "child1-region-b"); !slices.Equal(got, want) {
		t.Errorf("OwnFirst = %v, want %v", got, want)
	}

	children = nil // the child was removed: the answer is asked anew each time
	if f.IsChild("child1") {
		t.Error("a removed child is still a child")
	}
}
