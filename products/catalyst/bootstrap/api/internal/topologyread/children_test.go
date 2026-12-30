package topologyread

import (
	"log/slog"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// parentCache is the cache of a Sovereign that is itself a parent.
func parentCache(t *testing.T) *k8scache.Factory {
	t.Helper()
	f, err := k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.DiscardHandler), Registry: k8scache.NewRegistry(), Clusters: []k8scache.ClusterRef{
		{ID: "child1", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset()},
		{ID: "sovereign-parent", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	f.SetChildren(func() []string { return []string{"child1"} })
	return f
}

// TestEnvironmentsOfAParent: the Sovereign's own id reads its own cluster, a
// child's id the child's.
func TestEnvironmentsOfAParent(t *testing.T) {
	f := parentCache(t)
	rt := New(func() *k8scache.Factory { return f })
	for id, want := range map[string]string{"own": "sovereign-parent", "child1": "child1"} {
		if got := rt.cache(id).Clusters(); !slices.Equal(got, []string{want}) {
			t.Errorf("%s reads %v, want %s", id, got, want)
		}
	}
}
