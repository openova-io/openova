package k8scache

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestDefaultKinds_SharedManagedServices pins the two kinds the removal of an Organization reads (SVC-666): the exact
// group, version and resource of the definitions of bp-crossplane-claims, namespaced, optional (a cluster without the
// definitions still starts the cache) and not sensitive.
func TestDefaultKinds_SharedManagedServices(t *testing.T) {
	for name, resource := range map[string]string{KindPostgresInstance: "postgresinstances", KindObjectBucket: "objectbuckets"} {
		n := 0
		for _, k := range DefaultKinds {
			if k.Name != name {
				continue
			}
			n++
			if want := (schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: resource}); k.GVR != want {
				t.Errorf("kind %s watches %s, want %s", name, k.GVR, want)
			}
			if !k.Namespaced || !k.Optional || k.Sensitive {
				t.Errorf("kind %s: Namespaced=%v Optional=%v Sensitive=%v, want true true false", name, k.Namespaced, k.Optional, k.Sensitive)
			}
		}
		if n != 1 {
			t.Errorf("DefaultKinds has %d kinds %s, want one", n, name)
		}
	}
}
