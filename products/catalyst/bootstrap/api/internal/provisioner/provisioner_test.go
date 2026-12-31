// Package provisioner — unit tests for Request.Validate.
//
// Covers the per-provider rework:
//  1. Empty Regions falls back to the legacy singular fields (back-compat
//     path used by handler/load_test.go and any pre-rework wizard payload).
//  2. Non-empty Regions mirrors Regions[0] into the legacy singular fields
//     so writeTfvars()'s single-region apply path keeps working.
//  3. Per-region validation errors fire (provider, cloudRegion,
//     controlPlaneSize required; workerSize required when workerCount > 0).
package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// jsonMarshal is a tiny helper so the GHCR-token serialization-leak test
// reads naturally: the test asserts on a string, the helper produces a
// string from the JSON-marshaled Request.
func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// validBase returns a Request with the non-Region fields filled so the
// downstream "hetzner token is required" / "SSH public key is required" /
// etc. checks don't short-circuit the test for the field under exam.
//
// validBase intentionally leaves SovereignDomainMode unset — tests that
// exercise the GHCR-token gating path set DomainMode=pool explicitly so
// the validator's pool-only branch fires. Tests for back-compat paths
// keep DomainMode empty (treated as BYO for validation purposes).
//
// Object Storage fields (issue #371) are pre-populated with a valid
// fsn1 bucket triple so non-Object-Storage validation paths don't trip
// the new required-field checks. The handler derives the bucket name
// from the FQDN at runtime; here we hardcode a matching slug so the
// provisioner-layer tests don't depend on handler-layer logic.
func validBase() Request {
	return Request{
		// #4706 — deliberate single-region validation shape (the BCP
		// default is multi-region; implicit 1-region is rejected).
		BcpTopology:   BcpTopologySingleRegion,
		OrgName:       "ACME",
		OrgEmail:      "ops@acme.io",
		SovereignFQDN: "acme.openova.io",
		Provider:      "hetzner",
		Credentials:   map[string]string{"hcloud_token": "TEST-TOKEN-NOT-REAL", "hcloud_project_id": "test-project"},
		SSHPublicKey:  "ssh-ed25519 AAAA test-not-a-real-key",
		// HarborRobotToken — issue #557 tightened Validate() to require
		// this on every Request (Inviolable Principle #11: every Sovereign
		// image pull MUST go through harbor.openova.io; falling through to
		// docker.io is not allowed). Production catalyst-api reads
		// CATALYST_HARBOR_ROBOT_TOKEN from the env at New() and stamps
		// it into every Request; the tests need to mirror that contract.
		HarborRobotToken:       "test-harbor-robot-token-not-real",
		ObjectStorageRegion:    "fsn1",
		ObjectStorageAccessKey: "TESTACCESSKEY1234567",
		ObjectStorageSecretKey: "TESTSECRETKEY1234567890123456789012345678",
		ObjectStorageBucket:    "catalyst-acme-openova-io",
	}
}

func TestValidate_EmptyRegions_UsesLegacySingularFields(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.WorkerSize = "cx32"
	r.WorkerCount = 0

	if err := r.Validate(); err != nil {
		t.Fatalf("empty Regions + valid singular fields should pass: %v", err)
	}
	if r.Region != "fsn1" {
		t.Errorf("legacy Region was clobbered: got %q, want fsn1", r.Region)
	}
}

func TestValidate_EmptyRegions_RejectsMissingRegion(t *testing.T) {
	r := validBase()
	// Region intentionally empty — the legacy fallback path must reject.
	if err := r.Validate(); err == nil {
		t.Fatalf("empty Regions + empty Region should be rejected")
	}
}

func TestValidate_NonEmptyRegions_MirrorsIndex0ToSingularFields(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2},
		// One provider: a request whose regions use two is refused by name
		// (TestValidate_MixedProviders_RefusedByName).
		{Provider: "hetzner", CloudRegion: "hel1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 0},
	}
	// validBase() declares single-region (#4706); this test is 2-region —
	// clear it so Validate auto-derives active-hotstandby.
	r.BcpTopology = ""

	if err := r.Validate(); err != nil {
		t.Fatalf("valid Regions should pass: %v", err)
	}
	if r.Region != "fsn1" {
		t.Errorf("Region was not mirrored from Regions[0]: got %q, want fsn1", r.Region)
	}
	if r.ControlPlaneSize != "cx42" {
		t.Errorf("ControlPlaneSize was not mirrored: got %q", r.ControlPlaneSize)
	}
	if r.WorkerSize != "cx32" {
		t.Errorf("WorkerSize was not mirrored: got %q", r.WorkerSize)
	}
	if r.WorkerCount != 2 {
		t.Errorf("WorkerCount was not mirrored: got %d", r.WorkerCount)
	}
}

func TestValidate_RegionsEntry_RequiresProvider(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "", CloudRegion: "fsn1", ControlPlaneSize: "cx42"},
	}
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "provider") {
		t.Fatalf("expected provider-required error, got %v", err)
	}
}

func TestValidate_RegionsEntry_RequiresCloudRegion(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "", ControlPlaneSize: "cx42"},
	}
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "cloudRegion") {
		t.Fatalf("expected cloudRegion-required error, got %v", err)
	}
}

func TestValidate_RegionsEntry_RequiresControlPlaneSize(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: ""},
	}
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "controlPlaneSize") {
		t.Fatalf("expected controlPlaneSize-required error, got %v", err)
	}
}

func TestValidate_RegionsEntry_RequiresWorkerSizeWhenCountGtZero(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "", WorkerCount: 3},
	}
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "workerSize") {
		t.Fatalf("expected workerSize-required error when count>0, got %v", err)
	}
}

func TestValidate_RegionsEntry_AcceptsZeroWorkers(t *testing.T) {
	r := validBase()
	// Solo deployment — workerCount=0 means no workers, workerSize is allowed
	// to be empty.
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "", WorkerCount: 0},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("workerCount=0 + empty workerSize should pass: %v", err)
	}
}

func TestValidate_RegionsEntry_RejectsNegativeWorkerCount(t *testing.T) {
	r := validBase()
	r.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerCount: -1},
	}
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "workerCount") {
		t.Fatalf("expected workerCount-non-negative error, got %v", err)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// GHCR pull token coverage — the durable fix for the
// `secrets "ghcr-pull" not found` Phase-1 stall verified live on
// omantel.omani.works pre-fix.
// ─────────────────────────────────────────────────────────────────────────

// TestNew_ReadsGHCRPullTokenFromEnv proves provisioner.New() picks up
// CATALYST_GHCR_PULL_TOKEN from the process env. The catalyst chart
// mounts the value from the `catalyst-ghcr-pull-token` Secret in the
// catalyst namespace; this test mirrors the deployment-time wiring.
func TestNew_ReadsGHCRPullTokenFromEnv(t *testing.T) {
	const tok = "ghp_TEST_TOKEN_FOR_NEW_READ_DO_NOT_LEAK"
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", tok)

	p := New()
	if p.GHCRPullToken != tok {
		t.Fatalf("New() did not read CATALYST_GHCR_PULL_TOKEN: got %q, want %q", p.GHCRPullToken, tok)
	}
}

// TestNew_TolerantOfMissingGHCRPullToken proves the catalyst-api Pod
// can come up cleanly when the env var (and therefore the underlying
// K8s Secret) is missing — the chart's secretKeyRef has optional=true
// for exactly this reason. Validate() then rejects managed-pool
// deployments with a clear error pointing at the rotation runbook;
// BYO-flow endpoints continue to work.
func TestNew_TolerantOfMissingGHCRPullToken(t *testing.T) {
	// Force the env var unset so the test is deterministic regardless of
	// the runner's environment.
	os.Unsetenv("CATALYST_GHCR_PULL_TOKEN")

	p := New()
	if p.GHCRPullToken != "" {
		t.Fatalf("New() should leave GHCRPullToken empty when env is missing, got %q", p.GHCRPullToken)
	}
	// And the Provisioner must still be wired with the other fields the
	// rest of the code path reads — proves the whole struct didn't
	// short-circuit on the missing env. ModulePath is empty by default:
	// the module is the request's provider under cloudprofile.DefaultDir.
	if p.WorkDir == "" {
		t.Fatalf("New() returned an under-populated Provisioner: %+v", p)
	}
}

// TestValidate_PoolDomainMode_RejectsEmptyGHCRPullToken proves a managed-
// pool deployment fails fast at /api/v1/deployments POST time when the
// catalyst-api Pod was launched without the token. The error message
// must point at the secret name + rotation runbook so an operator
// chasing an unprovisioned Sovereign sees the fix path immediately.
func TestValidate_PoolDomainMode_RejectsEmptyGHCRPullToken(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.SovereignDomainMode = "pool"
	r.SovereignPoolDomain = "omani.works"
	r.SovereignSubdomain = "acme"
	// GHCRPullToken intentionally empty.

	err := r.Validate()
	if err == nil {
		t.Fatalf("pool-mode + empty GHCRPullToken should be rejected")
	}
	// Operator-facing error: must mention the env var name and the
	// runbook. A generic "token required" string would force the
	// operator to grep the source.
	msg := err.Error()
	if !strings.Contains(msg, "CATALYST_GHCR_PULL_TOKEN") {
		t.Errorf("error must reference CATALYST_GHCR_PULL_TOKEN env var, got %q", msg)
	}
	if !strings.Contains(msg, "SECRET-ROTATION") {
		t.Errorf("error must reference docs/SECRET-ROTATION.md, got %q", msg)
	}
}

// TestValidate_PoolDomainMode_AcceptsNonEmptyGHCRPullToken is the
// happy-path counterpart — managed-pool deployment with a token in
// the Request validates cleanly.
func TestValidate_PoolDomainMode_AcceptsNonEmptyGHCRPullToken(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.SovereignDomainMode = "pool"
	r.SovereignPoolDomain = "omani.works"
	r.SovereignSubdomain = "acme"
	r.GHCRPullToken = "ghp_TEST_VALID_FORMAT_NOT_REAL"

	if err := r.Validate(); err != nil {
		t.Fatalf("pool-mode + non-empty GHCRPullToken should pass: %v", err)
	}
}

// TestValidate_BYOMode_AcceptsEmptyGHCRPullToken — the catalyst-api
// Pod must keep working for BYO deployments when the token is missing.
// BYO Sovereigns will still hit Phase-1 GHCR pulls on their own
// cluster; that gating is Flow B's concern (issue #169) and lives
// downstream. Here we prove only that the validator does NOT block
// BYO submission when the catalyst-api was deployed without the
// Secret rolled out.
func TestValidate_BYOMode_AcceptsEmptyGHCRPullToken(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.SovereignDomainMode = "byo"
	// GHCRPullToken intentionally empty.

	if err := r.Validate(); err != nil {
		t.Fatalf("byo-mode + empty GHCRPullToken should pass: %v", err)
	}
}

// TestRequest_GHCRPullToken_NotSerialized proves the json:"-" tag is
// load-bearing: the persistence agent's Redact() in internal/store
// already drops every credential field, but keeping this one off the
// wire entirely is the simpler invariant. A regression that drops the
// `json:"-"` tag would land here as a test failure rather than as a
// silent leak through any path that marshals a Request.
func TestRequest_GHCRPullToken_NotSerialized(t *testing.T) {
	const sentinel = "ghp_LEAKED_IF_BROKEN_NOT_REAL"
	r := Request{GHCRPullToken: sentinel}

	// Use the same json package the persistence + handler layers use.
	// json.Marshal on a Request with the field tagged json:"-" must
	// produce output that does NOT contain the sentinel.
	raw, err := jsonMarshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(raw, sentinel) {
		t.Fatalf("Request.GHCRPullToken leaked through json.Marshal output:\n%s", raw)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// Hetzner Object Storage credentials coverage (issue #371). All four
// fields are required: a missing region / access / secret / bucket has
// to surface as 400 at /api/v1/deployments POST time, not 5 minutes
// into `tofu apply` against an unauthorised S3 endpoint.
// ─────────────────────────────────────────────────────────────────────────

func TestValidate_ObjectStorage_RejectsEmptyRegion(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.ObjectStorageRegion = ""
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "object_storage_region") {
		t.Fatalf("expected object storage region required, got %v", err)
	}
}

func TestValidate_ObjectStorage_RejectsEmptyAccessKey(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.ObjectStorageAccessKey = ""
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "access key") {
		t.Fatalf("expected access key required, got %v", err)
	}
}

func TestValidate_ObjectStorage_RejectsEmptySecretKey(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.ObjectStorageSecretKey = ""
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "secret key") {
		t.Fatalf("expected secret key required, got %v", err)
	}
}

func TestValidate_ObjectStorage_RejectsEmptyBucket(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.ObjectStorageBucket = ""
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "bucket") {
		t.Fatalf("expected bucket required, got %v", err)
	}
}

func TestValidate_ObjectStorage_RejectsBadBucketName(t *testing.T) {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.ObjectStorageBucket = "BAD_BUCKET_NAME" // uppercase + underscore — fails S3 RFC
	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "bucket") {
		t.Fatalf("expected bucket-name RFC violation, got %v", err)
	}
}

func TestValidate_ObjectStorage_AcceptsAllValidRegions(t *testing.T) {
	for _, region := range []string{"fsn1", "nbg1", "hel1"} {
		r := validBase()
		r.Region = "fsn1"
		r.ControlPlaneSize = "cx42"
		r.ObjectStorageRegion = region
		if err := r.Validate(); err != nil {
			t.Errorf("region %q should validate: %v", region, err)
		}
	}
}

// TestRequest_ObjectStorageSecretKey_Serialized proves the secret key
// IS serialised in the wire format (it has json:"objectStorageSecretKey"
// not json:"-"). The wizard's CreateDeployment POST carries it; the
// store's Redact path is what scrubs it from on-disk records. This
// test just guards against an accidental json:"-" change that would
// silently drop the key from the wire and break provisioning.
func TestRequest_ObjectStorageSecretKey_Serialized(t *testing.T) {
	const sentinel = "test-secret-key-must-appear-in-wire"
	r := Request{ObjectStorageSecretKey: sentinel}
	raw, err := jsonMarshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(raw, sentinel) {
		t.Fatalf("ObjectStorageSecretKey must serialise to wire (wizard payload depends on it):\n%s", raw)
	}
}

// TestWriteTfvars_OmitsEmptySingularSizes proves writeTfvars does NOT emit
// "control_plane_size": "" / "worker_size": "" when the legacy singular
// fields are empty. An empty string in tofu.auto.tfvars.json overrides the
// variables.tf default ("cpx21" / "cpx31") with "" — which fails the SKU
// regex validator at `tofu plan`. Live failure surfaced on otech85
// (DID a3c32a2b82758007, 2026-05-04 11:04:27Z) when the autopilot launched
// the cost-optimized-defaults verification cycle without per-request
// SKU overrides.
func TestWriteTfvars_OmitsEmptySingularSizes(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	// Zero-override request: every singular SKU field empty, WorkerCount
	// set explicitly to 2 (the wizard default). Every required identity
	// + secret field populated so writeTfvars can run.
	req := Request{
		SovereignFQDN: "otech85.omani.works",
		OrgName:       "Acme",
		OrgEmail:      "ops@acme.io",
		Provider:      "hetzner",
		Credentials:   map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:        "fsn1",
		WorkerCount:   2,
		// ControlPlaneSize / WorkerSize intentionally empty.
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}

	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read tfvars: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse tfvars: %v", err)
	}
	if _, ok := parsed["control_plane_size"]; ok {
		t.Fatalf("control_plane_size MUST be omitted when empty (variables.tf default cpx21 takes effect). Got: %s", string(raw))
	}
	if _, ok := parsed["worker_size"]; ok {
		t.Fatalf("worker_size MUST be omitted when empty (variables.tf default cpx31 takes effect). Got: %s", string(raw))
	}
	// worker_count is always emitted (zero is a valid solo-Sovereign
	// choice; the wizard always sends 2 by default).
	if v, ok := parsed["worker_count"]; !ok || v.(float64) != 2 {
		t.Fatalf("worker_count must be emitted with the request value (2). Got: %v", parsed["worker_count"])
	}
}

// TestWriteTfvars_RegionsOfARequestWithoutRegions proves writeTfvars
// writes `regions` as a JSON array with one entry of module contract
// version 1 when the request has no per-region entries (CLD-090): never
// JSON null and never an empty array. The contract refuses an empty
// list, and OpenTofu cannot walk a null list in the module's
// `for r in var.regions` (live failure on otech86, DID
// 103c52d08510006f, 2026-05-04 11:12:43Z).
func TestWriteTfvars_RegionsOfARequestWithoutRegions(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	req := Request{
		SovereignFQDN: "otech86.omani.works",
		OrgName:       "Acme",
		OrgEmail:      "ops@acme.io",
		Provider:      "hetzner",
		Credentials:   map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:        "fsn1",
		WorkerCount:   2,
		// Regions intentionally nil — the legacy singular path.
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Never `"regions": null`.
	if strings.Contains(string(raw), `"regions": null`) {
		t.Fatalf("regions must never serialise as null: OpenTofu's `for r in var.regions` validator refuses it. Got:\n%s", string(raw))
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	regions, ok := parsed["regions"].([]any)
	if !ok {
		t.Fatalf("regions must be a JSON array, got %T (%v)", parsed["regions"], parsed["regions"])
	}
	if len(regions) != 1 {
		t.Fatalf("regions must have one entry when the request has none, got %d entries", len(regions))
	}
	first, _ := regions[0].(map[string]any)
	if first["code"] != "fsn1" || first["cloud_region"] != "fsn1" || first["role"] != "primary" || first["worker_count"] != float64(2) {
		t.Fatalf("regions[0] must be built from the singular fields (code and cloud_region fsn1, role primary, worker_count 2), got %v", regions[0])
	}
}

// TestWriteTfvars_EmitsSingularSizesWhenSet proves writeTfvars DOES emit
// the singular SKU fields when the operator sets them explicitly. Guards
// against a regression where an over-eager omission rule drops legitimate
// operator overrides.
func TestWriteTfvars_EmitsSingularSizesWhenSet(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	req := Request{
		SovereignFQDN:    "otech85.omani.works",
		OrgName:          "Acme",
		OrgEmail:         "ops@acme.io",
		Provider:         "hetzner",
		Credentials:      map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:           "fsn1",
		ControlPlaneSize: "cpx52",
		WorkerSize:       "cpx41",
		WorkerCount:      3,
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read tfvars: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse tfvars: %v", err)
	}
	if v, _ := parsed["control_plane_size"].(string); v != "cpx52" {
		t.Fatalf("control_plane_size must round-trip operator override: got %q want cpx52", v)
	}
	if v, _ := parsed["worker_size"].(string); v != "cpx41" {
		t.Fatalf("worker_size must round-trip operator override: got %q want cpx41", v)
	}
}

// TestWriteTfvars_QAFixtures_DefaultDisabled proves writeTfvars emits
// qa_fixtures_enabled="false" + qa_test_session_enabled="false" when the
// caller does NOT set Request.QATestEnabled. This is the customer-Sovereign
// invariant: a zero-touch provision MUST NOT spawn the qaFixtures stack
// (qa-<sov> ns + qa-wp Application + Continuum CR + CNPGPair + PDM CRs +
// status-seeder Jobs + tier-bound UserAccess seeder) on a customer's
// production Sovereign — those resources are QA scaffolding, not customer
// workloads. Fix #73 root-cause: the provisioner never threaded the
// toggle so the chart's `${QA_FIXTURES_ENABLED:-false}` default fired
// uniformly — including on QA Sovereigns where ~140 matrix TCs depend
// on the fixtures being present.
func TestWriteTfvars_QAFixtures_DefaultDisabled(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-qa-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	req := Request{
		SovereignFQDN: "acme-customer.openova.io",
		OrgName:       "Acme",
		OrgEmail:      "ops@acme.io",
		Provider:      "hetzner",
		Credentials:   map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:        "fsn1",
		WorkerCount:   2,
		// QATestEnabled intentionally false (customer Sovereign).
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, _ := parsed["qa_fixtures_enabled"].(string); v != "false" {
		t.Fatalf("qa_fixtures_enabled MUST default 'false' on customer Sovereigns, got %q", v)
	}
	if v, _ := parsed["qa_test_session_enabled"].(string); v != "false" {
		t.Fatalf("qa_test_session_enabled MUST default 'false' on customer Sovereigns, got %q", v)
	}
	// Zero-touch (founder 2026-11-06, supersedes #4061): a Sovereign that
	// sets neither flag auto-fires the cutover on handover.
	if v := handoverAuto(parsed); v != "true" {
		t.Fatalf("variables[HANDOVER_AUTO] MUST default 'true' (zero-touch cutover), got %q", v)
	}
	// Fix #123 — wildcard_cert_use_staging MUST default 'false' so a
	// customer Sovereign issues real-trusted production LE certs (not
	// Fake-LE-Intermediate-X1 staging certs that browsers reject).
	if v, _ := parsed["wildcard_cert_use_staging"].(string); v != "false" {
		t.Fatalf("wildcard_cert_use_staging MUST default 'false' on customer Sovereigns (real-trusted production certs), got %q", v)
	}
}

// TestWriteTfvars_QAFixtures_EnabledDerivesNamespaceAndOrg proves that when
// QATestEnabled=true, writeTfvars emits qa_fixtures_enabled="true" AND
// derives qa_fixtures_namespace + qa_organization from the SovereignFQDN's
// first DNS label per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode).
//
// "qa.example.com" → "qa-qa" / "qa-platform"  (first label is "qa")
// "omantel.biz"    → "qa-omantel" / "omantel-platform"
// "demo.openova.io" → "qa-demo" / "demo-platform"
//
// Without this derivation the chart's bootstrapping defaults
// ("qa-omantel" / "omantel-platform") would leak onto every QA Sovereign
// — exactly the cross-Sovereign collision shape principle #4 forbids.
func TestWriteTfvars_QAFixtures_EnabledDerivesNamespaceAndOrg(t *testing.T) {
	cases := []struct {
		name        string
		fqdn        string
		wantNs      string
		wantOrgName string
	}{
		{name: "omantel", fqdn: "omantel.biz", wantNs: "qa-omantel", wantOrgName: "omantel-platform"},
		{name: "qa-prefix", fqdn: "qa.example.com", wantNs: "qa-qa", wantOrgName: "qa-platform"},
		{name: "demo-openova", fqdn: "demo.openova.io", wantNs: "qa-demo", wantOrgName: "demo-platform"},
		{name: "uppercase-input-normalised", fqdn: "QA.Example.COM", wantNs: "qa-qa", wantOrgName: "qa-platform"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "writeTfvars-qa-on-*")
			if err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			defer os.RemoveAll(dir)

			req := Request{
				SovereignFQDN: tc.fqdn,
				OrgName:       "QA",
				OrgEmail:      "qa@openova.io",
				Provider:      "hetzner",
				Credentials:   map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
				Region:        "fsn1",
				WorkerCount:   2,
				QATestEnabled: true,
			}
			if err := writeTfvars(dir, req); err != nil {
				t.Fatalf("writeTfvars: %v", err)
			}
			raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			var parsed map[string]any
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatalf("parse: %v", err)
			}
			if v, _ := parsed["qa_fixtures_enabled"].(string); v != "true" {
				t.Errorf("qa_fixtures_enabled: got %q want \"true\"", v)
			}
			if v, _ := parsed["qa_test_session_enabled"].(string); v != "true" {
				t.Errorf("qa_test_session_enabled: got %q want \"true\"", v)
			}
			// Fix #123 — wildcard_cert_use_staging auto-flips 'true' on QA
			// Sovereigns so the Sovereign issues from LE staging (separate
			// generous rate limits) instead of production. Without this the
			// wipe + re-provision cadence of QA Sovereigns trips the
			// production 5/168h ceiling within hours.
			if v, _ := parsed["wildcard_cert_use_staging"].(string); v != "true" {
				t.Errorf("wildcard_cert_use_staging: got %q want \"true\" (QA Sovereigns MUST issue staging certs to bypass LE production rate limit)", v)
			}
			if v, _ := parsed["qa_fixtures_namespace"].(string); v != tc.wantNs {
				t.Errorf("qa_fixtures_namespace: got %q want %q (derived from FQDN first label)", v, tc.wantNs)
			}
			if v, _ := parsed["qa_organization"].(string); v != tc.wantOrgName {
				t.Errorf("qa_organization: got %q want %q (derived from FQDN first label)", v, tc.wantOrgName)
			}
			// North Star decoupling — fire_cutover_on_handover stays 'false'
			// here even though QATestEnabled=true. The QA path's auto-cutover
			// comes from the chart ORing qaFixtures.enabled into
			// CATALYST_FIRE_CUTOVER_ON_HANDOVER (#4648), NOT from this
			// independent flag. The flag is the ONLY thing QATestEnabled does
			// NOT set, which is exactly what lets a PROD-cert prov auto-cutover.
			// Zero-touch default: the flag is unset here, so it renders
			// true regardless of QATestEnabled.
			if v := handoverAuto(parsed); v != "true" {
				t.Errorf("variables[HANDOVER_AUTO]: got %q want \"true\" (zero-touch default)", v)
			}
		})
	}
}

// TestWriteTfvars_FireCutoverOnHandover_DecoupledFromQA is the North Star
// invariant: a PROD-cert Sovereign (QATestEnabled=false) that opts into
// FireCutoverOnHandover=true emits fire_cutover_on_handover="true" while
// qa_fixtures_enabled / qa_test_session_enabled / wildcard_cert_use_staging all
// stay "false". This is the decoupling that lets a browser-trusted Sovereign
// (real production LE certs, NO qaFixtures scaffolding) ALSO auto-fire the
// self-sovereign cutover on handover and reach cutoverComplete with ZERO manual
// steps. Before this seam the only way to auto-cutover was QATestEnabled=true,
// which forced LE-STAGING certs (browser-unusable) + the qaFixtures stack.
func TestWriteTfvars_FireCutoverOnHandover_DecoupledFromQA(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-cutover-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	req := Request{
		SovereignFQDN:         "prod-sovereign.omani.works",
		OrgName:               "Prod",
		OrgEmail:              "ops@omani.works",
		Provider:              "hetzner",
		Credentials:           map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:                "fsn1",
		WorkerCount:           2,
		QATestEnabled:         false,         // PROD-cert Sovereign — NO qaFixtures, NO staging certs.
		FireCutoverOnHandover: boolPtr(true), // ...but DO auto-fire the cutover on handover.
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	// The independent flag is TRUE.
	if v := handoverAuto(parsed); v != "true" {
		t.Fatalf("variables[HANDOVER_AUTO]: got %q want \"true\" (North Star — PROD-cert Sovereign opts into auto-cutover)", v)
	}
	// ...while EVERY qaTestEnabled-coupled var stays false. This is the proof
	// the cutover auto-fire is DECOUPLED from QA: a browser-trusted Sovereign
	// (production certs, no QA scaffolding) still drives the zero-touch walk.
	for _, key := range []string{"qa_fixtures_enabled", "qa_test_session_enabled", "wildcard_cert_use_staging"} {
		if v, _ := parsed[key].(string); v != "false" {
			t.Errorf("%s: got %q want \"false\" (cutover auto-fire MUST NOT drag in QA fixtures or staging certs — that is the whole point of the decoupling)", key, v)
		}
	}
}

// TestWriteTfvars_QAFixtures_OperatorOverrideWins proves that explicit
// Request.QAFixturesNamespace / QAOrganization values take precedence
// over the FQDN-derived defaults. Reserved for the rare future case
// where one Sovereign hosts multiple isolated QA tenants.
func TestWriteTfvars_QAFixtures_OperatorOverrideWins(t *testing.T) {
	dir, err := os.MkdirTemp("", "writeTfvars-qa-override-*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	defer os.RemoveAll(dir)

	req := Request{
		SovereignFQDN:       "omantel.biz",
		OrgName:             "QA",
		OrgEmail:            "qa@openova.io",
		Provider:            "hetzner",
		Credentials:         map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"},
		Region:              "fsn1",
		WorkerCount:         2,
		QATestEnabled:       true,
		QAFixturesNamespace: "qa-team-alpha",
		QAOrganization:      "team-alpha-platform",
	}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, _ := parsed["qa_fixtures_namespace"].(string); v != "qa-team-alpha" {
		t.Errorf("qa_fixtures_namespace: operator override must win, got %q", v)
	}
	if v, _ := parsed["qa_organization"].(string); v != "team-alpha-platform" {
		t.Errorf("qa_organization: operator override must win, got %q", v)
	}
}

// Zero-touch default (founder 2026-11-06): a prov that does not mention
// the flag auto-fires the cutover; only an explicit false opts out.
func TestWriteTfvars_FireCutoverOnHandover_DefaultsTrue(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    *bool
		want string
	}{{"omitted", nil, "true"}, {"explicit-true", boolPtr(true), "true"}, {"explicit-false", boolPtr(false), "false"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			req := Request{SovereignFQDN: "z.omani.works", OrgName: "Z", OrgEmail: "ops@omani.works",
				Provider: "hetzner", Credentials: map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"}, Region: "fsn1", WorkerCount: 2,
				FireCutoverOnHandover: tc.v}
			if err := writeTfvars(dir, req); err != nil {
				t.Fatalf("writeTfvars: %v", err)
			}
			raw, err := os.ReadFile(dir + "/tofu.auto.tfvars.json")
			if err != nil {
				t.Fatal(err)
			}
			var parsed map[string]any
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			if got := handoverAuto(parsed); got != tc.want {
				t.Fatalf("variables[HANDOVER_AUTO]=%q want %q", got, tc.want)
			}
			if _, ok := parsed["fire_cutover_on_handover"]; ok {
				t.Fatalf("tfvars still carry fire_cutover_on_handover; HANDOVER_AUTO of the variables document replaces it")
			}
		})
	}
}

// handoverAuto returns HANDOVER_AUTO of the variables document of parsed tfvars.
func handoverAuto(parsed map[string]any) string {
	doc, _ := parsed["variables"].(map[string]any)
	v, _ := doc["HANDOVER_AUTO"].(string)
	return v
}

// checkVariablesDocument fails when doc does not hold exactly the keys of
// contract C5, or breaks its schema or a cross-field rule.
func checkVariablesDocument(t *testing.T, name string, doc map[string]string, ownFQDN string) {
	t.Helper()
	v, err := upstream.FromMap(doc)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	full := v.ToMap()
	for k := range doc {
		if _, ok := full[k]; !ok {
			t.Errorf("%s: %s is not a contract key", name, k)
		}
	}
	if len(doc) != len(full) {
		t.Errorf("%s: %d keys, want the %d contract keys", name, len(doc), len(full))
	}
	if errs := v.Validate(ownFQDN); len(errs) > 0 {
		t.Errorf("%s: %v", name, errs)
	}
}

// SOV-131: writeTfvars passes the variables document as the module input
// `variables`. It passes contract C5 and names today's values.
func TestWriteTfvars_VariablesDocument(t *testing.T) {
	dir := t.TempDir()
	req := Request{SovereignFQDN: "t31.omani.works", OrgName: "T", OrgEmail: "ops@omani.works",
		Provider: "hetzner", Credentials: map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"}, Region: "fsn1", WorkerCount: 2}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Variables map[string]string `json:"variables"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("variables is not a map of strings: %v", err)
	}
	checkVariablesDocument(t, "tfvars", parsed.Variables, req.SovereignFQDN)
	for key, want := range map[string]string{
		"SOVEREIGN_CONSUME": "origin", "HANDOVER_AUTO": "true", "LOCAL_REGISTRY_HOST": "registry.t31.omani.works",
		"REGISTRY_HOST": "ghcr.io", "REGISTRY_PATH_CHARTS": "openova-io", "ORIGIN_PARENT_FQDN": "openova.io",
		"ORIGIN_PARENT_API_URL": "https://console.openova.io/sovereign", "K3S_VERSION": moduleK3sVersion,
	} {
		if parsed.Variables[key] != want {
			t.Errorf("variables[%s] = %q, want %q", key, parsed.Variables[key], want)
		}
	}
}

// SOV-131: K3S_VERSION states the k3s version that the modules install.
func TestModuleK3sVersionIsTheModuleDefault(t *testing.T) {
	re := regexp.MustCompile(`(?s)variable "k3s_version" \{.*?\n  default +=\s*"([^"]+)"`)
	for _, p := range []string{"hetzner", "huawei"} {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers", p, "variables.tf")))
		if err != nil {
			t.Fatal(err)
		}
		if m := re.FindSubmatch(raw); m == nil || string(m[1]) != moduleK3sVersion {
			t.Errorf("%s: the k3s_version default is not moduleK3sVersion %q: change both together", p, moduleK3sVersion)
		}
	}
}

// SOV-338: before a destroy, a kept tfvars file is brought to exactly the keys
// of contract C5: a missing key gets the value of a new document, a key the
// contract no longer has is dropped, held values stay, a complete document is
// not rewritten, and a `variables` that is not an object is an error.
func TestAddVariablesIfMissing(t *testing.T) {
	const apiURL = "https://console.openova.io/sovereign"
	req := Request{SovereignFQDN: "t31.omani.works", FireCutoverOnHandover: boolPtr(false)}
	fresh, err := childVariables(req, apiURL)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]string{"HANDOVER_AUTO": "true", "HANDOVER_HOLD_SECONDS": "120"}
	cases := []struct {
		name, drop, add string
		noDocument      bool
	}{
		{name: "no document", noDocument: true},
		{name: "missing key", drop: "REGISTRY_PATH_NODE_ARTIFACTS"},
		{name: "retired key", add: "REGISTRY_PATH_RETIRED"},
		{name: "complete"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]any{"catalyst_api_url": apiURL}
			want := map[string]string{}
			for k, v := range fresh {
				want[k] = v
			}
			if !tc.noDocument {
				doc := map[string]string{}
				for k, v := range fresh {
					doc[k] = v
				}
				for k, v := range held {
					doc[k], want[k] = v, v
				}
				delete(doc, tc.drop)
				if tc.add != "" {
					doc[tc.add] = "retired"
				}
				vars["variables"] = doc
			}
			old, _ := json.Marshal(vars)
			path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
			if err := os.WriteFile(path, old, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := addVariablesIfMissing(path, req); err != nil {
				t.Fatalf("addVariablesIfMissing: %v", err)
			}
			raw, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "complete" && string(raw) != string(old) {
				t.Errorf("a file whose document has exactly the contract keys was rewritten")
			}
			var parsed struct {
				Variables map[string]string `json:"variables"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			checkVariablesDocument(t, tc.name, parsed.Variables, req.SovereignFQDN)
			for k, v := range want {
				if parsed.Variables[k] != v {
					t.Errorf("variables[%s] = %q, want %q", k, parsed.Variables[k], v)
				}
			}
		})
	}
	t.Run("not an object", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
		if err := os.WriteFile(path, []byte(`{"variables": "x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := addVariablesIfMissing(path, req); err == nil {
			t.Errorf("a variables value that is not an object was accepted")
		}
	})
}

// The hours before the parent lets go: the key stands in the document only when
// they are not 0, a kept file keeps its own value and is not written again for
// a key it rightly lacks.
func TestReleaseAfterHoursInTheVariablesDocument(t *testing.T) {
	const apiURL, key = "https://console.parent.example.org/sovereign", "PARENT_RELEASE_AFTER_HOURS"
	req := Request{SovereignFQDN: "alpha.example.org"}
	plain, err := childVariables(req, apiURL)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := plain[key]; ok {
		t.Errorf("the document of a request without hours holds %s=%q", key, v)
	}
	req.ReleaseAfterHours = 10
	held, err := childVariables(req, apiURL)
	if err != nil {
		t.Fatal(err)
	}
	if held[key] != "10" || len(held) != len(plain)+1 {
		t.Errorf("%s=%q in a document of %d keys, want 10 and one key more than the %d without", key, held[key], len(held), len(plain))
	}
	req.ReleaseAfterHours = 25
	if _, err := childVariables(req, apiURL); err == nil {
		t.Error("a document with 25 hours was built")
	}

	kept := func(doc map[string]string, hours HoldHours) (string, bool) {
		t.Helper()
		old, _ := json.Marshal(map[string]any{"catalyst_api_url": apiURL, "variables": doc})
		path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
		if err := os.WriteFile(path, old, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := addVariablesIfMissing(path, Request{SovereignFQDN: req.SovereignFQDN, ReleaseAfterHours: hours}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Variables map[string]string `json:"variables"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed.Variables[key], string(raw) != string(old)
	}
	if v, written := kept(plain, 10); v != "" || written {
		t.Errorf("a complete document without the key: %s=%q, written again: %v", key, v, written)
	}
	if v, written := kept(held, 0); v != "10" || written {
		t.Errorf("a complete document with the key: %s=%q, written again: %v", key, v, written)
	}
	delete(plain, "REGISTRY_PATH_NODE_ARTIFACTS")
	if v, _ := kept(plain, 10); v != "10" {
		t.Errorf("an older document brought to the contract: %s=%q, want the 10 of the request", key, v)
	}
}

// A create states whole hours from 0 to 24; anything else is answered with 422
// before the rest of the request is judged. Without the field nothing changes.
func TestAdmitRequestReleaseAfterHours(t *testing.T) {
	for _, tc := range []struct {
		body string
		want HoldHours
		ok   bool
	}{
		{`{}`, 0, true}, {`{"releaseAfterHours":null}`, 0, true}, {`{"releaseAfterHours":0}`, 0, true},
		{`{"releaseAfterHours":1}`, 1, true}, {`{"releaseAfterHours":24}`, 24, true},
		{`{"releaseAfterHours":-1}`, -1, false}, {`{"releaseAfterHours":25}`, 25, false},
		{`{"releaseAfterHours":1.5}`, -1, false}, {`{"releaseAfterHours":"x"}`, -1, false},
		{`{"releaseAfterHours":"5"}`, -1, false}, {`{"releaseAfterHours":true}`, -1, false},
		{`{"releaseAfterHours":[1]}`, -1, false}, {`{"releaseAfterHours":99999999999999999999}`, -1, false},
	} {
		var req Request
		if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
			t.Errorf("%s: the decoder refuses it: %v", tc.body, err)
			continue
		}
		if req.ReleaseAfterHours != tc.want {
			t.Errorf("%s reads as %d, want %d", tc.body, req.ReleaseAfterHours, tc.want)
		}
		code, err := AdmitRequest(&req) // an otherwise empty request: 400 once the hours are admitted
		if tc.ok && code != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want the 400 of the empty request", tc.body, code, err)
		}
		if !tc.ok && (code != http.StatusUnprocessableEntity || err == nil || !strings.Contains(err.Error(), "releaseAfterHours must be a whole number of hours from 0 to 24")) {
			t.Errorf("%s: %d %v, want 422 with the reason", tc.body, code, err)
		}
	}
}

// AIP-321: the two model keys of a child's variables document, every cell of
// the table of modelUpstream: an address that is not https://<host> is
// refused with a sentence that names it, whatever the key.
func TestModelUpstream(t *testing.T) {
	const address = "https://models.t31.omani.works"
	cases := []struct {
		address, key string
		wantURL      string
		wantOn       bool
		refused      bool
	}{
		{address: "", key: "", wantURL: "", wantOn: false},
		{address: "", key: "ovk_k", wantURL: "", wantOn: false},
		{address: address, key: "", wantURL: address, wantOn: false},
		{address: address, key: "ovk_k", wantURL: address, wantOn: true},
		{address: "http://models.t31.omani.works", key: "ovk_k", refused: true},
		{address: "https://models.t31.omani.works:8443", key: "ovk_k", refused: true},
		{address: "https://models.t31.omani.works/v1", key: "", refused: true},
		{address: "https://Models.t31.omani.works", key: "ovk_k", refused: true},
		{address: "https://localhost", key: "ovk_k", refused: true},
	}
	for _, tc := range cases {
		url, on, err := modelUpstream(tc.address, tc.key)
		if tc.refused {
			if err == nil || !strings.Contains(err.Error(), "CATALYST_MODEL_GATEWAY_URL is \""+tc.address+"\"") {
				t.Errorf("(%q, %q): error %v, want the refusal that names the address", tc.address, tc.key, err)
			}
			if url != "" || on {
				t.Errorf("(%q, %q): a refusal returned %q, %v", tc.address, tc.key, url, on)
			}
			continue
		}
		if err != nil || url != tc.wantURL || on != tc.wantOn {
			t.Errorf("(%q, %q) = %q, %v, %v; want %q, %v", tc.address, tc.key, url, on, err, tc.wantURL, tc.wantOn)
		}
	}
}

// AIP-321: writeTfvars hands the key down as model_upstream_key and the
// document names the parent's model gateway, on only with a key; with no
// published gateway both stay off, and an address that is not https://<host>
// writes no file.
func TestWriteTfvars_ModelUpstream(t *testing.T) {
	const address = "https://models.openova.io"
	cases := []struct {
		name, env, key  string
		wantURL, wantOn string
		refused         bool
	}{
		{name: "no gateway", env: "", key: "", wantURL: "", wantOn: "false"},
		{name: "gateway, no key", env: address, key: "", wantURL: address, wantOn: "false"},
		{name: "gateway and key", env: address, key: "ovk_childkey", wantURL: address, wantOn: "true"},
		{name: "invalid gateway", env: "https://models.openova.io/v1", key: "ovk_childkey", refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.env)
			dir := t.TempDir()
			req := Request{SovereignFQDN: "t31.omani.works", OrgName: "T", OrgEmail: "ops@omani.works", ModelUpstreamKey: tc.key,
				Provider: "hetzner", Credentials: map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"}, Region: "fsn1", WorkerCount: 2}
			err := writeTfvars(dir, req)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "variables document: CATALYST_MODEL_GATEWAY_URL is") {
					t.Fatalf("writeTfvars: error %v, want the refusal of the address", err)
				}
				if _, serr := os.Stat(filepath.Join(dir, "tofu.auto.tfvars.json")); !os.IsNotExist(serr) {
					t.Errorf("a refused address left a variables file: %v", serr)
				}
				return
			}
			if err != nil {
				t.Fatalf("writeTfvars: %v", err)
			}
			raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Key       *string           `json:"model_upstream_key"`
				Variables map[string]string `json:"variables"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Key == nil || *parsed.Key != tc.key {
				t.Errorf("model_upstream_key = %v, want %q", parsed.Key, tc.key)
			}
			checkVariablesDocument(t, tc.name, parsed.Variables, req.SovereignFQDN)
			if got := parsed.Variables["ORIGIN_PARENT_MODEL_URL"]; got != tc.wantURL {
				t.Errorf("ORIGIN_PARENT_MODEL_URL = %q, want %q", got, tc.wantURL)
			}
			if got := parsed.Variables["ORIGIN_PARENT_MODEL_UPSTREAM"]; got != tc.wantOn {
				t.Errorf("ORIGIN_PARENT_MODEL_UPSTREAM = %q, want %q", got, tc.wantOn)
			}
			if strings.Contains(string(raw), "ovk_") && tc.key == "" {
				t.Errorf("a file of a child with no key holds a virtual key")
			}
		})
	}
}

// keepModelKeys restores the registered issuer, revoker and checker and
// forgets the keys runs took, when t ends.
func keepModelKeys(t *testing.T) {
	issue, revoke, check := modelKeyIssuer.Load(), modelKeyRevoker.Load(), modelKeyChecker.Load()
	forget := func() {
		modelKeyMemo.Range(func(k, _ any) bool { modelKeyMemo.Delete(k); return true })
	}
	forget()
	t.Cleanup(func() {
		modelKeyIssuer.Store(issue)
		modelKeyRevoker.Store(revoke)
		modelKeyChecker.Store(check)
		forget()
	})
}

// AIP-321: the key of a provisioning: none without a published gateway (the
// issuer is not called); the key an earlier attempt kept, when the checker
// finds it registered, else a new one; else the registered issuer's, asked
// with the child's FQDN and deployment id; and an error sentence for no
// issuer, an issuer registered as nil, a failing issuer, an empty key, no
// checker, a failing checker, a kept value that is not a string, an
// unreadable kept file and an invalid address.
func TestModelUpstreamKey(t *testing.T) {
	keepModelKeys(t)
	const address = "https://models.openova.io"
	req := Request{SovereignFQDN: "t31.omani.works", DeploymentID: "0123456789abcdef"}
	type call struct{ fqdn, id string }
	cases := []struct {
		name, env, kept string
		noIssuer        bool
		nilIssuer       bool
		noChecker       bool
		issued          string
		issueErr        error
		registered      bool
		checkErr        error
		want            string
		wantCalls       int
		wantChecks      int
		wantErr         string
	}{
		{name: "no gateway", env: "", issued: "ovk_new", want: "", wantCalls: 0},
		{name: "issued", env: address, issued: "ovk_new", want: "ovk_new", wantCalls: 1},
		{name: "kept", env: address, kept: `{"model_upstream_key":"ovk_kept"}`, issued: "ovk_new", registered: true, want: "ovk_kept", wantCalls: 0, wantChecks: 1},
		{name: "kept revoked or unknown", env: address, kept: `{"model_upstream_key":"ovk_kept"}`, issued: "ovk_new", want: "ovk_new", wantCalls: 1, wantChecks: 1},
		{name: "kept and no checker", env: address, kept: `{"model_upstream_key":"ovk_kept"}`, noChecker: true, issued: "ovk_new", wantErr: "the model gateway of this Sovereign is published at https://models.openova.io, but no checker of its virtual keys is registered, so the kept key of t31.omani.works cannot be validated"},
		{name: "kept and the check fails", env: address, kept: `{"model_upstream_key":"ovk_kept"}`, checkErr: errors.New("registry unreadable"), issued: "ovk_new", wantChecks: 1, wantErr: "check the kept virtual key of the model gateway at https://models.openova.io for t31.omani.works: registry unreadable"},
		{name: "kept empty", env: address, kept: `{"model_upstream_key":""}`, issued: "ovk_new", want: "ovk_new", wantCalls: 1},
		{name: "kept file without the key", env: address, kept: `{"harbor_robot_token":"x"}`, issued: "ovk_new", want: "ovk_new", wantCalls: 1},
		{name: "no issuer", env: address, noIssuer: true, wantErr: "the model gateway of this Sovereign is published at https://models.openova.io, but no issuer of its virtual keys is registered, so t31.omani.works cannot be given a key"},
		{name: "issuer registered as nil", env: address, nilIssuer: true, wantErr: "the model gateway of this Sovereign is published at https://models.openova.io, but no issuer of its virtual keys is registered, so t31.omani.works cannot be given a key"},
		{name: "issuer fails", env: address, issueErr: errors.New("registry moved"), wantCalls: 1, wantErr: "issue a virtual key of the model gateway at https://models.openova.io for t31.omani.works: registry moved"},
		{name: "empty key", env: address, issued: " ", wantCalls: 1, wantErr: "the issuer of the model gateway at https://models.openova.io returned an empty virtual key for t31.omani.works"},
		{name: "kept not a string", env: address, kept: `{"model_upstream_key":7}`, wantErr: "the variables file of an earlier attempt of t31.omani.works holds a model_upstream_key that is not a string"},
		{name: "kept file unreadable", env: address, kept: `{`, wantErr: "read the variables file of an earlier attempt of t31.omani.works"},
		{name: "invalid gateway", env: "http://models.openova.io", issued: "ovk_new", wantErr: "CATALYST_MODEL_GATEWAY_URL is \"http://models.openova.io\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keepModelKeys(t)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.env)
			dir := t.TempDir()
			if tc.kept != "" {
				if err := os.WriteFile(filepath.Join(dir, "tofu.auto.tfvars.json"), []byte(tc.kept), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var calls []call
			checks := 0
			if tc.noChecker {
				modelKeyChecker.Store(nil)
			} else {
				SetModelKeyChecker(func(_ context.Context, fqdn, id, key string) (bool, error) {
					checks++
					if fqdn != "t31.omani.works" || id != "0123456789abcdef" || key != "ovk_kept" {
						t.Errorf("the checker was asked for %s %s %s, want the child's FQDN, deployment id and kept key", fqdn, id, key)
					}
					return tc.registered, tc.checkErr
				})
			}
			switch {
			case tc.noIssuer:
				modelKeyIssuer.Store(nil)
			case tc.nilIssuer:
				SetModelKeyIssuer(nil)
			default:
				SetModelKeyIssuer(func(_ context.Context, fqdn, id string) (string, error) {
					calls = append(calls, call{fqdn, id})
					return tc.issued, tc.issueErr
				})
			}
			key, err := modelUpstreamKey(context.Background(), dir, req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				if key != "" {
					t.Errorf("an error returned the key %q", key)
				}
			} else if err != nil || key != tc.want {
				t.Fatalf("= %q, %v; want %q", key, err, tc.want)
			}
			if len(calls) != tc.wantCalls {
				t.Fatalf("the issuer was called %d times, want %d", len(calls), tc.wantCalls)
			}
			if checks != tc.wantChecks {
				t.Fatalf("the checker was called %d times, want %d", checks, tc.wantChecks)
			}
			for _, c := range calls {
				if c != (call{"t31.omani.works", "0123456789abcdef"}) {
					t.Errorf("the issuer was asked for %+v, want the child's FQDN and deployment id", c)
				}
			}
		})
	}
}

// AIP-321: the memo and the lock of a child's key are one per Sovereign and
// deployment, whatever the case of the FQDN and with or without its trailing dot.
func TestModelKeyIDNormalisesTheFQDN(t *testing.T) {
	a := modelKeyID(Request{SovereignFQDN: "T43.omani.works.", DeploymentID: "d"})
	b := modelKeyID(Request{SovereignFQDN: "t43.omani.works", DeploymentID: "d"})
	if a != b {
		t.Fatalf("modelKeyID gives %q and %q for one Sovereign, want one id", a, b)
	}
}

// AIP-321: runs of one deployment at once, none with a variables file yet,
// take one key: the issuer is called once and every run returns its key.
func TestModelUpstreamKeyConcurrent(t *testing.T) {
	keepModelKeys(t)
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "https://models.openova.io")
	req := Request{SovereignFQDN: "t31.omani.works", DeploymentID: "0123456789abcdef"}
	var mu sync.Mutex
	registered, issued := "", 0
	SetModelKeyIssuer(func(context.Context, string, string) (string, error) {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		issued++
		registered = fmt.Sprintf("ovk_%d", issued)
		return registered, nil
	})
	SetModelKeyChecker(func(_ context.Context, _, _, key string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return key == registered, nil
	})
	const runs = 8
	keys := make([]string, runs)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, err := modelUpstreamKey(context.Background(), t.TempDir(), req)
			if err != nil {
				t.Error(err)
			}
			keys[i] = key
		}()
	}
	wg.Wait()
	if issued != 1 {
		t.Fatalf("the issuer was called %d times, want once", issued)
	}
	for i, k := range keys {
		if k != registered {
			t.Errorf("run %d took %q, want the one registered key %q", i, k, registered)
		}
	}
}

// AIP-321: RevokeModelKey asks the revoker for the child's FQDN and
// deployment id and forgets the key the runs took, so the next run issues a
// new key; it asks also while the gateway is not published (AIP-623); no
// revoker and a failing revoker are errors.
func TestRevokeModelKey(t *testing.T) {
	keepModelKeys(t)
	req := Request{SovereignFQDN: "t31.omani.works", DeploymentID: "0123456789abcdef"}
	var revoked []string
	var revokeErr error
	SetModelKeyRevoker(func(_ context.Context, fqdn, id string) error {
		revoked = append(revoked, fqdn+" "+id)
		return revokeErr
	})
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
	if err := RevokeModelKey(context.Background(), req); err != nil || len(revoked) != 1 {
		t.Fatalf("without a published gateway: %v, revoker called %d times; want nil and once", err, len(revoked))
	}
	revoked = nil
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "https://models.openova.io")
	modelKeyMemo.Store(modelKeyID(req), "ovk_old")
	if err := RevokeModelKey(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(revoked) != 1 || revoked[0] != "t31.omani.works 0123456789abcdef" {
		t.Fatalf("revoked %v, want the child's FQDN and deployment id once", revoked)
	}
	SetModelKeyChecker(func(context.Context, string, string, string) (bool, error) { return true, nil })
	SetModelKeyIssuer(func(context.Context, string, string) (string, error) { return "ovk_new", nil })
	if key, err := modelUpstreamKey(context.Background(), t.TempDir(), req); err != nil || key != "ovk_new" {
		t.Fatalf("after the revoke a run took %q, %v; want a new key", key, err)
	}

	revokeErr = errors.New("registry moved")
	if err := RevokeModelKey(context.Background(), req); err == nil || !strings.Contains(err.Error(), "revoke the virtual key of the model gateway at https://models.openova.io for t31.omani.works: registry moved") {
		t.Fatalf("a failing revoker = %v, want the revoke error", err)
	}

	modelKeyRevoker.Store(nil)
	if err := RevokeModelKey(context.Background(), req); err == nil || !strings.Contains(err.Error(), "no revoker of the virtual keys of the model gateway at https://models.openova.io is registered, so the key of t31.omani.works cannot be revoked") {
		t.Fatalf("no revoker = %v, want the error sentence", err)
	}
}

// AIP-623: the kit key MODEL_PLANE_OFFER can be switched off between the issue
// of a child's key and the wipe of the child. The wipe revokes the key all the
// same, so it is not valid again when the offer is switched on later.
func TestWipeRevokesAKeyGivenBeforeTheOfferWentOff(t *testing.T) {
	const address = "https://models.t1.example.org"
	for name, wipe := range map[string]func(req *Request) string{
		"RevokeModelKey": func(req *Request) string {
			if err := RevokeModelKey(context.Background(), *req); err != nil {
				return err.Error()
			}
			return ""
		},
		"EndModelKey": func(req *Request) string {
			return EndModelKey(&sync.Mutex{}, req, req.DeploymentID, func(string, string, string) {}, func() {})
		},
	} {
		t.Run(name, func(t *testing.T) {
			keepModelKeys(t)
			req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: "0123456789abcdef"}
			registered := map[string]bool{}
			SetModelKeyIssuer(func(_ context.Context, fqdn, id string) (string, error) {
				registered[fqdn+" "+id] = true
				return "ovk_child", nil
			})
			SetModelKeyRevoker(func(_ context.Context, fqdn, id string) error {
				delete(registered, fqdn+" "+id)
				return nil
			})
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", address)
			if _, err := modelUpstreamKey(context.Background(), t.TempDir(), req); err != nil || len(registered) != 1 {
				t.Fatalf("offer on: %v, registered %v; want the child's key", err, registered)
			}
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
			if note := wipe(&req); note != "" {
				t.Fatalf("offer off, child wiped: %s", note)
			}
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", address)
			if len(registered) != 0 {
				t.Fatalf("offer on again: the wiped child's key is still registered: %v", registered)
			}
		})
	}
}

// AIP-623: while the gateway is not published, only the revoker's answer says
// that no key stands: whatever the variables file holds, a failure and a
// missing revoker are returned.
func TestRevokeModelKeyWhileNotPublished(t *testing.T) {
	req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: "0123456789abcdef"}
	revokes := func(err error) ModelKeyRevoker {
		return func(context.Context, string, string) error { return err }
	}
	const empty, held = `{"model_upstream_key":""}`, `{"model_upstream_key":"ovk_child"}`
	for _, tc := range []struct {
		name    string
		revoker ModelKeyRevoker
		file    string
		want    string
	}{
		{"revoked, no file", revokes(nil), "", ""},
		{"revoked, an unreadable file", revokes(nil), "{", ""},
		{"no revoker, no file", nil, "", "no revoker of the virtual keys of the model gateway that is not published now is registered, so the key of child.t1.example.org cannot be revoked"},
		{"a failure, no file", revokes(errors.New("registry moved")), "", "for child.t1.example.org: registry moved"},
		{"a failure, the file holds an empty key", revokes(errors.New("registry moved")), empty, "for child.t1.example.org: registry moved"},
		{"a failure, the file holds a key", revokes(errors.New("registry moved")), held, "for child.t1.example.org: registry moved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepModelKeys(t)
			work := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", work)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
			SetModelKeyRevoker(tc.revoker)
			if tc.file != "" {
				dir := filepath.Join(work, req.workdirKey())
				if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "tofu.auto.tfvars.json"), []byte(tc.file), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			err := RevokeModelKey(context.Background(), req)
			if tc.want == "" && err != nil {
				t.Fatalf("= %v, want nil", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "ovk_child")) {
				t.Fatalf("= %v, want %q and no key in it", err, tc.want)
			}
		})
	}
}
