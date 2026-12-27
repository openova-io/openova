package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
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
		"provider": "huawei", "installation": "test-installation", "region": "test-region-1", "objectStorageRegion": "test-region-1",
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

// A pool domain for Organizations is delegated with the parent's registrar
// account whatever the request brings, so it needs a sovereign-admin.
func TestCreate_APoolDomainNeedsASovereignAdmin(t *testing.T) {
	h, fake := parentWithTokens(t)
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "http://pool-domain-manager.parent.test")
	h.dynadotAPIKey, h.dynadotAPISecret = "parent-registrar-PLACEHOLDER", "parent-registrar-PLACEHOLDER"
	own := map[string]any{
		"dynadotAPIKey": "own", "dynadotAPISecret": "own", "ghcrPullToken": "own", "harborRobotToken": "own",
		"parentDomains": []map[string]string{
			{"name": "omani.works", "role": "primary"}, {"name": "pool.example.net", "role": "org-pool", "registrarKind": "dynadot"},
		},
	}
	msg := wantCredentialsRequired(t, createAs(t, h, admissionStranger, "viewer", own), "parentDomains[org-pool]")
	if !strings.Contains(msg, "only a sovereign-admin may name an Organization pool domain") {
		t.Errorf("the message does not say who may name the domain: %s", msg)
	}
	if created(h) != nil || len(fake.reserves) != 0 {
		t.Fatal("a refused create left a record or a reservation")
	}
	if w := createAs(t, h, admissionAdmin, "admin", own); w.Code != http.StatusCreated {
		t.Fatalf("a sovereign-admin got %d %s; want 201", w.Code, w.Body)
	}
}

// The operator's own path: empty registry tokens and empty cloud keys are
// accepted from a sovereign-admin and filled from the parent.
func TestCreate_SovereignAdminLeavesTheCloudKeysToTheParent(t *testing.T) {
	h, _ := parentWithTokens(t)
	operatorCredentialFiles(t, "hetzner", map[string]string{"hcloud_token": "parent-cloud-PLACEHOLDER", "hcloud_project_id": "parent-project"})
	body := map[string]any{"credentials": map[string]string{}, "ghcrPullToken": "", "harborRobotToken": ""}
	wantCredentialsRequired(t, createAs(t, h, admissionStranger, "viewer", body),
		"ghcrPullToken", "harborRobotToken", "credentials.hcloud_project_id", "credentials.hcloud_token")
	if w := createAs(t, h, admissionAdmin, "admin", body); w.Code != http.StatusCreated {
		t.Fatalf("got %d %s; want 201", w.Code, w.Body)
	}
	req := created(h).Request
	if req.Credential("hcloud_token") != "parent-cloud-PLACEHOLDER" || req.GHCRPullToken != "parent-pull-PLACEHOLDER" || req.HarborRobotToken != "parent-robot-PLACEHOLDER" {
		t.Fatal("the parent did not fill the credentials a sovereign-admin left out")
	}
}

// The wipe uses the parent's cloud keys for a sovereign-admin only; the owner
// below that tier wipes with the keys of his own deployment.
func TestWipe_ParentCloudKeysNeedASovereignAdmin(t *testing.T) {
	parent := map[string]string{"hcloud_token": "parent-cloud-PLACEHOLDER", "hcloud_project_id": "parent-project", "object_storage_access_key": "parent-storage-PLACEHOLDER", "object_storage_secret_key": "parent-storage-PLACEHOLDER"}
	own := map[string]string{"hcloud_token": "own", "hcloud_project_id": "own", "object_storage_access_key": "own", "object_storage_secret_key": "own"}
	all := []string{"credentials.hcloud_project_id", "credentials.hcloud_token", "credentials.object_storage_access_key", "credentials.object_storage_secret_key"}
	for _, c := range []struct {
		name, tier string
		sent       map[string]string // in the body
		record     map[string]string // left from the create
		refused    []string
	}{
		{"owner, no keys", "viewer", nil, nil, all},
		{"owner, the record holds the parent's", "viewer", nil, parent, all},
		{"owner, his own in the body", "viewer", own, nil, nil},
		{"owner, his own in the record", "viewer", nil, own, nil},
		{"sovereign-admin, no keys", "admin", nil, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := admissionHandler(t, admissionOwner)
			operatorCredentialFiles(t, "hetzner", parent)
			v, _ := h.deployments.Load("dep-1")
			dep := v.(*Deployment)
			dep.Request.Credentials, dep.Request.ObjectStorageRegion = maps.Clone(c.record), "test-region-1"
			dep.Request.SetCredential("object_storage_region", "test-region-1")
			body, _ := json.Marshal(map[string]any{"credentials": c.sent})
			w := httptest.NewRecorder()
			admissionRouter(h).ServeHTTP(w, sessionRequest(http.MethodPost, "/d/dep-1/wipe", string(body), admissionOwner, c.tier))
			if c.refused != nil {
				wantCredentialsRequired(t, w, c.refused...)
				if dep.Status != "failed" {
					t.Errorf("a refused wipe changed the record: status %q", dep.Status)
				}
				return
			}
			if w.Code != http.StatusAccepted {
				t.Fatalf("got %d %s; want 202", w.Code, w.Body)
			}
			waitForWipeDone(t, dep, 30*time.Second)
		})
	}
}

// A Sovereign that is no parent admits every tier to the reads as before.
func TestSovereignAdmitsEveryTierToItsOwnDeployment(t *testing.T) {
	for _, tier := range []string{"", "viewer", "operator", "admin", "owner"} {
		h := admissionHandler(t, "")
		t.Setenv("SOVEREIGN_FQDN", "admission.example.com")
		for _, c := range admissionCalls {
			if c.method == http.MethodGet && !admitted(t, h, c.method, c.path, c.body, admissionStranger, tier) {
				t.Errorf("tier %q: %s refused", tier, c.name)
			}
		}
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
	r.Get("/d/{depId}/topology", h.GetInfrastructureTopology)
	r.Get("/d/{depId}/storage", h.GetInfrastructureStorage)
	r.Get("/d/{depId}/components", h.GetComponentsState)
	r.Get("/d/{depId}/reconciliation", h.GetReconciliationDAG)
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

// A record that still holds what the parent filled in for a sovereign-admin
// brings nothing of the caller's, so a retry below that tier is refused; a
// record with the User's own values is retried.
func TestRetry_TheParentsValuesInTheRecordAreNotTheCallersOwn(t *testing.T) {
	parent := map[string]string{"hcloud_token": "parent-cloud-PLACEHOLDER", "hcloud_project_id": "parent-project"}
	own := map[string]string{"hcloud_token": "own", "hcloud_project_id": "own"}
	all := []string{"ghcrPullToken", "harborRobotToken", "credentials.hcloud_project_id", "credentials.hcloud_token"}
	for _, c := range []struct {
		name, tier, pull, robot string
		record                  map[string]string
		refused                 []string
	}{
		{"viewer, the parent's values", "viewer", "parent-pull-PLACEHOLDER", "parent-robot-PLACEHOLDER", parent, all},
		{"operator, the parent's values", "operator", "parent-pull-PLACEHOLDER", "parent-robot-PLACEHOLDER", parent, all},
		{"no tier, the parent's values", "", "parent-pull-PLACEHOLDER", "parent-robot-PLACEHOLDER", parent, all},
		{"viewer, his own values", "viewer", "own-pull", "own-robot", own, nil},
		{"sovereign-admin, the parent's values", "admin", "parent-pull-PLACEHOLDER", "parent-robot-PLACEHOLDER", parent, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := parentWithTokens(t)
			operatorCredentialFiles(t, "hetzner", parent)
			t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
			t.Setenv("PATH", t.TempDir()) // no tofu: an accepted retry ends before any network call
			t.Cleanup(func() { waitForProvisioningRuns(t, h) })
			dep := &Deployment{ID: "retry-1", Status: "failed", OwnerEmail: admissionOwner, Request: provisioner.Request{
				Provider: "hetzner", SovereignFQDN: "admission.example.com", SovereignDomainMode: "byo",
				GHCRPullToken: c.pull, HarborRobotToken: c.robot, Credentials: maps.Clone(c.record),
			}}
			h.deployments.Store(dep.ID, dep)
			w := httptest.NewRecorder()
			admissionRouter(h).ServeHTTP(w, sessionRequest(http.MethodPost, "/d/retry-1/phases/tofu-apply/retry", "{}", admissionOwner, c.tier))
			if c.refused == nil {
				if w.Code != http.StatusOK {
					t.Fatalf("got %d %s; want 200", w.Code, w.Body)
				}
				return
			}
			wantCredentialsRequired(t, w, c.refused...)
			if dep.Status != "failed" {
				t.Errorf("a refused retry changed the record: status %q", dep.Status)
			}
		})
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
	{"topology", http.MethodGet, "/topology", ""},
	{"storage", http.MethodGet, "/storage", ""},
	{"components", http.MethodGet, "/components", ""},
	{"reconciliation", http.MethodGet, "/reconciliation", ""},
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
	h.deployments.Store("dep-1", &Deployment{ID: "dep-1", OwnerEmail: admissionOwner, kubeconfigBearerHash: deploymentbearer.Hash("right"),
		Request: provisioner.Request{Regions: []provisioner.RegionSpec{{CloudRegion: "a"}, {CloudRegion: "b"}}}})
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
