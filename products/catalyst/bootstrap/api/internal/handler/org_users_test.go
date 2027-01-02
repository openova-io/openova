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

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// fakeKC is a stub OrgKeycloakClient.
type fakeKC struct {
	mu       sync.Mutex
	calls    []string
	failNext bool // when true, return error on next call (then resets)
	id       string
}

func (f *fakeKC) EnsureOrgUser(_ context.Context, _, realm, email, uuid, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, realm+":"+email+":"+uuid)
	if f.failNext {
		f.failNext = false
		return "", errors.New("kc 502")
	}
	if f.id == "" {
		return "kc-uid-" + email, nil
	}
	return f.id, nil
}

// fakeEmitter records emitted events.
type fakeEmitter struct {
	mu      sync.Mutex
	created []store.UserProvisionRecord
	deleted []store.UserProvisionRecord
}

func (f *fakeEmitter) EmitOrgUserCreated(_ context.Context, r store.UserProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, r)
	return nil
}
func (f *fakeEmitter) EmitOrgUserDeleted(_ context.Context, r store.UserProvisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, r)
	return nil
}

func newTestHandlerWithOrg(t *testing.T) (*Handler, *fakeKC, *fakeEmitter) {
	t.Helper()
	dir := t.TempDir()
	reg, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	if err := seedIndex(reg, store.TenantRegistration{
		Host:                  "console.acme.otech.example",
		TenantID:              "tenant-acme",
		KeycloakRealmURL:      "https://kc.acme.otech.example/realms/org-acme",
		KeycloakClientID:      "catalyst-ui",
		TenantKind:            store.TenantKindOrg,
		OrganizationNamespace: "org-acme",
		OrgKeycloakAdminURL:   "http://keycloak-org-acme.org-acme.svc:8080",
		OrgKeycloakRealmName:  "org-acme",
	}); err != nil {
		t.Fatalf("put tenant: %v", err)
	}
	if err := seedIndex(reg, store.TenantRegistration{
		Host:             "console.otech.example",
		TenantID:         "tenant-otech",
		TenantKind:       store.TenantKindOTECH,
		KeycloakRealmURL: "https://kc.otech.example/realms/otech",
		KeycloakClientID: "catalyst-ui",
	}); err != nil {
		t.Fatalf("put otech: %v", err)
	}

	ups, err := store.NewUserProvisionStore(dir)
	if err != nil {
		t.Fatalf("ups: %v", err)
	}

	kc := &fakeKC{}
	em := &fakeEmitter{}

	h := &Handler{log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	h.SetTenantIndex(reg)
	h.SetOrgDeps(OrgDeps{
		UserProvisionStore: ups,
		KeycloakClient:     kc,
		Events:             em,
	})
	return h, kc, em
}

// storedUser reads back the record the hook persisted, by Get and as the
// one listed item, so a test fails when the hook drops a persist call.
func storedUser(t *testing.T, h *Handler, uuid string) store.UserProvisionRecord {
	t.Helper()
	rec, ok := h.orgDeps.UserProvisionStore.Get("tenant-acme", uuid)
	if !ok {
		t.Fatalf("no stored record for %q", uuid)
	}
	listed := h.orgDeps.UserProvisionStore.List("tenant-acme")
	if len(listed) != 1 || listed[0].OrgUserUUID != uuid || listed[0].State != rec.State || listed[0].LastError != rec.LastError {
		t.Fatalf("listed = %+v, want only the stored record %+v", listed, rec)
	}
	return rec
}

// TestOrgUsers_Create_HappyPath: the hook is the Keycloak user create
// followed by the created event; it ends in `done` and issues no
// per-user gateway key (no key Secret, no gateway user id in the body).
func TestOrgUsers_Create_HappyPath(t *testing.T) {
	h, kc, em := newTestHandlerWithOrg(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body = %s", w.Code, w.Body.String())
	}
	var resp orgUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != store.UPSDone {
		t.Errorf("State = %q, want done; resp = %+v", resp.State, resp)
	}
	if resp.Steps.KC != "done" {
		t.Errorf("Steps = %+v", resp.Steps)
	}
	if resp.KCUserID != "kc-uid-alice@acme.example" {
		t.Errorf("KCUserID = %q", resp.KCUserID)
	}
	if len(kc.calls) != 1 {
		t.Errorf("kc.calls = %d, want 1", len(kc.calls))
	}
	if len(em.created) != 1 {
		t.Fatalf("emitter created = %d, want 1", len(em.created))
	}
	if em.created[0].State != store.UPSDone || em.created[0].KCUserID != "kc-uid-alice@acme.example" {
		t.Errorf("created event record = %+v, want done with the Keycloak id", em.created[0])
	}
	stored := storedUser(t, h, resp.UUID)
	if stored.State != store.UPSDone || stored.KCUserID != "kc-uid-alice@acme.example" || stored.LastError != "" {
		t.Errorf("stored record = %+v, want done with the Keycloak id and no error", stored)
	}

	// The wire body carries exactly the Keycloak step and no key fields.
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	for _, k := range []string{"newapi_user_id", "secret_name", "api_key"} {
		if _, ok := raw[k]; ok {
			t.Errorf("response carries %q: %s", k, w.Body.String())
		}
	}
	steps, _ := raw["steps"].(map[string]any)
	if len(steps) != 1 || steps["kc"] != "done" {
		t.Errorf("steps = %v, want only kc=done", raw["steps"])
	}
}

// TestOrgUsers_Create_NoKeycloak_Failed: without a Keycloak client the
// hook fails terminally and reports the Keycloak step as failed.
func TestOrgUsers_Create_NoKeycloak_Failed(t *testing.T) {
	h, _, em := newTestHandlerWithOrg(t)
	deps := h.orgDeps
	deps.KeycloakClient = nil
	h.SetOrgDeps(deps)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)

	var resp orgUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	const wantErr = "kc_create:terminal:keycloak client not wired"
	if resp.State != store.UPSFailed || resp.Steps.KC != "failed" || resp.LastError != wantErr {
		t.Errorf("resp = %+v, want failed with kc=failed and %q", resp, wantErr)
	}
	stored := storedUser(t, h, resp.UUID)
	if stored.State != store.UPSFailed || stored.LastError != wantErr || stored.KCUserID != "" {
		t.Errorf("stored record = %+v, want failed with %q", stored, wantErr)
	}
	if len(em.created) != 0 {
		t.Errorf("emitter created = %d, want 0", len(em.created))
	}
}

// TestOrgUsers_RecordToResponse_Steps: the Keycloak step follows the
// record's Keycloak user id, so records persisted by an earlier build in
// a removed gateway-key state still list their Keycloak user as done.
func TestOrgUsers_RecordToResponse_Steps(t *testing.T) {
	cases := []struct {
		name  string
		state store.UserProvisionState
		kcID  string
		want  string
	}{
		{"pending", store.UPSPending, "", "pending"},
		{"done", store.UPSDone, "kc-1", "done"},
		{"legacy kc created", store.UPSKCCreated, "kc-1", "done"},
		{"legacy gateway user created", store.UserProvisionState("newapi_created"), "kc-1", "done"},
		{"legacy secret applied", store.UserProvisionState("secret_applied"), "kc-1", "done"},
		{"failed after keycloak", store.UPSFailed, "kc-1", "done"},
		{"failed at keycloak", store.UPSFailed, "", "failed"},
		{"deleted", store.UPSDeleted, "kc-1", "pending"},
	}
	for _, c := range cases {
		got := recordToResponse(store.UserProvisionRecord{State: c.state, KCUserID: c.kcID})
		if got.Steps.KC != c.want {
			t.Errorf("%s: Steps.KC = %q, want %q", c.name, got.Steps.KC, c.want)
		}
	}
}

func TestOrgUsers_Create_RejectsOTECHTenant(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"alice@otech.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 (otech tenant blocked from Organization endpoint); body=%s", w.Code, w.Body.String())
	}
}

func TestOrgUsers_Create_RejectsUnknownTenant(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"x@y.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.unknown.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestOrgUsers_Create_RejectsMissingTenantHeader(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"x@y.example"}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestOrgUsers_Create_RejectsBadEmail(t *testing.T) {
	for _, address := range []string{"not-an-email", "o@acme", "o@\u0645\u062b\u0627\u06441.example"} {
		h, _, _ := newTestHandlerWithOrg(t)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
			strings.NewReader(`{"email":"`+address+`"}`))
		req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleCreateOrgUser(w, req)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "name@example.com") {
			t.Errorf("%q: got %d %s, want 400 with the sentence", address, w.Code, w.Body)
		}
	}
}

func TestOrgUsers_Create_KCFailure_PartialState(t *testing.T) {
	h, kc, _ := newTestHandlerWithOrg(t)
	kc.failNext = true // first call fails

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (partial state still 202)", w.Code)
	}
	var resp orgUserResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.State == store.UPSDone {
		t.Errorf("state should NOT be done on kc failure: %+v", resp)
	}
	const wantErr = "kc_create:transient:kc 502"
	if resp.LastError != wantErr {
		t.Errorf("LastError = %q, want %q", resp.LastError, wantErr)
	}
	if resp.Steps.KC != "pending" {
		t.Errorf("Steps.KC = %q, want pending after a transient Keycloak error", resp.Steps.KC)
	}
	stored := storedUser(t, h, resp.UUID)
	if stored.State != store.UPSPending || stored.LastError != wantErr || stored.RetryCount != 1 || stored.KCUserID != "" {
		t.Errorf("stored record = %+v, want pending with %q and one retry", stored, wantErr)
	}
}

// kcAnswers is an http.RoundTripper that answers the Keycloak admin API
// calls of OrgKeycloakDirectClient by method, without a network: the
// user create with post (and location on a 201), the lookup after a 409
// with 200 and the lookup body.
type kcAnswers struct {
	post     int
	location string
	lookup   string
}

func (a kcAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: a.post, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}
	if r.Method == http.MethodGet {
		resp.StatusCode = http.StatusOK
		resp.Body = io.NopCloser(strings.NewReader(a.lookup))
	} else if a.location != "" {
		resp.Header.Set("Location", a.location)
	}
	return resp, nil
}

func kcDirect(a kcAnswers) OrgKeycloakDirectClient {
	return OrgKeycloakDirectClient{SAToken: "sa", HTTPClient: &http.Client{Transport: a}}
}

// kcNoID is an OrgKeycloakClient that answers no id and no error.
type kcNoID struct{}

func (kcNoID) EnsureOrgUser(context.Context, string, string, string, string, string) (string, error) {
	return "", nil
}

// TestOrgUsers_Create_KeycloakAnswersWithoutID: a record is done only
// with the Keycloak user id it was made for. When the identity service
// answers a 201 without a Location, or a 409 whose lookup holds a user
// without an id, EnsureOrgUser returns the error and the hook fails the
// stored record with its sentence; the rows with an id end done with it.
func TestOrgUsers_Create_KeycloakAnswersWithoutID(t *testing.T) {
	const noID = "kc_create:terminal:the identity service answered without the user's id"
	const usersURL = "http://kc.example/admin/realms/org-acme/users/"
	cases := []struct {
		name   string
		client OrgKeycloakClient
		wantID string // "" = the answer carries no id
	}{
		{"201 without Location", kcDirect(kcAnswers{post: http.StatusCreated}), ""},
		{"201 with a Location ending in a slash", kcDirect(kcAnswers{post: http.StatusCreated, location: usersURL}), ""},
		{"201 with the id", kcDirect(kcAnswers{post: http.StatusCreated, location: usersURL + "kc-77"}), "kc-77"},
		{"409 then a user without id", kcDirect(kcAnswers{post: http.StatusConflict, lookup: `[{"id":"","username":"alice@acme.example"}]`}), ""},
		{"409 then the user", kcDirect(kcAnswers{post: http.StatusConflict, lookup: `[{"id":"kc-88","username":"alice@acme.example"}]`}), "kc-88"},
		{"a client answering no id and no error", kcNoID{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if direct, ok := c.client.(OrgKeycloakDirectClient); ok {
				id, err := direct.EnsureOrgUser(context.Background(), "http://kc.example", "org-acme", "alice@acme.example", "u-1", "tenant-acme")
				if c.wantID == "" && (id != "" || !errors.Is(err, errKeycloakNoUserID)) {
					t.Errorf("EnsureOrgUser = (%q, %v), want no id and %q", id, err, errKeycloakNoUserID)
				}
				if c.wantID != "" && (id != c.wantID || err != nil) {
					t.Errorf("EnsureOrgUser = (%q, %v), want %q", id, err, c.wantID)
				}
			}

			h, _, em := newTestHandlerWithOrg(t)
			deps := h.orgDeps
			deps.KeycloakClient = c.client
			h.SetOrgDeps(deps)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
				bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
			req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleCreateOrgUser(w, req)
			var resp orgUserResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			stored := storedUser(t, h, resp.UUID)

			if c.wantID == "" {
				if stored.State != store.UPSFailed || stored.LastError != noID || stored.KCUserID != "" {
					t.Errorf("stored record = %+v, want failed with %q", stored, noID)
				}
				if resp.State != store.UPSFailed || resp.Steps.KC != "failed" || resp.LastError != noID {
					t.Errorf("resp = %+v, want failed with kc=failed and %q", resp, noID)
				}
				if len(em.created) != 0 {
					t.Errorf("emitter created = %d, want 0", len(em.created))
				}
				return
			}
			if stored.State != store.UPSDone || stored.KCUserID != c.wantID || stored.LastError != "" {
				t.Errorf("stored record = %+v, want done with %q", stored, c.wantID)
			}
			if resp.State != store.UPSDone || resp.Steps.KC != "done" || resp.KCUserID != c.wantID {
				t.Errorf("resp = %+v, want done with kc=done and %q", resp, c.wantID)
			}
		})
	}
}

func TestOrgUsers_List_ScopedToTenant(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)
	h.SetSovereignDepsFactory(rosterDeps("org-acme", "owner@acme.example"))

	// Create alice + bob in tenant-acme.
	for _, email := range []string{"alice@acme.example", "bob@acme.example"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
			bytes.NewReader([]byte(`{"email":"`+email+`"}`)))
		req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleCreateOrgUser(w, req)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/org/users", nil)
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	w := httptest.NewRecorder()
	h.HandleListOrgUsers(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d", w.Code)
	}
	var listResp struct {
		Items []orgUserResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if len(listResp.Items) != 2 {
		t.Errorf("items = %d, want 2", len(listResp.Items))
	}
}

func TestOrgUsers_Delete(t *testing.T) {
	h, _, em := newTestHandlerWithOrg(t)

	// Create.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users",
		bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)
	var created orgUserResponse
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	// Delete.
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("uuid", created.UUID)
	dreq := httptest.NewRequest(http.MethodDelete, "/api/v1/org/users/"+created.UUID, nil)
	dreq.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	dreq = dreq.WithContext(context.WithValue(dreq.Context(), chi.RouteCtxKey, rctx))
	dw := httptest.NewRecorder()
	h.HandleDeleteOrgUser(dw, dreq)

	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204; body=%s", dw.Code, dw.Body.String())
	}
	if len(em.deleted) != 1 {
		t.Errorf("emitter deleted = %d, want 1", len(em.deleted))
	}
}

func TestTenantDiscover_Public(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)

	// 200 — known Organization host.
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/tenant/discover?host=console.acme.otech.example", nil)
	w := httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp tenantDiscoverResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.TenantKind != store.TenantKindOrg {
		t.Errorf("TenantKind = %q, want org", resp.TenantKind)
	}
	if resp.KeycloakRealmURL == "" || resp.KeycloakClientID == "" {
		t.Errorf("realm/client missing: %+v", resp)
	}
	// Confirm admin URLs are NOT exposed.
	body := w.Body.String()
	if strings.Contains(body, "org_keycloak_admin_url") || strings.Contains(body, "8080") {
		t.Errorf("admin URL leaked in public response: %s", body)
	}

	// 404 — unknown host.
	req = httptest.NewRequest(http.MethodGet,
		"/api/v1/tenant/discover?host=unknown.example", nil)
	w = httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown host status = %d, want 404", w.Code)
	}

	// 400 — missing query host AND no Host header. Conformant clients
	// always send Host, but the contract still rejects the empty case.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tenant/discover", nil)
	req.Host = ""
	w = httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing host status = %d, want 400", w.Code)
	}
}

// TestTenantDiscover_HostHeaderFallback asserts the canonical
// pre-auth bootstrap flow: when the SPA hits /api/v1/tenant/discover
// without an explicit `?host=` query param, the handler falls back
// to the Host header that the upstream proxy preserved (TC-R-045).
func TestTenantDiscover_HostHeaderFallback(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)

	// No ?host= query param — Host header carries the registered tenant.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenant/discover", nil)
	req.Host = "console.acme.otech.example"
	w := httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("Host-header fallback status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp tenantDiscoverResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Host != "console.acme.otech.example" {
		t.Errorf("Host = %q, want console.acme.otech.example", resp.Host)
	}
	if resp.TenantKind != store.TenantKindOrg {
		t.Errorf("TenantKind = %q, want org", resp.TenantKind)
	}

	// Host header carries port (HTTP/1.1 :443 form) — port must still
	// be stripped before registry lookup, same as the query-param path.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tenant/discover", nil)
	req.Host = "console.acme.otech.example:443"
	w = httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("Host-header-with-port status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	// Explicit query param wins over Host header (callers who pass it
	// are looking up a different tenant; preserve that semantic).
	req = httptest.NewRequest(http.MethodGet,
		"/api/v1/tenant/discover?host=unknown.example", nil)
	req.Host = "console.acme.otech.example"
	w = httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("query-param wins status = %d, want 404", w.Code)
	}
}

func TestTenantDiscover_StripsPort(t *testing.T) {
	h, _, _ := newTestHandlerWithOrg(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/tenant/discover?host=console.acme.otech.example:443", nil)
	w := httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (port stripped); body=%s", w.Code, w.Body.String())
	}
}

func TestTenantDiscover_503WhenUnwired(t *testing.T) {
	h := &Handler{log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/tenant/discover?host=anything.example", nil)
	w := httptest.NewRecorder()
	h.HandleTenantDiscover(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}
