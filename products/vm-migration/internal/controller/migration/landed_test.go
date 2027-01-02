package migration

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
)

// TestADeletedMigrationKeepsItsLandedServer deletes a Migration whose machine
// has landed and plays the garbage collector on what the Migration owned: the
// server, the only running copy of the fenced source, is kept, not destroyed.
func TestADeletedMigrationKeepsItsLandedServer(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.converted()
	h.reconcile(migName)
	h.apply(migName, "")
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseValidating)
	h.reconcile(migName)
	h.finish(migName, "probe", ok("probe"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseLanded)

	mig := h.get(migName)
	name := h.wsName(migName)
	h.del(mig)
	// The fake API server has no garbage collector: delete what the
	// Migration controlled, as the garbage collector does.
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(landing.GVK.GroupVersion().WithKind(landing.GVK.Kind + "List"))
	if err := h.c.List(h.ctx, list, client.InNamespace(testNS)); err != nil {
		t.Fatal(err)
	}
	var collected []string
	for i := range list.Items {
		if ws := &list.Items[i]; metav1.IsControlledBy(ws, mig) {
			collected = append(collected, ws.GetName())
			h.del(ws)
		}
	}
	p := &landingtest.Provider{Client: h.c}
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: name}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(collected, []string{name}) || len(p.Destroyed) > 0 || !slices.Equal(p.Orphaned, []string{name}) {
		t.Fatalf("collected %q; the provider destroyed %q and kept %q, want %s kept", collected, p.Destroyed, p.Orphaned, name)
	}
}

// TestARehearsalServerGoesWithItsWorkspace: the source of a rehearsal runs
// on, so its server keeps the default policies and a deletion of its
// Workspace destroys it.
func TestARehearsalServerGoesWithItsWorkspace(t *testing.T) {
	h := newHarness(t)
	h.cfg.RehearsalSubnetID = "subnet-r"
	w := newWorld()
	cutoverFacts(w)
	h.install(w)
	h.migration(migName, rehearse)
	h.reconcile(migName)
	h.apply(migName, "")
	m := landingMachine(h.now)
	if err := landingPass(t, h, h.reconciler(), h.now).server(h.ctx, m); err != nil {
		t.Fatal(err)
	}
	ws := h.workspace(h.wsName(migName))
	if ws == nil || landing.Stage(ws) != landing.StageServer || landing.ManagementPolicies(ws) != nil {
		t.Fatalf("the rehearsal Workspace is %v at stage %q with policies %v, want stage server and the default policies", ws != nil, landing.Stage(ws), landing.ManagementPolicies(ws))
	}
}

// landingMachine is the machine in Landing since the time given, with its
// port and both volumes.
func landingMachine(since time.Time) *migrationv1alpha1.MachineStatus {
	s := metav1.NewTime(since)
	return &migrationv1alpha1.MachineStatus{ID: vmID, Phase: migrationv1alpha1.MachinePhaseLanding, PhaseSince: &s,
		Port:  &migrationv1alpha1.LandedPort{ID: "port-1", MAC: "fa:16:3e:00:00:01", IP: "10.0.0.5"},
		Disks: []migrationv1alpha1.MachineDisk{{Key: rootKey, VolumeID: "vol-root"}, {Key: dataKey, VolumeID: "vol-data"}}}
}

func landingPass(t *testing.T, h *harness, r *MigrationReconciler, now time.Time) *pass {
	t.Helper()
	p := &pass{r: r, mig: h.get(migName), now: metav1.NewTime(now)}
	if err := p.load(h.ctx); err != nil {
		t.Fatal(err)
	}
	return p
}

// refuseWorkspacePatches answers every patch of a Workspace as the landing
// rule answered the server stage of a Workspace made before a release roll.
func refuseWorkspacePatches(r *MigrationReconciler) {
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return apierrors.NewForbidden(schema.GroupResource{Group: landing.GVK.Group, Resource: "workspaces"}, obj.GetName(),
					fmt.Errorf("ValidatingAdmissionPolicy 'vm-migration-landing-workspaces' denied request: module address not allowed in %s", testNS))
			}
			return cl.Patch(ctx, obj, p, opts...)
		},
	})
}

// TestARefusedServerStageFailsTheMachineAfterTheApplyTimeout: a server stage
// the API server keeps refusing is retried until the apply timeout, then the
// machine fails with LandingFailed instead of staying in Landing.
func TestARefusedServerStageFailsTheMachineAfterTheApplyTimeout(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.converted()
	pass := func() error {
		r := h.reconciler()
		refuseWorkspacePatches(r)
		_, err := r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: migName}})
		return err
	}
	if err := pass(); err == nil || !strings.Contains(err.Error(), "module address not allowed") {
		t.Fatalf("a refused server stage within the apply timeout = %v, want the refusal to be retried", err)
	}
	h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	h.now = h.now.Add(h.cfg.applyTimeout() + time.Second)
	if err := pass(); err != nil {
		t.Fatalf("a refused server stage past the apply timeout = %v, want the machine failed", err)
	}
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhaseLanding || m.Error.Reason != migrationv1alpha1.ReasonLandingFailed ||
		!strings.Contains(m.Error.Message, "module address not allowed") {
		t.Fatalf("the error is %+v; want LandingFailed with the refusal", m.Error)
	}
}

// TestAColdCutoverWakesTheMigrationAtItsTime: a cold machine awaits its
// cutover from its first pass, and the pass asks to be woken at the cutover.
func TestAColdCutoverWakesTheMigrationAtItsTime(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	cold(w)
	h.install(w)
	cutover := t0.Add(2 * time.Hour)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(cutover)
		m.Spec.Cutover = &c
	})
	h.reconcile(migName)
	h.apply(migName, "")
	h.now = h.now.Add(time.Minute)
	res := h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseAwaitingCutover)
	if want := cutover.Sub(h.now); res.RequeueAfter != want {
		t.Fatalf("the pass asks to be woken in %s, want %s: at the cutover", res.RequeueAfter, want)
	}
	h.now = h.now.Add(res.RequeueAfter)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
}
