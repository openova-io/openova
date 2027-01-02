package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
)

// The installation's bucket release brings the archive of the runtime's
// database, in the region the kit's release states, and its arrival reaches
// every Organization.
func TestAgentRuntimeArchiveFollowsTheInstallationsBuckets(t *testing.T) {
	ctx := context.Background()
	r, gs := runtimeReconciler(t, kitKagentRelease(t))
	login := "acme/catalyst-tenant/" + gitops.SharedHostAppsDir + "/" + gitops.AgentRuntimeBackupDoc
	if _, err := r.Reconcile(ctx, acmeRequest); err != nil {
		t.Fatal(err)
	}
	if _, written := gs.files[login]; written {
		t.Fatal("an archive is written on an installation that makes no buckets")
	}

	store := watchObject(helmReleaseGVK)
	store.SetNamespace(orgruntime.KitNamespace)
	store.SetName(orgruntime.ObjectStore)
	if !helmReleaseChanged().Create(event.CreateEvent{Object: store}) || helmReleaseChanged().Update(event.UpdateEvent{ObjectOld: store, ObjectNew: store}) {
		t.Fatal("the watch takes the bucket release's create, and no update of it")
	}
	if got := r.organizationsForHelmRelease(ctx, store); !reflect.DeepEqual(got, []reconcile.Request{acmeRequest}) {
		t.Fatalf("the bucket release maps to %v, want every Organization", got)
	}
	if err := r.Create(ctx, store); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, acmeRequest); err != nil {
		t.Fatal(err)
	}
	if _, written := gs.files[login]; !written {
		t.Fatalf("no %s is written", login)
	}
	rt, err := r.readAgentRuntime(ctx, "id-1")
	if err != nil || rt.inputs == nil || !rt.inputs.Archive || rt.inputs.OrganizationID != "id-1" ||
		!strings.Contains(rt.inputs.ArchiveRegion, "SOVEREIGN_REGION_CANONICAL_LABEL") {
		t.Fatalf("read %+v %v", rt.inputs, err)
	}
}
