package k8scache

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestDefaultKinds_MachineKinds pins the three inventory kinds of
// bp-machine-operations that the Machines page reads (INF-170): each is
// registered under its exact group, version and resource, namespaced,
// optional (a cluster without the Blueprint still starts the cache) and not
// sensitive, and the plural of each resolves to its own kind.
func TestDefaultKinds_MachineKinds(t *testing.T) {
	want := map[string]schema.GroupVersionResource{
		"machine":       {Group: "machines.openova.io", Version: "v1alpha1", Resource: "machines"},
		"machinesource": {Group: "machines.openova.io", Version: "v1alpha1", Resource: "machinesources"},
		"machinerun":    {Group: "machines.openova.io", Version: "v1alpha1", Resource: "machineruns"},
	}
	r := NewRegistry()
	found := map[string]Kind{}
	for _, k := range DefaultKinds {
		if err := r.Add(k); err != nil {
			t.Fatalf("Add %q: %v", k.Name, err)
		}
		if _, ok := want[k.Name]; ok {
			found[k.Name] = k
		}
	}
	for name, gvr := range want {
		k, ok := found[name]
		if !ok {
			t.Errorf("DefaultKinds has no kind %q", name)
			continue
		}
		if k.GVR != gvr {
			t.Errorf("kind %q watches %s, want %s", name, k.GVR, gvr)
		}
		if !k.Namespaced || !k.Optional || k.Sensitive {
			t.Errorf("kind %q: Namespaced=%v Optional=%v Sensitive=%v, want true true false", name, k.Namespaced, k.Optional, k.Sensitive)
		}
		got, ok := r.Get(gvr.Resource)
		if !ok || got.Name != name {
			t.Errorf("the plural %q resolves to %q (found %v), want %q", gvr.Resource, got.Name, ok, name)
		}
	}
}
