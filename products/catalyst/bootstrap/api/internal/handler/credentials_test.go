// credentials_test.go — handler-level tests for the credential
// validators (issue #371, vendor-agnostic since #425).
//
// We exercise the input-validation branches end-to-end through the
// HTTP handler — the checks of the cloud profile, short-input rejection,
// region whitelist, body decode errors. No test reaches a cloud: each
// one is answered before the adapter calls it.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newCredentialsHandler() *Handler {
	log := slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	return New(log)
}

func TestValidateObjectStorageCredentials_BadJSON(t *testing.T) {
	h := newCredentialsHandler()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader([]byte("{not-json")))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400", w.Code)
	}
}

func TestValidateObjectStorageCredentials_MissingRegion(t *testing.T) {
	h := newCredentialsHandler()
	body, _ := json.Marshal(map[string]string{
		"accessKey": "TESTACCESSKEY1234567",
		"secretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader(body))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "region") {
		t.Errorf("body must mention region, got %s", w.Body.String())
	}
}

func TestValidateObjectStorageCredentials_InvalidRegion(t *testing.T) {
	h := newCredentialsHandler()
	body, _ := json.Marshal(map[string]string{
		"region":    "us-east-1",
		"accessKey": "TESTACCESSKEY1234567",
		"secretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader(body))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400, body=%s", w.Code, w.Body.String())
	}
	// No provider: the one adapter with ObjectStorageValidator answers;
	// us-east-1 is not one of its regions, so ObjectStorageEndpoint
	// returns "" and the handler surfaces "region not supported by the
	// chosen object storage provider".
	if !strings.Contains(w.Body.String(), "region not supported") {
		t.Errorf("body must mention 'region not supported', got %s", w.Body.String())
	}
}

func TestValidateObjectStorageCredentials_UnsupportedProvider(t *testing.T) {
	h := newCredentialsHandler()
	body, _ := json.Marshal(map[string]string{
		"provider":  "made-up-cloud",
		"region":    "fsn1",
		"accessKey": "TESTACCESSKEY1234567",
		"secretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader(body))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "unsupported object storage provider") {
		t.Errorf("body must mention unsupported provider, got %s", w.Body.String())
	}
}

func TestValidateObjectStorageCredentials_ShortAccessKey(t *testing.T) {
	h := newCredentialsHandler()
	body, _ := json.Marshal(map[string]string{
		"region":    "fsn1",
		"accessKey": "tooshort",
		"secretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader(body))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "access key") {
		t.Errorf("body must mention access-key, got %s", w.Body.String())
	}
}

func TestValidateObjectStorageCredentials_ShortSecretKey(t *testing.T) {
	h := newCredentialsHandler()
	body, _ := json.Marshal(map[string]string{
		"region":    "fsn1",
		"accessKey": "TESTACCESSKEY1234567",
		"secretKey": "tooshort",
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/api/v1/credentials/object-storage/validate",
		bytes.NewReader(body))
	h.ValidateObjectStorageCredentials(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "secret key") {
		t.Errorf("body must mention secret-key, got %s", w.Body.String())
	}
}

// postValidate sends body to ValidateCredentials and returns the status and
// the decoded answer.
func postValidate(t *testing.T, body string) (int, validateResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/credentials/validate", strings.NewReader(body))
	newCredentialsHandler().ValidateCredentials(w, r)
	var got validateResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %s: decode the answer %q: %v", body, w.Body.String(), err)
	}
	return w.Code, got
}

// A 10-character token fails the pattern of the Hetzner profile's credential
// field hcloud_token before the cloud is called.
func TestValidateCredentials_TokenFailsTheProfilePattern(t *testing.T) {
	body := `{"provider":"hetzner","credentials":{"hcloud_token":"0123456789"}}`
	code, got := postValidate(t, body)
	if code != http.StatusBadRequest || got.Valid || got.Field != "hcloud_token" {
		t.Errorf("body %s: got %d %+v, want 400 with field hcloud_token", body, code, got)
	}
}

// A credentials map is checked for every field its profile marks required.
func TestValidateCredentials_RequiredFieldOfTheProfile(t *testing.T) {
	token := strings.Repeat("t", 64)
	for body, want := range map[string]string{
		`{"provider":"huawei","installation":"test-installation","credentials":{"access_key":"a"}}`: "secret_key",
		`{"provider":"hetzner","credentials":{"hcloud_token":"` + token + `"}}`:                     "object_storage_access_key",
		`{"provider":"hetzner","credentials":{}}`:                                                   "hcloud_token",
	} {
		code, got := postValidate(t, body)
		if code != http.StatusBadRequest || got.Field != want {
			t.Errorf("body %s: got %d %+v, want 400 with field %s", body, code, got, want)
		}
	}
}

// The provider is never assumed, and an unknown one is 404.
func TestValidateCredentials_ProviderNamedAndKnown(t *testing.T) {
	creds := `"credentials":{"hcloud_token":"` + strings.Repeat("t", 64) + `"}`
	if code, got := postValidate(t, `{`+creds+`}`); code != http.StatusBadRequest || got.Field != "provider" {
		t.Errorf("no provider: got %d %+v, want 400 with field provider", code, got)
	}
	if code, got := postValidate(t, `{"provider":"made-up-cloud",`+creds+`}`); code != http.StatusNotFound || got.Valid {
		t.Errorf("unknown provider: got %d %+v, want 404", code, got)
	}
	if code, got := postValidate(t, `{"provider":"hetzner","installation":"site-x",`+creds+`}`); code != http.StatusBadRequest || got.Field != "installation" {
		t.Errorf("unreadable installation: got %d %+v, want 400 with field installation", code, got)
	}
}

// The JSON fields that carried a credential before the credentials map carry
// none since CLD-124: a body with only such a field misses the required field
// of the profile and is answered 400 before the cloud is called.
func TestValidateCredentials_LegacyFieldsCarryNoCredential(t *testing.T) {
	token := strings.Repeat("t", 64)
	for _, field := range []string{"token", "hetznerToken"} {
		body := `{"provider":"hetzner","` + field + `":"` + token + `"}`
		code, got := postValidate(t, body)
		if code != http.StatusBadRequest || got.Valid || got.Field != "hcloud_token" {
			t.Errorf("body with %s: got %d %+v, want 400 with field hcloud_token", field, code, got)
		}
	}
}

// testInstallationDoc is the one installation document of the parent of the
// tests of this package (CLD-162): neutral names and addresses; its API domain
// is localhost (RFC 6761), so that a test that reaches the adapter's cloud calls
// is refused at once, offline.
const testInstallationDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: localhost, authURL: "", insecureTLS: true}
  regions:
    - {code: me-east-215, label: Region 1, location: Test, zones: [me-east-215a], defaultZone: me-east-215a}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: s7n.large.4, vcpu: 2, memoryGiB: 8, roles: [control-plane, worker]}
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
`

// init wires the engine's reader of installation documents for this
// package, as cmd/api does, over testInstallationDoc alone.
func init() {
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) { return [][]byte{[]byte(testInstallationDoc)}, nil }
	provisioner.ReadInstallation = provisioner.InstallationByName(provisioner.ListInstallations)
}

// withNoInstallation empties the parent's documents for one test.
func withNoInstallation(t *testing.T) {
	t.Helper()
	old := provisioner.ListInstallations
	t.Cleanup(func() { provisioner.ListInstallations = old })
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) { return nil, nil }
}

// The handler's call sites take the settings of a cloud call from the
// deployment's installation and from nowhere else (CLD-162): the wipe, the
// janitor's probes and destroy, the operator's sweep and the retry stamp them
// or refuse with a sentence; a body that names a setting is refused.
func TestCallSites_StampTheInstallationOrRefuse(t *testing.T) {
	operatorCredentialFiles(t, "huawei", huaweiOperator)
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h := NewWithPDM(silentLogger(), &fakePDM{})
	record := func(id, installation string) *Deployment {
		dep := &Deployment{ID: id, Status: "failed", StartedAt: time.Now().Add(-time.Hour), Request: provisioner.Request{
			SovereignFQDN: id + ".example.test", Provider: "huawei", Installation: installation,
			Regions: []provisioner.RegionSpec{{Provider: "huawei", CloudRegion: "region-1"}}}}
		h.deployments.Store(dep.ID, dep)
		return dep
	}
	stamped := func(site string, creds map[string]string) {
		t.Helper()
		if creds[provisioner.CloudAPIDomainKey] != "localhost" || creds[provisioner.CloudAPIInsecureTLSKey] != "true" || creds[provisioner.InstallationSetting] != "test-installation" {
			t.Errorf("%s: creds = %v; want the settings of test-installation", site, creds)
		}
	}
	cp, _ := providers.Get("huawei")

	// A record from before this story stores no installation: the single
	// document of the parent.
	old := record("0000aaaa11112222", "")
	creds, err := deploymentCallCredentials(cp, "huawei", nil, old.Request, "")
	if err != nil {
		t.Fatal(err)
	}
	stamped("wipe", creds)
	stamped("janitor list, liveness and destroy", h.janitorWipeCredsRaw(cp, "huawei", old, t.TempDir()))
	sweep, ok := h.sweepCredentials(cp, "huawei", t.TempDir())
	if !ok {
		t.Fatal("sweepCredentials: not ok")
	}
	stamped("operator's sweep", sweep)
	// The operator's account with no record to take the credentials from.
	alone := NewWithPDM(silentLogger(), &fakePDM{})
	if sweep, ok := alone.sweepCredentials(cp, "huawei", t.TempDir()); !ok {
		t.Errorf("the operator's sweep with no record: not ok, creds %v", sweep)
	} else {
		stamped("operator's sweep with no record", sweep)
	}
	if name, err := provisioner.RecordInstallation(context.Background(), "huawei", ""); err != nil || name != "test-installation" {
		t.Errorf("retry: %q, %v; want test-installation", name, err)
	}

	// A body that names a setting of the call is refused.
	if w := callWipeDeployment(h, old.ID, "", `{"credentials":{"cloud_api_domain":"elsewhere.example.test"}}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "credentials.cloud_api_domain") {
		t.Errorf("wipe naming the domain: %d %s; want 400 on credentials.cloud_api_domain", w.Code, w.Body.String())
	}
	if code, got := postValidate(t, `{"provider":"huawei","installation":"test-installation","credentials":{"access_key":"a","cloud_api_insecure_tls":"true"}}`); code != http.StatusBadRequest || got.Field != "credentials.cloud_api_insecure_tls" {
		t.Errorf("check naming the TLS posture: %d %+v; want 400 on credentials.cloud_api_insecure_tls", code, got)
	}
	if code, got := postValidate(t, `{"provider":"huawei","credentials":{"access_key":"a"}}`); code != http.StatusBadRequest || got.Field != "installation" {
		t.Errorf("check naming no installation: %d %+v; want 400 on installation", code, got)
	}

	// Zero documents on the parent: the wipe and the retry are refused with
	// the count; a record that stores its installation is not affected by
	// the count, but reads its document by name.
	withNoInstallation(t)
	if w := callWipeDeployment(h, old.ID, "", `{}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "0 installation documents") {
		t.Errorf("wipe with zero documents: %d %s; want 400 that says 0 installation documents", w.Code, w.Body.String())
	}
	if creds, _ := h.sweepCredentials(cp, "huawei", t.TempDir()); creds[provisioner.CloudAPIDomainKey] != "" {
		t.Errorf("the operator's sweep: creds = %v; want no domain, so that the adapter refuses", creds)
	}
	if creds, ok := alone.sweepCredentials(cp, "huawei", t.TempDir()); ok || creds != nil {
		t.Errorf("the operator's sweep with no record and zero documents: %v, %v; want no credentials and not ok", creds, ok)
	}
	if creds := h.janitorWipeCredsRaw(cp, "huawei", old, t.TempDir()); creds[provisioner.CloudAPIDomainKey] != "" {
		t.Errorf("janitor: creds = %v; want no domain, so that the adapter refuses", creds)
	}
	stored := record("0000bbbb11112222", "test-installation")
	if _, err := deploymentCallCredentials(cp, "huawei", nil, stored.Request, ""); err != nil {
		t.Errorf("a record that stores its installation: %v; want its document by name", err)
	}
}

// The retry of a record from before this story resolves and stores its
// installation, or is refused with the count before any tofu command; the
// gateway ELB calls take the record's keys and the installation's settings
// (CLD-162).
func TestRetryAndGatewayTakeTheInstallation(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := &Deployment{ID: "0000cccc11112222", Status: "failed", StartedAt: time.Now().Add(-time.Hour), Request: provisioner.Request{
		SovereignFQDN: "retry.example.test", Provider: "huawei", GitopsBranch: "not a branch!",
		Credentials: map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "p"}}}
	h.deployments.Store(dep.ID, dep)

	gateway := func() (map[string]string, *providers.FieldError) {
		return provisioner.RecordCloudCall(context.Background(), "huawei", dep.Request, "access_key", "secret_key", "project_id", "region")
	}
	creds, err := gateway()
	if err != nil || creds["access_key"] != "ak" || creds["region"] != "me-east-215" || creds[provisioner.CloudAPIDomainKey] != "localhost" {
		t.Errorf("gateway credentials = %v, %v; want the record's keys and the installation's region and domain", creds, err)
	}

	// One document on the parent: the retry of a record that stores none
	// stores the installation it resolves; its run stops at the branch name.
	old := &Deployment{ID: "0000dddd11112222", Status: "failed", StartedAt: time.Now().Add(-time.Hour), Request: provisioner.Request{
		SovereignFQDN: "retry-old.example.test", Provider: "huawei", GitopsBranch: "not a branch!"}}
	old.retries.Start()
	h.deployments.Store(old.ID, old)
	if rr, _ := postRetryPhase(t, h, old.ID, "tofu-apply"); rr.Code != http.StatusOK {
		t.Fatalf("retry with one document: %d %s; want 200", rr.Code, rr.Body.String())
	}
	old.mu.Lock()
	stored, done := old.Request.Installation, old.done
	old.mu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the retry did not finish")
	}
	if stored != "test-installation" {
		t.Errorf("retry with one document stored %q; want test-installation", stored)
	}

	withNoInstallation(t)
	if _, err := gateway(); err == nil || !strings.Contains(err.Error(), "0 installation documents") {
		t.Errorf("gateway credentials with zero documents: %v; want the count", err)
	}
	rr, _ := postRetryPhase(t, h, dep.ID, "tofu-apply")
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "0 installation documents") || dep.Request.Installation != "" {
		t.Errorf("retry with zero documents: %d %s, stored %q; want 400 with the count and nothing stored", rr.Code, rr.Body.String(), dep.Request.Installation)
	}
}
