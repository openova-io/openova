package controller

import (
	"strings"
	"testing"
)

// TestReconcile_NamespaceCarriesTheKind: the committed namespace of an internal
// Organization says so. bp-sso-bridge reads it in a region without the control
// plane; without it no sign-in client of the Organization exists there.
func TestReconcile_NamespaceCarriesTheKind(t *testing.T) {
	for _, kind := range []string{"internal", "customer"} {
		org := sampleOrg()
		org.Spec.Kind = kind
		r, gs, _ := makeReconciler(t, org)
		// The first passes only add finalizers and ask for the next one.
		for pass := 0; pass < 5; pass++ {
			res, err := reconcileAcmeOnce(r)
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			if !res.Requeue {
				break
			}
		}
		f, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/namespace.yaml")
		if !ok {
			t.Fatalf("%s: no namespace committed", kind)
		}
		if !strings.Contains(string(f.content), "\n    openova.io/organization-kind: "+kind+"\n") {
			t.Errorf("%s: the namespace does not carry its kind:\n%s", kind, f.content)
		}
	}
}
