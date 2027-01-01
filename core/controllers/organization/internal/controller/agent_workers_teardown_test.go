package controller

// CTL-830: the removal of an Organization is done only when its agent workers
// are gone; until then the status names what is still there and what holds it.

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

const heldWorkerFinalizer = "example.test/held"

// stored is the object as the API server holds it.
func stored(t *testing.T, c client.Client, like *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	out := watchObject(like.GroupVersionKind())
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(like), out); err != nil {
		t.Fatalf("read %s: %v", like.GetName(), err)
	}
	return out
}

// release lets the object go: its last finalizer is removed.
func release(t *testing.T, c client.Client, like *unstructured.Unstructured) {
	t.Helper()
	obj := stored(t, c, like)
	obj.SetFinalizers(nil)
	if err := c.Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

// The release and the workers are held back long after the time the Keycloak
// release is waited for: every pass keeps the finalizer and says why. Released
// one after the other, the removal ends with the second.
func TestReconcileHoldsTheRemovalUntilTheAgentWorkersAreGone(t *testing.T) {
	ctx := context.Background()
	r := statefulReconciler()
	runtime := acmeRelease("1.2.3", 1, 1, "True")
	runtime.SetLabels(map[string]string{OrganizationLabel: statefulSlug})
	runtime.SetFinalizers([]string{"finalizers.fluxcd.io"})
	pool := workersOfSlug(statefulSlug, 1, 1)
	pool.SetFinalizers([]string{heldWorkerFinalizer})
	c, flux, deletes := statefulClient(t, r, "", deletingOrgSince(24*time.Hour), runtime, pool, workersOfSlug("other", 1, 1))
	fluxRemovesTheRelease(t, flux)
	r.agentPlatform = newPlatformSeen()

	held := func(when string, names, notNames []string) {
		t.Helper()
		res, org := reconcileStateful(t, r, c)
		if org == nil || !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
			t.Fatalf("%s: the removal is reported as done while the agent workers are there", when)
		}
		// No poll: the watches wake it, the timer is the safety net.
		if res.RequeueAfter < agentWorkersWaitSafety-time.Minute || res.RequeueAfter > agentWorkersWaitSafety {
			t.Errorf("%s: requeue after %v; want the safety net of %v", when, res.RequeueAfter, agentWorkersWaitSafety)
		}
		cond := teardownCondition(org)
		if cond == nil || cond.Reason != AgentWorkersWaitReason {
			t.Fatalf("%s: the status does not say that the removal waits for the agent workers: %+v", when, org.Status.Conditions)
		}
		for _, w := range names {
			if !strings.Contains(cond.Message, w) {
				t.Errorf("%s: the status does not name %q: %q", when, w, cond.Message)
			}
		}
		for _, w := range notNames {
			if strings.Contains(cond.Message, w) {
				t.Errorf("%s: the status names %q: %q", when, w, cond.Message)
			}
		}
		first := *cond
		_, org = reconcileStateful(t, r, c)
		if again := *teardownCondition(org); again != first {
			t.Errorf("%s: the status is written again although nothing changed: %+v then %+v", when, first, again)
		}
	}
	const theRelease, thePool = "HelmRelease bp-kagent in namespace acme", "WorkerPool agents-acme in namespace ate-system"

	held("before Flux deletes them", []string{theRelease, thePool, "its deletion has not begun"}, []string{heldWorkerFinalizer, "agents-other"})
	select {
	case <-r.agentPlatform.ch:
	default:
		t.Error("the waiting removal does not begin the watch of the WorkerPools")
	}

	// Flux begins, and the uninstall fails.
	before := stored(t, c, runtime)
	if err := flux.Delete(ctx, stored(t, c, runtime)); err != nil {
		t.Fatal(err)
	}
	deleting := stored(t, c, runtime)
	if !helmReleaseChanged().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: deleting}) {
		t.Error("the watch drops the begin of the release's deletion")
	}
	for _, words := range []string{"the first failure", "the second failure"} {
		before = stored(t, c, runtime)
		failed := before.DeepCopy()
		_ = unstructured.SetNestedSlice(failed.Object, []any{map[string]any{"type": "Ready", "status": "False",
			"reason": "UninstallFailed", "message": words, "observedGeneration": int64(1)}}, "status", "conditions")
		if err := flux.Update(ctx, failed); err != nil {
			t.Fatal(err)
		}
		if !helmReleaseChanged().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: failed}) {
			t.Errorf("the watch drops %q", words)
		}
		held(words, []string{theRelease, "finalizers.fluxcd.io", "UninstallFailed: " + words, thePool}, nil)
	}

	// The release goes, the workers stay in their deletion.
	release(t, flux, runtime)
	if err := flux.Delete(ctx, stored(t, c, pool)); err != nil {
		t.Fatal(err)
	}
	held("without the release", []string{thePool, heldWorkerFinalizer}, []string{"HelmRelease"})

	last := stored(t, c, pool)
	release(t, flux, pool)
	if !agentWorkersChanged().Delete(event.DeleteEvent{Object: last}) {
		t.Error("the watch drops the delete of the workers")
	}
	if woken := r.organizationsForWorkerPool(ctx, last); len(woken) != 1 || woken[0].Name != statefulSlug {
		t.Fatalf("the delete of the workers enqueues %v; want the Organization %s", woken, statefulSlug)
	}
	if _, org := reconcileStateful(t, r, c); org != nil && len(org.Finalizers) > 0 {
		t.Errorf("the removal is not done although the workers are gone: %v", org.Finalizers)
	}
	noHelmReleaseDelete(t, *deletes)
}

// noKind answers for one kind as the API server's client does when the kind is
// not served.
type noKind struct {
	client.Reader
	gvk schema.GroupVersionKind
}

func (n noKind) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if obj.GetObjectKind().GroupVersionKind() == n.gvk {
		return &meta.NoKindMatchError{GroupKind: n.gvk.GroupKind(), SearchedVersions: []string{n.gvk.Version}}
	}
	return n.Reader.Get(ctx, key, obj, opts...)
}

// An installation without the agent platform removes its Organizations.
func TestReconcileRemovesAnOrganizationWhereNoWorkerPoolIsServed(t *testing.T) {
	r := statefulReconciler()
	c, flux, _ := statefulClient(t, r, "", deletingOrgSince(0))
	fluxRemovesTheRelease(t, flux)
	r.PodReader = noKind{Reader: c, gvk: workerPoolGVK}
	if _, org := reconcileStateful(t, r, c); org != nil && len(org.Finalizers) > 0 {
		t.Errorf("the removal waits for workers of a kind nobody serves: %+v", org.Status.Conditions)
	}
}

// A read that failed is not an absence.
func TestReconcileKeepsTheOrganizationWhenItsAgentWorkersCannotBeRead(t *testing.T) {
	namespace, name := gitops.AgentWorkerPool(statefulSlug)
	for _, unread := range []runtimeReadFails{
		{gvk: helmReleaseGVK, key: client.ObjectKey{Namespace: statefulSlug, Name: gitops.AgentRuntimeChart}},
		{gvk: workerPoolGVK, key: client.ObjectKey{Namespace: namespace, Name: name}},
	} {
		r := statefulReconciler()
		c, flux, _ := statefulClient(t, r, "", deletingOrgSince(24*time.Hour))
		fluxRemovesTheRelease(t, flux)
		unread.Reader = c
		r.PodReader = unread
		res, org := reconcileStateful(t, r, c)
		if org == nil || !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
			t.Fatalf("%s: the removal is reported as done although it could not be read", unread.gvk.Kind)
		}
		if res.RequeueAfter <= 0 {
			t.Errorf("%s: no retry after a failed read: %+v", unread.gvk.Kind, res)
		}
	}
}

// A change of an object that is not being deleted is not a change of what holds it.
func TestHeldByIsConstantOutsideADeletion(t *testing.T) {
	plain, touched := workersOfSlug(statefulSlug, 1, 1), workersOfSlug(statefulSlug, 1, 1)
	touched.SetFinalizers([]string{heldWorkerFinalizer})
	if agentWorkersChanged().Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: touched}) {
		t.Error("an update that says nothing of a deletion passes")
	}
	began := metav1.Now()
	touched.SetDeletionTimestamp(&began)
	if !agentWorkersChanged().Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: touched}) {
		t.Error("the begin of the deletion is dropped")
	}
}
