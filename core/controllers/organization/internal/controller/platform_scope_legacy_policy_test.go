package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

// legacyPlatformScopePolicy is the head of the file vcluster/platform-scope-policy.yaml
// as the controller wrote it before the policy moved to the current kinds: the
// legacy namespaced kind Policy of group kyverno.io (gate check CMP-G06 refuses it).
const legacyPlatformScopePolicy = `apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: org-platform-scope
  namespace: acme
spec:
  background: false
`

// TestReconcile_RewritesTheLegacyPlatformScopePolicy: an Organization whose
// boundary tree still holds the legacy Policy gets the file rewritten on its
// next reconcile, with the two current kinds and no legacy one, and nothing
// else is written. The boundary Kustomization that applies the tree prunes
// (TestReconcilePerOrgFlux_CreatesGitRepositoryAndKustomization asserts
// spec.prune true on the ./vcluster Kustomization), so Flux
// deletes the legacy Policy it applied once the file no longer holds it: no
// change by hand on a Sovereign.
func TestReconcile_RewritesTheLegacyPlatformScopePolicy(t *testing.T) {
	t.Parallel()
	r, gs, _ := makeReconciler(t, sampleOrg())
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	key := ""
	gs.mu.Lock()
	for k := range gs.files {
		if strings.HasSuffix(k, "/vcluster/platform-scope-policy.yaml") {
			key = k
		}
	}
	if key == "" {
		gs.mu.Unlock()
		t.Fatal("the first reconcile wrote no vcluster/platform-scope-policy.yaml")
	}
	f := gs.files[key]
	f.content = []byte(legacyPlatformScopePolicy)
	gs.files[key] = f
	updates := gs.updateFiles
	gs.mu.Unlock()

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if got := gs.updateFiles - updates; got != 1 {
		t.Errorf("the second reconcile updated %d files, want 1 (only the legacy policy file)", got)
	}
	body := string(gs.files[key].content)
	if strings.Contains(body, "apiVersion: kyverno.io/") || strings.Contains(body, "\nkind: Policy\n") {
		t.Errorf("%s still holds the legacy kind after the reconcile:\n%s", key, body)
	}
	for _, want := range []string{"kind: NamespacedMutatingPolicy\nmetadata:\n  name: org-platform-scope\n", "kind: NamespacedValidatingPolicy\nmetadata:\n  name: org-platform-scope-synced-pods\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("%s does not hold %q after the reconcile:\n%s", key, want, body)
		}
	}
}
