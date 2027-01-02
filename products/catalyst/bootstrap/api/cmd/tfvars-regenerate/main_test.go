package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Validate reads the cloud profile of a request's provider; the tests read
// the profiles of this repository. The parent of the tests has no variables
// document of its own (SOV-810) unless a test wires one.
func init() {
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	provisioner.OwnVariables = noDocument
}

// noDocument is the reader of a parent without a variables document of its
// own: the ConfigMap does not exist.
func noDocument(context.Context) (upstream.Variables, bool, error) {
	return upstream.Variables{}, false, nil
}

// mothershipDocument is a complete variables document of a mothership whose
// own registry is registry.t07.omani.works.
func mothershipDocument() map[string]string {
	v := upstream.Served("t06.omani.works", upstream.Variables{
		LocalRegistryHost: "registry.t06.omani.works", PathCharts: "openova-io", PathRelease: "openova-io/release",
		PathProviderPacks: "openova-io/provider-packs", PathXpkg: "proxy-xpkg", PathTofuProviders: "openova-io/tofu-providers-2",
		PathNodeArtifacts: "node-artifacts", ProxyProjects: map[string]string{"ghcr.io": "proxy-ghcr"},
		ReleaseChannel: "stable", ReleasePublicKeyB64: upstream.ReleasePublicKeyB64(),
	})
	v.Mode, v.LocalRegistryHost, v.K3sVersion = "mothership", "registry.t07.omani.works", "v1.33.1+k3s1"
	v.MailMode, v.CloudCredentialMode = "local", "supplied"
	return v.ToMap()
}

// keepHooks restores, when t ends, the readers of the parent a test rewires.
func keepHooks(t *testing.T) {
	t.Helper()
	own, list, read := provisioner.OwnVariables, provisioner.ListInstallations, provisioner.ReadInstallation
	t.Cleanup(func() {
		provisioner.OwnVariables, provisioner.ListInstallations, provisioner.ReadInstallation = own, list, read
	})
}

// pinEnv makes the test independent of the machine: every CATALYST_ variable
// is empty except the five that writeTfvars reads.
func pinEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "CATALYST_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("CATALYST_API_PUBLIC_URL", "https://console.parent.example.org/sovereign")
	t.Setenv("CATALYST_GITOPS_REPO_URL", "https://git.parent.example.org/catalog/openova")
	t.Setenv("CATALYST_GITOPS_BRANCH", "main")
	t.Setenv("CATALYST_EGRESS_CIDRS", "198.51.100.10/32")
	t.Setenv("CATALYST_DEFAULT_ADMIN_CIDRS", "203.0.113.0/24")
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "https://models.parent.example.org")
}

// request is a deployment request with every optional field set, the
// credentials among them. Every value is made up. TestRebuildGivesBackTheRequest
// fails when a field of the request is left unset here.
func request(provider string) provisioner.Request {
	addedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	off := false
	r := provisioner.Request{
		CloudCredentialShared: &off, CloudCredentialFingerprint: map[string]string{provider: strings.Repeat("0a", 32)},
		CloudAccounts: map[string]string{provider: "second"},
		OrgName:       "Regenerate Org", OrgEmail: "owner@example.com",
		SovereignFQDN: "rg.example.com", SovereignDomainMode: "pool",
		SovereignPoolDomain: "example.com", SovereignSubdomain: "rg",
		SovereignTimeZone: "Asia/Muscat",
		MailRelay:         &provisioner.MailRelay{Host: "smtp.example.org", Port: "2525", From: "noreply@example.org"},
		MailMode:          "relay",
		ParentDomains: []provisioner.ParentDomain{
			{Name: "example.com", Role: provisioner.ParentDomainRolePrimary, RegistrarKind: "dynadot", RegistrarCredsRef: "registrar-example-com", AddedAt: addedAt},
			{Name: "orgs.example.net", Role: provisioner.ParentDomainRoleOrgPool, RegistrarKind: "dynadot", RegistrarCredsRef: "registrar-example-net", AddedAt: addedAt},
		},
		Provider:  provider,
		HAEnabled: true, MarketplaceEnabled: true, EnableSharedPostgres: true, QATestEnabled: true, DNSEdgeOnly: true,
		AdminCIDRs:          []string{"192.0.2.0/28"},
		QAFixturesNamespace: "fixtures-custom", QAOrganization: "org-custom",
		SSHPublicKey:  "ssh-ed25519 AAAAregeneratetestkey owner@example.com",
		DynadotAPIKey: "test-dynadot-key", DynadotAPISecret: "test-dynadot-secret",
		GHCRPullToken: "test-ghcr-pull-token", HarborRobotToken: "test-harbor-robot-token",
		ModelUpstreamKey: "ovk_TESTMODELUPSTREAMKEYAAAAAAAAAAAAAAAAAAAA",
		ModelKeyStanding: "the virtual key sovereign-0123456789abcdef may still be valid",
		DeploymentID:     "0123456789abcdef", KubeconfigBearerToken: "test-kubeconfig-bearer-token",
		HandoverJWTPublicKey:   `{"kty":"RSA","n":"dGVzdA","e":"AQAB"}`,
		ObjectStorageAccessKey: "test-object-storage-access-key", ObjectStorageSecretKey: "test-object-storage-secret-key",
		ObjectStorageBucket: "rg-bucket", BcpTopology: "active-active",
		ConsoleIsolationEnabled: &off, FireCutoverOnHandover: &off, ReleaseAfterHours: 10,
		ClusterMeshName: "mesh-custom", ClusterMeshID: 9, GitopsBranch: "rc/20260102T030405Z-0123abc", ReleaseVersion: "20260102T030405Z-0123abc",
		KitKeys: map[string]string{"SOVEREIGN_CNPG_INSTANCES": "3"}, RingsDisabled: []string{"ai"}, ZoneDelegation: provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated, WrittenInto: "omani.works."},
		OrgNames:          provisioner.OrgNames{Local: true, PoolZones: []string{"omani.homes"}, Delegated: []string{"omani.homes"}},
		NodeContentDigest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", NodeContentVersion: "v9.99.0-k3s1-1",
	}
	r.CloudCredentialMode, r.CloudIdentity = provisioner.CredentialModeSupplied, provisioner.CloudIdentity{Identity: "sov-rg", KeyID: "key-rg", Revoked: true} // SOV-405
	switch provider {
	case "huawei":
		r.Credentials = map[string]string{"access_key": "test-huawei-access-key", "secret_key": "test-huawei-secret-key", "project_id": "test-huawei-project", "region": "region-1"}
		r.Installation = "test-installation" // CLD-162: installation_test.go
		r.ObjectStorageRegion = "region-1"
		r.StorageClass = "csi-disk-ssd"
		r.Regions = []provisioner.RegionSpec{
			{Provider: "huawei", CloudRegion: "region-1-a", ControlPlaneSize: "m7n.large.8", WorkerSize: "m7n.xlarge.8", WorkerCount: 4, Code: "region-1-a", Role: "primary"},
			{Provider: "huawei", CloudRegion: "region-1-b", ControlPlaneSize: "m7n.large.8", WorkerSize: "m7n.xlarge.8", WorkerCount: 3, Code: "region-1-b", Role: "secondary"},
		}
	default:
		// The cloud profile of hetzner allows one region and a token of 64 characters or more.
		r.BcpTopology = provisioner.BcpTopologySingleRegion
		r.Credentials = map[string]string{"hcloud_token": "test-hetzner-token-" + strings.Repeat("0", 64), "hcloud_project_id": "test-hetzner-project"}
		r.ObjectStorageRegion = "fsn1"
		r.StorageClass = "hcloud-volumes"
		r.Regions = []provisioner.RegionSpec{
			{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx43", WorkerSize: "cx53", WorkerCount: 3, Code: "fsn1", Role: "primary"},
		}
	}
	return r
}

// deployment writes what the engine leaves for req: the variables file in a
// working directory and the record in a deployments directory. It returns the
// record's path and the working directory.
func deployment(t *testing.T, req provisioner.Request) (string, string) {
	t.Helper()
	if err := req.Validate(); err != nil {
		t.Fatalf("the test request is not valid: %v", err)
	}
	sealKeys(t, req)
	work := t.TempDir()
	if err := provisioner.WriteTfvars(context.Background(), work, req); err != nil {
		t.Fatalf("WriteTfvars: %v", err)
	}
	raw, err := json.Marshal(store.Record{ID: req.DeploymentID, Status: "ready", Request: store.Redact(req)})
	if err != nil {
		t.Fatalf("encode the record: %v", err)
	}
	recordPath := filepath.Join(t.TempDir(), req.DeploymentID+".json")
	if err := os.WriteFile(recordPath, raw, 0o600); err != nil {
		t.Fatalf("write the record: %v", err)
	}
	return recordPath, work
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// TestRoundTrip: for a deployment whose kept file the engine wrote, the
// command writes the same file again and reports no difference. It fails when
// a field that a record does not hold is missing from type kept or is not
// found as a credential. The probe file leaves nothing behind.
func TestRoundTrip(t *testing.T) {
	pinEnv(t)
	for _, provider := range []string{"huawei", "hetzner"} {
		t.Run(provider, func(t *testing.T) {
			recordPath, work := deployment(t, request(provider))
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			want := readFile(t, filepath.Join(work, tfvarsName))
			var stdout, stderr bytes.Buffer
			if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 0 {
				t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
			}
			if got := readFile(t, filepath.Join(work, tfvarsName)); !bytes.Equal(got, want) {
				t.Errorf("the file written again differs from the kept file; reported: %q", stdout.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("reported differences for an unchanged deployment: %q", stdout.String())
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("the probe left %d entries in the temporary directory", len(left))
			}
		})
	}
}

// TestRebuildKeepsTheDNSEdgeOnlySwitch (NET-186): the command rebuilds the
// request through the record, so a deployment fired with the switch dns_edge_only
// on is written again with it on, and one fired with it off without it. It
// fails when the record or the command drops the switch: the file written
// again would lose dns_edge_only and silently move port 53 back.
func TestRebuildKeepsTheDNSEdgeOnlySwitch(t *testing.T) {
	pinEnv(t)
	for _, on := range []bool{true, false} {
		req := request("huawei")
		req.DNSEdgeOnly = on
		recordPath, work := deployment(t, req)
		t.Setenv("TMPDIR", t.TempDir())
		var rec store.Record
		if err := readJSON(recordPath, &rec); err != nil {
			t.Fatal(err)
		}
		if got := fromRecord(rec).DNSEdgeOnly; got != on {
			t.Errorf("switch %v: the request rebuilt from the record has DNSEdgeOnly %v", on, got)
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 0 {
			t.Fatalf("switch %v: exit code %d, stderr: %s", on, code, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("switch %v: reported differences: %q", on, stdout.String())
		}
		var file map[string]any
		if err := json.Unmarshal(readFile(t, filepath.Join(work, tfvarsName)), &file); err != nil {
			t.Fatalf("decode the file written again: %v", err)
		}
		if got, held := file["dns_edge_only"]; held != on || (on && got != true) {
			t.Errorf("switch %v: the file written again holds dns_edge_only %v (present %v)", on, got, held)
		}
	}
}

// TestCredentialKeys: the probe finds the key of every credential that the
// variables file of each provider holds, and no key of a field that the
// record holds.
func TestCredentialKeys(t *testing.T) {
	pinEnv(t)
	common := []string{"dynadot_key", "dynadot_secret", "ghcr_pull_token", "harbor_robot_token",
		"kubeconfig_bearer_token", "handover_jwt_public_key", "model_upstream_key"}
	for provider, own := range map[string][]string{
		"huawei":  {"huawei_project_id", "huawei_region"},
		"hetzner": {"hcloud_project_id"},
	} {
		t.Run(provider, func(t *testing.T) {
			req := request(provider)
			if err := req.Validate(); err != nil {
				t.Fatalf("the test request is not valid: %v", err)
			}
			keys, err := credentialKeys(context.Background(), req)
			if err != nil {
				t.Fatalf("credentialKeys: %v", err)
			}
			found := map[string]bool{}
			for _, key := range keys {
				found[key] = true
			}
			for _, key := range append(append([]string{}, common...), own...) {
				if !found[key] {
					t.Errorf("no credential is read from %s; found %v", key, keys)
				}
			}
			for _, key := range []string{"org_email", "sovereign_fqdn", "deployment_id", "bcp_topology", "gitops_branch",
				"object_storage_access_key", "object_storage_secret_key", "huawei_access_key", "huawei_secret_key", "hcloud_token"} {
				if found[key] {
					t.Errorf("%s is read as a credential", key)
				}
			}
		})
	}
}

// TestEveryKeptFieldMatters: for a record of an older engine, blanking any
// one field of the kept file that the command reads (a field of type kept or
// a credential that the file holds) changes the file written again, so none
// of them is dead and TestRoundTrip_RecordOfAnOlderEngine really covers each
// one.
func TestEveryKeptFieldMatters(t *testing.T) {
	pinEnv(t)
	req := request("huawei")
	recordPath, work := deployment(t, req)
	olderRecord(t, recordPath)
	path := filepath.Join(work, tfvarsName)
	original := readFile(t, path)
	var doc map[string]any
	if err := json.Unmarshal(original, &doc); err != nil {
		t.Fatalf("decode the kept file: %v", err)
	}
	keys := map[string]any{}
	raw, _ := json.Marshal(kept{})
	_ = json.Unmarshal(raw, &keys)
	_ = req.Validate()
	creds, err := credentialKeys(context.Background(), req)
	if err != nil {
		t.Fatalf("credentialKeys: %v", err)
	}
	for _, key := range creds {
		// A credential that this file leaves empty cannot change the result
		// (the hetzner round trip covers its token), so only the others are tried.
		if s, _ := doc[key].(string); s != "" {
			keys[key] = nil
		}
	}
	for key := range keys {
		t.Run(key, func(t *testing.T) {
			changed := map[string]any{}
			for k, v := range doc {
				changed[k] = v
			}
			if key == "variables" {
				vars := map[string]any{}
				for k, v := range doc["variables"].(map[string]any) {
					vars[k] = v
				}
				vars["HANDOVER_AUTO"] = "true"
				changed[key] = vars
			} else {
				delete(changed, key)
			}
			body, _ := json.Marshal(changed)
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			// The field matters when the engine refuses the request without it (exit
			// code 3) or writes another file.
			var stdout, stderr bytes.Buffer
			code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr)
			if code != 0 && code != 3 {
				t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
			}
			if code == 0 && bytes.Equal(readFile(t, path), original) {
				t.Errorf("without %s in the kept file the command still wrote the original file", key)
			}
		})
	}
}

// TestRecordCredentialsMapIsNotRead: the record keeps the keys of the
// credentials map with redaction markers for values. A cloud's key that no place
// holds is missing, never the marker: the command refuses and names it.
func TestRecordCredentialsMapIsNotRead(t *testing.T) {
	pinEnv(t)
	recordPath, work := deployment(t, request("hetzner"))
	var rec store.Record
	if err := json.Unmarshal(readFile(t, recordPath), &rec); err != nil {
		t.Fatalf("decode the record: %v", err)
	}
	marker := rec.Request.Credentials["object_storage_access_key"]
	if marker == "" || marker == request("hetzner").ObjectStorageAccessKey {
		t.Fatalf("the record does not hold the redacted credentials map this test is about: %q", marker)
	}
	path := filepath.Join(work, tfvarsName)
	var doc map[string]any
	if err := json.Unmarshal(readFile(t, path), &doc); err != nil {
		t.Fatalf("decode the kept file: %v", err)
	}
	t.Setenv(testVaultEnv, t.TempDir()) // the installation ended: its keys are gone
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 3 || !strings.Contains(stderr.String(), "no place has the cloud's key hcloud_token") {
		t.Errorf("exit code %d, want 3 and the missing key; stderr: %s", code, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(readFile(t, path), &got); err != nil {
		t.Fatalf("decode the file written again: %v", err)
	}
	for key, value := range got {
		if value == marker {
			t.Errorf("the file written again carries the record's redaction marker under %s", key)
		}
	}
}

// TestReportsWhatTheRecordChanges: a record that differs from the kept file
// gives a file with the record's value and names the key, not its value.
func TestReportsWhatTheRecordChanges(t *testing.T) {
	pinEnv(t)
	req := request("huawei")
	_, work := deployment(t, req)
	req.OrgEmail = "other@example.com"
	recordPath, _ := deployment(t, req)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "changed org_email\n") || strings.Contains(got, "other@example.com") {
		t.Errorf("want the line \"changed org_email\" and no value, got %q", got)
	}
	if !strings.Contains(string(readFile(t, filepath.Join(work, tfvarsName))), "other@example.com") {
		t.Errorf("the file written again does not carry the record's value")
	}
}

// TestRefusals: what the command cannot read is exit code 2, what the engine
// refuses is exit code 3, and neither is ever a written file.
func TestRefusals(t *testing.T) {
	pinEnv(t)
	recordPath, work := deployment(t, request("huawei"))
	empty := t.TempDir()
	badRecord := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badRecord, []byte(`{"id": "", "request": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := request("huawei")
	refused.Regions[0].CloudRegion = ""
	refusedRecord := filepath.Join(t.TempDir(), "refused.json")
	raw, _ := json.Marshal(store.Record{ID: "fedcba9876543210", Request: store.Redact(refused)})
	if err := os.WriteFile(refusedRecord, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		args []string
		code int
	}{
		{"no arguments", nil, 2},
		{"no directory", []string{"-record", recordPath}, 2},
		{"a stray argument", []string{"-record", recordPath, "-dir", work, "x"}, 2},
		{"no record file", []string{"-record", filepath.Join(empty, "none.json"), "-dir", work}, 2},
		{"a record without an id", []string{"-record", badRecord, "-dir", work}, 2},
		{"no kept file", []string{"-record", recordPath, "-dir", empty}, 2},
		{"a request the engine refuses", []string{"-record", refusedRecord, "-dir", work}, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(c.args, &stdout, &stderr); code != c.code {
				t.Errorf("exit code %d, want %d; stderr: %s", code, c.code, stderr.String())
			}
		})
	}
	if _, err := os.Stat(filepath.Join(empty, tfvarsName)); err == nil {
		t.Errorf("a refused run wrote a variables file")
	}
}

// TestRoundTrip_RecordWithoutCredentialsMap: a record written before the
// request had a credentials map names no credential key. The keys come from
// the cloud profile and the operator's own keys, so the command still writes
// the same file again (CLD-104).
func TestRoundTrip_RecordWithoutCredentialsMap(t *testing.T) {
	pinEnv(t)
	for _, provider := range []string{"huawei", "hetzner"} {
		t.Run(provider, func(t *testing.T) {
			recordPath, work := deployment(t, request(provider))
			var rec map[string]any
			if err := json.Unmarshal(readFile(t, recordPath), &rec); err != nil {
				t.Fatalf("decode the record: %v", err)
			}
			delete(rec["request"].(map[string]any), "credentials")
			raw, _ := json.Marshal(rec)
			if err := os.WriteFile(recordPath, raw, 0o600); err != nil {
				t.Fatalf("write the record: %v", err)
			}
			want := readFile(t, filepath.Join(work, tfvarsName))
			var stdout, stderr bytes.Buffer
			if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 0 {
				t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
			}
			if got := readFile(t, filepath.Join(work, tfvarsName)); !bytes.Equal(got, want) {
				t.Errorf("the file written again differs from the kept file; reported: %q", stdout.String())
			}
		})
	}
}

// testInstallationDoc is the one installation document of the parent of the
// tests of this command (CLD-162): neutral names and addresses. It names two regions, so
// that the region of a request comes from its credentials.
const testInstallationDoc = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: test-installation
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: example-cloud.test, authURL: "", insecureTLS: true}
  regions:
    - {code: region-1, label: Region 1, location: Test, zones: [region-1a], defaultZone: region-1a}
    - {code: region-2, label: Region 2, location: Test, zones: [region-2a], defaultZone: region-2a}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["192.0.2.0/24"]
`

// init wires the reader of installation documents as main does, over
// testInstallationDoc alone.
func init() {
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) { return [][]byte{[]byte(testInstallationDoc)}, nil }
	provisioner.ReadInstallation = provisioner.InstallationByName(provisioner.ListInstallations)
}

// A record from before the installation values became inputs names no
// installation: the command takes the single document of the pack on the
// parent and writes the same file the engine wrote with it; with no document
// it refuses with the count.
func TestARecordWithoutAnInstallation(t *testing.T) {
	pinEnv(t)
	recordPath, work := deployment(t, request("huawei"))
	var rec store.Record
	if err := json.Unmarshal(readFile(t, recordPath), &rec); err != nil {
		t.Fatal(err)
	}
	rec.Request.Installation = ""
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(recordPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	want := readFile(t, filepath.Join(work, tfvarsName))
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 0 || stdout.Len() != 0 {
		t.Fatalf("exit code %d, stdout %q, stderr %s; want 0 and no change", code, stdout.String(), stderr.String())
	}
	if got := readFile(t, filepath.Join(work, tfvarsName)); !bytes.Equal(got, want) {
		t.Errorf("the file changed:\n%s\nwant\n%s", got, want)
	}
	old := provisioner.ListInstallations
	t.Cleanup(func() { provisioner.ListInstallations = old })
	provisioner.ListInstallations = func(context.Context) ([][]byte, error) { return nil, nil }
	stderr.Reset()
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 3 || !bytes.Contains(stderr.Bytes(), []byte("0 installation documents")) {
		t.Errorf("with no document: exit code %d, stderr %s; want 3 and the count", code, stderr.String())
	}
}

// TestStartRefusesAnUnwiredReader (SOV-810): without a client of its own
// cluster the command cannot read the parent's variables document, so it
// refuses to run with exit code 2 and names the ConfigMap; it never writes a
// child's variables as if the parent had no document. A typed nil client is
// refused like a nil one, and so is the command's own client builder out of a
// cluster. The one line on stderr shows run was not reached.
func TestStartRefusesAnUnwiredReader(t *testing.T) {
	var typedNil *fake.Clientset
	cases := map[string]func() (kubernetes.Interface, error){
		"no builder":         nil,
		"a nil client":       func() (kubernetes.Interface, error) { return nil, nil },
		"a typed nil client": func() (kubernetes.Interface, error) { return typedNil, nil },
		"a builder error":    func() (kubernetes.Interface, error) { return nil, errors.New("no in-cluster configuration") },
		"out of a cluster":   jobauth.InCluster,
	}
	for name, newClient := range cases {
		t.Run(name, func(t *testing.T) {
			keepHooks(t)
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			t.Setenv("KUBERNETES_SERVICE_PORT", "")
			provisioner.OwnVariables = noDocument
			var stdout, stderr bytes.Buffer
			code := start(newClient, []string{"-record", "absent.json", "-dir", t.TempDir()}, &stdout, &stderr)
			if code != 2 {
				t.Errorf("exit code %d, want 2", code)
			}
			for _, want := range []string{"refuses to run", "flux-system/sovereign-variables"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr %q does not say %q", stderr.String(), want)
				}
			}
			if lines := strings.Count(strings.TrimRight(stderr.String(), "\n"), "\n") + 1; lines != 1 {
				t.Errorf("stderr has %d lines, want the one refusal: %q", lines, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout %q, want nothing", stdout.String())
			}
			if provisioner.OwnVariables != nil {
				t.Error("the reader of the parent's document is still wired after the refusal")
			}
		})
	}
}

// configMapGets counts the reads of a ConfigMap by name on cs.
func configMapGets(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() == "get" && a.GetResource().Resource == "configmaps" {
			n++
		}
	}
	return n
}

// TestEngineAndCommandWriteTheSameFileForAMothership (SOV-810): for a parent
// whose own cluster holds a mothership variables document, the engine and the
// command, started as main starts it with one client of that cluster, write
// the same variables file, and the file carries the parent's own registry
// from the document. The command reads the document once per run.
func TestEngineAndCommandWriteTheSameFileForAMothership(t *testing.T) {
	pinEnv(t)
	for _, provider := range []string{"huawei", "hetzner"} {
		t.Run(provider, func(t *testing.T) {
			keepHooks(t)
			cs := fake.NewClientset(
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name}, Data: mothershipDocument()},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: cloudprofile.InstallationNamespace, Name: "test-installation", Labels: map[string]string{cloudprofile.InstallationLabel: "true"}},
					Data:       map[string]string{cloudprofile.InstallationKey: testInstallationDoc},
				},
			)
			if err := provisioner.WireOwnVariables(cs); err != nil {
				t.Fatal(err)
			}
			recordPath, work := deployment(t, request(provider))
			want := readFile(t, filepath.Join(work, tfvarsName))
			if !bytes.Contains(want, []byte("registry.t07.omani.works")) {
				t.Fatalf("the engine's file does not carry the parent's own registry from its document:\n%s", want)
			}
			cs.ClearActions()
			provisioner.OwnVariables = nil
			var stdout, stderr bytes.Buffer
			code := start(func() (kubernetes.Interface, error) { return cs, nil }, []string{"-record", recordPath, "-dir", work}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
			}
			if got := readFile(t, filepath.Join(work, tfvarsName)); !bytes.Equal(got, want) {
				t.Errorf("the command's file differs from the engine's; reported: %q", stdout.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("reported differences: %q", stdout.String())
			}
			if n := configMapGets(cs); n != 1 {
				t.Errorf("the run read the document %d times, want 1", n)
			}
		})
	}
}

// TestAnUnreadableDocumentStopsTheRun (SOV-810): when the parent's own
// variables document cannot be read, the command stops with exit code 2 and
// says so; the kept file is left as it was, never written as if the parent
// had no document.
func TestAnUnreadableDocumentStopsTheRun(t *testing.T) {
	pinEnv(t)
	keepHooks(t)
	recordPath, work := deployment(t, request("huawei"))
	want := readFile(t, filepath.Join(work, tfvarsName))
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) {
		return upstream.Variables{}, false, errors.New("the API server does not answer")
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "the parent's variables document") || !strings.Contains(stderr.String(), "does not answer") {
		t.Errorf("exit code %d, stderr %q; want 2 and the failed read", code, stderr.String())
	}
	if got := readFile(t, filepath.Join(work, tfvarsName)); !bytes.Equal(got, want) {
		t.Error("the kept file changed after a failed read")
	}
}
