package controller

// CTL-208 renders the Organization's Keycloak HelmRelease and own-domain
// Certificate prune-disabled, so no Kustomization deletes them. Both live in
// the Organization's namespace, which the vcluster Kustomization prunes once
// the region file is gone; the namespace controller then deletes them. The
// controller's role grants only get, list and watch on helmreleases, and Flux
// is the one writer of the Flux kinds (ADR-0021 C6): the deletion never
// deletes the release, it waits for it to be gone, for a bounded time, and
// says so in the Organization's status. The Certificate (delete granted) is
// still deleted by name, and a failed delete of it holds the Organization.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const statefulSlug = "acme"

func statefulObj(gvk schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetAnnotations(map[string]string{gitops.PruneAnnotation: gitops.PruneDisabled})
	return u
}

func statefulExists(t *testing.T, c client.Client, gvk schema.GroupVersionKind, ns, name string) bool {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, u)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, ns, name, err)
	}
	return err == nil
}

func statefulReconciler() *Reconciler {
	return &Reconciler{Log: logr.Discard(), GiteaInClusterURL: "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth"}
}

// statefulClient seeds the Organization's two stateful objects and another
// Organization's Keycloak release. The client the controller gets refuses
// every HelmRelease delete with Forbidden, as the API server does for the
// organization-controller's role (get, list and watch on helmreleases), and
// refuses the kind named by refuse too; each Delete is recorded with whether
// the region file was still committed. flux is the same store without that
// gate: it stands in for Flux and the namespace controller.
func statefulClient(t *testing.T, r *Reconciler, refuse string, extra ...client.Object) (c, flux client.Client, deletes *[]string) {
	t.Helper()
	s := fluxScheme(t)
	for _, gvk := range []schema.GroupVersionKind{helmReleaseGVK, certificateGVK, gatewayGVK, workerPoolGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	fg := ensureTestRegionWiring(r)
	var recorded []string
	objs := append([]client.Object{
		statefulObj(helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease),
		statefulObj(certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)),
		statefulObj(helmReleaseGVK, "other", gitops.OrgTenantKeycloakRelease),
	}, extra...)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&orgapi.Organization{}).Build()
	gated := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			kind := obj.GetObjectKind().GroupVersionKind().Kind
			owner, repo := r.sovereignRegionRepo()
			_, committed := fg.get(owner + "/" + repo + "/" + perOrgRegionFilePath(r.regionFQDN(newTestOrg(statefulSlug)), testRegionA, statefulSlug))
			recorded = append(recorded, fmt.Sprintf("%s/%s/%s regionFile=%v", kind, obj.GetNamespace(), obj.GetName(), committed))
			if kind == "HelmRelease" || kind == refuse {
				return apierrors.NewForbidden(schema.GroupResource{Group: obj.GetObjectKind().GroupVersionKind().Group, Resource: strings.ToLower(kind) + "s"}, obj.GetName(), fmt.Errorf("refused"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	r.Client = gated
	return gated, base, &recorded
}

func noHelmReleaseDelete(t *testing.T, deletes []string) {
	t.Helper()
	for _, d := range deletes {
		if strings.HasPrefix(d, "HelmRelease/") {
			t.Errorf("the controller deleted a HelmRelease: %s (all deletes %v)", d, deletes)
		}
	}
}

// fluxRemovesTheRelease stands in for the namespace controller once Flux has
// pruned the Organization's namespace.
func fluxRemovesTheRelease(t *testing.T, flux client.Client) {
	t.Helper()
	if err := flux.Delete(context.Background(), statefulObj(helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease)); err != nil {
		t.Fatalf("flux delete: %v", err)
	}
}

func TestTeardownWaitsForFluxToRemoveTheKeycloakRelease(t *testing.T) {
	r := statefulReconciler()
	c, flux, deletes := statefulClient(t, r, "")
	ctx := context.Background()
	org := newTestOrg(statefulSlug)
	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("setup reconcile: %v", err)
	}
	*deletes = nil
	err := teardownPerOrgFluxApplied(t, r, ctx, org)
	var wait *fluxPruneWait
	if !errors.As(err, &wait) {
		t.Fatalf("teardown with the release present: %v; want a wait for Flux", err)
	}
	if !strings.Contains(wait.msg, "HelmRelease acme/bp-keycloak") {
		t.Errorf("the wait does not name what it waits for: %q", wait.msg)
	}
	noHelmReleaseDelete(t, *deletes)
	if want := "Certificate/acme/console-acme-tls regionFile=true"; len(*deletes) == 0 || (*deletes)[0] != want {
		t.Errorf("deletes in order %v; want %q first", *deletes, want)
	}
	if statefulExists(t, c, certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)) {
		t.Error("the deleted Organization's own-domain Certificate is left behind")
	}
	if !statefulExists(t, c, helmReleaseGVK, "other", gitops.OrgTenantKeycloakRelease) {
		t.Error("another Organization's Keycloak HelmRelease was deleted")
	}
	fluxRemovesTheRelease(t, flux)
	if err := teardownPerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("teardown after Flux removed the release: %v", err)
	}
}

func deletingOrgSince(ago time.Duration) *orgapi.Organization {
	o := newTestOrg(statefulSlug)
	o.Finalizers = []string{TenantNetworkingFinalizer}
	began := metav1.NewTime(time.Now().Add(-ago))
	o.DeletionTimestamp = &began
	return o
}

func deletingOrg() *orgapi.Organization { return deletingOrgSince(0) }

func reconcileStateful(t *testing.T, r *Reconciler, c client.Client) (ctrl.Result, *orgapi.Organization) {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: statefulSlug}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var org orgapi.Organization
	err = c.Get(context.Background(), types.NamespacedName{Name: statefulSlug}, &org)
	if apierrors.IsNotFound(err) {
		return res, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return res, &org
}

func teardownCondition(org *orgapi.Organization) *orgapi.Condition {
	for i := range org.Status.Conditions {
		if org.Status.Conditions[i].Type == TeardownConditionType {
			return &org.Status.Conditions[i]
		}
	}
	return nil
}

// The release exists and its delete is Forbidden. Before the repair the
// controller deleted it, got Forbidden and requeued forever with every
// finalizer held. Now it never deletes it, holds the finalizer while it waits
// and writes what it waits for into the status, the same message every pass.
func TestReconcileWaitsForTheKeycloakReleaseWithoutDeletingIt(t *testing.T) {
	r := statefulReconciler()
	c, _, deletes := statefulClient(t, r, "", deletingOrgSince(0))
	res, org := reconcileStateful(t, r, c)
	// No poll: one timer, at the deadline; the HelmRelease watch wakes it sooner.
	if res.RequeueAfter < keycloakReleaseFluxWait-time.Minute || res.RequeueAfter > keycloakReleaseFluxWait {
		t.Errorf("the wait requeues after %v; want one timer at the deadline, %v after the deletion began", res.RequeueAfter, keycloakReleaseFluxWait)
	}
	if org == nil || !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Fatalf("the Organization was released while its Keycloak release is there: %+v", org)
	}
	cond := teardownCondition(org)
	if cond == nil || cond.Reason != "WaitingForFlux" || !strings.Contains(cond.Message, "HelmRelease acme/bp-keycloak") {
		t.Fatalf("the status does not say what the deletion waits for: %+v", org.Status.Conditions)
	}
	first := cond.Message
	_, org = reconcileStateful(t, r, c)
	if cond := teardownCondition(org); cond == nil || cond.Message != first {
		t.Errorf("the wait message changes between passes (each change rewrites the status): %q then %+v", first, cond)
	}
	noHelmReleaseDelete(t, *deletes)
	if !statefulExists(t, c, helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease) {
		t.Error("the Keycloak release is gone without Flux")
	}
}

// Flux has pruned the release: its delete event passes the HelmRelease watch
// and enqueues the Organization, and that reconcile removes the finalizer.
func TestReconcileReleasesTheOrganizationOnceFluxRemovedTheRelease(t *testing.T) {
	r := statefulReconciler()
	c, flux, deletes := statefulClient(t, r, "", deletingOrgSince(0))
	if _, org := reconcileStateful(t, r, c); org == nil || !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Fatalf("released before Flux removed the release: %+v", org)
	}
	fluxRemovesTheRelease(t, flux)
	gone := statefulObj(helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease)
	if !helmReleaseChanged().Delete(event.DeleteEvent{Object: gone}) {
		t.Fatal("the HelmRelease watch drops the delete of the Organization's Keycloak release")
	}
	woken := r.organizationsForHelmRelease(context.Background(), gone)
	if len(woken) != 1 || woken[0].Name != statefulSlug {
		t.Fatalf("the delete of %s/%s enqueues %v; want the Organization %s", statefulSlug, gitops.OrgTenantKeycloakRelease, woken, statefulSlug)
	}
	if other := r.organizationsForHelmRelease(context.Background(), statefulObj(helmReleaseGVK, "other", gitops.OrgTenantKeycloakRelease)); len(other) != 0 {
		t.Errorf("a Keycloak release of no Organization enqueues %v", other)
	}
	if _, org := reconcileStateful(t, r, c); org != nil && containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Errorf("the finalizer is held after Flux removed the release: %v", org.Finalizers)
	}
	noHelmReleaseDelete(t, *deletes)
	if statefulExists(t, c, certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)) {
		t.Error("the deleted Organization's own-domain Certificate is left behind")
	}
}

// The wait is bounded: past it the Organization is released, and the release
// is left to Flux and the namespace controller, not deleted.
func TestReconcileReleasesTheOrganizationAfterTheBoundedWait(t *testing.T) {
	r := statefulReconciler()
	c, _, deletes := statefulClient(t, r, "", deletingOrgSince(keycloakReleaseFluxWait+time.Minute))
	if _, org := reconcileStateful(t, r, c); org != nil && containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Errorf("the finalizer is held past the bound: %v", org.Finalizers)
	}
	noHelmReleaseDelete(t, *deletes)
	if !statefulExists(t, c, helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease) {
		t.Error("the controller removed the Keycloak release")
	}
}

func TestReconcileFailedCertificateDeleteKeepsTheFinalizer(t *testing.T) {
	r := statefulReconciler()
	c, _, _ := statefulClient(t, r, "Certificate", deletingOrgSince(keycloakReleaseFluxWait+time.Minute))
	res, org := reconcileStateful(t, r, c)
	if res.RequeueAfter <= 0 {
		t.Errorf("Certificate refused: no retry (%+v)", res)
	}
	if org == nil || !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Errorf("Certificate refused: the finalizer is dropped: %+v", org)
	}
}
