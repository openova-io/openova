package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// newOrgTenantHandlerWithDynamic wires the Organization pipeline deps AND a
// fake dynamic client (via SetSovereignDepsFactory) registering the
// Organization GVR, and an orgFluxSim over it (CTL-180): the #3687
// Organization step at the STSTenantRegistered → STSDone transition commits
// the file, which the sim applies to the fake apiserver as Flux does.
func newOrgTenantHandlerWithDynamic(t *testing.T) (*Handler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	// Every Organization this Handler creates resolves the Sovereign console record
	// (resolveSovereignConsoleIPv4) and takes TestMain's answer, no such host.
	askSeam(t, seamConsoleLookup)
	// The pipeline's step-7 console-TLS finaliser polls the console Gateway for
	// listener admission against a fake client that has no Gateway: it spent its
	// whole 60s budget in TestCreateOrgTenant_MintsOrganizationCR. Shrink it the
	// way newOrgPipelineHandlerWithCRs and org_console_tls_test.go do.
	prevBudget, prevInterval := orgConsoleListenerAdmitBudget, orgConsoleListenerAdmitPollInterval
	orgConsoleListenerAdmitBudget = 50 * time.Millisecond
	orgConsoleListenerAdmitPollInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		orgConsoleListenerAdmitBudget, orgConsoleListenerAdmitPollInterval = prevBudget, prevInterval
	})
	dir := t.TempDir()
	tenantStore, err := store.NewOrganizationProvisionStore(dir)
	if err != nil {
		t.Fatalf("tenant store: %v", err)
	}
	registry, err := store.NewTenantRegistry(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantRegistry(registry)
	h.SetOrganizationDeps(OrganizationDeps{
		Store:            tenantStore,
		GitOps:           &fakeGitOps{},
		DNS:              &fakeDNS{},
		KeycloakClients:  &fakeKCClients{},
		Events:           &fakeTenantEmitter{},
		TenantRegistry:   registry,
		OTECHFQDN:        "otech.example",
		OTECHIngressIPv4: "192.0.2.10",
		MaxRetryCount:    5,
	})

	scheme := runtime.NewScheme()
	gvrToList := map[schema.GroupVersionResource]string{
		organizationGVR(): "OrganizationList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToList)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
		return &sovereignDeps{core: nil, dyn: dyn}, nil
	})
	wireOrgFluxSim(t, h, dyn)
	return h, dyn
}

// TestCreateOrgTenant_MintsOrganizationCR is the #3687 binary DoD: a
// completed Organization create commits the Organization Flux applies, so
// `kubectl get organizations -A` is ≥1. Asserts the CR exists with the
// org-controller's spec shape (slug/displayName/kind/tier/billingMode/
// owners/tenantPublic).
func TestCreateOrgTenant_MintsOrganizationCR(t *testing.T) {
	h, dyn := newOrgTenantHandlerWithDynamic(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":     "acme",
			"admin_email":   "owner@acme.test",
			"company_name":  "Acme Corp",
			"domain_mode":   "free-subdomain",
			"parent_domain": "otech.example"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status: want 202 got %d body=%s", w.Code, w.Body.String())
	}
	var got orgTenantResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// #5501 — the CR mint is a SUBMIT, not a completion: the org-controller
	// authors the boundary from this CR and has not observed it yet (the CR
	// this request just POSTed carries no status), so the record holds at the
	// highest non-terminal state. This test's subject is the mint below; the
	// terminal-state contract is owned by
	// org_create_fake_green_5501_test.go.
	if got.State == store.STSDone {
		t.Fatalf("state: a create whose boundary was never observed must not report done (#5501), lastError=%s", got.LastError)
	}
	if got.State != store.STSTenantRegistered {
		t.Fatalf("state: want %s got %s (lastError=%s)", store.STSTenantRegistered, got.State, got.LastError)
	}

	// The Organization CR must now exist — the dead-object-model fix.
	org, err := dyn.Resource(organizationGVR()).Get(context.Background(), "acme", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Organization CR `acme` not created — `kubectl get organizations -A` would be 0: %v", err)
	}
	spec, _, _ := unstructuredNestedMap(org.Object, "spec")
	if spec["slug"] != "acme" {
		t.Errorf("spec.slug: want acme got %v", spec["slug"])
	}
	if spec["displayName"] != "Acme Corp" {
		t.Errorf("spec.displayName: want 'Acme Corp' got %v", spec["displayName"])
	}
	if spec["kind"] != "customer" {
		t.Errorf("spec.kind: want customer got %v", spec["kind"])
	}
	if spec["tier"] != "org" {
		t.Errorf("spec.tier: want org got %v", spec["tier"])
	}
	if spec["billingMode"] != "real" {
		t.Errorf("spec.billingMode: want real got %v", spec["billingMode"])
	}
	// #4292: an Organization minted without an explicit plan slug must still
	// carry spec.planSlug (defaulted to "s"), never empty — so the
	// org-controller always materializes a ResourceQuota + LimitRange.
	if spec["planSlug"] != "s" {
		t.Errorf("spec.planSlug: want s (default) got %v", spec["planSlug"])
	}
	if spec["sovereignRef"] != "otech.example" {
		t.Errorf("spec.sovereignRef: want otech.example got %v", spec["sovereignRef"])
	}
	owners, ok := spec["owners"].([]interface{})
	if !ok || len(owners) != 1 {
		t.Fatalf("spec.owners: want 1 owner got %v", spec["owners"])
	}
	owner0, _ := owners[0].(map[string]interface{})
	if owner0["email"] != "owner@acme.test" || owner0["role"] != "owner" {
		t.Errorf("spec.owners[0]: %v", owner0)
	}
	tp, ok := spec["tenantPublic"].(map[string]interface{})
	if !ok || tp["parentDomain"] != "otech.example" || tp["subdomain"] != "acme" {
		t.Errorf("spec.tenantPublic: %v", spec["tenantPublic"])
	}
	// Label back-reference to the Organization projection row.
	labels := org.GetLabels()
	if labels["openova.io/source"] != "org-tenant-funnel" {
		t.Errorf("label openova.io/source: %v", labels)
	}
}

// TestCreateOrgTenant_CommitsTheOrganizationAndWritesNoCR is CTL-180: the
// create commits the Organization's file of the fleet repository and writes
// nothing to the cluster. With Flux not applying, the file is in Git, the
// cluster has no Organization and no write reached it.
func TestCreateOrgTenant_CommitsTheOrganizationAndWritesNoCR(t *testing.T) {
	h, dyn := newOrgTenantHandlerWithDynamic(t)
	sim := orgSim(t, h)
	sim.off = true
	rec := store.OrganizationProvisionRecord{OrganizationID: "tid-9", State: store.STSTenantRegistered, Subdomain: "acme",
		AdminEmail: "owner@acme.test", CompanyName: "Acme Corp", ParentDomain: "otech.example", OTECHFQDN: "otech.example"}
	h.createOrgOrganizationCR(context.Background(), rec)

	file := sim.orgFile(t, "acme")
	if file == nil {
		t.Fatalf("no file %s in the fleet repository", intent.OrganizationPath(orgSimFQDN, "acme"))
	}
	want := organizationCR(rec, "otech.example").Object["spec"]
	if !reflect.DeepEqual(file.Object["spec"], want) || file.GetLabels()["openova.io/tenant-id"] != "tid-9" ||
		file.GetLabels()[intent.ManagedByLabel] != intent.ManagedByValue {
		t.Fatalf("the file: %v; want the spec %v, the tenant id and the label of Flux", file.Object, want)
	}
	ids := sim.changeIDs("Create Organization acme\n")
	if len(ids) != 1 || file.GetAnnotations()[intent.ChangeIDAnnotation] != ids[0] {
		t.Fatalf("commits %v, change-id annotation %q; want one create commit whose Change-Id the file carries", ids, file.GetAnnotations()[intent.ChangeIDAnnotation])
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() != "get" && a.GetVerb() != "list" && a.GetVerb() != "watch" {
			t.Fatalf("the create wrote to the cluster: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
	if _, err := dyn.Resource(organizationGVR()).Get(context.Background(), "acme", metav1.GetOptions{}); err == nil {
		t.Fatal("the Organization is in the cluster although Flux applied nothing")
	}
}

// TestCreateOrgTenant_OrganizationCR_Idempotent re-runs the pipeline against
// the same record and asserts the second create is a benign conflict on the
// file (no error, one commit, still exactly one CR).
func TestCreateOrgTenant_OrganizationCR_Idempotent(t *testing.T) {
	h, dyn := newOrgTenantHandlerWithDynamic(t)

	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "tid-1",
		State:           store.STSTenantRegistered,
		Subdomain:       "acme",
		AdminEmail:      "owner@acme.test",
		CompanyName:     "Acme",
		OTECHFQDN:       "otech.example",
		TenantNamespace: "org-tid-1",
	}
	// First create.
	h.createOrgOrganizationCR(context.Background(), rec)
	// Second create — must not error, must not duplicate.
	h.createOrgOrganizationCR(context.Background(), rec)

	list, err := dyn.Resource(organizationGVR()).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list organizations: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("want exactly 1 Organization CR after double-create, got %d", len(list.Items))
	}
	if n := len(orgSim(t, h).Commits()); n != 1 {
		t.Fatalf("want exactly 1 commit after double-create, got %d", n)
	}
}

// TestCreateOrgTenant_OrganizationCR_InvalidSlugSkipped asserts a subdomain
// that is a valid RFC-1123 label but NOT a valid Org slug (digit-leading)
// is skipped without panicking and without creating a CR.
func TestCreateOrgTenant_OrganizationCR_InvalidSlugSkipped(t *testing.T) {
	h, dyn := newOrgTenantHandlerWithDynamic(t)

	rec := store.OrganizationProvisionRecord{
		OrganizationID: "tid-2",
		State:       store.STSTenantRegistered,
		Subdomain:   "9acme", // digit-leading: valid subdomain, invalid Org slug
		AdminEmail:  "owner@acme.test",
		OTECHFQDN:   "otech.example",
	}
	h.createOrgOrganizationCR(context.Background(), rec)

	list, err := dyn.Resource(organizationGVR()).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list organizations: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("want 0 Organization CRs for invalid slug, got %d", len(list.Items))
	}
	if n := len(orgSim(t, h).Commits()); n != 0 {
		t.Fatalf("want 0 commits for invalid slug, got %d", n)
	}
}

// TestCreateOrgTenant_OrganizationCR_NoIntentSkipped asserts that when the
// Organization routes have no intent dependencies, the create is a logged
// no-op that does not panic — the Organization pipeline still completes.
func TestCreateOrgTenant_OrganizationCR_NoIntentSkipped(t *testing.T) {
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetOrganizationDeps(OrganizationDeps{OTECHFQDN: "otech.example"})
	// SetOrganizationIntent not called → intent-not-configured → skip.
	rec := store.OrganizationProvisionRecord{
		OrganizationID: "tid-3",
		State:       store.STSTenantRegistered,
		Subdomain:   "acme",
		AdminEmail:  "owner@acme.test",
		OTECHFQDN:   "otech.example",
	}
	h.createOrgOrganizationCR(context.Background(), rec) // no-op, no panic
}

// ensureOrganizationCR seeds the Organization of rec in the fake cluster dyn,
// as Flux applies its file: the state a converged create leaves behind.
func ensureOrganizationCR(ctx context.Context, dyn dynamic.Interface, rec store.OrganizationProvisionRecord, sovereignFQDN string) error {
	_, err := dyn.Resource(organizationGVR()).Create(ctx, organizationCR(rec, sovereignFQDN), metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// unstructuredNestedMap is a thin helper for reading spec out of the
// unstructured CR in assertions.
func unstructuredNestedMap(obj map[string]interface{}, key string) (map[string]interface{}, bool, error) {
	v, ok := obj[key]
	if !ok {
		return nil, false, nil
	}
	m, ok := v.(map[string]interface{})
	return m, ok, nil
}
