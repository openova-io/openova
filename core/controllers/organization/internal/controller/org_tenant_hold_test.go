package controller

// CTL-208 — the hold of an Organization behind the retired org-tenants source
// ends by an event of that source, never by a timer; every other render
// failure is retried on the timer.

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

func kustomization(ns, name string, suspend bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sourcehandover.GVK)
	u.SetNamespace(ns)
	u.SetName(name)
	u.Object["spec"] = map[string]any{"prune": true, "suspend": suspend}
	return u
}

func funnelSample() *orgapi.Organization {
	org := sampleOrg()
	org.Labels = map[string]string{orgSourceLabel: orgSourceFunnel, orgTenantIDLabel: "org-9c21"}
	return org
}

func readyOf(t *testing.T, c client.Client, name string) orgapi.Condition {
	t.Helper()
	var got orgapi.Organization
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &got); err != nil {
		t.Fatalf("get organization %s: %v", name, err)
	}
	for _, c := range got.Status.Conditions {
		if c.Type == "Ready" {
			return c
		}
	}
	t.Fatalf("organization %s has no Ready condition", name)
	return orgapi.Condition{}
}

// TestHeldOrganizationIsReleasedByTheSourcesDeleteNotATimer: the held reconcile
// sets no timer; the delete of the source passes the watch and maps to the held
// Organization; the reconcile that event starts writes the Organization's tree.
func TestHeldOrganizationIsReleasedByTheSourcesDeleteNotATimer(t *testing.T) {
	ctx := context.Background()
	source := kustomization(sourcehandover.Namespace, sourcehandover.Name, false)
	r, gs, _ := makeReconciler(t, funnelSample(), source)
	r.OrgKeycloakChartVersion = "1.5.33"
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("held reconcile: %v", err)
	}
	if res.RequeueAfter != 0 || res.Requeue {
		t.Fatalf("the hold set a timer (%+v); it must wait for an event of the source", res)
	}
	if got := readyOf(t, r.Client, "acme"); got.Reason != retiredSourceHoldReason {
		t.Fatalf("held: Ready reason %q, want %q", got.Reason, retiredSourceHoldReason)
	}
	if gs.createFiles+gs.updateFiles != 0 {
		t.Fatalf("held: %d file writes, want none", gs.createFiles+gs.updateFiles)
	}

	// The upgrade deletes the source: the event passes and names the Organization.
	if err := r.Delete(ctx, source); err != nil {
		t.Fatalf("delete the source: %v", err)
	}
	if !retiredSourceChanged().Delete(event.DeleteEvent{Object: source}) {
		t.Fatal("the delete of the retired source does not pass the watch")
	}
	reqs := r.organizationsForRetiredSource(ctx, source)
	if !reflect.DeepEqual(reqs, []reconcile.Request{req}) {
		t.Fatalf("the delete maps to %v, want [%v]", reqs, req)
	}

	// The reconcile that event starts writes the tree.
	if _, err := r.Reconcile(ctx, reqs[0]); err != nil {
		t.Fatalf("released reconcile: %v", err)
	}
	if gs.createFiles+gs.updateFiles == 0 {
		t.Fatalf("released: the reconcile after the source is gone wrote nothing (Ready %+v)", readyOf(t, r.Client, "acme"))
	}
	if got := readyOf(t, r.Client, "acme"); got.Reason == retiredSourceHoldReason {
		t.Fatalf("released: still held (%+v)", got)
	}
}

// TestRetiredSourceWatchPassesOnlyTheSource: the predicate and the map pass the
// one Kustomization flux-system/org-tenants, its suspend changes and nothing
// else, and the map names the funnel's Organizations only, sorted.
func TestRetiredSourceWatchPassesOnlyTheSource(t *testing.T) {
	p := retiredSourceChanged()
	src := kustomization(sourcehandover.Namespace, sourcehandover.Name, false)
	other := kustomization(sourcehandover.Namespace, "org-acme", false)
	elsewhere := kustomization("acme", sourcehandover.Name, false)
	suspended := kustomization(sourcehandover.Namespace, sourcehandover.Name, true)
	statusOnly := src.DeepCopy()
	statusOnly.Object["status"] = map[string]any{"lastAttemptedRevision": "main@sha1:2"}
	cases := []struct {
		name string
		got  bool
		want bool
	}{
		{"create of the source", p.Create(event.CreateEvent{Object: src}), true},
		{"delete of the source", p.Delete(event.DeleteEvent{Object: src}), true},
		{"suspend set", p.Update(event.UpdateEvent{ObjectOld: src, ObjectNew: suspended}), true},
		{"suspend cleared (a restore)", p.Update(event.UpdateEvent{ObjectOld: suspended, ObjectNew: src}), true},
		{"a status change of the source", p.Update(event.UpdateEvent{ObjectOld: src, ObjectNew: statusOnly}), false},
		{"another Kustomization", p.Delete(event.DeleteEvent{Object: other}), false},
		{"the same name in another namespace", p.Create(event.CreateEvent{Object: elsewhere}), false},
		{"a generic event", p.Generic(event.GenericEvent{Object: src}), false},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: passes %v, want %v", c.name, c.got, c.want)
		}
	}

	plain := sampleOrg()
	plain.Name = "plain"
	zeta, beta := funnelSample(), funnelSample()
	zeta.Name, beta.Name = "zeta", "beta"
	r, _, _ := makeReconciler(t, plain, zeta, beta)
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "beta"}}, {NamespacedName: types.NamespacedName{Name: "zeta"}}}
	if got := r.organizationsForRetiredSource(context.Background(), src); !reflect.DeepEqual(got, want) {
		t.Errorf("the source maps to %v, want %v", got, want)
	}
	if got := r.organizationsForRetiredSource(context.Background(), other); got != nil {
		t.Errorf("another Kustomization maps to %v, want nothing", got)
	}
}

// TestRenderFailureIsRetriedOnATimer: a render failure that is not the hold (an
// invalid mail setting) records ManifestRenderFailed and is retried on the
// timer: only the hold waits for an event.
func TestRenderFailureIsRetriedOnATimer(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name},
		Data: map[string]string{"MAIL_MODE": "bogus"}}
	r, gs, _ := makeReconciler(t, funnelSample(), cm)
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := readyOf(t, r.Client, "acme"); got.Reason != "ManifestRenderFailed" {
		t.Fatalf("Ready reason %q, want ManifestRenderFailed", got.Reason)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("a render failure is not retried (%+v)", res)
	}
}
