package k8scache

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestDefaultKinds_WebApplicationFirewall pins the kind the firewall routes
// and the Firewalls page read (NET-259): registered under the exact group,
// version and resource of the definition of bp-crossplane-claims,
// namespaced, optional (a cluster without the definition still starts the
// cache) and not sensitive, and its plural resolves to it.
func TestDefaultKinds_WebApplicationFirewall(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: "webapplicationfirewalls"}
	r := NewRegistry()
	var found *Kind
	for _, k := range DefaultKinds {
		if err := r.Add(k); err != nil {
			t.Fatalf("Add %q: %v", k.Name, err)
		}
		if k.Name == KindWebApplicationFirewall {
			k := k
			found = &k
		}
	}
	if KindWebApplicationFirewall != "webapplicationfirewall" {
		t.Fatalf("KindWebApplicationFirewall is %q, want the lowercase kind webapplicationfirewall", KindWebApplicationFirewall)
	}
	if found == nil {
		t.Fatalf("DefaultKinds has no kind %q", KindWebApplicationFirewall)
	}
	if found.GVR != gvr {
		t.Errorf("kind %q watches %s, want %s", found.Name, found.GVR, gvr)
	}
	if !found.Namespaced || !found.Optional || found.Sensitive {
		t.Errorf("kind %q: Namespaced=%v Optional=%v Sensitive=%v, want true true false", found.Name, found.Namespaced, found.Optional, found.Sensitive)
	}
	got, ok := r.Get(gvr.Resource)
	if !ok || got.Name != KindWebApplicationFirewall {
		t.Errorf("the plural %q resolves to %q (found %v), want %q", gvr.Resource, got.Name, ok, KindWebApplicationFirewall)
	}
}
