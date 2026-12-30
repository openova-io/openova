package k8scache

import (
	"fmt"
	"testing"
)

// TestDefaultKinds_AccessKinds pins the two access kinds of bp-guacamole that
// the access routes read (ACC-121): each under its exact group, version and
// resource, namespaced, optional (a cluster without the Blueprint still starts
// the cache), not sensitive, and the plural of each resolves to its own kind.
func TestDefaultKinds_AccessKinds(t *testing.T) {
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if err := r.Add(k); err != nil {
			t.Fatalf("Add %q: %v", k.Name, err)
		}
	}
	for name, plural := range map[string]string{KindAccessTarget: "accesstargets", KindAccessGrant: "accessgrants"} {
		k, ok := r.Get(plural)
		got := fmt.Sprintf("%v %s %s/%s/%s %v %v %v", ok, k.Name, k.GVR.Group, k.GVR.Version, k.GVR.Resource, k.Namespaced, k.Optional, k.Sensitive)
		if want := "true " + name + " access.openova.io/v1alpha1/" + plural + " true true false"; got != want {
			t.Errorf("the plural %q resolves to %q, want %q", plural, got, want)
		}
	}
}
