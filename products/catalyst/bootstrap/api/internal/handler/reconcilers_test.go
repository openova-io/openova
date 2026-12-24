// reconcilers_test.go — coverage for the #3996 lightweight ArgoCD/Flux
// management surface: LIST (status + revision + suspended), the audited
// reconcile patch via the dynamic client (no shell-out), the 409 of suspend
// and resume, and the RBAC 403 / unknown-kind 400 gates.
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// fakeManageDynamicFactory registers the manageable Flux GVRs (the six the
// management surface lists + patches) with the dynamic-fake client so the
// List + Patch calls resolve.
func fakeManageDynamicFactory(seed ...runtime.Object) (func(string) (dynamic.Interface, error), *dynamicfake.FakeDynamicClient) {
	scheme := runtime.NewScheme()
	listKinds := map[schema.GroupVersionResource]string{
		helmwatch.HelmReleaseGVR:    "HelmReleaseList",
		helmwatch.KustomizationGVR:  "KustomizationList",
		helmwatch.GitRepositoryGVR:  "GitRepositoryList",
		helmwatch.OCIRepositoryGVR:  "OCIRepositoryList",
		helmwatch.HelmRepositoryGVR: "HelmRepositoryList",
		helmwatch.HelmChartGVR:      "HelmChartList",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, seed...)
	return func(_ string) (dynamic.Interface, error) { return client, nil }, client
}

// helmReleaseObj builds an unstructured HelmRelease with the given Ready
// status + suspend + applied revision.
func helmReleaseObj(name string, ready bool, suspend bool, revision string) *unstructured.Unstructured {
	readyStatus := "True"
	if !ready {
		readyStatus = "False"
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2",
		"kind":       "HelmRelease",
		"metadata": map[string]any{
			"name":      name,
			"namespace": helmwatch.FluxNamespace,
		},
		"spec": map[string]any{"suspend": suspend},
		"status": map[string]any{
			"lastAppliedRevision": revision,
			"conditions": []any{map[string]any{
				"type":               "Ready",
				"status":             readyStatus,
				"reason":             "ReconciliationSucceeded",
				"message":            "Release reconciliation succeeded",
				"lastTransitionTime": "2026-06-20T10:00:00Z",
			}},
		},
	}}
}

// manageHarness wires a Handler with a deployment owned by ownerEmail (with
// a kubeconfig so sovereignDynamicClient/CoreClient use the injected fakes),
// the three management routes, and the seeded dynamic objects.
func manageHarness(t *testing.T, ownerEmail string, dynSeed ...runtime.Object) (*chi.Mux, *Handler, string) {
	t.Helper()
	h := New(silentLogger())
	factory, _ := fakeManageDynamicFactory(dynSeed...)
	h.dynamicFactory = factory
	h.coreFactory = func(_ string) (kubernetes.Interface, error) {
		return kfake.NewSimpleClientset(), nil
	}

	depID := "dep-manage"
	kubePath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubePath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	dep := &Deployment{
		ID:         depID,
		OwnerEmail: ownerEmail,
		Request:    provisioner.Request{SovereignFQDN: "t99.omani.works"},
		Result:     &provisioner.Result{KubeconfigPath: kubePath},
	}
	h.deployments.Store(depID, dep)

	r := chi.NewRouter()
	r.Get("/api/v1/deployments/{depId}/reconcilers", h.ListReconcilers)
	r.Get("/api/v1/deployments/{depId}/reconcilers/{kind}/{ns}/{name}/logs", h.GetReconcilerLogs)
	r.Post("/api/v1/deployments/{depId}/reconcilers/{kind}/{ns}/{name}/{action}", h.ReconcilerAction)
	return r, h, depID
}

func manageActionReq(depID, kind, ns, name, action string, claims *auth.Claims) *http.Request {
	url := "/api/v1/deployments/" + depID + "/reconcilers/" + kind + "/" + ns + "/" + name + "/" + action
	req := adminRequest(http.MethodPost, url, nil)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		if claims.Email != "" {
			req.Header.Set("X-User-Email", claims.Email)
		}
	}
	return req
}

// List returns the seeded reconcilers with live status + revision +
// suspended flag, and the reconciled/total counts.
func TestListReconcilers_StatusRevisionSuspended(t *testing.T) {
	r, _, depID := manageHarness(t, "",
		helmReleaseObj("bp-keycloak", true /*ready*/, false /*suspend*/, "0.4.1"),
		helmReleaseObj("bp-grafana", true, true /*suspended*/, "8.0.0"),
	)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, adminRequest(http.MethodGet,
		"/api/v1/deployments/"+depID+"/reconcilers", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Reconcilers []helmwatch.ManagedReconciler `json:"reconcilers"`
		Reconciled  int                           `json:"reconciled"`
		Total       int                           `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Total != 2 {
		t.Fatalf("want total=2, got %d", out.Total)
	}
	// Reconciled count = only the non-suspended Ready=True one (the suspended
	// row maps to Suspended, NOT Reconciled).
	if out.Reconciled != 1 {
		t.Fatalf("want reconciled=1 (suspended excluded), got %d", out.Reconciled)
	}
	byName := map[string]helmwatch.ManagedReconciler{}
	for _, rc := range out.Reconcilers {
		byName[rc.Name] = rc
	}
	kc := byName["bp-keycloak"]
	if kc.State != helmwatch.ManageStateReconciled || kc.Revision != "0.4.1" || kc.Suspended {
		t.Fatalf("keycloak row wrong: %+v", kc)
	}
	if kc.Controller != "helm-controller" {
		t.Fatalf("keycloak controller want helm-controller, got %q", kc.Controller)
	}
	gf := byName["bp-grafana"]
	if gf.State != helmwatch.ManageStateSuspended || !gf.Suspended {
		t.Fatalf("grafana row should be Suspended: %+v", gf)
	}
}

// Reconcile annotates reconcile.fluxcd.io/requestedAt on the live object via
// the dynamic client (no shell-out).
func TestReconcilerAction_Reconcile_AnnotatesRequestedAt(t *testing.T) {
	r, h, depID := manageHarness(t, "",
		helmReleaseObj("bp-keycloak", true, false, "0.4.1"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", helmwatch.FluxNamespace, "bp-keycloak", "reconcile", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	dyn, _ := h.dynamicFactory("")
	got, err := dyn.Resource(helmwatch.HelmReleaseGVR).Namespace(helmwatch.FluxNamespace).
		Get(context.Background(), "bp-keycloak", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after reconcile: %v", err)
	}
	ann := got.GetAnnotations()
	if ann[reconcileRequestedAtAnnotation] == "" {
		t.Fatalf("want %s annotation set, annotations=%v", reconcileRequestedAtAnnotation, ann)
	}
}

// #6795 — a reconcile on a HelmRelease must stamp the counter-clearing tokens
// too, with the SAME value. requestedAt alone is what an operator gets today
// when they press reconcile on the object they most often press it on: one
// whose install retries are exhausted (Stalled=True, RetriesExceeded).
// helm-controller reads requestedAt, sees the failure counter still above the
// limit, and does nothing — measured live on hw307, bp-chargeback stuck at
// installFailures=6 through repeated requestedAt patches.
func TestReconcilerAction_Reconcile_HelmReleaseAlsoResetsFailureCounters(t *testing.T) {
	r, h, depID := manageHarness(t, "",
		helmReleaseObj("bp-chargeback", false /*ready*/, false /*suspend*/, "0.1.2"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", helmwatch.FluxNamespace, "bp-chargeback", "reconcile", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	dyn, _ := h.dynamicFactory("")
	got, err := dyn.Resource(helmwatch.HelmReleaseGVR).Namespace(helmwatch.FluxNamespace).
		Get(context.Background(), "bp-chargeback", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after reconcile: %v", err)
	}
	ann := got.GetAnnotations()
	requested := ann[reconcileRequestedAtAnnotation]
	force := ann[fluxReconcileForceAtAnnotation]
	reset := ann[fluxReconcileResetAtAnnotation]
	if requested == "" || force == "" || reset == "" {
		t.Fatalf("want requestedAt+forceAt+resetAt all set, got requestedAt=%q forceAt=%q resetAt=%q",
			requested, force, reset)
	}
	// Matching values are the half that makes helm-controller honour them —
	// the proven #5261 shape. Three different timestamps would look right in a
	// diff and still leave the release stalled.
	if requested != force || requested != reset {
		t.Errorf("tokens must MATCH: requestedAt=%q forceAt=%q resetAt=%q", requested, force, reset)
	}
	// The response says which keys were written so a caller can tell a
	// counter-clearing retry from a bare nudge.
	var body struct {
		Annotations []string `json:"annotations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(body.Annotations) != 3 {
		t.Errorf("want the 3 written annotation keys echoed, got %v", body.Annotations)
	}
}

// A Kustomization has no failure counters, so it keeps the single-token patch:
// writing resetAt there would claim a capability the object does not have.
func TestReconcilerAction_Reconcile_NonHelmReleaseKeepsSingleToken(t *testing.T) {
	kustomization := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata": map[string]any{
			"name":      "catalyst-platform",
			"namespace": helmwatch.FluxNamespace,
		},
	}}
	r, h, depID := manageHarness(t, "", kustomization)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "Kustomization", helmwatch.FluxNamespace, "catalyst-platform", "reconcile", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%s", rec.Code, rec.Body.String())
	}
	dyn, _ := h.dynamicFactory("")
	got, err := dyn.Resource(helmwatch.KustomizationGVR).Namespace(helmwatch.FluxNamespace).
		Get(context.Background(), "catalyst-platform", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after reconcile: %v", err)
	}
	ann := got.GetAnnotations()
	if ann[reconcileRequestedAtAnnotation] == "" {
		t.Fatalf("want requestedAt set, annotations=%v", ann)
	}
	if ann[fluxReconcileResetAtAnnotation] != "" || ann[fluxReconcileForceAtAnnotation] != "" {
		t.Errorf("a Kustomization must not be stamped with HelmRelease retry tokens: %v", ann)
	}
}

// Suspend and resume change spec.suspend, which Git owns: each answers 409
// managed-by-git naming the reconciler, writes nothing and records nothing.
func TestReconcilerAction_SuspendResumeRefused(t *testing.T) {
	for _, c := range []struct {
		action    string
		suspended bool // spec.suspend before the request, and after it
	}{{"suspend", false}, {"resume", true}} {
		r, h, depID := manageHarness(t, "ops@t99.omani.works", helmReleaseObj("bp-keycloak", true, c.suspended, "0.4.1"))
		pub := &resourceAuditRecorder{}
		h.SetAuditBus(audit.NewBus(audit.BusConfig{Publisher: pub}))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", "flux-system", "bp-keycloak", c.action,
			&auth.Claims{Email: "ops@t99.omani.works", Tier: "operator"}))
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusConflict ||
			body["error"] != "managed-by-git" || body["owner"] != "HelmRelease flux-system/bp-keycloak" {
			t.Fatalf("%s: got %d %s, want 409 managed-by-git with owner HelmRelease flux-system/bp-keycloak", c.action, rec.Code, rec.Body.String())
		}
		dyn, _ := h.dynamicFactory("")
		got, err := dyn.Resource(helmwatch.HelmReleaseGVR).Namespace("flux-system").Get(context.Background(), "bp-keycloak", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s: get: %v", c.action, err)
		}
		if s, found, _ := unstructured.NestedBool(got.Object, "spec", "suspend"); !found || s != c.suspended || len(pub.events) != 0 {
			t.Fatalf("%s: spec.suspend %v (found %v), %d audit events; want %v unchanged and none", c.action, s, found, len(pub.events), c.suspended)
		}
	}
}

// Reconcile is an operation: recorded on the audit stream before the patch
// and after it. When the stream does not take the intent event (a bus
// without a Publisher) the answer is 503 audit-unavailable and nothing is
// patched.
func TestReconcilerAction_Reconcile_Audited(t *testing.T) {
	for _, durable := range []bool{true, false} {
		r, h, depID := manageHarness(t, "ops@t99.omani.works", helmReleaseObj("bp-keycloak", true, false, "0.4.1"))
		pub, config := &resourceAuditRecorder{}, audit.BusConfig{}
		if durable {
			config.Publisher = pub
		}
		h.SetAuditBus(audit.NewBus(config))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", "flux-system", "bp-keycloak", "reconcile",
			&auth.Claims{Email: "ops@t99.omani.works", Tier: "operator"}))
		dyn, _ := h.dynamicFactory("")
		got, err := dyn.Resource(helmwatch.HelmReleaseGVR).Namespace("flux-system").Get(context.Background(), "bp-keycloak", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("durable=%v: get: %v", durable, err)
		}
		requested := got.GetAnnotations()[reconcileRequestedAtAnnotation]
		if !durable {
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"audit-unavailable"`) || requested != "" {
				t.Fatalf("no stream: got %d %s, requestedAt %q; want 503 audit-unavailable and no patch", rec.Code, rec.Body.String(), requested)
			}
			continue
		}
		if rec.Code != http.StatusOK || requested == "" || !strings.Contains(rec.Body.String(), `"requestedBy":"ops@t99.omani.works"`) {
			t.Fatalf("got %d %s, requestedAt %q; want 200 by ops@t99.omani.works and the annotation", rec.Code, rec.Body.String(), requested)
		}
		wantOperation(t, "reconcile", pub.events, "reconcile", "HelmRelease flux-system/bp-keycloak", "ops@t99.omani.works", "ok")
	}
}

// A non-operator (viewer) session is denied 403. OwnerEmail empty on a
// Sovereign + OPERATOR_EMAIL cleared isolates the RBAC gate as the decision point.
func TestReconcilerAction_Forbidden_Viewer(t *testing.T) {
	t.Setenv("OPERATOR_EMAIL", "")
	t.Setenv("SOVEREIGN_FQDN", "console.example.com")
	r, _, depID := manageHarness(t, "", /* no owner */
		helmReleaseObj("bp-keycloak", true, false, "0.4.1"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", helmwatch.FluxNamespace, "bp-keycloak", "suspend",
		&auth.Claims{Email: "viewer@t99.omani.works", Tier: "viewer"}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403 for viewer, got %d; body=%s", rec.Code, rec.Body.String())
	}
}

// An unknown kind is rejected 400 before touching the cluster.
func TestReconcilerAction_UnknownKind(t *testing.T) {
	r, _, depID := manageHarness(t, "")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "Banana", "ns", "x", "reconcile", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for unknown kind, got %d; body=%s", rec.Code, rec.Body.String())
	}
}

// An unsupported action is rejected 400.
func TestReconcilerAction_UnsupportedAction(t *testing.T) {
	r, _, depID := manageHarness(t, "",
		helmReleaseObj("bp-keycloak", true, false, "0.4.1"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, manageActionReq(depID, "HelmRelease", helmwatch.FluxNamespace, "bp-keycloak", "delete", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for unsupported action, got %d; body=%s", rec.Code, rec.Body.String())
	}
}
