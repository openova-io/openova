package capabilityapi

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

// TestCapabilitiesOfAParent: a child's cluster is not one of the Sovereign's.
func TestCapabilitiesOfAParent(t *testing.T) {
	f := parentCache(t)
	if got := New(func() *k8scache.Factory { return f }, nil).cache().Clusters(); !slices.Equal(got, []string{"sovereign-parent"}) {
		t.Errorf("read from %v, want the Sovereign's own cluster", got)
	}
}
