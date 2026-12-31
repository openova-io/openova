package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// fakeGitOps records the renders of the initial Applications' values and
// renders none, as a Sovereign without the console's create function:
// CTL-208, the API commits nothing to Git for an Organization.
type fakeGitOps struct {
	mu      sync.Mutex
	renders []store.OrganizationProvisionRecord
}

func (f *fakeGitOps) RenderTenantOverlay(rec store.OrganizationProvisionRecord) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renders = append(f.renders, rec)
	return nil, errNoInitialApplicationRenderer
}

// fakeDNS records the BYO CNAME checks + returns canned responses.
type fakeDNS struct {
	mu         sync.Mutex
	cnameCalls []string
	cnameErr   error
}

func (f *fakeDNS) ValidateBYOCNAME(_ context.Context, byo, legacy string, accepted ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	tail := strings.Join(accepted, ",")
	f.cnameCalls = append(f.cnameCalls, byo+"->"+legacy+"|"+tail)
	return f.cnameErr
}

// fakeTenantEmitter records events.
type fakeTenantEmitter struct {
	mu      sync.Mutex
	created []store.OrganizationProvisionRecord
	deleted []store.OrganizationProvisionRecord
	changed []store.OrganizationProvisionRecord
}

func (f *fakeTenantEmitter) EmitOrganizationCreated(_ context.Context, r store.OrganizationProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, r)
	return nil
}
func (f *fakeTenantEmitter) EmitOrganizationStateChanged(_ context.Context, r store.OrganizationProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changed = append(f.changed, r)
	return nil
}
func (f *fakeTenantEmitter) EmitOrganizationDeleted(_ context.Context, r store.OrganizationProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, r)
	return nil
}

func newTestHandlerWithOrganizationDeps(t *testing.T) (*Handler, *fakeGitOps, *fakeDNS, *fakeTenantEmitter, *TenantIndex) {
	t.Helper()
	dir := t.TempDir()
	tenantStore, err := store.NewOrganizationProvisionStore(dir)
	if err != nil {
		t.Fatalf("tenant store: %v", err)
	}
	registry, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	gitops := &fakeGitOps{}
	dns := &fakeDNS{}
	emitter := &fakeTenantEmitter{}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantIndex(registry)
	h.SetOrganizationDeps(OrganizationDeps{
		Store:            tenantStore,
		GitOps:           gitops,
		DNS:              dns,
		Events:           emitter,
		OTECHFQDN:        "otech.example",
		OTECHIngressIPv4: "192.0.2.10",
		MaxRetryCount:    5,
	})
	wireOrgFluxSim(t, h, nil)
	return h, gitops, dns, emitter, registry
}

// TestCreateOrganization_RefusesASignInRealmOfThePlatform: the console's door
// answers 422 with a sentence for the name of a sign-in realm the platform owns,
// in any letter case, and for the realm of this Sovereign, and records nothing.
func TestCreateOrganization_RefusesASignInRealmOfThePlatform(t *testing.T) {
	t.Setenv("CATALYST_KC_REALM", "north")
	for _, slug := range []string{"sovereign", "Master", "catalyst", "openova", "north"} {
		t.Run(slug, func(t *testing.T) {
			h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations", strings.NewReader(
				`{"subdomain":"`+slug+`","admin_email":"admin@acme.test","company_name":"Acme","domain_mode":"free-subdomain"}`))
			w := httptest.NewRecorder()
			h.HandleCreateOrganization(w, req)
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), intent.OrganizationNameTaken) {
				t.Fatalf("%d %s, want 422 and the sentence that the name is taken", w.Code, w.Body.String())
			}
			if rows := h.orgTenantDeps.Store.List(); len(rows) != 0 {
				t.Fatalf("a refused name left a record: %+v", rows)
			}
		})
	}
}

func TestCreateOrganization_HappyPathFreeSubdomain(t *testing.T) {
	h, gitops, dns, emitter, registry := newTestHandlerWithOrganizationDeps(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":    "acme",
			"admin_email":  "admin@acme.test",
			"company_name": "Acme",
			"domain_mode":  "free-subdomain"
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
	// #5501 — the happy path is that every ORCHESTRATOR-side side effect ran
	// (asserted below: registry row present; the DNS
	// records and the console callback are the organization-controller's,
	// CTL-202 and CTL-203). It is NOT that the Organization is
	// provisioned: the boundary is authored downstream by the org-controller
	// and this handler has no in-cluster client here, so the substrate was
	// never observed. Terminal success over an unobserved substrate is the
	// defect (`state:"done"` in zero seconds over an empty cluster), so the
	// record holds at the highest non-terminal state.
	if got.State != store.STSTenantRegistered {
		t.Fatalf("state: want %s (all side effects committed, boundary unobserved) got %s (lastError=%s)",
			store.STSTenantRegistered, got.State, got.LastError)
	}
	if got.ConsoleHost != "console.acme.otech.example" {
		t.Errorf("console_host: %s", got.ConsoleHost)
	}
	_ = gitops // CTL-208: nothing is committed to Git; the org-controller reconciles the Organization
	// CTL-202: the pipeline writes no DNS record (the organization-controller
	// does) and checks no CNAME for a free subdomain.
	if len(dns.cnameCalls) != 0 {
		t.Errorf("dns calls of a free subdomain: want none got %v", dns.cnameCalls)
	}
	if len(emitter.created) != 1 || len(emitter.changed) < 5 {
		t.Errorf("events: created=%d changed=%d", len(emitter.created), len(emitter.changed))
	}

	// Tenant registry must have been populated.
	reg, ok := registry.Get("console.acme.otech.example")
	if !ok {
		t.Fatalf("registry: tenant not registered")
	}
	if reg.TenantKind != store.TenantKindOrg {
		t.Errorf("registry kind: %s", reg.TenantKind)
	}
	// #4290 — the per-Organization host namespace is the org-controller-owned
	// `<slug>` (the single boundary), NOT a stray `org-<uuid>`. The registry
	// row must reference that `<slug>` namespace so day-2 surfaces resolve to
	// the boundary the org-controller actually builds.
	if reg.OrganizationNamespace != "acme" {
		t.Errorf("registry namespace: want <slug> \"acme\" got %q", reg.OrganizationNamespace)
	}
}

// TestCreateOrganization_ANameStillHeldIsRefused — the console's order of a
// name whose former Organization still has a section of a shared bucket
// answers 409 organization-removing and keeps neither a record nor a file.
func TestCreateOrganization_ANameStillHeldIsRefused(t *testing.T) {
	h, _, _, emitter, _ := newTestHandlerWithOrganizationDeps(t)
	sim := wireOrgFluxSim(t, h, nil)
	seedOrgSection(t, sim, "acme")

	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		strings.NewReader(`{"subdomain":"acme","admin_email":"admin@acme.test","company_name":"Acme","domain_mode":"free-subdomain"}`)))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), binding.OrganizationRemoving) {
		t.Fatalf("the order of a held name: %d %s; want 409 %s", w.Code, w.Body.String(), binding.OrganizationRemoving)
	}
	if len(emitter.created) != 0 {
		t.Errorf("the refused order created %v", emitter.created)
	}
}

func TestCreateOrganization_BYOValidationSuccess(t *testing.T) {
	h, _, dns, _, registry := newTestHandlerWithOrganizationDeps(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":   "acme",
			"admin_email": "admin@acme.com",
			"domain_mode": "byo",
			"byo_domain":  "acme.com"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status: %d body=%s", w.Code, w.Body.String())
	}
	// Multi-domain Sovereign: the call now carries legacy=otech.example
	// AND the accepted-targets list (which on a single-domain Sovereign
	// degenerates to OTECHFQDN). The "|" separator is the test harness
	// shape — see fakeDNS.ValidateBYOCNAME.
	if got := dns.cnameCalls; len(got) != 1 || !strings.HasPrefix(got[0], "acme.com->otech.example|") {
		t.Errorf("byo cname call shape: %v", got)
	}
	if _, ok := registry.Get("console.acme.com"); !ok {
		t.Errorf("byo tenant not registered")
	}
}

func TestCreateOrganization_BYOValidationFailureMarksTerminal(t *testing.T) {
	h, _, dns, _, registry := newTestHandlerWithOrganizationDeps(t)
	dns.cnameErr = errBYOCNAMEMismatch

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":   "acme",
			"admin_email": "admin@acme.com",
			"domain_mode": "byo",
			"byo_domain":  "acme.com"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	var got orgTenantResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.State != store.STSFailed {
		t.Fatalf("state: want failed got %s", got.State)
	}
	if !strings.HasPrefix(got.LastError, "dns:terminal:") {
		t.Errorf("lastError prefix: %s", got.LastError)
	}
	if got.Steps.DNS != "failed" {
		t.Errorf("steps.dns: %s", got.Steps.DNS)
	}
	if _, ok := registry.Get("console.acme.com"); ok {
		t.Errorf("registry should NOT contain failed tenant")
	}
}

// TestCreateOrganization_PendingAtTheRollIsCompleted — CTL-208: an
// Organization the previous API left Pending (its overlay commit failed, or
// the roll stopped it mid-pipeline) is completed by the new API, which
// commits nothing: the reconcile pass advances it past the vCluster step to
// the end of the orchestrator's ladder and clears the old error.
func TestCreateOrganization_PendingAtTheRollIsCompleted(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":   "acme",
			"admin_email": "admin@acme.com"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)
	var first orgTenantResponse
	_ = json.Unmarshal(w.Body.Bytes(), &first)

	// The record as the previous API left it at the roll.
	rec, ok := h.orgTenantDeps.Store.Get(first.OrganizationID)
	if !ok {
		t.Fatalf("precondition: record %s not stored", first.OrganizationID)
	}
	rec.State = store.STSPending
	rec.LastError = "vcluster:transient:transient-network-error"
	rec.RetryCount = 2
	if err := h.orgTenantDeps.Store.Save(&rec); err != nil {
		t.Fatalf("seed the Pending record: %v", err)
	}

	h.ReconcileAllPending(context.Background())

	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/organizations/"+first.OrganizationID, nil)
	r2.Header.Set("Content-Type", "application/json")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", first.OrganizationID)
	r2 = r2.WithContext(context.WithValue(r2.Context(), chi.RouteCtxKey, rctx))
	w2 := httptest.NewRecorder()
	h.HandleGetOrganization(w2, r2)
	var second orgTenantResponse
	_ = json.Unmarshal(w2.Body.Bytes(), &second)
	// The record MOVED PAST the vCluster step to the end of the orchestrator's
	// own ladder. It does not reach STSDone here because no in-cluster client
	// exists to observe the boundary (#5501) — the terminal promotion is
	// exercised against an observed-Ready CR in org_create_fake_green_5501_test.go.
	if second.State != store.STSTenantRegistered {
		t.Fatalf("after reconcile: want %s got %s lastError=%s", store.STSTenantRegistered, second.State, second.LastError)
	}
	if second.LastError != "" {
		t.Errorf("the completed record keeps the old error %q", second.LastError)
	}
	if got, _ := h.orgTenantDeps.Store.Get(first.OrganizationID); got.RetryCount != 0 {
		t.Errorf("the completed record keeps retry count %d", got.RetryCount)
	}
}

func TestCreateOrganization_ValidationErrors(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
	cases := []struct {
		name string
		body string
		want int
	}{
		{"missing-subdomain", `{"admin_email":"a@b.test"}`, 400},
		{"invalid-subdomain", `{"subdomain":"Bad_NAME","admin_email":"a@b.test"}`, 400},
		{"missing-email", `{"subdomain":"acme"}`, 400},
		{"bad-email", `{"subdomain":"acme","admin_email":"no-at"}`, 400},
		{"byo-missing-domain", `{"subdomain":"acme","admin_email":"a@b.test","domain_mode":"byo"}`, 400},
		{"name-with-a-line-break", `{"subdomain":"acme","admin_email":"a@b.test","company_name":"Acme\nkey: value"}`, 400},
		{"address-with-two-at-signs", `{"subdomain":"acme","admin_email":"a@@b.test"}`, 400},
		{"address-with-a-line-break", `{"subdomain":"acme","admin_email":"a@b.test\nkey: value"}`, 400},
		{"address-that-cannot-be-stored", `{"subdomain":"acme","admin_email":"a${x}@b.test"}`, 400},
		{"name-that-cannot-be-stored", `{"subdomain":"acme","admin_email":"a@b.test","company_name":"Acme ${x}"}`, 400},
		{"bad-mode", `{"subdomain":"acme","admin_email":"a@b.test","domain_mode":"oops"}`, 400},
		{"name-of-the-sovereign", `{"subdomain":"otech","admin_email":"a@b.test"}`, 422},
		{"name-of-the-platform", `{"subdomain":"registry","admin_email":"a@b.test"}`, 422},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
				bytes.NewReader([]byte(tc.body)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleCreateOrganization(w, req)
			if w.Code != tc.want {
				t.Errorf("status: want %d got %d body=%s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}

// A name whose zone is another parent domain of the Sovereign is refused.
func TestCreateOrganization_NameOfAnotherParentDomain(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
	h.orgTenantDeps.ParentDomains = []OrganizationParentDomain{
		{Name: "orgs.example", Role: "org-pool", NSFlipReady: true}, {Name: "west.orgs.example", Role: "org-pool", NSFlipReady: true}}
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		strings.NewReader(`{"subdomain":"west","admin_email":"a@b.test","parent_domain":"orgs.example"}`)))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "west.orgs.example") {
		t.Errorf("status %d body %s; want 422 that names the domain", w.Code, w.Body.String())
	}
}

// TestCreateOrganization_AReservedNameIsRefusedBeforeAnythingIsMade: the
// platform's own realms, a Gitea Org of the platform and a platform namespace
// are no Organization's name. The answer is 422 and the store holds no record,
// so no step of the pipeline runs for such a name.
func TestCreateOrganization_AReservedNameIsRefusedBeforeAnythingIsMade(t *testing.T) {
	for _, name := range []string{"sovereign", "master", "openova", "catalog-sovereign", "kube-system", " Sovereign "} {
		h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
			strings.NewReader(`{"subdomain":"`+name+`","admin_email":"a@b.test"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleCreateOrganization(w, req)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "subdomain-taken") {
			t.Errorf("subdomain %q: got %d %s, want 422 subdomain-taken", name, w.Code, w.Body.String())
		}
		if left := h.orgTenantDeps.Store.List(); len(left) != 0 {
			t.Errorf("subdomain %q: %d records were made for a refused name", name, len(left))
		}
	}
}

func TestCreateOrganization_NoStoreReturns503(t *testing.T) {
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetOrganizationDeps(OrganizationDeps{}) // empty -> no store
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{"subdomain":"acme","admin_email":"a@b.test"}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("want 503 got %d", w.Code)
	}
}

func TestCreateOrganization_OTECHFQDNUnconfiguredReturns503(t *testing.T) {
	dir := t.TempDir()
	tenantStore, _ := store.NewOrganizationProvisionStore(dir)
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetOrganizationDeps(OrganizationDeps{Store: tenantStore})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{"subdomain":"acme","admin_email":"a@b.test"}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("want 503 got %d body=%s", w.Code, w.Body.String())
	}
}

func TestListOrganizations(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
	for _, sub := range []string{"acme", "globex"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
			bytes.NewReader([]byte(`{"subdomain":"`+sub+`","admin_email":"admin@`+sub+`.test"}`)))
		req.Header.Set("Content-Type", "application/json")
		h.HandleCreateOrganization(httptest.NewRecorder(), req)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/organizations", nil)
	w := httptest.NewRecorder()
	h.HandleListOrganizations(w, req)
	var got struct {
		Items []orgTenantResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Items) != 2 {
		t.Errorf("items: want 2 got %d", len(got.Items))
	}
}

func TestDeleteOrganization_RemovesFromRegistry(t *testing.T) {
	h, _, _, _, registry := newTestHandlerWithOrganizationDeps(t)

	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{"subdomain":"acme","admin_email":"a@b.test"}`)))
	createReq.Header.Set("Content-Type", "application/json")
	createW := httptest.NewRecorder()
	h.HandleCreateOrganization(createW, createReq)
	var created orgTenantResponse
	_ = json.Unmarshal(createW.Body.Bytes(), &created)

	// Sanity: registry has the host.
	if _, ok := registry.Get("console.acme.otech.example"); !ok {
		t.Fatalf("precondition: registry missing host")
	}

	delReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/organizations/"+created.OrganizationID, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", created.OrganizationID)
	delReq = delReq.WithContext(context.WithValue(delReq.Context(), chi.RouteCtxKey, rctx))
	delW := httptest.NewRecorder()
	h.HandleDeleteOrganization(delW, delReq)
	if delW.Code != http.StatusNoContent {
		t.Errorf("delete: want 204 got %d", delW.Code)
	}
	if _, ok := registry.Get("console.acme.otech.example"); ok {
		t.Errorf("registry should be cleared after delete")
	}
}

// TestRenderOrganizationOverlay_AgenityChartVersionBounded is the #4922 guard.
// The bp-agenity per-Org HelmRelease MUST pin a BOUNDED SemVer range
// (>=0.5.0 <0.6.0), never the unbounded "*". The bp-agenity CHART OCI repo was
// historically squatted by the dashboard IMAGE (tag == appVersion 0.9.7, a
// 1-descriptor Docker manifest) before #4706 moved the image to
// ghcr.io/openova-io/agenity. A "*" pin resolves the HIGHEST semver tag, so
// that lingering image (0.9.7 > 0.5.20 chart) out-ranks the real chart and
// Flux dies with "manifest does not contain minimum number of descriptors (2),
// found: 1" — bp-agenity never installs (rows 218/219). The bound makes the
// resolution deterministic even before the squatting tags are pruned. An
// explicit CATALYST_ORG_BP_AGENITY_VER still wins verbatim.
func TestRenderOrganizationOverlay_AgenityChartVersionBounded(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		ParentDomain:    "omani.homes",
		TenantNamespace: "org-t-acme",
	}

	// Unconfigured version → the bounded range, NOT "*".
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-agenity.yaml"]
	if !ok {
		t.Fatalf("bp-agenity.yaml missing")
	}
	if !strings.Contains(body, `version: ">=0.5.0 <0.6.0"`) {
		t.Errorf("bp-agenity.yaml must pin the bounded chart range, got:\n%s", body)
	}
	if strings.Contains(body, `version: "*"`) {
		t.Errorf("bp-agenity.yaml must NOT pin the unbounded \"*\" (would resolve the squatting 0.9.7 image, #4922):\n%s", body)
	}

	// An explicit env-provided version still wins verbatim.
	filesPinned, err := renderOrganizationOverlay(rec, OrganizationChartVersions{Agenity: "0.5.20"})
	if err != nil {
		t.Fatalf("render pinned: %v", err)
	}
	if !strings.Contains(filesPinned["bp-agenity.yaml"], `version: "0.5.20"`) {
		t.Errorf("explicit Agenity version should render verbatim, got:\n%s", filesPinned["bp-agenity.yaml"])
	}
}

// TestRenderOrganizationOverlay_AgenityWiresNoToolBearer (AIP-157): the
// bp-agenity overlay keeps the Org tenant host of the openova-MCP and wires no
// tool bearer: no bearer Secret, no verify-key Secret of a seeded bearer, no
// ExternalSecret of the per-Org OpenBao bearer path.
func TestRenderOrganizationOverlay_AgenityWiresNoToolBearer(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		ParentDomain:    "omani.homes",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-agenity.yaml"]
	if !ok {
		t.Fatalf("bp-agenity.yaml missing")
	}
	// #4624 — the ORG console host pinned as the MCP tenant host
	// (X-Tenant-Host). MUST be the Org host, never the Sovereign console
	// host (which is not a registered tenant → create_application 404s).
	if !strings.Contains(body, "    openovaMCP:\n") || !strings.Contains(body, `      tenantHost: "console.acme.omani.homes"`+"\n") {
		t.Errorf("bp-agenity.yaml lost openovaMCP.tenantHost console.acme.omani.homes\n---\n%s", body)
	}
	for _, gone := range []string{
		"bearerSecret",
		"rs256PubkeySecret",
		"mcpBearer",
		"mcp-bearer",
		"remoteBearerProperty",
		"remotePubkeyProperty",
	} {
		if strings.Contains(body, gone) {
			t.Errorf("bp-agenity.yaml still wires the tool bearer: it contains %q\n---\n%s", gone, body)
		}
	}
}

// TestRenderOrganizationOverlay_AgenityOIDCGateWiring is the #4553/#4556
// durable-gate guard. The bp-agenity overlay MUST enable the chart's
// bp-oidc-gate companion (oidcGate.enabled) and pin the per-Org clientId to
// agenity-<slug>, so EVERY per-Org agenity install gets a chart-managed
// zero-click SSO gate + spaTokenSeed no-paste landing — NOT the agnstar walk's
// hand-created drift-disabled live instance. Without this a fresh agenity Org
// or a re-prov serves the dashboard un-gated.
func TestRenderOrganizationOverlay_AgenityOIDCGateWiring(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		ParentDomain:    "omani.homes",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-agenity.yaml"]
	if !ok {
		t.Fatalf("bp-agenity.yaml missing")
	}
	for _, want := range []string{
		"oidcGate:",
		"allowedGroups:\n        - \"acme\"",
		`clientId: "agenity-acme"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("bp-agenity.yaml missing durable oidc-gate wiring %q\n---\n%s", want, body)
		}
	}
}

func TestRenderOrganizationOverlay_FreeSubdomain_AllChartsPresent(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     "Acme Corp",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	// CTL-208: only the initial Applications' values; the Organization's
	// substrate (namespace, Keycloak, Certificate) is the org-controller's.
	// AIP-181: no per-Organization gateway (bp-newapi) and no proxy shell
	// (bp-openclaw) — the exact-length check below fails if either returns.
	want := []string{
		"bp-wordpress-tenant.yaml",
		"bp-stalwart-tenant.yaml",
		"bp-agenity.yaml",
	}
	for _, name := range want {
		body, ok := files[name]
		if !ok {
			t.Errorf("file %s missing", name)
			continue
		}
		if !strings.Contains(body, "acme") && !strings.Contains(body, "t-acme") {
			t.Errorf("file %s has no Organization identifier", name)
		}
	}
	if len(files) != len(want) {
		t.Errorf("render wrote %v, want only %v", fileNames(files), want)
	}
}

// TestRenderOrganizationOverlay_NoVClusterDuplicate is the #4188
// idempotency guard. The bootstrap-api org-tenant overlay used to render
// a SECOND, orphaned vCluster HelmRelease (`vc-<subdomain>`, chart
// vcluster@0.19.x, raw `rancher/k3s` image) alongside the canonical
// per-Org vCluster the CRD org-controller owns (chart vcluster@0.33.x,
// ns `<subdomain>`). On a Harbor-only Sovereign the rancher/k3s image
// could never pull, so the duplicate sat in Init:ImagePullBackOff for
// good and its HelmRelease stayed False on the spine — a fake-green trap.
//
// This test pins the overlay to NEVER emit a vCluster: no vcluster.yaml
// file, no `vc-<subdomain>` HelmRelease in any rendered doc, no
// `rancher/k3s` image, no `chart: vcluster` reference, and no `loft`
// HelmRepository sourceRef. A re-render of any existing Org therefore
// can't leave a stale-version vCluster duplicate behind (prune=true on
// the org-tenants Kustomization then reaps any pre-existing one). Refs
// #4188.
func TestRenderOrganizationOverlay_NoVClusterDuplicate(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     "Acme Corp",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	// 1. No standalone vcluster overlay file.
	if body, ok := files["vcluster.yaml"]; ok {
		t.Errorf("#4188 regression: overlay emitted vcluster.yaml — the per-Org vCluster belongs to the CRD org-controller, not this path; got:\n%s", body)
	}

	// 2. No rendered doc may carry the legacy vc-<subdomain> HelmRelease,
	//    the rancher/k3s distro, the bare `chart: vcluster` ref, or a loft
	//    sourceRef — any of those reintroduces the duplicate.
	banned := []string{
		"vc-acme",         // the legacy vc-<subdomain> HelmRelease name
		"rancher/k3s",     // the un-mirrorable distro image
		"chart: vcluster", // the vcluster chart
		"name: loft",      // the loft HelmRepository sourceRef
		`version: "0.19`,  // the stale 0.19.x pin
	}
	for name, body := range files {
		for _, b := range banned {
			if strings.Contains(body, b) {
				t.Errorf("#4188 regression: overlay file %s contains banned vCluster token %q — the duplicate vCluster is back:\n%s", name, b, body)
			}
		}
	}

	// 3. Re-rendering the SAME record STILL carries no vCluster.
	files2, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("re-render: %v", err)
	}
	if _, ok := files2["vcluster.yaml"]; ok {
		t.Errorf("#4188 regression: re-render re-introduced vcluster.yaml")
	}
}

// TestRenderOrganizationOverlay_SameRecordSameBytesAcrossASecond: the render
// of one record is the same bytes at any time. The kustomization.yaml header
// carried the wall clock to the second, so two renders that straddled a
// second differed, and the idempotence check above failed about one run in
// a few hundred. The second render here starts after the next whole second,
// so a clock in any file of the overlay fails this test on every run.
func TestRenderOrganizationOverlay_SameRecordSameBytesAcrossASecond(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     "Acme Corp",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	first, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second + 50*time.Millisecond).Sub(now))
	second, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("re-render: %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("re-render wrote %d files, the first render %d", len(second), len(first))
	}
	for name, body := range first {
		if second[name] != body {
			t.Errorf("%s differs between two renders of the same record a second apart:\nfirst:\n%s\nsecond:\n%s", name, body, second[name])
		}
	}
}

// #915 (D1) — bp-wordpress-tenant.yaml MUST emit per-tenant OIDC values
// so the chart's post-install wp-cli Job seeds openid-connect-generic. The
// realm, the client and its secret come with openova.identity (ADR-0069).
func TestRenderOrganizationOverlay_WordPressEmitsOIDC(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-alice",
		Subdomain:       "alice",
		ParentDomain:    "omantel.omani.works",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@alice.test",
		CompanyName:     "Alice Corp",
		OTECHFQDN:       "otech107.omani.works",
		VClusterName:    "vc-alice",
		TenantNamespace: "org-t-alice",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-wordpress-tenant.yaml"]
	if !ok {
		t.Fatalf("bp-wordpress-tenant.yaml missing from rendered overlay")
	}
	// Canonical oidc.* block — chart >= 0.2.0 contract.
	wantOIDC := []string{
		"    oidc:",
		"      enabled: true",
		"      clientId: wordpress",
		"      clientSecretName: wordpress-oidc-client-secret",
		"      defaultRole: subscriber",
		"      identityKey: preferred_username",
	}
	for _, line := range wantOIDC {
		if !strings.Contains(body, line) {
			t.Errorf("bp-wordpress-tenant oidc block missing line %q\n--- rendered ---\n%s", line, body)
		}
	}
	// Where the Organization's people sign in is openova.identity, which the
	// application-controller adds (ADR-0069). The chart lets an issuer among
	// the values win over it, so the overlay names none, under no key.
	for _, key := range []string{"issuerURL:", "realmURL:", "/realms/"} {
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, key) && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				t.Errorf("bp-wordpress-tenant names a sign-in address: %q", line)
			}
		}
	}
	// #3785: the WordPress public host now flows through the Cilium Gateway
	// HTTPRoute (gateway.host: ...) instead of the dead traefik ingress block;
	// the host string is asserted here so a regression to the exposure surface
	// trips in the same test.
	if !strings.Contains(body, `host: "wordpress.alice.omantel.omani.works"`) {
		t.Errorf("wordpress gateway host missing")
	}
	// And the gateway block MUST parent the dedicated console Gateway.
	if !strings.Contains(body, `name: "cilium-gateway-console"`) {
		t.Errorf("wordpress HTTPRoute must parent cilium-gateway-console (#3785)")
	}
	if !strings.Contains(body, `email: "admin@alice.test"`) {
		t.Errorf("admin email missing")
	}
	// dependsOn: bp-keycloak so the wp-cli Job runs AFTER the realm
	// import + Secret materialisation.
	if !strings.Contains(body, "name: bp-keycloak") {
		t.Errorf("expected dependsOn bp-keycloak in bp-wordpress-tenant.yaml")
	}
}

// #3785 (Refs #3376 #3761) — the WordPress HelmRelease MUST set
// global.imageRegistry to the Sovereign Harbor DockerHub proxy-cache so the
// chart's main + wp-cli images (Docker Hub `wordpress`) route through
// `<registry>/proxy-dockerhub/...` and pass the harbor-proxy-pull Kyverno
// ClusterPolicy (Enforce). Without this the customer's purchased app is
// admission-denied and never Runs — the funnel's terminal acceptance.
func TestRenderOrganizationOverlay_WordPressImageProxiedThroughHarbor(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-alice",
		Subdomain:       "alice",
		ParentDomain:    "omantel.omani.works",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@alice.test",
		CompanyName:     "Alice Corp",
		OTECHFQDN:       "otech107.omani.works",
		VClusterName:    "vc-alice",
		TenantNamespace: "org-t-alice",
	}

	// Default registry (env unset) → harbor.openova.io.
	t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "")
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body := files["bp-wordpress-tenant.yaml"]
	if !strings.Contains(body, "    global:") ||
		!strings.Contains(body, `      imageRegistry: "harbor.openova.io/proxy-dockerhub"`) {
		t.Fatalf("WordPress HR must proxy images via global.imageRegistry harbor.openova.io/proxy-dockerhub\n--- rendered ---\n%s", body)
	}

	// Operator override (Principle #4).
	t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "harbor.alice.omantel.omani.works")
	files2, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render (override): %v", err)
	}
	if !strings.Contains(files2["bp-wordpress-tenant.yaml"],
		`      imageRegistry: "harbor.alice.omantel.omani.works/proxy-dockerhub"`) {
		t.Errorf("CATALYST_VCLUSTER_IMAGE_REGISTRY override not honoured in WordPress HR\n%s",
			files2["bp-wordpress-tenant.yaml"])
	}
}

// #915 (D1) — BYO domain mode must emit OIDC against the BYO host, not
// the otech default zone. Mirrors the BYO certificate-emission test for
// wordpress.
func TestRenderOrganizationOverlay_WordPressOIDC_BYOMode(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainBYO,
		BYODomain:       "acme.com",
		AdminEmail:      "admin@acme.com",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body := files["bp-wordpress-tenant.yaml"]
	// BYO ingress host is wordpress.acme.com (derived from BYO domain).
	if !strings.Contains(body, `host: "wordpress.acme.com"`) {
		t.Errorf("byo wordpress host missing — got:\n%s", body)
	}
	// orgDomain (BYO mode) is the bare BYO domain. The producer keeps the
	// chart-consumed data-value key orgDomain (#3383 WIRE-STABLE invariant);
	// the bp-wordpress-tenant chart reads .Values.orgDomain.
	if !strings.Contains(body, `orgDomain: "acme.com"`) {
		t.Errorf("byo orgDomain missing")
	}
}

// #915 (C2) — bp-stalwart-tenant.yaml MUST emit per-tenant Keycloak OIDC
// values so the chart's setup Job seeds the OIDC directory entry against
// the per-tenant Keycloak realm. Without these the chart falls back to
// its empty default `keycloak.realmURL` and Stalwart's webmail / IMAP /
// SMTP login flow can't reach Keycloak.
func TestRenderOrganizationOverlay_StalwartEmitsKeycloakOIDC(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     "Acme Corp",
		OTECHFQDN:       "omantel.omani.works",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-stalwart-tenant.yaml"]
	if !ok {
		t.Fatalf("bp-stalwart-tenant.yaml missing")
	}
	// Per-tenant realm URL — must point at the Organization's vcluster Keycloak,
	// not a shared otech-level IdP.
	wantRealmURL := "https://keycloak.acme.omantel.omani.works/realms/org-acme"
	if !strings.Contains(body, wantRealmURL) {
		t.Errorf("realmURL missing — want %s in body", wantRealmURL)
	}
	// Confidential client ID + the Secret the per-Org Keycloak writes into the
	// Organization namespace. No OpenBao path: nothing writes one for this
	// client, and an ExternalSecret on it holds the release not ready. The
	// parameter-level contract is TestFunnelStalwartTakesItsOIDCSecretFromThePerOrgKeycloak
	// of internal/mailsignon.
	for _, want := range []string{
		"clientID: stalwart",
		"clientSecretName: stalwart-oidc-client-secret",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in bp-stalwart-tenant.yaml — got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "sovereign/omantel.omani.works/stalwart/t-acme/oidc") {
		t.Errorf("the OIDC OpenBao path must NOT be emitted — no component writes it; the per-Org Keycloak writes the Secret directly")
	}
	// SEC-242 — the chart seeds ADMIN_PASSWORD into the store itself and reads
	// no admin.* value, so the overlay passes no admin block and names no
	// admin path of the store.
	if strings.Contains(body, "sovereign/omantel.omani.works/stalwart/t-acme/admin") {
		t.Errorf("admin ExternalSecret remoteRef must NOT be emitted — the chart seeds the password itself (SEC-242)")
	}
	if strings.Contains(body, "\n    admin:") || strings.Contains(body, "externalSecret:\n") {
		t.Errorf("expected no admin block: bp-stalwart-tenant reads no admin.* value (SEC-242) — got:\n%s", body)
	}
	// dependsOn: bp-keycloak so the Helm install order is deterministic.
	if !strings.Contains(body, "name: bp-keycloak") {
		t.Errorf("expected dependsOn bp-keycloak in bp-stalwart-tenant.yaml")
	}
	// Setup Job MUST be enabled — that's what seeds the OIDC directory
	// into Stalwart's runtime settings store at t=0.
	if !strings.Contains(body, "setupJob:\n        enabled: true") {
		t.Errorf("expected mailboxProvisioner.setupJob.enabled=true")
	}
	// Webmail ingress host correctly composed for free-subdomain.
	if !strings.Contains(body, `host: "mail.acme.omantel.omani.works"`) {
		t.Errorf("mail host missing in bp-stalwart-tenant.yaml")
	}
	// #4307 — the webmail HTTPRoute MUST parent the DEDICATED
	// cilium-gateway-console (NOT the apps cilium-gateway), else
	// mail.<slug>.<pool> matches no listener → NoMatchingListenerHostname →
	// the gateway serves a 404 despite a healthy Pod. The overlay restates the
	// parentRef explicitly (belt-and-suspenders over the chart default).
	for _, want := range []string{
		"parentRef:",
		`name: "cilium-gateway-console"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected webmail %q in bp-stalwart-tenant.yaml (#4307 console-gateway) — got:\n%s", want, body)
		}
	}
	// #4307 — install.disableWait + upgrade.disableWait MUST be set. The
	// StatefulSet mounts the non-optional stalwart-tls Secret so the Pod blocks
	// at ContainerCreating until cert-manager issues the DNS-01 leaf; with
	// Flux's default --wait, helm blocks on StatefulSet readiness BEFORE running
	// the post-install setup Job (a Helm hook) → install times out, HR wedges
	// InstallFailed, Job never fires. disableWait breaks the deadlock.
	for _, line := range []string{
		"  install:",
		"  upgrade:",
		"    disableWait: true",
	} {
		if !strings.Contains(body, line) {
			t.Errorf("bp-stalwart-tenant.yaml missing disableWait line %q (#4307 cert-mount deadlock)\n--- rendered ---\n%s", line, body)
		}
	}
}

func TestStepsForState(t *testing.T) {
	cases := []struct {
		state store.OrganizationProvisionState
		err   string
		want  string // serialised steps for sanity
	}{
		{store.STSDone, "", `{"vcluster":"done","bp_charts":"done","dns":"done","certs":"done","keycloak_clients":"done","registry":"done"}`},
		{store.STSDNSProvisioned, "", `{"vcluster":"done","bp_charts":"done","dns":"done","certs":"pending","keycloak_clients":"pending","registry":"pending"}`},
		{store.STSFailed, "dns:transient:powerdns down", `{"vcluster":"done","bp_charts":"done","dns":"failed","certs":"pending","keycloak_clients":"pending","registry":"pending"}`},
		{store.STSFailed, "registry:terminal:nope", `{"vcluster":"done","bp_charts":"done","dns":"done","certs":"done","keycloak_clients":"done","registry":"failed"}`},
	}
	for _, tc := range cases {
		got := stepsForState(tc.state, tc.err)
		raw, _ := json.Marshal(got)
		if string(raw) != tc.want {
			t.Errorf("state=%s err=%s: want %s got %s", tc.state, tc.err, tc.want, raw)
		}
	}
}

// Verifies the BYO CNAME validator's success/failure shapes against a
// stub Resolver.
type stubResolver struct {
	cname string
	err   error
}

func (s stubResolver) LookupCNAME(_ context.Context, _ string) (string, error) {
	return s.cname, s.err
}

func TestValidateBYOCNAME_Success(t *testing.T) {
	p := DefaultOrganizationDNSChecker{Resolver: stubResolver{cname: "ingress.otech.example."}}
	if err := p.ValidateBYOCNAME(context.Background(), "acme.com", "otech.example"); err != nil {
		t.Errorf("expected nil err got %v", err)
	}
}

func TestValidateBYOCNAME_Mismatch(t *testing.T) {
	p := DefaultOrganizationDNSChecker{Resolver: stubResolver{cname: "elsewhere.invalid."}}
	if err := p.ValidateBYOCNAME(context.Background(), "acme.com", "otech.example"); err == nil {
		t.Errorf("expected error for mismatched CNAME")
	}
}

// Multi-domain Sovereign (#828): a CNAME pointing at any parent in
// the role:org-pool list MUST validate, not just OTECHFQDN.
func TestValidateBYOCNAME_MultiDomainAccepted(t *testing.T) {
	// Resolver returns a CNAME ending in omani.trade — one of the
	// pool entries, not the legacy primary OTECHFQDN.
	p := DefaultOrganizationDNSChecker{Resolver: stubResolver{cname: "ingress.omani.trade."}}
	err := p.ValidateBYOCNAME(context.Background(), "acme.com", "otech.example",
		"otech.example", "omani.works", "omani.trade")
	if err != nil {
		t.Errorf("expected nil err for multi-domain match got %v", err)
	}
}

// And: a CNAME pointing at NONE of the parents in the pool fails.
func TestValidateBYOCNAME_MultiDomainRejected(t *testing.T) {
	p := DefaultOrganizationDNSChecker{Resolver: stubResolver{cname: "ingress.attacker.invalid."}}
	err := p.ValidateBYOCNAME(context.Background(), "acme.com", "otech.example",
		"otech.example", "omani.works", "omani.trade")
	if err == nil {
		t.Errorf("expected mismatch error when CNAME doesn't match any pool entry")
	}
}

// Read-once ioutil-equivalent helper for body inspection in tests.
func readAll(r io.Reader) string {
	b, _ := io.ReadAll(r)
	return string(b)
}

// keep readAll unused-warning at bay for some builds.
var _ = readAll

/* ── Multi-domain Sovereign tests (epic #825 / MD-3 #828) ─────────── */

// newTestHandlerWithMultiDomainPool spins up a Handler whose Organization
// deps include a 2-entry org-pool (omani.works ready + omani.trade
// ready) plus a primary OTECHFQDN — exercising the full #828 path.
func newTestHandlerWithMultiDomainPool(t *testing.T, pool []OrganizationParentDomain) (*Handler, *fakeGitOps, *fakeDNS, *fakeTenantEmitter, *TenantIndex) {
	t.Helper()
	dir := t.TempDir()
	tenantStore, err := store.NewOrganizationProvisionStore(dir)
	if err != nil {
		t.Fatalf("tenant store: %v", err)
	}
	registry, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	gitops := &fakeGitOps{}
	dns := &fakeDNS{}
	emitter := &fakeTenantEmitter{}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantIndex(registry)
	h.SetOrganizationDeps(OrganizationDeps{
		Store:            tenantStore,
		GitOps:           gitops,
		DNS:              dns,
		Events:           emitter,
		OTECHFQDN:        "otech.example",
		OTECHIngressIPv4: "192.0.2.10",
		ParentDomains:    pool,
		MaxRetryCount:    5,
	})
	wireOrgFluxSim(t, h, nil)
	return h, gitops, dns, emitter, registry
}

// TestCreateOrganization_MultiDomain_OperatorPicksPool — the operator
// sets parent_domain=omani.trade. The resulting console host is
// console.acme.omani.trade and the DNS provisioner writes under that
// zone (NOT the primary OTECHFQDN).
func TestCreateOrganization_MultiDomain_OperatorPicksPool(t *testing.T) {
	h, _, _, _, registry := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
		{Name: "otech.example", Role: "primary", NSFlipReady: true},
		{Name: "omani.works", Role: "org-pool", NSFlipReady: true},
		{Name: "omani.trade", Role: "org-pool", NSFlipReady: true},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":     "acme",
			"admin_email":   "admin@acme.test",
			"domain_mode":   "free-subdomain",
			"parent_domain": "omani.trade"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status: %d body=%s", w.Code, w.Body.String())
	}
	var got orgTenantResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ParentDomain != "omani.trade" {
		t.Errorf("parent_domain in response: %q want omani.trade", got.ParentDomain)
	}
	if got.ConsoleHost != "console.acme.omani.trade" {
		t.Errorf("console_host: %q want console.acme.omani.trade", got.ConsoleHost)
	}
	if _, ok := registry.Get("console.acme.omani.trade"); !ok {
		t.Errorf("registry lookup miss for console.acme.omani.trade")
	}
}

// TestCreateOrganization_MultiDomain_DefaultsToFirstReady — when the
// operator omits parent_domain on a multi-entry pool the orchestrator
// picks the first NS-flip-ready org-pool entry.
func TestCreateOrganization_MultiDomain_DefaultsToFirstReady(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
		{Name: "otech.example", Role: "primary", NSFlipReady: true},
		{Name: "omani.works", Role: "org-pool", NSFlipReady: true},
		{Name: "omani.trade", Role: "org-pool", NSFlipReady: true},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":   "acme",
			"admin_email": "admin@acme.test",
			"domain_mode": "free-subdomain"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status: %d body=%s", w.Code, w.Body.String())
	}
	var got orgTenantResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.ParentDomain != "omani.works" {
		t.Errorf("default parent_domain: %q want omani.works (first ready org-pool entry)", got.ParentDomain)
	}
}

// TestCreateOrganization_MultiDomain_RejectsUnknownParent — picking a
// parent that isn't in the org-pool list = 400.
func TestCreateOrganization_MultiDomain_RejectsUnknownParent(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
		{Name: "omani.works", Role: "org-pool", NSFlipReady: true},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":     "acme",
			"admin_email":   "admin@acme.test",
			"domain_mode":   "free-subdomain",
			"parent_domain": "evil.example"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status: %d body=%s want 400", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "parent-domain-invalid") {
		t.Errorf("body: %s", w.Body.String())
	}
}

// TestCreateOrganization_MultiDomain_RejectsNotReady — picking a parent
// whose NS-flip is still pending returns 503 + Retry-After.
func TestCreateOrganization_MultiDomain_RejectsNotReady(t *testing.T) {
	h, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
		{Name: "omani.works", Role: "org-pool", NSFlipReady: true},
		{Name: "omani.trade", Role: "org-pool", NSFlipReady: false},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		bytes.NewReader([]byte(`{
			"subdomain":     "acme",
			"admin_email":   "admin@acme.test",
			"domain_mode":   "free-subdomain",
			"parent_domain": "omani.trade"
		}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrganization(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status: %d body=%s want 503", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Errorf("Retry-After header missing")
	}
	if !strings.Contains(w.Body.String(), "ns-flip-pending") {
		t.Errorf("body: %s", w.Body.String())
	}
}

// storefrontOrganizationCR is the Organization CR the provisioning service
// writes for an Organization the storefront created (createOrganizationCR,
// core/services/provisioning/handlers/organization_create.go): named after the
// slug, labelled with the storefront's tenant id. No provision record exists.
func storefrontOrganizationCR(slug, tenantID string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1",
		"kind":       "Organization",
		"metadata": map[string]any{
			"name":   slug,
			"labels": map[string]any{"openova.io/tenant-id": tenantID, "openova.io/source": "tenant-created-event"},
		},
		"spec": map[string]any{"slug": slug, "kind": "customer", "tier": "org",
			"tenantPublic": map[string]any{"parentDomain": "omani.rest", "subdomain": slug}},
	}}
}

// TestDeleteOrganization_StorefrontOrganizationDeletesItsCR is BSS-071. An
// Organization the storefront created has no provision record, only its CR,
// and the console lists it under its tenant id. DELETE of that id answered
// 404 and left the CR, so the finalizer cascade that removes its namespaces
// never ran (gate check BSS-G01: "DELETE /api/v1/organizations/<id> answered
// 404", the Organization and its namespaces left in both regions). The DELETE
// must delete exactly that CR, by tenant id or by slug, and nothing else.
func TestDeleteOrganization_StorefrontOrganizationDeletesItsCR(t *testing.T) {
	const slug, tenantID = "g01-y2x9bk2y", "c90e9dc4-3393-4638-baf4-cca8203b8764"
	for _, id := range []string{tenantID, slug} {
		t.Run(id, func(t *testing.T) {
			h, dyn, mu, steps := newOrgDeleteCascadeHarness(t)
			orgs := dyn.Resource(organizationGVR())
			for _, cr := range []*unstructured.Unstructured{storefrontOrganizationCR(slug, tenantID),
				storefrontOrganizationCR("other-org", "0b6a2c1e-5d4f-4e3a-9b8c-7d6e5f4a3b2c")} {
				if _, err := orgs.Create(context.Background(), cr, metav1.CreateOptions{}); err != nil {
					t.Fatalf("seed %s: %v", cr.GetName(), err)
				}
			}

			w := deleteOrgViaHandler(t, h, id)
			if w.Code != http.StatusNoContent {
				t.Fatalf("DELETE %s: want 204, got %d %s", id, w.Code, w.Body.String())
			}
			if _, err := orgs.Get(context.Background(), slug, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("the Organization CR %s survived the DELETE (err=%v): its finalizer cascade never runs", slug, err)
			}
			if _, err := orgs.Get(context.Background(), "other-org", metav1.GetOptions{}); err != nil {
				t.Fatalf("the CR of another Organization was deleted: %v", err)
			}
			mu.Lock()
			got := strings.Join(*steps, ",")
			mu.Unlock()
			if got != "cr-delete" {
				t.Fatalf("teardown steps: want cr-delete (one CR delete, no overlay reap of a record that does not exist), got %q", got)
			}
			if _, ok := h.orgTenantDeps.Store.Get(id); ok {
				t.Fatalf("the DELETE wrote a provision record for %s", id)
			}
		})
	}

	// An id that names no CR is still 404 and deletes nothing.
	h, dyn, mu, steps := newOrgDeleteCascadeHarness(t)
	if _, err := dyn.Resource(organizationGVR()).Create(context.Background(), storefrontOrganizationCR(slug, tenantID), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if w := deleteOrgViaHandler(t, h, "f4605972-1340-4308-91f7-8f9af1cec03c"); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "org-tenant-not-found") {
		t.Fatalf("DELETE of an id no CR carries: want 404 org-tenant-not-found, got %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*steps) != 0 {
		t.Fatalf("DELETE of an id no CR carries ran %v", *steps)
	}
}
