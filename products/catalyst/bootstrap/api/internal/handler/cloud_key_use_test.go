package handler

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// SOV-674: a cloud key that was promised to one Sovereign alone is refused to
// every later create, also after its record was deleted without a wipe; keys
// that are shared go on being used by several.
func TestCreateRefusesTheKeyOfAnotherSovereign(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	pdm.ResetManagedDomains()
	operatorCredentialFiles(t, "hetzner", nil)
	h, _ := makeStoreHandler(t)
	create := func(fqdn, token, shared string) (int, string, string) {
		t.Helper()
		body := bytes.Replace(createBodyOf(fqdn), []byte(`"tok"`), []byte(`"`+token+`"`), 1)
		if shared != "" {
			body = bytes.Replace(body, []byte("{"), []byte(`{"cloudCredentialFingerprint":{"hetzner":"forged"},"cloudCredentialShared":`+shared+`,`), 1)
		}
		w := createOn(h, body)
		var resp struct{ ID, Error string }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.ID != "" {
			waitForGoroutine(t, h, resp.ID)
		}
		return w.Code, resp.ID, w.Body.String()
	}
	code, first, raw := create("k1.acme.io", "key-one", "false")
	if code != http.StatusCreated {
		t.Fatalf("a new key: %d %s", code, raw)
	}
	print := cloudkey.Fingerprint("hetzner", map[string]string{"hcloud_token": "key-one"})
	rec, err := h.store.Load(first)
	if err != nil || rec.Request.CloudCredentialShared == nil || *rec.Request.CloudCredentialShared ||
		!maps.Equal(rec.Request.CloudCredentialFingerprint, map[string]string{"hetzner": print}) {
		t.Fatalf("the record: %+v %v", rec.Request.CloudCredentialFingerprint, err)
	}
	for _, mark := range []string{"", "true", "false"} {
		if code, _, raw := create("k2.acme.io", "key-one", mark); code != http.StatusConflict || !strings.Contains(raw, "cloud-key-in-use") || !strings.Contains(raw, "k1.acme.io") {
			t.Errorf("the key of a Sovereign that has it alone, mark %q: %d %s", mark, code, raw)
		}
	}
	del := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(del, adminRequest(http.MethodDelete, "/api/v1/deployments/"+first, nil))
	if _, held := h.deployments.Load(first); del.Code != http.StatusOK || held {
		t.Fatalf("delete: %d %s", del.Code, del.Body)
	}
	if code, _, raw := create("k3.acme.io", "key-one", "true"); code != http.StatusConflict || !strings.Contains(raw, "record was deleted") {
		t.Errorf("the key of a deleted record: %d %s", code, raw)
	}
	if code, _, raw := create("k4.acme.io", "key-two", "true"); code != http.StatusCreated {
		t.Errorf("a shared key: %d %s", code, raw)
	}
	code, second, raw := create("k5.acme.io", "key-two", "false")
	if code != http.StatusCreated {
		t.Fatalf("a shared key again: %d %s", code, raw)
	}
	if rec, err := h.store.Load(second); err != nil || rec.Request.CloudCredentialShared == nil || !*rec.Request.CloudCredentialShared {
		t.Errorf("a key another deployment uses is recorded as serving one alone: %v", err)
	}
}

// A record whose key cannot be kept is not deleted.
func TestDeleteKeepsTheRecordWhenTheKeyIsNotKept(t *testing.T) {
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	h, dir := makeStoreHandler(t)
	dep := newDepForDelete("dep-key", "failed", "", nil)
	dep.Request.Provider, dep.Request.Credentials = "hetzner", map[string]string{"hcloud_token": "key"}
	h.deployments.Store(dep.ID, dep)
	h.persistDeployment(dep)
	writeFile(t, filepath.Join(dir, "deleted"), "in the way")
	rec := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(rec, adminRequest(http.MethodDelete, "/api/v1/deployments/dep-key", nil))
	_, held := h.deployments.Load(dep.ID)
	if _, err := h.store.Load(dep.ID); rec.Code != http.StatusInternalServerError || err != nil || !held {
		t.Errorf("%d %s, record %v, in memory %t", rec.Code, rec.Body, err, held)
	}
}

// The parent's operator key is the child's key: the release says so for each
// cloud, on the record before anything is purged, and a further cloud's
// working directory and credential go with the release.
func TestReleaseReportsTheKeyTheParentGoesOnKnowing(t *testing.T) {
	f := newRelFixture(t)
	operatorCredentialFiles(t, "hetzner", map[string]string{"hcloud_token": relCred})
	f.dep.Request.Provider = "hetzner"
	f.dep.Request.Regions = []provisioner.RegionSpec{{Provider: "hetzner", CloudRegion: "fsn1"}, {Provider: "aws", CloudRegion: "eu-west-1"}}
	f.dep.Request.CredentialsByProvider = map[string]map[string]string{"aws": {"aws_access_key": "ID", "aws_secret_key": "SECOND"}}
	f.h.persistDeployment(f.dep)
	second := filepath.Join(os.Getenv("CATALYST_TOFU_WORKDIR"), relID+"~r1")
	writeFile(t, filepath.Join(second, "terraform.tfstate"), `{"version":4,"serial":1,"lineage":"`+relLineage+`"}`)
	token := f.send(t)

	if err := Custody(f.h).CompareKeys(relID); err != nil {
		t.Fatal(err)
	}
	same, elsewhere := map[string]bool{"hetzner": true, "aws": false}, map[string]bool{"hetzner": false, "aws": false}
	rec, err := f.st.Load(relID)
	if err != nil || !maps.Equal(rec.Custody.OperatorCredentialSame, same) || !maps.Equal(rec.Custody.CredentialKnownElsewhere, elsewhere) || rec.Request.CloudCredentialFingerprint["aws"] == "" {
		t.Fatalf("saved before the purge: %+v %v", rec.Custody, err)
	}
	operatorCredentialFiles(t, "hetzner", nil) // a comparison made now would differ
	got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID+"?credential=adopted", token, releaseBody(7))
	var rep lifecycle.Report
	if err := json.Unmarshal(got.Body.Bytes(), &rep); err != nil || got.Code != http.StatusOK || !maps.Equal(rep.OperatorCredentialSame, same) || !maps.Equal(rep.CredentialKnownElsewhere, elsewhere) {
		t.Fatalf("the release: %d %s", got.Code, got.Body)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Errorf("the second cloud's working directory is left: %v", err)
	}
	rec, err = f.st.Load(relID)
	if err != nil || !rec.Custody.CredentialAdopted || !maps.Equal(rec.Custody.OperatorCredentialSame, same) || rec.Request.CloudCredentialFingerprint["hetzner"] == "" {
		t.Errorf("the tombstone: %+v %v", rec, err)
	}
	disk, err := os.ReadFile(filepath.Join(f.st.Dir(), relID+".json"))
	if err != nil || bytes.Contains(disk, []byte("SECOND")) || bytes.Contains(disk, []byte(relCred)) {
		t.Errorf("the tombstone holds a credential (%v)", err)
	}
}
