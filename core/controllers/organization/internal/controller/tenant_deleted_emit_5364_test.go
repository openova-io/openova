// tenant_deleted_emit_5364_test.go — pins the #5364 emit-on-finalizer fix.
//
// Root cause (#5364): Org teardown is SPLIT across two producers.
//  1. The org-controller finalizer prunes the per-Org vCluster Flux +
//     tenant-networking (this file's Reconciler).
//  2. The provisioning service's `tenant.deleted` consumer prunes the
//     `org-tenants` gitops dir (the <slug> Namespace manifest + tenant
//     HelmReleases from the org-tenants Flux Kustomization inventory).
//
// The tenant-service's DELETE /api/organizations/{id} route publishes
// tenant.deleted → half #2 runs. But a raw `kubectl delete organization`
// runs ONLY the org-controller (half #1) and never publishes tenant.deleted,
// so the org-tenants dir survives and the Kustomization perpetually recreates
// the ns + HRs. The fix makes the org-controller finalizer ALSO publish
// tenant.deleted so BOTH halves fire on ANY Org-CR delete.
//
// These tests pin the three behaviors the fix must guarantee:
//  1. The delete branch publishes a tenant.deleted{slug} event via the
//     injected publisher.
//  2. With a nil publisher (no NATS), the teardown still completes without
//     error (degrade to pre-#5364 behavior).
//  3. While the message system does not confirm the event, the CR stays and
//     says why; once it does, the CR is gone (SVC-649). The teardown itself
//     goes on meanwhile.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"

	"k8s.io/apimachinery/pkg/types"
)

// fakeTenantEventPublisher records every Publish call so the tests can assert
// the subject + envelope. When err is set, Publish returns it (to exercise the
// path of a stopped message system). Implements controller.TenantEventPublisher.
type fakeTenantEventPublisher struct {
	mu       sync.Mutex
	subjects []string
	events   []*natsbus.Event
	err      error
}

func (f *fakeTenantEventPublisher) Publish(_ context.Context, subject string, ev *natsbus.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subjects = append(f.subjects, subject)
	f.events = append(f.events, ev)
	return f.err
}

func (f *fakeTenantEventPublisher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// deleteReq is the reconcile request for the sampleOrg (name == slug == "acme").
var deleteReq = ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

// driveToDeletion brings the sampleOrg to steady state (adds the
// per-org-realm finalizer so the CR is held through deletion), then marks it
// for deletion. The caller runs the delete-path Reconcile.
func driveToDeletion(t *testing.T, r *Reconciler) {
	t.Helper()
	// PerOrgRealmEnabled=true makes the reconciler add the per-org-realm
	// finalizer — the single finalizer that holds the CR long enough for the
	// deletion branch (and our publish) to run. The fakeKeycloak DeleteRealm is
	// a no-op-safe stub.
	r.PerOrgRealmEnabled = true
	reconcileTwice(t, r, "acme")
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatalf("get steady: %v", err)
	}
	if !containsFinalizer(got.Finalizers, PerOrgRealmFinalizer) {
		t.Fatalf("precondition: per-org-realm finalizer should hold the CR, got %v", got.Finalizers)
	}
	if err := r.Delete(context.Background(), &got); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// setErr stops (an error) or returns (nil) the message system.
func (f *fakeTenantEventPublisher) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// TestReconcile_Delete_PublishesTenantDeleted pins behavior #1: the deletion
// branch publishes a tenant.deleted event on the canonical subject with the
// Org slug in both the tenant_id and the {id, slug} payload, and with the id of
// its tenant, which tells it from a new Organization of the same name.
func TestReconcile_Delete_PublishesTenantDeleted(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	if org.Labels == nil {
		org.Labels = map[string]string{}
	}
	org.Labels[orgTenantIDLabel] = "org-9c21"
	r, _, _ := makeReconciler(t, org)
	fp := &fakeTenantEventPublisher{}
	r.TenantEventPublisher = fp

	driveToDeletion(t, r)

	if fp.count() != 0 {
		t.Fatalf("no publish should occur before the delete-path reconcile, got %d", fp.count())
	}
	if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
		t.Fatalf("delete reconcile: %v", err)
	}

	if fp.count() == 0 {
		t.Fatalf("delete branch must publish tenant.deleted, got 0 publishes")
	}
	if fp.subjects[0] != natsbus.SubjectTenantDeleted {
		t.Errorf("publish subject = %q, want %q", fp.subjects[0], natsbus.SubjectTenantDeleted)
	}
	ev := fp.events[0]
	if ev.Type != "tenant.deleted" {
		t.Errorf("event type = %q, want tenant.deleted", ev.Type)
	}
	if ev.Source != "organization-controller" {
		t.Errorf("event source = %q, want organization-controller", ev.Source)
	}
	if ev.TenantID != "acme" {
		t.Errorf("event tenant_id = %q, want acme", ev.TenantID)
	}
	var payload struct {
		ID       string `json:"id"`
		Slug     string `json:"slug"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.Unmarshal(ev.Data, &payload); err != nil {
		t.Fatalf("unmarshal event data: %v", err)
	}
	if payload.Slug != "acme" {
		t.Errorf("payload.slug = %q, want acme (the provisioning consumer keys teardown off slug)", payload.Slug)
	}
	if payload.TenantID != "org-9c21" {
		t.Errorf("payload.tenant_id = %q, want org-9c21, the Organization's label", payload.TenantID)
	}
	if payload.ID == "" {
		t.Errorf("payload.id must be non-empty (envelope shape parity with tenant-service)")
	}
}

// TestReconcile_Delete_NilPublisher_NoError pins behavior #2: with NO publisher
// wired (Catalyst-Zero / NATS_URL unset), the teardown still completes without
// error and the CR tombstones — degrade to pre-#5364 behavior, never a wedge.
func TestReconcile_Delete_NilPublisher_NoError(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	r, _, _ := makeReconciler(t, org)
	// r.TenantEventPublisher is nil (default).

	driveToDeletion(t, r)

	if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
		t.Fatalf("delete reconcile with nil publisher must not error: %v", err)
	}
	// The finalizer must have been dropped → the CR is fully deleted.
	var gone orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &gone); !apierrors.IsNotFound(err) {
		t.Errorf("CR should tombstone after teardown (finalizer dropped), get err = %v (want NotFound)", err)
	}
}

var errStopped = errors.New("message system stopped")

// mustBeHeld fails unless the deleted Organization still exists with exactly
// these finalizers and says in its status that it waits for the message system.
func mustBeHeld(t *testing.T, r *Reconciler, finalizers ...string) {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), deleteReq.NamespacedName, &org); err != nil {
		t.Fatalf("the Organization must stay until its end is announced: %v", err)
	}
	if !slices.Equal(org.Finalizers, finalizers) {
		t.Errorf("finalizers = %v, want %v", org.Finalizers, finalizers)
	}
	for _, c := range org.Status.Conditions {
		if c.Type == TeardownConditionType {
			if c.Status != "True" || c.Reason != EndAnnouncementWaitReason || c.Message != endAnnouncementWaitMessage {
				t.Errorf("condition %s = %s/%s %q", c.Type, c.Status, c.Reason, c.Message)
			}
			return
		}
	}
	t.Errorf("no condition %s says what the deletion waits for: %+v", TeardownConditionType, org.Status.Conditions)
}

func mustBeGone(t *testing.T, r *Reconciler) {
	t.Helper()
	var org orgapi.Organization
	if err := r.Get(context.Background(), deleteReq.NamespacedName, &org); !apierrors.IsNotFound(err) {
		t.Fatalf("the Organization must be gone, get err = %v, finalizers = %v", err, org.Finalizers)
	}
}

// TestReconcile_Delete_MessageSystemStopped_HeldUntilConfirmed pins behavior
// #3: deleted while the message system is stopped, the Organization is torn
// down but stays, with a plain reason; each pass ends with the error that makes
// the work queue's pauses grow; when the message system is back the event is
// confirmed, the same one that was tried before, and the object is gone.
func TestReconcile_Delete_MessageSystemStopped_HeldUntilConfirmed(t *testing.T) {
	t.Parallel()
	org := sampleOrg()
	org.UID = "3f6c0f5e-0d5b-4a55-9a3e-6d1b8f0f7a11"
	org.Labels = map[string]string{orgTenantIDLabel: "org-9c21"}
	r, _, _ := makeReconciler(t, org)
	fp := &fakeTenantEventPublisher{err: errStopped}
	r.TenantEventPublisher = fp

	driveToDeletion(t, r)

	for range 3 {
		if res, err := r.Reconcile(context.Background(), deleteReq); !errors.Is(err, errStopped) {
			t.Fatalf("a pass without confirmation must end with its error, so that the pauses grow: %+v, %v", res, err)
		}
		mustBeHeld(t, r, EndAnnouncementFinalizer)
	}

	fp.setErr(nil)
	if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
		t.Fatalf("the message system is back: %v", err)
	}
	mustBeGone(t, r)
	if fp.count() != 4 {
		t.Errorf("publishes = %d, want 3 without and 1 with a confirmation", fp.count())
	}
	for i, ev := range fp.events {
		if ev.ID == "" || ev.ID != fp.events[0].ID {
			t.Errorf("attempt %d has id %q, want the id of the first, %q: a repeat is the same event", i, ev.ID, fp.events[0].ID)
		}
	}
}

// TestReconcile_Delete_NoOtherFinalizer_HeldUntilConfirmed: an Organization
// that needs no teardown of its own is held for the announcement too, and the
// next Organization of the same name has an event of its own.
func TestReconcile_Delete_NoOtherFinalizer_HeldUntilConfirmed(t *testing.T) {
	t.Parallel()
	var ids []string
	for _, uid := range []types.UID{"first", "second"} {
		org := sampleOrg()
		org.UID = uid
		r, _, _ := makeReconciler(t, org)
		fp := &fakeTenantEventPublisher{err: errStopped}
		r.TenantEventPublisher = fp
		reconcileTwice(t, r, "acme")
		if err := r.Delete(context.Background(), org); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := r.Reconcile(context.Background(), deleteReq); !errors.Is(err, errStopped) {
			t.Fatalf("err = %v, want %v", err, errStopped)
		}
		mustBeHeld(t, r, EndAnnouncementFinalizer)
		fp.setErr(nil)
		if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
			t.Fatalf("the message system is back: %v", err)
		}
		mustBeGone(t, r)
		ids = append(ids, fp.events[0].ID)
	}
	if ids[0] == ids[1] {
		t.Errorf("two Organizations of one name share the event id %q", ids[0])
	}
}

// TestReconcile_Delete_WithoutAnnouncementFinalizer_TeardownWaits: an
// Organization already being deleted when the controller learned the finalizer
// cannot take it; the finalizers it has hold it until the event is confirmed.
func TestReconcile_Delete_WithoutAnnouncementFinalizer_TeardownWaits(t *testing.T) {
	t.Parallel()
	r, _, _ := makeReconciler(t, sampleOrg())
	driveToDeletion(t, r) // no publisher yet, so no announcement finalizer
	fp := &fakeTenantEventPublisher{err: errStopped}
	r.TenantEventPublisher = fp

	if _, err := r.Reconcile(context.Background(), deleteReq); !errors.Is(err, errStopped) {
		t.Fatalf("err = %v, want %v", err, errStopped)
	}
	mustBeHeld(t, r, PerOrgRealmFinalizer)

	fp.setErr(nil)
	if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
		t.Fatalf("the message system is back: %v", err)
	}
	mustBeGone(t, r)
}

// TestReconcile_Delete_MessageSystemRemoved_Released: with the message system
// taken out of the configuration there is nobody to tell, so an Organization
// that carries the finalizer from before is not held by it.
func TestReconcile_Delete_MessageSystemRemoved_Released(t *testing.T) {
	t.Parallel()
	r, _, _ := makeReconciler(t, sampleOrg())
	r.TenantEventPublisher = &fakeTenantEventPublisher{}
	driveToDeletion(t, r)
	r.TenantEventPublisher = nil

	if _, err := r.Reconcile(context.Background(), deleteReq); err != nil {
		t.Fatalf("delete reconcile: %v", err)
	}
	mustBeGone(t, r)
}
