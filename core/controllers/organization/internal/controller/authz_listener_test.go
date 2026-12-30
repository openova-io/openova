package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// NET-171 — the controller commits the fence's exception org-fence-authz
// while the Organization declares the open-banking product: its
// spec.tenantPublic.passthroughHosts holds the label "fingate". No pod is read:
// the exception itself admits the sign-in service only to the pods labelled
// fingate.openova.io/listener=authz.

const (
	authzShared        = "acme/catalyst-tenant/vcluster/host-apps"
	authzBaseline      = "acme/catalyst-tenant/vcluster/region-baseline/host-apps"
	authzSharedFile    = authzShared + "/org-fence-authz.yaml"
	authzBaselineFile  = authzBaseline + "/org-fence-authz.yaml"
	authzSharedIndex   = authzShared + "/kustomization.yaml"
	authzBaselineIndex = authzBaseline + "/kustomization.yaml"
)

func reconcileAcme(t *testing.T, r *Reconciler, step string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatalf("%s: reconcile: %v", step, err)
	}
}

// checkAuthzException asserts both copies of the exception, their index
// entries and the fence's selector are present exactly when want is.
func checkAuthzException(t *testing.T, gs *giteaServer, step string, want bool) {
	t.Helper()
	for _, tree := range []string{authzShared, authzBaseline} {
		if _, got := gs.files[tree+"/org-fence-authz.yaml"]; got != want {
			t.Errorf("%s: %s/org-fence-authz.yaml committed = %v, want %v", step, tree, got, want)
		}
		fence, ok := gs.files[tree+"/org-fence.yaml"]
		if !ok {
			t.Fatalf("%s: the controller did not commit %s/org-fence.yaml", step, tree)
		}
		if left := strings.Contains(string(fence.content), "fingate.openova.io/listener"); left != want {
			t.Errorf("%s: %s/org-fence.yaml leaves the listener out = %v, want %v\n%s", step, tree, left, want, fence.content)
		}
		index, ok := gs.files[tree+"/kustomization.yaml"]
		if !ok {
			t.Fatalf("%s: the controller did not commit %s/kustomization.yaml", step, tree)
		}
		if listed := strings.Contains(string(index.content), "- org-fence-authz.yaml"); listed != want {
			t.Errorf("%s: %s/kustomization.yaml lists org-fence-authz.yaml = %v, want %v", step, tree, listed, want)
		}
	}
}

// inOneCommit asserts the changes named in want land together in exactly one
// of the commits made since before.
func inOneCommit(t *testing.T, gs *giteaServer, step string, before int, want []string) {
	t.Helper()
	commits := 0
	for _, batch := range gs.batches[before:] {
		hits := 0
		for _, w := range want {
			if slices.Contains(batch, w) {
				hits++
			}
		}
		if hits > 0 {
			commits++
		}
		if hits > 0 && hits != len(want) {
			t.Errorf("%s: a commit carries %d of the %d changes, want all of them: %v", step, hits, len(want), batch)
		}
	}
	if commits != 1 {
		t.Errorf("%s: the changes %v landed in %d commits, want 1: %v", step, want, commits, gs.batches[before:])
	}
}

func setPassthroughHosts(t *testing.T, r *Reconciler, hosts []string) {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &org); err != nil {
		t.Fatalf("get the Organization: %v", err)
	}
	org.Spec.TenantPublic.PassthroughHosts = hosts
	if err := r.Update(context.Background(), &org); err != nil {
		t.Fatalf("update the Organization: %v", err)
	}
}

// Only the label "fingate" in spec.tenantPublic.passthroughHosts renders the
// exception; the same word in another field, or another host label, does not.
func TestReconcile_TheDeclaredProductCommitsTheFenceException(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		set  func(*orgapi.Organization)
		want bool
	}{
		{"no declaration", func(*orgapi.Organization) {}, false},
		{"declared", func(o *orgapi.Organization) { o.Spec.TenantPublic.PassthroughHosts = []string{"fingate"} }, true},
		{"declared beside another host", func(o *orgapi.Organization) { o.Spec.TenantPublic.PassthroughHosts = []string{"api", "fingate"} }, true},
		{"another host", func(o *orgapi.Organization) { o.Spec.TenantPublic.PassthroughHosts = []string{"api"} }, false},
		{"the product field", func(o *orgapi.Organization) { o.Spec.TenantPublic.Product = "fingate" }, false},
	} {
		org := sampleOrg()
		c.set(org)
		r, gs, _ := makeReconciler(t, org)
		reconcileAcme(t, r, c.name)
		checkAuthzException(t, gs, c.name, c.want)
	}
}

// An Organization whose spec gains the label gets both files and the index
// entries in one commit; one that loses it loses them in one commit, the
// funnel's entry stays, and the steady state after it writes nothing and reads
// no file of the exception.
func TestReconcile_TheFenceExceptionFollowsTheDeclaration(t *testing.T) {
	t.Parallel()
	r, gs, _ := makeReconciler(t, sampleOrg())
	reconcileAcme(t, r, "without the label")
	checkAuthzException(t, gs, "without the label", false)

	setPassthroughHosts(t, r, []string{"fingate"})
	before := len(gs.batches)
	reconcileAcme(t, r, "gains the label")
	checkAuthzException(t, gs, "gains the label", true)
	inOneCommit(t, gs, "gains the label", before, []string{
		"create " + authzSharedFile, "create " + authzBaselineFile,
		"update " + authzSharedIndex, "update " + authzBaselineIndex,
	})

	idx := gs.files[authzSharedIndex] // the funnel adds its own entry to the shared index
	gs.files[authzSharedIndex] = fileEntry{sha: idx.sha + "-funnel", content: []byte(string(idx.content) + "  - app-wordpress-hostroute.yaml\n")}
	setPassthroughHosts(t, r, nil)
	before = len(gs.batches)
	reconcileAcme(t, r, "loses the label")
	checkAuthzException(t, gs, "loses the label", false)
	if !strings.Contains(string(gs.files[authzSharedIndex].content), "- app-wordpress-hostroute.yaml") {
		t.Errorf("the funnel's entry was dropped from the shared index:\n%s", gs.files[authzSharedIndex].content)
	}
	inOneCommit(t, gs, "loses the label", before, []string{
		"delete " + authzSharedFile, "delete " + authzBaselineFile,
		"update " + authzSharedIndex, "update " + authzBaselineIndex,
	})

	writes := gs.createFiles + gs.updateFiles
	reads := gs.reads[authzSharedFile] + gs.reads[authzBaselineFile]
	before = len(gs.batches)
	reconcileAcme(t, r, "steady state")
	checkAuthzException(t, gs, "steady state", false)
	if got := gs.createFiles + gs.updateFiles; got != writes || len(gs.batches) != before {
		t.Errorf("a steady-state reconcile without the label wrote %d files in %d commits", got-writes, len(gs.batches)-before)
	}
	if got := gs.reads[authzSharedFile] + gs.reads[authzBaselineFile]; got != reads {
		t.Errorf("a steady-state reconcile without the label read the retired file %d times", got-reads)
	}
}
