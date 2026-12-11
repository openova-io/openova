package controller

// CTL-208 — the Organization's Keycloak HelmRelease and own-domain Certificate
// are rendered prune-disabled, so no Kustomization deletes them; the
// Organization's deletion must, by name, before the Kustomizations go, and a
// failed delete must hold the Organization.

import (
	"context"
	"fmt"
	"slices"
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

// statefulClient seeds the Organization's two stateful objects and another
// Organization's Keycloak release; refuse names a kind whose Delete fails;
// each Delete is recorded with whether the region file was still committed.
func statefulClient(t *testing.T, r *Reconciler, refuse string, extra ...client.Object) (client.Client, *[]string) {
	t.Helper()
	s := fluxScheme(t)
	for _, gvk := range []schema.GroupVersionKind{helmReleaseGVK, certificateGVK, gatewayGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	fg := ensureTestRegionWiring(r)
	var deletes []string
	objs := append([]client.Object{
		statefulObj(helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease),
		statefulObj(certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)),
		statefulObj(helmReleaseGVK, "other", gitops.OrgTenantKeycloakRelease),
	}, extra...)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				kind := obj.GetObjectKind().GroupVersionKind().Kind
				owner, repo := r.sovereignRegionRepo()
				_, committed := fg.get(owner + "/" + repo + "/" + perOrgRegionFilePath(r.regionFQDN(newTestOrg(statefulSlug)), testRegionA, statefulSlug))
				deletes = append(deletes, fmt.Sprintf("%s/%s/%s regionFile=%v", kind, obj.GetNamespace(), obj.GetName(), committed))
				if kind == refuse {
					return apierrors.NewForbidden(schema.GroupResource{Resource: kind}, obj.GetName(), fmt.Errorf("refused"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
	r.Client = c
	return c, &deletes
}

func TestTeardownDeletesTheStatefulObjectsByNameBeforeTheKustomizations(t *testing.T) {
	r := &Reconciler{Log: logr.Discard(), GiteaInClusterURL: "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth"}
	c, deletes := statefulClient(t, r, "")
	ctx := context.Background()
	org := newTestOrg(statefulSlug)
	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("setup reconcile: %v", err)
	}
	*deletes = nil
	if err := teardownPerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("teardownPerOrgFlux: %v", err)
	}
	if statefulExists(t, c, helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease) {
		t.Error("the deleted Organization's Keycloak HelmRelease is left behind")
	}
	if statefulExists(t, c, certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)) {
		t.Error("the deleted Organization's own-domain Certificate is left behind")
	}
	if !statefulExists(t, c, helmReleaseGVK, "other", gitops.OrgTenantKeycloakRelease) {
		t.Error("another Organization's Keycloak HelmRelease was deleted")
	}
	// First the two by name, while the region file (and so every
	// Kustomization) still stands; only then a Flux object.
	want := []string{
		"HelmRelease/acme/bp-keycloak regionFile=true",
		"Certificate/acme/console-acme-tls regionFile=true",
	}
	got := *deletes
	if len(got) < len(want)+1 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("deletes in order %v; want %v first", *deletes, want)
	}
}

func deletingOrg() *orgapi.Organization {
	o := newTestOrg(statefulSlug)
	o.Finalizers = []string{TenantNetworkingFinalizer}
	now := metav1.NewTime(time.Now())
	o.DeletionTimestamp = &now
	return o
}

func TestReconcileFailedStatefulDeleteKeepsTheFinalizer(t *testing.T) {
	for _, refuse := range []string{"HelmRelease", "Certificate"} {
		r := &Reconciler{Log: logr.Discard()}
		c, _ := statefulClient(t, r, refuse, deletingOrg())
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: statefulSlug}})
		if err != nil {
			t.Fatalf("%s refused: reconcile: %v", refuse, err)
		}
		if res.RequeueAfter <= 0 {
			t.Errorf("%s refused: no retry (%+v)", refuse, res)
		}
		var org orgapi.Organization
		if err := c.Get(context.Background(), types.NamespacedName{Name: statefulSlug}, &org); err != nil {
			t.Fatalf("%s refused: the Organization is gone: %v", refuse, err)
		}
		if !containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
			t.Errorf("%s refused: the finalizer is dropped: %v", refuse, org.Finalizers)
		}
	}
	// The control: permitted, both go and the Organization is released.
	r := &Reconciler{Log: logr.Discard()}
	c, _ := statefulClient(t, r, "", deletingOrg())
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: statefulSlug}}); err != nil {
		t.Fatalf("permitted: reconcile: %v", err)
	}
	if statefulExists(t, c, helmReleaseGVK, statefulSlug, gitops.OrgTenantKeycloakRelease) ||
		statefulExists(t, c, certificateGVK, statefulSlug, gitops.OrgTenantCertificateName(statefulSlug)) {
		t.Error("permitted: a stateful object is left behind")
	}
	var org orgapi.Organization
	err := c.Get(context.Background(), types.NamespacedName{Name: statefulSlug}, &org)
	if err == nil && containsFinalizer(org.Finalizers, TenantNetworkingFinalizer) {
		t.Error("permitted: the finalizer is held after a clean teardown")
	}
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}
