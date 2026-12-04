package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgtenantrepos"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// fakeGitOps records overlay writes/deletes and returns deterministic
// SHAs.
type fakeGitOps struct {
	mu       sync.Mutex
	writes   []store.OrganizationProvisionRecord
	deletes  []store.OrganizationProvisionRecord
	failNext bool
	terminal bool // when true return a terminal-class error
}

func (f *fakeGitOps) WriteTenantOverlay(_ context.Context, rec store.OrganizationProvisionRecord) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		if f.terminal {
			return "", errors.New("terminal-config-error")
		}
		return "", errors.New("transient-network-error")
	}
	f.writes = append(f.writes, rec)
	return "sha-" + rec.OrganizationID, nil
}

func (f *fakeGitOps) DeleteTenantOverlay(_ context.Context, rec store.OrganizationProvisionRecord) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, rec)
	return "sha-del-" + rec.OrganizationID, nil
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

// fakeKCClients tracks calls.
type fakeKCClients struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeKCClients) ProvisionOrganizationClients(_ context.Context, rec store.OrganizationProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, rec.OrganizationID)
	return f.err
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

func newTestHandlerWithOrganizationDeps(t *testing.T) (*Handler, *fakeGitOps, *fakeDNS, *fakeKCClients, *fakeTenantEmitter, *store.TenantRegistry) {
	t.Helper()
	// Every Organization this Handler creates resolves the Sovereign console record
	// (resolveSovereignConsoleIPv4) and takes TestMain's answer, no such host.
	askSeam(t, seamConsoleLookup)
	dir := t.TempDir()
	tenantStore, err := store.NewOrganizationProvisionStore(dir)
	if err != nil {
		t.Fatalf("tenant store: %v", err)
	}
	registry, err := store.NewTenantRegistry(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	gitops := &fakeGitOps{}
	dns := &fakeDNS{}
	kc := &fakeKCClients{}
	emitter := &fakeTenantEmitter{}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantRegistry(registry)
	h.SetOrganizationDeps(OrganizationDeps{
		Store:            tenantStore,
		GitOps:           gitops,
		DNS:              dns,
		KeycloakClients:  kc,
		Events:           emitter,
		TenantRegistry:   registry,
		OTECHFQDN:        "otech.example",
		OTECHIngressIPv4: "192.0.2.10",
		MaxRetryCount:    5,
	})
	wireOrgFluxSim(t, h, nil)
	return h, gitops, dns, kc, emitter, registry
}

func TestCreateOrganization_HappyPathFreeSubdomain(t *testing.T) {
	h, gitops, dns, kc, emitter, registry := newTestHandlerWithOrganizationDeps(t)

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
	// (asserted below: overlay committed, DNS written, Keycloak clients
	// created, registry row present). It is NOT that the Organization is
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
	if got.CommitSHA == "" {
		t.Errorf("commit_sha empty")
	}
	if len(gitops.writes) != 1 {
		t.Errorf("gitops writes: want 1 got %d", len(gitops.writes))
	}
	// CTL-202: the pipeline writes no DNS record (the organization-controller
	// does) and checks no CNAME for a free subdomain.
	if len(dns.cnameCalls) != 0 {
		t.Errorf("dns calls of a free subdomain: want none got %v", dns.cnameCalls)
	}
	if len(kc.calls) != 1 {
		t.Errorf("kc calls: want 1 got %d", len(kc.calls))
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

func TestCreateOrganization_BYOValidationSuccess(t *testing.T) {
	h, _, dns, _, _, registry := newTestHandlerWithOrganizationDeps(t)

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
	h, _, dns, _, _, registry := newTestHandlerWithOrganizationDeps(t)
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

func TestCreateOrganization_GitOpsTransientFailure_Retryable(t *testing.T) {
	h, gitops, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
	// First call fails transiently; reconcile should retry and succeed.
	gitops.failNext = true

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
	if first.State == store.STSDone {
		t.Fatalf("expected partial state on first call")
	}
	// Transient gitops failure leaves State=STSPending (retry budget not yet exhausted)
	// + LastError populated. The reconciler picks this up on the next pass.
	if first.State != store.STSPending {
		t.Errorf("first state: want pending got %s", first.State)
	}
	if !strings.HasPrefix(first.LastError, "vcluster:transient:") {
		t.Errorf("last_error prefix: %s", first.LastError)
	}

	// Now run reconciler — gitops returns SHA on second call.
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
	// The retry is proven by the record having MOVED PAST the failing gitops
	// step to the end of the orchestrator's own ladder. It does not reach
	// STSDone here because no in-cluster client exists to observe the
	// boundary (#5501) — the terminal promotion is exercised against an
	// observed-Ready CR in org_create_fake_green_5501_test.go.
	if second.State != store.STSTenantRegistered {
		t.Fatalf("after reconcile: want %s got %s lastError=%s", store.STSTenantRegistered, second.State, second.LastError)
	}
	if second.LastError != "" {
		t.Errorf("after a successful retry last_error must be cleared, got %q", second.LastError)
	}
	if second.CommitSHA == "" {
		t.Errorf("after a successful retry the overlay commit SHA must be recorded")
	}
}

func TestCreateOrganization_ValidationErrors(t *testing.T) {
	h, _, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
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
		{"bad-mode", `{"subdomain":"acme","admin_email":"a@b.test","domain_mode":"oops"}`, 400},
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
	h, _, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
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
	h, gitops, _, _, _, registry := newTestHandlerWithOrganizationDeps(t)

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
	if len(gitops.deletes) != 1 {
		t.Errorf("expected 1 gitops delete got %d", len(gitops.deletes))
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
	if !strings.Contains(body, "    openovaMCP:\n") || !strings.Contains(body, "      tenantHost: console.acme.omani.homes\n") {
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
		"clientId: agenity-acme",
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
	for _, name := range []string{
		"kustomization.yaml",
		"namespace.yaml",
		// vcluster.yaml deliberately absent (#4188): the per-Org vCluster
		// is owned by the CRD org-controller, not this overlay.
		"bp-keycloak.yaml",
		"bp-newapi.yaml",
		"bp-wordpress-tenant.yaml",
		"bp-openclaw.yaml",
		"bp-stalwart-tenant.yaml",
		"certificate.yaml",
	} {
		body, ok := files[name]
		if !ok {
			t.Errorf("file %s missing", name)
			continue
		}
		if !strings.Contains(body, "acme") && !strings.Contains(body, "t-acme") {
			t.Errorf("file %s has no tenant identifier", name)
		}
	}
	// Free-subdomain mode must NOT emit a Certificate.
	if strings.Contains(files["certificate.yaml"], "kind: Certificate") {
		t.Errorf("free-subdomain should not emit a Certificate; got: %s", files["certificate.yaml"])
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
		"vc-acme",            // the legacy vc-<subdomain> HelmRelease name
		"rancher/k3s",        // the un-mirrorable distro image
		"chart: vcluster",    // the upstream vcluster chart
		"name: loft",         // the loft HelmRepository sourceRef
		`version: "0.19`,     // the stale 0.19.x pin
	}
	for name, body := range files {
		for _, b := range banned {
			if strings.Contains(body, b) {
				t.Errorf("#4188 regression: overlay file %s contains banned vCluster token %q — the duplicate vCluster is back:\n%s", name, b, body)
			}
		}
	}

	// 3. The kustomization resource list must not reference vcluster.yaml.
	if strings.Contains(files["kustomization.yaml"], "vcluster.yaml") {
		t.Errorf("#4188 regression: kustomization.yaml still lists vcluster.yaml:\n%s", files["kustomization.yaml"])
	}

	// 4. Re-rendering the SAME record is byte-identical and STILL carries
	//    no vCluster — idempotency across repeated provision re-runs.
	files2, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("re-render: %v", err)
	}
	if _, ok := files2["vcluster.yaml"]; ok {
		t.Errorf("#4188 regression: re-render re-introduced vcluster.yaml")
	}
	if files["kustomization.yaml"] != files2["kustomization.yaml"] {
		t.Errorf("#4188: kustomization.yaml not idempotent across re-render")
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

// TestOrgTenantSharedHelmRepositories_NoLoft pins the shared
// HelmRepository set to NOT reference the upstream loft chart repo. The
// loft repo was the only source the legacy vc-<subdomain> overlay pulled
// from; with the vCluster removed (#4188) it is dead weight and its
// presence would imply the duplicate could come back.
func TestOrgTenantSharedHelmRepositories_NoLoft(t *testing.T) {
	if strings.Contains(orgtenantrepos.Template, "charts.loft.sh") {
		t.Errorf("#4188 regression: shared HelmRepositories still reference charts.loft.sh:\n%s", orgtenantrepos.Template)
	}
	if strings.Contains(orgtenantrepos.Template, "name: loft") {
		t.Errorf("#4188 regression: shared HelmRepositories still declare the loft HelmRepository:\n%s", orgtenantrepos.Template)
	}
}

// TestOrgTenantSharedHelmRepositories_DeclaresAgenity pins the #4180/#4239
// gap: the per-Org overlay emits a bp-agenity HelmRelease whose sourceRef
// is HelmRepository/bp-agenity/flux-system, but the shared HelmRepository
// set declared blocks ONLY for keycloak/cnpg/newapi/wordpress-tenant/
// openclaw/stalwart-tenant — no bp-agenity. A fresh per-Org prov therefore
// failed `HelmRepository bp-agenity not found`, only resolving when someone
// hand-applied the HelmRepository (the forbidden kubectl patch). This test
// asserts the block is present and shape-matches its siblings, and that
// EVERY chart the overlay sourceRefs into has a declared HelmRepository.
func TestOrgTenantSharedHelmRepositories_DeclaresAgenity(t *testing.T) {
	// 1. bp-agenity must be declared.
	if !strings.Contains(orgtenantrepos.Template, "name: bp-agenity") {
		t.Fatalf("#4180 regression: shared HelmRepositories missing bp-agenity block:\n%s", orgtenantrepos.Template)
	}

	// 2. Every chart whose overlay HelmRelease pins
	//    sourceRef: HelmRepository/bp-* MUST have a matching block, or the
	//    rendered HR fails `HelmRepository <name> not found` on a fresh Org.
	for _, want := range []string{
		"name: bp-keycloak",
		"name: bp-newapi",
		"name: bp-wordpress-tenant",
		"name: bp-openclaw",
		"name: bp-stalwart-tenant",
		"name: bp-agenity",
	} {
		if !strings.Contains(orgtenantrepos.Template, want) {
			t.Errorf("shared HelmRepositories missing %q", want)
		}
	}
	// #4920 — the per-Org bp-cnpg operator was removed; its HelmRepository
	// must no longer be declared in the shared block.
	if strings.Contains(orgtenantrepos.Template, "name: bp-cnpg") {
		t.Errorf("#4920 regression: shared HelmRepositories still declares bp-cnpg (the per-Org operator was removed)")
	}

	// 3. Shape parity with the siblings: the bp-agenity block must carry
	//    the canonical oci type + ghcr url + ghcr-pull secretRef + the
	//    flux-system namespace, so Flux owns it (GitOps-managed, never a
	//    hand-applied patch).
	idx := strings.Index(orgtenantrepos.Template, "name: bp-agenity")
	block := orgtenantrepos.Template[idx:]
	for _, want := range []string{
		"namespace: flux-system",
		"type: oci",
		"url: oci://ghcr.io/openova-io",
		"name: ghcr-pull",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("bp-agenity HelmRepository block missing %q\n--- block ---\n%s", want, block)
		}
	}
}

// TestRenderOrganizationOverlay_AgenityHRResolvesToDeclaredRepo proves the
// fresh-prov fix end-to-end: a rendered per-Org overlay emits the
// bp-agenity HelmRelease AND its sourceRef HelmRepository is declared in
// the shared set written alongside it (#4180).
func TestRenderOrganizationOverlay_AgenityHRResolvesToDeclaredRepo(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	hr, ok := files["bp-agenity.yaml"]
	if !ok {
		t.Fatalf("bp-agenity.yaml missing from rendered overlay")
	}
	// The HR pins this exact source.
	for _, want := range []string{
		"kind: HelmRepository",
		"name: bp-agenity",
		"namespace: flux-system",
	} {
		if !strings.Contains(hr, want) {
			t.Errorf("rendered bp-agenity HR missing sourceRef line %q\n--- rendered ---\n%s", want, hr)
		}
	}
	// And that source is declared in the shared set written to the same
	// overlay parent, so Flux resolves it (no `not found`, no hand-patch).
	if !strings.Contains(orgtenantrepos.Template, "name: bp-agenity") {
		t.Fatalf("#4180: rendered HR sourceRefs HelmRepository/bp-agenity but the shared set never declares it")
	}
}

func TestRenderOrganizationOverlay_BYO_EmitsCertificate(t *testing.T) {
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
	body := files["certificate.yaml"]
	if !strings.Contains(body, "kind: Certificate") {
		t.Errorf("byo mode: Certificate missing")
	}
	if !strings.Contains(body, "console.acme.com") {
		t.Errorf("byo cert: dnsNames missing console.acme.com — got %s", body)
	}
}

func TestRenderOrganizationOverlay_VersionsApplied(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	versions := OrganizationChartVersions{
		Keycloak: "1.2.3", CNPG: "0.5.0", WordPress: "0.1.0", OpenClaw: "0.1.0", Stalwart: "0.1.0",
	}
	files, err := renderOrganizationOverlay(rec, versions)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(files["bp-keycloak.yaml"], `version: "1.2.3"`) {
		t.Errorf("keycloak version missing: %s", files["bp-keycloak.yaml"])
	}
	// #4920 — the per-Org bp-cnpg operator overlay was removed; no bp-cnpg.yaml
	// is rendered (the cluster-wide platform operator reconciles Org Clusters).
	if _, ok := files["bp-cnpg.yaml"]; ok {
		t.Errorf("#4920 regression: bp-cnpg.yaml must not be rendered")
	}
}

func TestRenderOrganizationOverlay_NoVersionsDefaultsToStar(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		OTECHFQDN:       "otech.example",
		VClusterName:    "vc-acme",
		TenantNamespace: "org-t-acme",
	}
	files, _ := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if !strings.Contains(files["bp-keycloak.yaml"], `version: "*"`) {
		t.Errorf("expected default '*' version: %s", files["bp-keycloak.yaml"])
	}
}

// TestRenderOrganizationOverlay_OpenClawOIDCAndLLMBlocks asserts that the
// bp-openclaw HelmRelease emits the canonical oidc.{issuerURL,clientId,
// clientSecret} + llm.{baseURL,apiKey,defaultModel} blocks per umbrella
// epic openova-io/openova#915. These blocks pre-wire OpenClaw to:
//   - per-tenant Keycloak (alice's users log in via alice's Keycloak)
//   - per-tenant NewAPI as the OpenAI-compatible LLM gateway
//     (alice's OpenClaw chats route through alice's NewAPI which
//     proxies to the configured channel — partner-hosted Qwen wired
//     by C4 of #915).
func TestRenderOrganizationOverlay_OpenClawOIDCAndLLMBlocks(t *testing.T) {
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
	body, ok := files["bp-openclaw.yaml"]
	if !ok {
		t.Fatalf("bp-openclaw.yaml missing from rendered overlay")
	}
	// OIDC block (canonical).
	wantOIDC := []string{
		"    oidc:",
		"      issuerURL: https://keycloak.alice.omantel.omani.works/realms/org-alice",
		"      clientId: openclaw",
		"      clientSecret:",
		"        name: openclaw-oidc-client-secret",
		"        key: OIDC_CLIENT_SECRET",
	}
	for _, line := range wantOIDC {
		if !strings.Contains(body, line) {
			t.Errorf("bp-openclaw oidc block missing line %q\n--- rendered ---\n%s", line, body)
		}
	}
	// LLM block (canonical) — per-tenant NewAPI endpoint, NOT direct
	// OpenAI; defaultModel is the placeholder NewAPI maps to the
	// partner-hosted Qwen channel C4 wires at tenant-create time.
	wantLLM := []string{
		"    llm:",
		"      baseURL: https://api.alice.omantel.omani.works/v1",
		"      defaultModel: qwen3.6",
	}
	for _, line := range wantLLM {
		if !strings.Contains(body, line) {
			t.Errorf("bp-openclaw llm block missing line %q\n--- rendered ---\n%s", line, body)
		}
	}
	// #6114 — the llm block must NOT pin a controller-side api-key Secret.
	// It used to name `openclaw-newapi-controller-token`, which nothing in
	// the repo has ever created, for a chart `secretKeyRef` that is now gone
	// and a controller binary that never read the env. Assert on the SHAPE
	// (an apiKey secret reference under llm:) rather than on the dead name,
	// so reintroducing the same defect under a different name still fails.
	if strings.Contains(body, "      apiKey:") {
		t.Errorf("bp-openclaw llm block pins an apiKey Secret reference, but no producer for a "+
			"controller-side NewAPI token exists (#6114). The end-user path is the per-user "+
			"newapi-key-{uuid} Secret (ADR-0003 §3.3), not a chart-level token.\n--- rendered ---\n%s", body)
	}
	// Per-tenant LLM endpoint MUST be the Organization's own api.<sub>.<parent>,
	// NEVER the otech-wide newapi.<otech-fqdn> (that would route every
	// Organization's traffic through one shared gateway, defeating per-tenant
	// channel routing).
	if strings.Contains(body, "https://newapi.otech107.omani.works") {
		t.Errorf("bp-openclaw llm.baseURL must be per-tenant api.<sub>.<parent>, not otech-wide newapi: %s", body)
	}
}

// TestRenderOrganizationOverlay_NewAPIEmitted asserts the Organization tenant
// overlay emits a per-tenant bp-newapi HelmRelease (#945). Without it
// the bp-openclaw HR points at https://api.<sub>.<parent>/v1 with no
// chart materialising that ingress — alice's OpenClaw boots and gets
// NXDOMAIN on every chat request.
//
// The chart values must:
//   - dependsOn bp-keycloak (admin-UI OIDC). Postgres is reconciled by the
//     cluster-wide platform cnpg-system operator (#4920 removed the per-Org
//     bp-cnpg operator); the chart still OWNS its CNPG Cluster via cnpg.enabled.
//   - Emit ingress.host = api.<sub>.<parent> + ingress.adminHost =
//     admin.<sub>.<parent> so OpenClaw's llm.baseURL resolves.
//   - Wire auth.adminUI to the per-tenant Keycloak realm
//     (alice's tenant Keycloak), NOT a shared otech-level IdP.
//   - Enable defaultChannels.qwenPartner so the chart's channel-seed
//     post-install Job auto-seeds the partner-hosted Qwen at install time
//     (canonical first-otech default per #915 C4 PR #919).
//   - NOT pin database.existingSecret / credentials.existingSecret to
//     names nothing creates (#3858) — leave them unset so the chart's
//     own cnpg.enabled + database-secret-sync-job + credentials.
//     autoProvision path converges, and set valkey.enabled: false
//     (the default cross-vCluster Redis is unreachable from the Org vc).
func TestRenderOrganizationOverlay_NewAPIEmitted(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-alice",
		Subdomain:       "alice",
		ParentDomain:    "omantel.omani.works",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@alice.test",
		CompanyName:     "Alice Corp",
		OTECHFQDN:       "otech113.omani.works",
		VClusterName:    "vc-alice",
		TenantNamespace: "org-t-alice",
	}
	files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	body, ok := files["bp-newapi.yaml"]
	if !ok {
		t.Fatalf("bp-newapi.yaml missing from rendered overlay")
	}

	// HelmRelease metadata.
	for _, want := range []string{
		"kind: HelmRelease",
		"name: bp-newapi",
		"namespace: org-t-alice",
		"chart: bp-newapi",
		`version: "*"`,    // unconfigured chart version falls back to "*"
		"name: bp-newapi", // sourceRef.name
	} {
		if !strings.Contains(body, want) {
			t.Errorf("bp-newapi.yaml missing %q\n--- rendered ---\n%s", want, body)
		}
	}

	// dependsOn: bp-keycloak only. #4920 removed the per-Org bp-cnpg operator;
	// Postgres is reconciled by the cluster-wide platform cnpg-system operator,
	// so bp-newapi must NOT dependsOn a (non-existent) per-Org bp-cnpg HR.
	wantDependsOn := []string{
		"  dependsOn:",
		"    - name: bp-keycloak",
		"      namespace: org-t-alice",
	}
	for _, line := range wantDependsOn {
		if !strings.Contains(body, line) {
			t.Errorf("bp-newapi.yaml dependsOn missing line %q\n--- rendered ---\n%s", line, body)
		}
	}
	if strings.Contains(body, "name: bp-cnpg") {
		t.Errorf("#4920 regression: bp-newapi.yaml must not dependsOn a per-Org bp-cnpg HR\n--- rendered ---\n%s", body)
	}

	// #4246 — install.disableWait + upgrade.disableWait MUST be set. The Pod
	// gates on a non-empty SQL_DSN that the chart's POST-INSTALL db-dsn-sync hook
	// PATCHes in; with wait enabled Helm blocks on Pod-Ready before running that
	// hook → permanent deadlock + 15m install timeout. disableWait breaks it.
	for _, line := range []string{
		"  install:",
		"  upgrade:",
		"    disableWait: true",
	} {
		if !strings.Contains(body, line) {
			t.Errorf("bp-newapi.yaml missing disableWait line %q (#4246 DSN deadlock)\n--- rendered ---\n%s", line, body)
		}
	}

	// Ingress hosts — customer-API + admin UI.
	wantIngress := []string{
		"      host: api.alice.omantel.omani.works",
		"      adminHost: admin.alice.omantel.omani.works",
		"        issuer: letsencrypt-prod",
	}
	for _, line := range wantIngress {
		if !strings.Contains(body, line) {
			t.Errorf("bp-newapi.yaml ingress missing line %q\n--- rendered ---\n%s", line, body)
		}
	}

	// Admin UI gated by the PER-TENANT Keycloak realm (NOT otech-wide).
	wantAdminAuth := []string{
		"        mode: keycloak",
		"          issuer: https://keycloak.alice.omantel.omani.works/realms/org-alice",
		"          clientId: newapi-admin",
		"          existingSecret: newapi-oidc-client-secret",
	}
	for _, line := range wantAdminAuth {
		if !strings.Contains(body, line) {
			t.Errorf("bp-newapi.yaml auth.adminUI missing line %q\n--- rendered ---\n%s", line, body)
		}
	}

	// Customer-API issuer = catalyst (Catalyst mints per-user keys; the
	// upstream's self-serve portal stays OFF on Catalyst Sovereigns).
	if !strings.Contains(body, "        keyIssuer: catalyst") {
		t.Errorf("bp-newapi.yaml customerAPI.keyIssuer must be 'catalyst' to disable the self-serve portal")
	}

	// #3858 / #3374 — DB/credentials/Valkey convergence.
	//
	// The overlay MUST NOT pin database.existingSecret / credentials.
	// existingSecret to names nothing creates. On a real Org the in-vCluster
	// CNPG renders `bp-newapi-newapi-pg-app` (key `uri`), NOT a
	// `newapi-pg-app`/SQL_DSN Secret, and nothing creates `newapi-credentials`.
	// Pinning either crashed the Pod (FailedMount / CreateContainerConfigError).
	// Leaving both UNSET lets the chart's canonical auto-provision path own
	// them: cnpg.enabled + database-secret-sync-job for the
	// `postgres://...?sslmode=require` DSN, credentials.autoProvision for the
	// random SESSION/CRYPTO secret. Validated live on the omantel.biz demo Org
	// (newapi 3/3 Running, GET /api/status → 200).
	// Scan only ACTIVE (non-comment) YAML lines — the rationale comments
	// intentionally name the old broken values, so a naive substring search
	// over the whole body would false-positive on the documentation itself.
	forbiddenSecretValues := []string{
		"existingSecret: newapi-pg-app",     // nothing creates this name
		"existingSecret: newapi-credentials", // nothing creates this name
	}
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") { // skip rationale comments
			continue
		}
		for _, bad := range forbiddenSecretValues {
			if strings.Contains(line, bad) {
				t.Errorf("bp-newapi.yaml must NOT pin a never-created Secret (%q) (#3858) — let the chart auto-provision\n--- rendered ---\n%s", bad, body)
			}
		}
	}
	// Valkey MUST be disabled for the per-Org overlay: the chart default
	// valkey.url is a host-synced rtz-vCluster Redis, unreachable from inside
	// an Org vCluster → NewAPI FATALs on the Redis ping probe.
	if !strings.Contains(body, "    valkey:\n      enabled: false") {
		t.Errorf("bp-newapi.yaml must set valkey.enabled: false for the per-Org overlay (#3858 — cross-vCluster Redis is unreachable)\n--- rendered ---\n%s", body)
	}

	// defaultChannels.qwenPartner — channel #1 auto-seeded by the
	// chart's post-install Helm hook Job (per #915 C4 PR #919).
	wantChannel := []string{
		"      qwenPartner:",
		"        enabled: true",
		"        name: qwen",
		// endpoint defaults to empty in the generated template; the
		// per-Sovereign overlay populates it via the operator-supplied
		// `newapi-channel-qwen-partner` Secret. See
		// docs/RUNBOOKS.md §Operator-setup.
		`        endpoint: ""`,
		"          - qwen3.6",
		"          - qwen3-coder",
		"        existingSecret: newapi-channel-qwen-partner",
		"        existingSecretKey: API_KEY",
		"          kind: commercial-contract",
	}
	for _, line := range wantChannel {
		if !strings.Contains(body, line) {
			t.Errorf("bp-newapi.yaml defaultChannels.qwenPartner missing line %q\n--- rendered ---\n%s", line, body)
		}
	}

	// MUST NOT point at the otech-wide newapi.<otech-fqdn> — that would
	// defeat per-tenant channel routing (alice + bob would share a
	// single channel set, audit log, and commercial-contract).
	if strings.Contains(body, "newapi.otech113.omani.works") {
		t.Errorf("bp-newapi.yaml must be per-tenant api.<sub>.<parent>, not otech-wide newapi: %s", body)
	}

	// ADR-0015 D5 — bp-newapi is an Application CR now (installFunnelApplications);
	// the overlay kustomization must NOT list it as a bare HelmRelease.
	kust, ok := files["kustomization.yaml"]
	if !ok {
		t.Fatalf("kustomization.yaml missing")
	}
	if strings.Contains(kust, "bp-newapi.yaml") {
		t.Errorf("kustomization.yaml still lists bp-newapi.yaml as a bare HelmRelease — got:\n%s", kust)
	}
}

// TestRenderOrganizationOverlay_NewAPIChartVersion asserts the NewAPI
// chart version is overridable via OrganizationChartVersions.NewAPI (per
// Inviolable Principle 4 — never hardcode versions in source).
func TestRenderOrganizationOverlay_NewAPIChartVersion(t *testing.T) {
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-alice",
		Subdomain:       "alice",
		ParentDomain:    "omantel.omani.works",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@alice.test",
		OTECHFQDN:       "otech113.omani.works",
		VClusterName:    "vc-alice",
		TenantNamespace: "org-t-alice",
	}
	versions := OrganizationChartVersions{NewAPI: "1.3.0"}
	files, err := renderOrganizationOverlay(rec, versions)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(files["bp-newapi.yaml"], `version: "1.3.0"`) {
		t.Errorf("bp-newapi version override missing — got:\n%s", files["bp-newapi.yaml"])
	}
}

// #915 (D1) — bp-wordpress-tenant.yaml MUST emit per-tenant OIDC values
// so the chart's post-install wp-cli Job seeds openid-connect-generic
// against the per-tenant Keycloak realm. PR #918 registers the matching
// `wordpress` client + Secret on the bp-keycloak side; this test pins
// the orchestrator-side contract that consumes them.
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
		"      issuerURL: https://keycloak.alice.omantel.omani.works/realms/org-alice",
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
	// Legacy keycloak.* alias — chart 0.1.x back-compat. Removed in 0.3.0.
	wantLegacy := []string{
		"    keycloak:",
		"      realmURL: https://keycloak.alice.omantel.omani.works/realms/org-alice",
		"      clientID: wordpress",
		"      clientSecretName: wordpress-oidc-client-secret",
	}
	for _, line := range wantLegacy {
		if !strings.Contains(body, line) {
			t.Errorf("bp-wordpress-tenant legacy keycloak block missing line %q (back-compat)", line)
		}
	}
	// Per-tenant realm URL MUST be the per-Organization Keycloak, not a shared
	// otech-level IdP. Same guardrail as the OpenClaw/Stalwart tests.
	bad := "https://keycloak.otech107.omani.works"
	if strings.Contains(body, bad) {
		t.Errorf("bp-wordpress-tenant issuerURL must be per-tenant, not otech-wide: %s", body)
	}
	// #3785: the WordPress public host now flows through the Cilium Gateway
	// HTTPRoute (gateway.host: ...) instead of the dead traefik ingress block;
	// the host string is asserted here so a regression to the exposure surface
	// trips in the same test.
	if !strings.Contains(body, "host: wordpress.alice.omantel.omani.works") {
		t.Errorf("wordpress gateway host missing")
	}
	// And the gateway block MUST parent the dedicated console Gateway.
	if !strings.Contains(body, "name: cilium-gateway-console") {
		t.Errorf("wordpress HTTPRoute must parent cilium-gateway-console (#3785)")
	}
	if !strings.Contains(body, "email: admin@alice.test") {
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
		!strings.Contains(body, "      imageRegistry: harbor.openova.io/proxy-dockerhub") {
		t.Fatalf("WordPress HR must proxy images via global.imageRegistry harbor.openova.io/proxy-dockerhub\n--- rendered ---\n%s", body)
	}

	// Operator override (Principle #4) → the post-cutover Harbor host.
	t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "harbor.alice.omantel.omani.works")
	files2, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render (override): %v", err)
	}
	if !strings.Contains(files2["bp-wordpress-tenant.yaml"],
		"      imageRegistry: harbor.alice.omantel.omani.works/proxy-dockerhub") {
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
	if !strings.Contains(body, "host: wordpress.acme.com") {
		t.Errorf("byo wordpress host missing — got:\n%s", body)
	}
	// orgDomain (BYO mode) is the bare BYO domain. The producer keeps the
	// chart-consumed data-value key orgDomain (#3383 WIRE-STABLE invariant);
	// the bp-wordpress-tenant chart reads .Values.orgDomain.
	if !strings.Contains(body, "orgDomain: acme.com") {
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
	// Confidential client ID + the OIDC ExternalSecret-store remoteRef path.
	// (The OIDC client secret IS materialised on a fresh Org — it is created by
	// the per-Org Keycloak SSO bridge — so sourcing it from the store is valid.)
	for _, want := range []string{
		"clientID: stalwart",
		"clientSecretName: stalwart-oidc-client-secret",
		"sovereign/omantel.omani.works/stalwart/t-acme/oidc",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in bp-stalwart-tenant.yaml — got:\n%s", want, body)
		}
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
	if !strings.Contains(body, "host: mail.acme.omantel.omani.works") {
		t.Errorf("mail host missing in bp-stalwart-tenant.yaml")
	}
	// #4307 — the webmail HTTPRoute MUST parent the DEDICATED
	// cilium-gateway-console (NOT the apps cilium-gateway), else
	// mail.<slug>.<pool> matches no listener → NoMatchingListenerHostname →
	// the gateway serves a 404 despite a healthy Pod. The overlay restates the
	// parentRef explicitly (belt-and-suspenders over the chart default).
	for _, want := range []string{
		"parentRef:",
		"name: cilium-gateway-console",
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

// Verify Keycloak client probe handles 404 + present clients correctly.
func TestVerifyKeycloakClients_Present(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/admin/realms/org-acme/clients") {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`[{"clientId":"catalyst-ui"},{"clientId":"wordpress"},{"clientId":"openclaw"},{"clientId":"stalwart"}]`))
	}))
	defer srv.Close()
	missing, err := verifyKeycloakClients(context.Background(), srv.Client(), srv.URL, "org-acme", "tok",
		[]string{"catalyst-ui", "wordpress", "openclaw", "stalwart"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(missing) != 0 {
		t.Errorf("missing: %v", missing)
	}
}

func TestVerifyKeycloakClients_Missing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"clientId":"catalyst-ui"}]`))
	}))
	defer srv.Close()
	missing, err := verifyKeycloakClients(context.Background(), srv.Client(), srv.URL, "org-acme", "tok",
		[]string{"catalyst-ui", "wordpress"})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(missing) != 1 || missing[0] != "wordpress" {
		t.Errorf("missing: %v", missing)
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
func newTestHandlerWithMultiDomainPool(t *testing.T, pool []OrganizationParentDomain) (*Handler, *fakeGitOps, *fakeDNS, *fakeKCClients, *fakeTenantEmitter, *store.TenantRegistry) {
	t.Helper()
	// Every Organization this Handler creates resolves the Sovereign console record
	// (resolveSovereignConsoleIPv4) and takes TestMain's answer, no such host.
	askSeam(t, seamConsoleLookup)
	dir := t.TempDir()
	tenantStore, err := store.NewOrganizationProvisionStore(dir)
	if err != nil {
		t.Fatalf("tenant store: %v", err)
	}
	registry, err := store.NewTenantRegistry(dir)
	if err != nil {
		t.Fatalf("tenant registry: %v", err)
	}
	gitops := &fakeGitOps{}
	dns := &fakeDNS{}
	kc := &fakeKCClients{}
	emitter := &fakeTenantEmitter{}
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h.SetTenantRegistry(registry)
	h.SetOrganizationDeps(OrganizationDeps{
		Store:            tenantStore,
		GitOps:           gitops,
		DNS:              dns,
		KeycloakClients:  kc,
		Events:           emitter,
		TenantRegistry:   registry,
		OTECHFQDN:        "otech.example",
		OTECHIngressIPv4: "192.0.2.10",
		ParentDomains:    pool,
		MaxRetryCount:    5,
	})
	wireOrgFluxSim(t, h, nil)
	return h, gitops, dns, kc, emitter, registry
}

// TestCreateOrganization_MultiDomain_OperatorPicksPool — the operator
// sets parent_domain=omani.trade. The resulting console host is
// console.acme.omani.trade and the DNS provisioner writes under that
// zone (NOT the primary OTECHFQDN).
func TestCreateOrganization_MultiDomain_OperatorPicksPool(t *testing.T) {
	h, _, _, _, _, registry := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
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
	h, _, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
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
	h, _, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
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
	h, _, _, _, _, _ := newTestHandlerWithMultiDomainPool(t, []OrganizationParentDomain{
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

// TestLoadOrganizationParentDomainsFromEnv_StubFallback — when the env
// knob is unset and OTECH_FQDN is set, the env loader returns the
// hardcoded 4-domain stub (omani.homes + omani.rest + omani.trade +
// omani.works) per DoD D30 (issue #1830). The pool entries mirror
// core/services/domain/store.AllowedTLDs and the marketplace
// /addons subdomain picker. The historical 2-entry stub (#828, MD-1
// in flight) was widened on 2026-05-18 to surface every TLD the
// customer-facing UI offers — keeping seed + UI + AllowedTLDs locked
// together prevents 422s on signup when the picker lists a TLD the
// catalyst-api validator doesn't recognise.
func TestLoadOrganizationParentDomainsFromEnv_StubFallback(t *testing.T) {
	t.Setenv("CATALYST_ORG_POOL_DOMAINS", "")
	t.Setenv("CATALYST_OTECH_FQDN", "otech.example")
	got := LoadOrganizationParentDomainsFromEnv()

	primary := 0
	pool := 0
	for _, p := range got {
		switch p.Role {
		case "primary":
			primary++
		case "org-pool":
			pool++
		}
	}
	if primary != 1 {
		t.Errorf("primary: want 1 got %d (%v)", primary, got)
	}
	if pool != 4 {
		t.Errorf("org-pool: want 4 got %d (%v)", pool, got)
	}
}

// TestLoadOrganizationParentDomainsFromEnv_Custom — operator-supplied
// CATALYST_ORG_POOL_DOMAINS overrides the stub.
func TestLoadOrganizationParentDomainsFromEnv_Custom(t *testing.T) {
	t.Setenv("CATALYST_ORG_POOL_DOMAINS", "acme.io:primary,acme.shop,acme.cloud")
	got := LoadOrganizationParentDomainsFromEnv()
	if len(got) != 3 {
		t.Fatalf("items: want 3 got %d (%v)", len(got), got)
	}
	if got[0].Name != "acme.io" || got[0].Role != "primary" {
		t.Errorf("primary entry: %+v", got[0])
	}
	for _, p := range got[1:] {
		if p.Role != "org-pool" {
			t.Errorf("non-primary entry should be org-pool: %+v", p)
		}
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
