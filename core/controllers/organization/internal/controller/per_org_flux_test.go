// per_org_flux_test.go — PR #3700 §4.3 (deferred half of #3687). Locks the
// contract that reconciling an Organization CR find-or-creates the
// host-cluster Flux GitRepository + Kustomization that reconcile the
// per-Org `catalyst-tenant` repo's ./vcluster tree onto the host cluster —
// i.e. the wiring that makes the vCluster manifest the controller PUT to
// Gitea actually get APPLIED (closing the orphaned-bytes / phase=Pending
// gap slice 2 surfaced honestly).
package controller

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// fluxScheme registers the core types + the unstructured Flux GitRepository
// and Kustomization (and their List kinds) so the fake client can serve
// Get/Create/Update/Delete on them.
func fluxScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := orgapi.AddToScheme(s); err != nil {
		t.Fatalf("add orgapi scheme: %v", err)
	}
	for _, gvk := range []schema.GroupVersionKind{fluxGitRepositoryGVK, fluxKustomizationGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return s
}

func newTestOrg(slug string) *orgapi.Organization {
	o := &orgapi.Organization{}
	o.SetName(slug)
	o.Spec.Slug = slug
	o.Spec.SovereignRef = "t99.omani.works"
	o.Spec.Tier = "org"
	return o
}

func getFlux(t *testing.T, cl client.Client, gvk schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, ns, name, err)
	}
	return u
}

func TestReconcilePerOrgFlux_CreatesGitRepositoryAndKustomization(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()

	r := &Reconciler{
		Log:                 logr.Discard(),
		HostCluster:         "hz-fsn-rtz-prod",
		GiteaInClusterURL:   "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxNamespace:       "flux-system",
		FluxIntervalSeconds: 60,
		Branch:              "main",
		// #4285 — the chart default is non-empty; a local-Gitea source MUST
		// carry a secretRef (bp-gitea REQUIRE_SIGNIN_VIEW=true → 401 anon).
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl

	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrg(slug)); err != nil {
		t.Fatalf("reconcilePerOrgFlux: %v", err)
	}

	grName, ksName := perOrgFluxNames(slug)

	// --- GitRepository assertions ---
	gr := getFlux(t, cl, fluxGitRepositoryGVK, "flux-system", grName)
	if got := gr.GetAPIVersion(); got != "source.toolkit.fluxcd.io/v1" {
		t.Errorf("GitRepository apiVersion = %q, want source.toolkit.fluxcd.io/v1", got)
	}
	url, _, _ := unstructured.NestedString(gr.Object, "spec", "url")
	wantURL := "http://gitea-http.gitea.svc.cluster.local:3000/acme/catalyst-tenant.git"
	if url != wantURL {
		t.Errorf("GitRepository spec.url = %q, want %q", url, wantURL)
	}
	br, _, _ := unstructured.NestedString(gr.Object, "spec", "ref", "branch")
	if br != "main" {
		t.Errorf("GitRepository spec.ref.branch = %q, want main", br)
	}
	// #4285 — secretRef is mandatory for the (Sovereign-local) per-Org source.
	if name, found, _ := unstructured.NestedString(gr.Object, "spec", "secretRef", "name"); !found || name != "openova-org-tenants-git-auth" {
		t.Errorf("GitRepository spec.secretRef.name = %q (found=%v), want openova-org-tenants-git-auth", name, found)
	}
	if org, _, _ := unstructured.NestedString(gr.Object, "metadata", "labels", "openova.io/organization"); org != slug {
		t.Errorf("GitRepository missing openova.io/organization=%s label (got %q)", slug, org)
	}

	// --- Kustomization assertions ---
	ks := getFlux(t, cl, fluxKustomizationGVK, "flux-system", ksName)
	if got := ks.GetAPIVersion(); got != "kustomize.toolkit.fluxcd.io/v1" {
		t.Errorf("Kustomization apiVersion = %q, want kustomize.toolkit.fluxcd.io/v1", got)
	}
	path, _, _ := unstructured.NestedString(ks.Object, "spec", "path")
	if path != "./vcluster" {
		t.Errorf("Kustomization spec.path = %q, want ./vcluster", path)
	}
	prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune")
	if !prune {
		t.Errorf("Kustomization spec.prune must be true (so deleting the Org GCs the vCluster)")
	}
	srcKind, _, _ := unstructured.NestedString(ks.Object, "spec", "sourceRef", "kind")
	srcName, _, _ := unstructured.NestedString(ks.Object, "spec", "sourceRef", "name")
	if srcKind != "GitRepository" || srcName != grName {
		t.Errorf("Kustomization spec.sourceRef = {kind:%q name:%q}, want {GitRepository %s}", srcKind, srcName, grName)
	}
	// No targetNamespace — the rendered manifests carry their own namespace.
	if tns, found, _ := unstructured.NestedString(ks.Object, "spec", "targetNamespace"); found && tns != "" {
		t.Errorf("Kustomization spec.targetNamespace must be unset (manifests declare their own ns), got %q", tns)
	}

	// The admission rule release-account admits the platform's three releases of
	// this folder only from the account that applies it: Flux's own in the
	// namespace of the Kustomization, as long as that names no other.
	for _, field := range []string{"serviceAccountName", "kubeConfig"} {
		if v, found, _ := unstructured.NestedFieldNoCopy(ks.Object, "spec", field); found {
			t.Errorf("Kustomization spec.%s = %v: the releases below ./vcluster come from another account than platformWriter of bp-kyverno-policies", field, v)
		}
	}
	policies, err := os.ReadFile("../../../../../platform/kyverno-policies/chart/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "\n    platformWriter: system:serviceaccount:" + ks.GetNamespace() + ":kustomize-controller\n"; !strings.Contains(string(policies), want) {
		t.Errorf("the chart values of bp-kyverno-policies hold no line %q", want)
	}

	// No cross-namespace ownerRefs (the Fix #42 trap) on either CR.
	if len(gr.GetOwnerReferences()) != 0 {
		t.Errorf("GitRepository must carry NO ownerReferences (cross-namespace GC trap)")
	}
	if len(ks.GetOwnerReferences()) != 0 {
		t.Errorf("Kustomization must carry NO ownerReferences (cross-namespace GC trap)")
	}
}

func TestReconcilePerOrgFlux_SecretRefWhenConfigured(t *testing.T) {
	const slug = "globex"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "catalyst-gitea-flux-auth",

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrg(slug)); err != nil {
		t.Fatalf("reconcilePerOrgFlux: %v", err)
	}
	grName, _ := perOrgFluxNames(slug)
	gr := getFlux(t, cl, fluxGitRepositoryGVK, "flux-system", grName)
	name, found, _ := unstructured.NestedString(gr.Object, "spec", "secretRef", "name")
	if !found || name != "catalyst-gitea-flux-auth" {
		t.Errorf("GitRepository spec.secretRef.name = %q (found=%v), want catalyst-gitea-flux-auth", name, found)
	}
}

// TestReconcilePerOrgFlux_EmptySecretErrors is the #4285 guard at the org leg:
// reconciling a per-Org Flux source against the Sovereign-local Gitea with an
// empty FluxGiteaSecretRef MUST fail loudly (so a future forgotten chart
// default fails CI / the reconcile, not live as a 401 source) rather than
// emit a dead anonymous source.
func TestReconcilePerOrgFlux_EmptySecretErrors(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:               logr.Discard(),
		GiteaInClusterURL: "http://gitea-http.gitea.svc.cluster.local:3000",
		// FluxGiteaSecretRef intentionally empty — the #4285 defect.

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrg(slug)); err == nil {
		t.Fatal("expected error for empty FluxGiteaSecretRef on local-Gitea source, got nil")
	}
}

func TestReconcilePerOrgFlux_NoopWhenGiteaURLUnset(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{Log: logr.Discard(), OpenBaoListenerStage: "tls"} // GiteaInClusterURL empty
	r.Client = cl
	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrg(slug)); err != nil {
		t.Fatalf("reconcilePerOrgFlux (no-op path) returned error: %v", err)
	}
	grName, ksName := perOrgFluxNames(slug)
	// Neither CR must exist.
	gr := &unstructured.Unstructured{}
	gr.SetGroupVersionKind(fluxGitRepositoryGVK)
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "flux-system", Name: grName}, gr); err == nil {
		t.Errorf("GitRepository must NOT be created when GiteaInClusterURL is unset")
	}
	ks := &unstructured.Unstructured{}
	ks.SetGroupVersionKind(fluxKustomizationGVK)
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "flux-system", Name: ksName}, ks); err == nil {
		t.Errorf("Kustomization must NOT be created when GiteaInClusterURL is unset")
	}
}

func TestReconcilePerOrgFlux_IdempotentSecondPass(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth", // #4285 — mandatory for local Gitea

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	ctx := context.Background()
	org := newTestOrg(slug)

	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	grName, _ := perOrgFluxNames(slug)
	rv1 := getFlux(t, cl, fluxGitRepositoryGVK, "flux-system", grName).GetResourceVersion()

	// Second pass on a steady-state CR must NOT rewrite the GitRepository
	// (byte-equal spec → no Update → resourceVersion unchanged).
	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	rv2 := getFlux(t, cl, fluxGitRepositoryGVK, "flux-system", grName).GetResourceVersion()
	if rv1 != rv2 {
		t.Errorf("idempotency violated: GitRepository resourceVersion changed %q → %q on a no-op second pass", rv1, rv2)
	}
}

// TestReconcile_WiresPerOrgFluxEndToEnd drives the FULL Reconcile loop
// (Keycloak + Gitea + vCluster manifests + the new step 3b) with
// GiteaInClusterURL set, and asserts the per-Org Flux GitRepository +
// Kustomization land on the host cluster. This is the integration proof
// that creating an Organization CR now closes the Flux loop — the deferred
// half of #3687 — rather than leaving the vCluster manifest as orphaned
// bytes. Uses the shared makeReconciler harness (full Gitea/Keycloak fakes).
func TestReconcile_WiresPerOrgFluxEndToEnd(t *testing.T) {
	org := sampleOrg() // slug "acme"
	r, _, _ := makeReconciler(t, org)
	r.GiteaInClusterURL = "http://gitea-http.gitea.svc.cluster.local:3000"
	r.FluxNamespace = "flux-system"
	r.FluxIntervalSeconds = 60
	r.FluxGiteaSecretRef = "openova-org-tenants-git-auth" // #4285 — mandatory for local Gitea

	fg := ensureTestRegionWiring(r)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "acme"},
	}); err != nil {
		t.Fatalf("full Reconcile: %v", err)
	}
	// ADR-0015 D1 — the controller committed one file per region; every
	// region's file must exist, and region A's Flux applies its copy.
	for _, region := range []string{testRegionA, testRegionB} {
		if _, ok := fg.get("openova/sovereign-regions/" + perOrgRegionFilePath(org.Spec.SovereignRef, region, "acme")); !ok {
			t.Fatalf("no per-Org Flux file committed for region %s", region)
		}
	}
	fluxApplyRegionFile(t, r, fg, org, testRegionA)

	grName, ksName := perOrgFluxNames("acme")
	gr := getFlux(t, r.Client, fluxGitRepositoryGVK, "flux-system", grName)
	url, _, _ := unstructured.NestedString(gr.Object, "spec", "url")
	if url != "http://gitea-http.gitea.svc.cluster.local:3000/acme/catalyst-tenant.git" {
		t.Errorf("end-to-end: GitRepository spec.url = %q", url)
	}
	ks := getFlux(t, r.Client, fluxKustomizationGVK, "flux-system", ksName)
	if path, _, _ := unstructured.NestedString(ks.Object, "spec", "path"); path != "./vcluster" {
		t.Errorf("end-to-end: Kustomization spec.path = %q, want ./vcluster", path)
	}
}

func TestTeardownPerOrgFlux_DeletesBoth(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth", // #4285 — mandatory for local Gitea

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	ctx := context.Background()
	org := newTestOrg(slug)

	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("setup reconcile: %v", err)
	}
	if err := teardownPerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("teardownPerOrgFlux: %v", err)
	}
	grName, ksName := perOrgFluxNames(slug)
	gr := &unstructured.Unstructured{}
	gr.SetGroupVersionKind(fluxGitRepositoryGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "flux-system", Name: grName}, gr); err == nil {
		t.Errorf("GitRepository must be deleted after teardown")
	}
	ks := &unstructured.Unstructured{}
	ks.SetGroupVersionKind(fluxKustomizationGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "flux-system", Name: ksName}, ks); err == nil {
		t.Errorf("Kustomization must be deleted after teardown")
	}

	// Teardown is absent-as-success — a second teardown on already-gone CRs
	// must not error.
	if err := teardownPerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Errorf("second teardown (absent) must succeed, got %v", err)
	}
}

// newTestOrgPlan is newTestOrg with an explicit plan slug so the #4293 MAJOR-2
// tier-gate on the apps Kustomization (kubeConfig only for the vcluster tier)
// can be exercised.
func newTestOrgPlan(slug, planSlug string) *orgapi.Organization {
	o := newTestOrg(slug)
	o.Spec.PlanSlug = planSlug
	return o
}

// TestReconcilePerOrgFlux_AppsKustomization_VclusterTier is the #4293 MAJOR-2
// lock. The default-deny NetworkPolicy the gitops renderer writes to
// vcluster/apps/networkpolicy.yaml must be reconciled by SOMETHING. The
// `-vcluster` Kustomization reconciles ./vcluster (and omits apps/); the funnel
// apps-sync reads a DIFFERENT repo. So the org-controller authors a SECOND
// Kustomization `catalyst-tenant-<slug>-apps` over ./vcluster/apps. For the
// VCLUSTER tier it carries spec.kubeConfig → the NP lands in the vcluster
// apiserver (the syncer reflects it to the host ns).
func TestReconcilePerOrgFlux_AppsKustomization_VclusterTier(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrgPlan(slug, "m")); err != nil {
		t.Fatalf("reconcilePerOrgFlux: %v", err)
	}
	appsName := perOrgAppsKustomizationName(slug)
	ks := getFlux(t, cl, fluxKustomizationGVK, "flux-system", appsName)

	if path, _, _ := unstructured.NestedString(ks.Object, "spec", "path"); path != "./vcluster/apps" {
		t.Errorf("apps Kustomization spec.path = %q, want ./vcluster/apps", path)
	}
	if tns, _, _ := unstructured.NestedString(ks.Object, "spec", "targetNamespace"); tns != slug {
		t.Errorf("apps Kustomization spec.targetNamespace = %q, want %q (rewrites the NP's apps ns → <slug>)", tns, slug)
	}
	// VCLUSTER tier MUST carry spec.kubeConfig referencing the vcluster mirror,
	// else the NP lands on the host (never reflected back in) — the bug B fixes.
	kcName, found, _ := unstructured.NestedString(ks.Object, "spec", "kubeConfig", "secretRef", "name")
	if !found {
		t.Fatalf("vcluster-tier apps Kustomization MISSING spec.kubeConfig — the NP would apply to the host, not the vcluster")
	}
	if kcName != perOrgKubeconfigSecretName(slug) {
		t.Errorf("apps Kustomization kubeConfig.secretRef.name = %q, want %q (must match the funnel apps-sync mirror)", kcName, perOrgKubeconfigSecretName(slug))
	}
	if kcKey, _, _ := unstructured.NestedString(ks.Object, "spec", "kubeConfig", "secretRef", "key"); kcKey != "config" {
		t.Errorf("apps Kustomization kubeConfig.secretRef.key = %q, want config", kcKey)
	}
	if prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune"); !prune {
		t.Errorf("apps Kustomization spec.prune must be true")
	}
}

// TestReconcilePerOrgFlux_AppsKustomization_EveryPlanRoutesThroughTheVcluster
// is the anti-creep guard for the per-Org Flux loop (founder 2026-09-10: every
// Organization has a vCluster). Every plan slug — s, free and the empty legacy
// slug included, which the removed #4292 tier gate used to apply straight to
// the host ns — gets an apps Kustomization that routes THROUGH the vCluster
// kubeconfig mirror. A plan-keyed `if` around spec.kubeConfig fails this on
// the first slug it excluded.
func TestReconcilePerOrgFlux_AppsKustomization_EveryPlanRoutesThroughTheVcluster(t *testing.T) {
	for _, plan := range []string{"", "free", "s", "m", "l", "xl", "flexi", "enterprise-2027"} {
		t.Run("plan="+plan, func(t *testing.T) {
			const slug = "acme"
			cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
			r := &Reconciler{
				Log:                logr.Discard(),
				GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
				FluxGiteaSecretRef: "openova-org-tenants-git-auth",

				OpenBaoListenerStage: "tls",
			}
			r.Client = cl
			if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrgPlan(slug, plan)); err != nil {
				t.Fatalf("reconcilePerOrgFlux: %v", err)
			}
			ks := getFlux(t, cl, fluxKustomizationGVK, "flux-system", perOrgAppsKustomizationName(slug))
			kcName, found, _ := unstructured.NestedString(ks.Object, "spec", "kubeConfig", "secretRef", "name")
			if !found {
				t.Fatalf("plan %q: apps Kustomization has NO spec.kubeConfig — the apps would land on the host ns outside the vCluster the org-controller authored for this Organization", plan)
			}
			if kcName != perOrgKubeconfigSecretName(slug) {
				t.Errorf("plan %q: kubeConfig.secretRef.name = %q, want %q", plan, kcName, perOrgKubeconfigSecretName(slug))
			}
			if kcKey, _, _ := unstructured.NestedString(ks.Object, "spec", "kubeConfig", "secretRef", "key"); kcKey != "config" {
				t.Errorf("plan %q: kubeConfig.secretRef.key = %q, want config", plan, kcKey)
			}
			// targetNamespace is the in-vCluster `<slug>` namespace (#4991).
			if tns, _, _ := unstructured.NestedString(ks.Object, "spec", "targetNamespace"); tns != slug {
				t.Errorf("plan %q: apps Kustomization spec.targetNamespace = %q, want %q", plan, tns, slug)
			}
		})
	}
}

// TestReconcilePerOrgFlux_HostAppsKustomization_AlwaysHostSide is the #4475 §1
// lock. The reserved-entity CiliumNetworkPolicy (vcluster/host-apps/) CANNOT
// apply into a CRD-less vcluster apiserver — so the org-controller authors a
// THIRD Kustomization `catalyst-tenant-<slug>-host-apps` over ./vcluster/host-apps
// that ALWAYS applies host-side (NO kubeConfig) for EVERY tier, targeting the
// host `<slug>` ns. For the vcluster tier this is the fix: without it the CNP in
// the kubeConfig-targeted apps tree wedged the whole tree.
func TestReconcilePerOrgFlux_HostAppsKustomization_AlwaysHostSide(t *testing.T) {
	// Every plan must get the host-apps Kustomization, and NONE may carry a
	// kubeConfig.
	for _, plan := range []string{"m", "s", "free", ""} {
		t.Run("plan="+plan, func(t *testing.T) {
			const slug = "acme"
			cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
			r := &Reconciler{
				Log:                logr.Discard(),
				GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
				FluxGiteaSecretRef: "openova-org-tenants-git-auth",

				OpenBaoListenerStage: "tls",
			}
			r.Client = cl
			if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrgPlan(slug, plan)); err != nil {
				t.Fatalf("reconcilePerOrgFlux: %v", err)
			}
			ks := getFlux(t, cl, fluxKustomizationGVK, "flux-system", perOrgHostAppsKustomizationName(slug))

			if path, _, _ := unstructured.NestedString(ks.Object, "spec", "path"); path != "./vcluster/host-apps" {
				t.Errorf("host-apps Kustomization spec.path = %q, want ./vcluster/host-apps", path)
			}
			if tns, _, _ := unstructured.NestedString(ks.Object, "spec", "targetNamespace"); tns != slug {
				t.Errorf("host-apps Kustomization spec.targetNamespace = %q, want %q", tns, slug)
			}
			// CRITICAL (#4475 §1): the host-apps Kustomization must NEVER carry a
			// kubeConfig — the CNP can only apply where Cilium's CRD lives (the
			// host), regardless of tier. A kubeConfig would route it into the
			// CRD-less vcluster apiserver and wedge.
			if _, found, _ := unstructured.NestedMap(ks.Object, "spec", "kubeConfig"); found {
				t.Errorf("host-apps Kustomization (plan=%q) MUST NOT carry kubeConfig — the CNP must apply host-side where Cilium's CRD lives", plan)
			}
			if prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune"); !prune {
				t.Errorf("host-apps Kustomization spec.prune must be true")
			}
		})
	}
}

// TestReconcilePerOrgFlux_AppsKustomization_NoCNPInVclusterTree is the companion
// #4475 §1 guard: the vcluster-tier apps Kustomization (kubeConfig-targeted into
// the vcluster apiserver) reconciles ./vcluster/apps — which must carry ONLY the
// syncable K8s NetworkPolicy, NOT the CNP. (Path-level separation; the gitops
// render test proves the CNP file lives under host-apps/.)
func TestReconcilePerOrgFlux_AppsKustomization_NoCNPInVclusterTree(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	if err := reconcilePerOrgFluxApplied(t, r, context.Background(), newTestOrgPlan(slug, "m")); err != nil {
		t.Fatalf("reconcilePerOrgFlux: %v", err)
	}
	// The vcluster-tier apps Kustomization (kubeConfig) reconciles ./vcluster/apps.
	apps := getFlux(t, cl, fluxKustomizationGVK, "flux-system", perOrgAppsKustomizationName(slug))
	if path, _, _ := unstructured.NestedString(apps.Object, "spec", "path"); path != "./vcluster/apps" {
		t.Errorf("apps Kustomization spec.path = %q, want ./vcluster/apps", path)
	}
	if _, found, _ := unstructured.NestedMap(apps.Object, "spec", "kubeConfig"); !found {
		t.Errorf("vcluster-tier apps Kustomization MUST carry kubeConfig (syncs the K8s NP through the vcluster apiserver)")
	}
	// The host-apps Kustomization (./vcluster/host-apps) is the distinct host-side
	// reconciler for the CNP.
	host := getFlux(t, cl, fluxKustomizationGVK, "flux-system", perOrgHostAppsKustomizationName(slug))
	if path, _, _ := unstructured.NestedString(host.Object, "spec", "path"); path != "./vcluster/host-apps" {
		t.Errorf("host-apps Kustomization spec.path = %q, want ./vcluster/host-apps", path)
	}
}

// TestTeardownPerOrgFlux_DeletesAppsKustomization — the apps Kustomization must
// be torn down with the rest of the per-Org Flux loop (#4293 MAJOR-2).
func TestTeardownPerOrgFlux_DeletesAppsKustomization(t *testing.T) {
	const slug = "acme"
	cl := fake.NewClientBuilder().WithScheme(fluxScheme(t)).Build()
	r := &Reconciler{
		Log:                logr.Discard(),
		GiteaInClusterURL:  "http://gitea-http.gitea.svc.cluster.local:3000",
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",

		OpenBaoListenerStage: "tls",
	}
	r.Client = cl
	ctx := context.Background()
	org := newTestOrgPlan(slug, "m")

	if err := reconcilePerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("setup reconcile: %v", err)
	}
	// Sanity: it exists before teardown.
	_ = getFlux(t, cl, fluxKustomizationGVK, "flux-system", perOrgAppsKustomizationName(slug))

	if err := teardownPerOrgFluxApplied(t, r, ctx, org); err != nil {
		t.Fatalf("teardownPerOrgFlux: %v", err)
	}
	ks := &unstructured.Unstructured{}
	ks.SetGroupVersionKind(fluxKustomizationGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "flux-system", Name: perOrgAppsKustomizationName(slug)}, ks); err == nil {
		t.Errorf("apps Kustomization must be deleted after teardown")
	}
	// #4475 §1: the host-apps Kustomization must also be torn down.
	hostKS := &unstructured.Unstructured{}
	hostKS.SetGroupVersionKind(fluxKustomizationGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "flux-system", Name: perOrgHostAppsKustomizationName(slug)}, hostKS); err == nil {
		t.Errorf("host-apps Kustomization must be deleted after teardown")
	}
}

// TestRenderPerOrgRegionFlux_TenMinuteIntervalOneMinuteRetry: CTL-132. With no
// configured interval every per-Org Flux object of a region polls every ten
// minutes and every Kustomization retries a failed apply after one minute; a
// configured interval moves the poll and never the retry. A GitRepository has
// no retryInterval. The home region's intent Kustomization (CTL-122) keeps
// the 10m and 1m of contract C4 whatever is configured, and its account has
// no spec.
func TestRenderPerOrgRegionFlux_TenMinuteIntervalOneMinuteRetry(t *testing.T) {
	for _, tc := range []struct {
		configured int
		want       string
	}{{0, "600s"}, {120, "120s"}} {
		r := &Reconciler{
			GiteaInClusterURL:   "http://gitea-http.gitea.svc.cluster.local:3000",
			FluxGiteaSecretRef:  "openova-org-tenants-git-auth",
			Regions:             testRegions,
			FluxIntervalSeconds: tc.configured,

			OpenBaoListenerStage: "tls",
		}
		for _, region := range []string{testRegionA, testRegionB} {
			objs, err := r.renderPerOrgRegionFlux(newTestOrg("acme"), region)
			if err != nil {
				t.Fatalf("configured %d, %s: %v", tc.configured, region, err)
			}
			kinds := ""
			for _, o := range objs {
				kinds += o.GetKind() + ","
				want, wantRetry := tc.want, "60s"
				if o.GetKind() == "ServiceAccount" {
					continue
				}
				if o.GetName() == perOrgIntentKustomizationName("acme") {
					want, wantRetry = "10m", "1m"
				}
				if got, _, _ := unstructured.NestedString(o.Object, "spec", "interval"); got != want {
					t.Errorf("configured %d, %s: %s %s spec.interval = %q, want %q", tc.configured, region, o.GetKind(), o.GetName(), got, want)
				}
				retry, found, _ := unstructured.NestedString(o.Object, "spec", "retryInterval")
				if o.GetKind() == "Kustomization" && retry != wantRetry {
					t.Errorf("configured %d, %s: Kustomization %s spec.retryInterval = %q (found=%v), want %q", tc.configured, region, o.GetName(), retry, found, wantRetry)
				}
				if o.GetKind() == "GitRepository" && found {
					t.Errorf("configured %d, %s: GitRepository %s carries spec.retryInterval %q", tc.configured, region, o.GetName(), retry)
				}
			}
			want := "GitRepository,Kustomization,Kustomization,Kustomization,Kustomization,"
			if region == testRegionA {
				want += "ServiceAccount,Kustomization,"
			}
			if kinds != want {
				t.Errorf("configured %d, %s: rendered kinds %q, want %q", tc.configured, region, kinds, want)
			}
		}
	}
}
