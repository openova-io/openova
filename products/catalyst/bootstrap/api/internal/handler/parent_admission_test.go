package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	admissionOwner    = "owner@example.com"
	admissionStranger = "stranger@example.com"
	admissionAdmin    = "admin@example.com"
	unknownDeployment = "deployment not found"
)

// sessionRequest is a request of the session of email with tier, as
// auth.RequireSession hands it to a handler.
func sessionRequest(method, target, body, email, tier string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("X-User-Email", email)
	return r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Email: email, Tier: tier}))
}

// parentWithTokens is a parent that holds a cluster registry token and a
// registry robot token of its own.
func parentWithTokens(t *testing.T) (*Handler, *fakePDM) {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("OPERATOR_EMAIL", "")
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "parent-pull-PLACEHOLDER")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "parent-robot-PLACEHOLDER")
	pdm.ResetManagedDomains()
	fake := &fakePDM{}
	return NewWithPDM(slog.Default(), fake), fake
}

func admissionBody(t *testing.T, email string, extra map[string]any) string {
	t.Helper()
	m := map[string]any{
		"sovereignFQDN": "admission.omani.works", "sovereignDomainMode": "pool", "sovereignPoolDomain": "omani.works",
		"sovereignSubdomain": "admission", "provider": "hetzner", "region": "fsn1", "orgName": "Example", "orgEmail": email,
		"credentials": map[string]string{"hcloud_token": "own", "hcloud_project_id": "own"},
		"bcpTopology": "single-region", "sshPublicKey": "ssh-ed25519 AAAA test", "objectStorageRegion": "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567", "objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	}
	for k, v := range extra {
		m[k] = v
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func createAs(t *testing.T, h *Handler, email, tier string, extra map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	body := admissionBody(t, email, extra)
	h.CreateDeployment(w, sessionRequest(http.MethodPost, "/api/v1/deployments", body, email, tier))
	return w
}

// created returns the one deployment h holds, or nil.
func created(h *Handler) *Deployment {
	var dep *Deployment
	h.deployments.Range(func(_, v any) bool { dep = v.(*Deployment); return false })
	return dep
}

// wantCredentialsRequired asserts the refusal and that it names every field.
func wantCredentialsRequired(t *testing.T, w *httptest.ResponseRecorder, fields ...string) string {
	t.Helper()
	var got struct {
		Error, Message string
		Missing        []string
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusForbidden || got.Error != "credentials-required" || !slices.Equal(got.Missing, fields) {
		t.Fatalf("got %d %s; want 403 credentials-required naming %v", w.Code, w.Body, fields)
	}
	for _, f := range fields {
		if !strings.Contains(got.Message, f) {
			t.Errorf("the message does not name %s: %s", f, got.Message)
		}
	}
	return got.Message
}

// R1: a caller below sovereign-admin that leaves a credential to the parent is
// refused by name; no name is reserved, no record is made.
func TestCreate_ParentCredentialsNeedASovereignAdmin(t *testing.T) {
	h, fake := parentWithTokens(t)
	wantCredentialsRequired(t, createAs(t, h, admissionStranger, "viewer", nil), "ghcrPullToken", "harborRobotToken")
	wantCredentialsRequired(t, createAs(t, h, admissionStranger, "viewer", map[string]any{"ghcrPullToken": "own"}), "harborRobotToken")
	if dep := created(h); dep != nil || len(fake.reserves) != 0 {
		t.Fatalf("a refused create left a record (%v) or a reservation (%d)", dep != nil, len(fake.reserves))
	}
}

// R1: the cloud keys of the parent, which no body can carry, refuse too.
func TestCreate_ParentCloudKeysNeedASovereignAdmin(t *testing.T) {
	h, _ := parentWithTokens(t)
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "")
	operatorCredentialFiles(t, "huawei", huaweiOperator)
	body := map[string]any{
		"provider": "huawei", "installation": "test-installation", "region": "me-east-215", "objectStorageRegion": "me-east-215",
		"sovereignDomainMode": "byo", "sovereignFQDN": "admission.example.com", "sovereignPoolDomain": "", "credentials": map[string]string{},
	}
	w := createAs(t, h, admissionStranger, "viewer", body)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "credentials.access_key") ||
		!strings.Contains(w.Body.String(), "this cloud needs a sovereign-admin") {
		t.Fatalf("got %d %s; want 403 naming credentials.access_key", w.Code, w.Body)
	}
	if created(h) != nil {
		t.Fatal("a refused create left a record")
	}
}

// R1: a sovereign-admin leaves the credentials to the parent, as before.
func TestCreate_SovereignAdminUsesTheParentsCredentials(t *testing.T) {
	h, fake := parentWithTokens(t)
	if w := createAs(t, h, admissionAdmin, "admin", nil); w.Code != http.StatusCreated {
		t.Fatalf("got %d %s; want 201", w.Code, w.Body)
	}
	dep := created(h)
	if dep.Request.GHCRPullToken != "parent-pull-PLACEHOLDER" || dep.Request.HarborRobotToken != "parent-robot-PLACEHOLDER" || len(fake.reserves) != 1 {
		t.Fatal("the parent did not fill the credentials a sovereign-admin left out")
	}
}

// R1: a visitor who brings every credential creates, with his own.
func TestCreate_AVisitorWithHisOwnCredentialsCreates(t *testing.T) {
	h, _ := parentWithTokens(t)
	body := map[string]any{"ghcrPullToken": "own-pull", "harborRobotToken": "own-robot"}
	if w := createAs(t, h, admissionStranger, "viewer", body); w.Code != http.StatusCreated {
		t.Fatalf("got %d %s; want 201", w.Code, w.Body)
	}
	if dep := created(h); dep.Request.GHCRPullToken != "own-pull" || dep.Request.HarborRobotToken != "own-robot" {
		t.Fatal("the deployment does not carry the credentials the visitor brought")
	}
}

// admissionRouter serves the routes that act on one deployment.
func admissionRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Post("/d/{id}/wipe", h.WipeDeployment)
	r.Get("/d/{id}/kubeconfig", h.GetKubeconfig)
	r.Get("/d/{id}/cloudinit-log", h.GetCloudInitLog)
	r.Post("/d/{id}/phases/{phase}/retry", h.RetryPhase)
	r.Delete("/d/{id}/release-subdomain", h.ReleaseSubdomain)
	return r
}

// R1: a retry of phase 0 fills from the parent like the create, so the owner
// below sovereign-admin gets the same refusal and the record stays as it is.
func TestRetry_ParentCredentialsNeedASovereignAdmin(t *testing.T) {
	h, _ := parentWithTokens(t)
	dep := &Deployment{ID: "retry-1", Status: "failed", OwnerEmail: admissionOwner, Request: provisioner.Request{
		Provider: "hetzner", SovereignFQDN: "admission.example.com", SovereignDomainMode: "byo",
		Credentials: map[string]string{"hcloud_token": "own", "hcloud_project_id": "own"},
	}}
	h.deployments.Store(dep.ID, dep)
	w := httptest.NewRecorder()
	admissionRouter(h).ServeHTTP(w, sessionRequest(http.MethodPost, "/d/retry-1/phases/tofu-apply/retry", "{}", admissionOwner, "viewer"))
	wantCredentialsRequired(t, w, "ghcrPullToken", "harborRobotToken")
	if dep.Status != "failed" || dep.Request.GHCRPullToken != "" {
		t.Fatalf("a refused retry changed the record: status %q", dep.Status)
	}
}

// The calls below end right after the admission: the wipe on a body that is no
// JSON, the retry on a phase that does not exist.
var admissionCalls = []struct{ name, method, path, body string }{
	{"wipe", http.MethodPost, "/wipe", "not json"},
	{"kubeconfig", http.MethodGet, "/kubeconfig", ""},
	{"log", http.MethodGet, "/cloudinit-log", ""},
	{"retry", http.MethodPost, "/phases/no-such-phase/retry", "{}"},
	{"release", http.MethodDelete, "/release-subdomain", ""},
}

// admissionHandler is a parent that holds one failed deployment of owner, with
// a first-boot log and a kubeconfig on disk.
func admissionHandler(t *testing.T, owner string) *Handler {
	t.Helper()
	h, _ := parentWithTokens(t)
	h.kubeconfigsDir = t.TempDir()
	path := filepath.Join(h.kubeconfigsDir, "dep-1.yaml")
	for _, f := range []string{path, filepath.Join(h.kubeconfigsDir, "dep-1-cloudinit.log")} {
		if err := os.WriteFile(f, []byte("content-of-the-test"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.deployments.Store("dep-1", &Deployment{ID: "dep-1", Status: "failed", OwnerEmail: owner,
		Request: provisioner.Request{Provider: "hetzner", SovereignFQDN: "admission.example.com", SovereignDomainMode: "byo"},
		Result:  &provisioner.Result{KubeconfigPath: path}})
	return h
}

func admitted(t *testing.T, h *Handler, method, path, body, email, tier string) bool {
	t.Helper()
	w := httptest.NewRecorder()
	admissionRouter(h).ServeHTTP(w, sessionRequest(method, "/d/dep-1"+path, body, email, tier))
	refused := strings.Contains(w.Body.String(), unknownDeployment)
	if refused && w.Code != http.StatusNotFound {
		t.Errorf("%s: refused with %d, want 404", path, w.Code)
	}
	return !refused
}

// R2: a record that names no owner answers a sovereign-admin alone.
func TestOwnerlessRecordAdmitsOnlyASovereignAdmin(t *testing.T) {
	for _, c := range admissionCalls {
		t.Run(c.name, func(t *testing.T) {
			if admitted(t, admissionHandler(t, ""), c.method, c.path, c.body, admissionStranger, "viewer") {
				t.Error("a viewer was admitted")
			}
			if !admitted(t, admissionHandler(t, ""), c.method, c.path, c.body, admissionAdmin, "admin") {
				t.Error("a sovereign-admin was refused")
			}
		})
	}
}

// R5: a record with an owner answers its owner and nobody else.
func TestOwnedRecordAdmitsItsOwner(t *testing.T) {
	for _, c := range admissionCalls {
		t.Run(c.name, func(t *testing.T) {
			if admitted(t, admissionHandler(t, admissionOwner), c.method, c.path, c.body, admissionStranger, "viewer") {
				t.Error("another session was admitted")
			}
			if !admitted(t, admissionHandler(t, admissionOwner), c.method, c.path, c.body, admissionOwner, "viewer") {
				t.Error("the owner was refused")
			}
		})
	}
}

// R3: once the record is gone the log on disk answers a sovereign-admin alone.
func TestLogOfAWipedDeploymentNeedsASovereignAdmin(t *testing.T) {
	h := admissionHandler(t, admissionOwner)
	h.deployments.Delete("dep-1")
	if admitted(t, h, http.MethodGet, "/cloudinit-log", "", admissionStranger, "viewer") {
		t.Error("a viewer read the log of a wiped deployment")
	}
	w := httptest.NewRecorder()
	admissionRouter(h).ServeHTTP(w, sessionRequest(http.MethodGet, "/d/dep-1/cloudinit-log", "", admissionAdmin, "admin"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "content-of-the-test") {
		t.Errorf("a sovereign-admin got %d %s; want the log", w.Code, w.Body)
	}
}

// R4: on a parent the secondary kubeconfig is taken only from the machine that
// holds the bearer of the deployment; a refused call writes no file.
func TestSecondaryKubeconfig_ParentNeedsTheDeploymentsBearer(t *testing.T) {
	dir := t.TempDir()
	h := newCompletenessTestHandler(t, dir)
	h.deployments.Store("dep-1", &Deployment{ID: "dep-1", OwnerEmail: admissionOwner, kubeconfigBearerHash: hashBearerToken("right")})
	h.deployments.Store("dep-nohash", &Deployment{ID: "dep-nohash", OwnerEmail: admissionOwner})
	for _, c := range []struct {
		name, id, bearer string
		want             int
	}{
		{"unknown deployment", "dep-unknown", "right", http.StatusNotFound},
		{"no bearer", "dep-1", "", http.StatusUnauthorized},
		{"another bearer", "dep-1", "wrong", http.StatusForbidden},
		{"a record without a hash", "dep-nohash", "right", http.StatusForbidden},
		{"the bearer of the deployment", "dep-1", "right", http.StatusCreated},
	} {
		raw, _ := json.Marshal(map[string]string{"deploymentId": c.id, "regionKey": "b", "kubeconfigYaml": completeKubeconfigSameCluster})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(raw))
		if c.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		w := httptest.NewRecorder()
		h.HandleSovereignSecondaryKubeconfig(w, req)
		if w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
		if files, _ := os.ReadDir(dir); c.want != http.StatusCreated && len(files) != 0 {
			t.Errorf("%s: a refused call wrote %d files", c.name, len(files))
		}
	}
}

// The list of the environment gives the sovereign-admin tier at sign-in, on a
// parent only and to nobody else.
func TestParentAdminEmailsGiveTheTier(t *testing.T) {
	h, _ := parentWithTokens(t)
	for _, c := range []struct {
		list, fqdn, email string
		want              bool
	}{
		{"", "", admissionAdmin, false},
		{"other@example.com, Admin@Example.com", "", admissionAdmin, true},
		{"other@example.com", "", admissionAdmin, false},
		{" , ", "", "", false},
		{admissionAdmin, "console.example.com", admissionAdmin, false},
	} {
		t.Setenv("CATALYST_PARENT_ADMIN_EMAILS", c.list)
		t.Setenv("SOVEREIGN_FQDN", c.fqdn)
		tier, roles := h.pinSessionAuthority(context.Background(), c.email)
		got := tier == "admin" && slices.Contains(roles, "catalyst-admin")
		if got != c.want {
			t.Errorf("list %q, fqdn %q, %q: tier %q roles %v, want sovereign-admin %v", c.list, c.fqdn, c.email, tier, roles, c.want)
		}
	}
}
