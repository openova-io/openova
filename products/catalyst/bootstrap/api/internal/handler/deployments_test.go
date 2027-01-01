// Tests for the catalyst-api → PDM lifecycle: reserve before tofu apply,
// commit on success, release on failure. These cover the deployment-level
// path #163 introduced — the wizard creates a deployment, PDM holds the
// reservation while tofu runs, and PDM owns the eventual DNS write.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// CATALYST_HARBOR_ROBOT_TOKEN — issue #557 tightened
// provisioner.Validate to reject any deployment without the env-stamped
// Harbor proxy-cache robot token (Inviolable Principle #11). The
// CreateDeployment handler reads this env at request time. Tests that
// exercise the success path must set it; the negative-path tests
// (RejectsMismatchedOrgEmail / AcceptsMatchingOrgEmail at L200/L251
// already do).
func TestCreateDeployment_ManagedPoolReservesViaPDM(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	// Pool-mode deployments require a GHCR pull token (Phase 1 pulls
	// private bp-* OCI artifacts from ghcr.io/openova-io). The chart
	// mounts CATALYST_GHCR_PULL_TOKEN from the catalyst-ghcr-pull-token
	// Secret; tests inject a placeholder so Validate() does not 400.
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "omantel.omani.works",
		"sovereignDomainMode":    "pool",
		"sovereignPoolDomain":    "omani.works",
		"sovereignSubdomain":     "omantel",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Omantel",
		"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
		"orgEmail":               "ops@omantel.om",
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})

	w := httptest.NewRecorder()
	r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	h.CreateDeployment(w, r)

	// 201 — deployment row created. The runProvisioning goroutine is
	// launched in a background goroutine; in this unit test the goroutine
	// will fail at tofu exec (not installed) but for this test we only
	// care that CreateDeployment reserved before launching it.
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(fake.reserves) != 1 {
		t.Fatalf("expected 1 PDM reserve, got %d", len(fake.reserves))
	}
	if fake.reserves[0].pool != "omani.works" || fake.reserves[0].sub != "omantel" {
		t.Errorf("reserve called with wrong args: %+v", fake.reserves[0])
	}
	// FND-G02: a new deployment records retry calls from its creation on,
	// so its list starts empty, never absent.
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("201 body names no id: %s (%v)", w.Body.String(), err)
	}
	val, ok := h.deployments.Load(created.ID)
	if !ok {
		t.Fatalf("deployment %s is not loaded", created.ID)
	}
	dep := val.(*Deployment)
	if calls := dep.retries.List(); calls == nil || len(calls) != 0 {
		t.Errorf("a new deployment must start with an empty list of retry calls, got %#v", calls)
	}
}

func TestCreateDeployment_PDMConflictBlocksDeployment(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{
		reserve: func(ctx context.Context, pool, sub, by string) (*pdm.Reservation, error) {
			return nil, pdm.ErrConflict
		},
	}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "omantel.omani.works",
		"sovereignDomainMode":    "pool",
		"sovereignPoolDomain":    "omani.works",
		"sovereignSubdomain":     "omantel",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Omantel",
		"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
		"orgEmail":               "ops@omantel.om",
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})

	w := httptest.NewRecorder()
	r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	h.CreateDeployment(w, r)

	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409 (subdomain-conflict), body=%s", w.Code, w.Body.String())
	}
}

func TestCreateDeployment_BYODoesNotReserve(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "k8s.acme.io",
		"sovereignDomainMode":    "byo",
		"sovereignPoolDomain":    "acme.io",
		"sovereignSubdomain":     "k8s",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Acme",
		"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
		"orgEmail":               "ops@acme.io",
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})

	w := httptest.NewRecorder()
	r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	h.CreateDeployment(w, r)

	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	// BYO must NOT consult PDM — the customer owns DNS.
	if len(fake.reserves) != 0 {
		t.Errorf("BYO reserved via PDM unexpectedly: %+v", fake.reserves)
	}
}

// TestCreateDeployment_DerivesObjectStorageBucketFromFQDN verifies the
// per-Sovereign Object Storage bucket name (issue #371, Fix #111) is
// derived deterministically from the (FQDN, deployment-id) pair —
// `catalyst-<fqdn-with-dots-replaced>-<8-hex>`. The wizard never
// surfaces this; the handler derives it before Validate() runs. We
// assert the persisted Deployment carries the derived value so the
// OpenTofu module's `aminueza/minio` provider finds a non-empty
// bucket name when writeTfvars renders, AND that the suffix matches
// the deployment ID's first 8 chars (proves Fix #111 collision-
// avoidance is in effect).
func TestCreateDeployment_DerivesObjectStorageBucketFromFQDN(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "k8s.acme.io",
		"sovereignDomainMode":    "byo",
		"sovereignSubdomain":     "k8s",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Acme",
		"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
		"orgEmail":               "ops@acme.io",
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
		// objectStorageBucket intentionally omitted — handler derives.
	})

	w := httptest.NewRecorder()
	r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	h.CreateDeployment(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	val, ok := h.deployments.Load(resp.ID)
	if !ok {
		t.Fatalf("deployment %s missing from sync.Map", resp.ID)
	}
	dep := val.(*Deployment)
	// Fix #111: bucket name is `catalyst-<fqdn-with-dashes>-<id-first-8>`.
	// The deployment ID is generated inside CreateDeployment via newID()
	// (16-hex random); we know what `dep.ID` is, so we can rebuild the
	// expected bucket name and assert exact equality.
	if len(dep.ID) < 8 {
		t.Fatalf("dep.ID = %q, expected >=8 hex chars from newID()", dep.ID)
	}
	want := "catalyst-k8s-acme-io-" + dep.ID[:8]
	if dep.Request.ObjectStorageBucket != want {
		t.Errorf("ObjectStorageBucket = %q, want %q (deployment-id-suffix shape per Fix #111)", dep.Request.ObjectStorageBucket, want)
	}
}

// TBD-V4 (issue #1968, 2026-05-19): a deployment POST that OMITS the
// `marketplaceEnabled` field MUST land with Request.MarketplaceEnabled=true.
// CreateDeployment pre-initialises the Request before json.Decode (the
// canonical Go pattern for default-true bool fields without a struct shape
// change), so the encoding/json package's "absent key leaves field
// untouched" semantics fall through to the pre-init value. The matching
// chart-side slot fallback `${MARKETPLACE_ENABLED:-true}` shipped in PR
// #1967; this handler-side flip closes the trace-end-to-end gap so a
// franchised Sovereign provisions marketplace-enabled out of the box.
// Test asserts both the canonical "field omitted" case (defaults true)
// AND the "wizard explicitly disables" case (false survives the decode).
func TestCreateDeployment_MarketplaceEnabledDefaultsTrue(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")

	cases := []struct {
		name           string
		marketplaceKey bool // include the key in the body
		marketplaceVal bool // value when included
		want           bool // expected dep.Request.MarketplaceEnabled
	}{
		{name: "omitted-defaults-true", marketplaceKey: false, want: true},
		{name: "explicit-true-passes-through", marketplaceKey: true, marketplaceVal: true, want: true},
		{name: "explicit-false-wizard-opt-out-survives", marketplaceKey: true, marketplaceVal: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pdm.ResetManagedDomains()
			fake := &fakePDM{}
			h := NewWithPDM(slog.Default(), fake)

			body := map[string]any{
				"sovereignFQDN":          "k8s.acme.io",
				"sovereignDomainMode":    "byo",
				"sovereignSubdomain":     "k8s",
				"provider":               "hetzner",
				"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
				"region":                 "fsn1",
				"orgName":                "Acme",
				"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
				"orgEmail":               "ops@acme.io",
				"sshPublicKey":           "ssh-ed25519 AAAA test",
				"objectStorageRegion":    "fsn1",
				"objectStorageAccessKey": "TESTACCESSKEY1234567",
				"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
			}
			if tc.marketplaceKey {
				body["marketplaceEnabled"] = tc.marketplaceVal
			}
			raw, _ := json.Marshal(body)

			w := httptest.NewRecorder()
			r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(raw))
			h.CreateDeployment(w, r)
			if w.Code != http.StatusCreated {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var resp struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			val, ok := h.deployments.Load(resp.ID)
			if !ok {
				t.Fatalf("deployment %s missing from sync.Map", resp.ID)
			}
			dep := val.(*Deployment)
			if dep.Request.MarketplaceEnabled != tc.want {
				t.Fatalf("MarketplaceEnabled = %v, want %v (TBD-V4 default-flip semantics)", dep.Request.MarketplaceEnabled, tc.want)
			}
		})
	}
}

// Refs #3370 — a deployment POST that OMITS `enableSharedPostgres` MUST
// land with Request.EnableSharedPostgres=true, the founder North-Star-2
// target state. CreateDeployment pre-initialises the Request before
// json.Decode (the same default-true bool idiom as MarketplaceEnabled), so
// the "absent key leaves field untouched" semantics fall through to the
// pre-init value. This is the only path that fires the bp-postgres chart's
// shared-pg engines + their self-registered Application CRs on a fresh
// prov; without the default ON, `/api/v1/sovereign/apps` projected ZERO
// instance cards + ZERO Contexts (the #3370 surface was invisible on
// hw138). Asserts the canonical "field omitted → true" case AND the
// "explicit false → byte-identical dedicated-cluster path survives the
// decode" case.
func TestCreateDeployment_EnableSharedPostgresDefaultsTrue(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")

	cases := []struct {
		name      string
		sharedKey bool // include enableSharedPostgres in the body
		sharedVal bool // value when included
		want      bool // expected dep.Request.EnableSharedPostgres
	}{
		{name: "omitted-defaults-true", sharedKey: false, want: true},
		{name: "explicit-true-passes-through", sharedKey: true, sharedVal: true, want: true},
		{name: "explicit-false-dedicated-cluster-survives", sharedKey: true, sharedVal: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pdm.ResetManagedDomains()
			fake := &fakePDM{}
			h := NewWithPDM(slog.Default(), fake)

			body := map[string]any{
				"sovereignFQDN":          "k8s.acme.io",
				"sovereignDomainMode":    "byo",
				"sovereignSubdomain":     "k8s",
				"provider":               "hetzner",
				"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
				"region":                 "fsn1",
				"orgName":                "Acme",
				"bcpTopology":            "single-region", // #4706 — implicit 1-region is rejected
				"orgEmail":               "ops@acme.io",
				"sshPublicKey":           "ssh-ed25519 AAAA test",
				"objectStorageRegion":    "fsn1",
				"objectStorageAccessKey": "TESTACCESSKEY1234567",
				"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
			}
			if tc.sharedKey {
				body["enableSharedPostgres"] = tc.sharedVal
			}
			raw, _ := json.Marshal(body)

			w := httptest.NewRecorder()
			r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(raw))
			h.CreateDeployment(w, r)
			if w.Code != http.StatusCreated {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var resp struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			val, ok := h.deployments.Load(resp.ID)
			if !ok {
				t.Fatalf("deployment %s missing from sync.Map", resp.ID)
			}
			dep := val.(*Deployment)
			if dep.Request.EnableSharedPostgres != tc.want {
				t.Fatalf("EnableSharedPostgres = %v, want %v (#3370 default-flip semantics)", dep.Request.EnableSharedPostgres, tc.want)
			}
		})
	}
}

// Issue #748 — orgEmail must match the authenticated session. A signed-in
// operator who tries to POST a deployment whose req.OrgEmail belongs to
// some OTHER identity must receive 403, NEVER 201. The session header
// (X-User-Email) stands in for the session JWT in tests; production
// auth.RequireSession middleware populates both the header AND the
// context Claims, and the handler treats the context Claims as canonical
// with the header as a fallback for off-prod / CI shapes.
func TestCreateDeployment_RejectsMismatchedOrgEmail(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "omantel.omani.works",
		"sovereignDomainMode":    "pool",
		"sovereignPoolDomain":    "omani.works",
		"sovereignSubdomain":     "omantel",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Omantel",
		"orgEmail":               "other@example.com", // ← differs from session
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	r.Header.Set("X-User-Email", "me@example.com")
	h.CreateDeployment(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403 (mismatched orgEmail), body=%s", w.Code, w.Body.String())
	}
	// PDM must not have been touched — the rejection is BEFORE the
	// reservation step.
	if len(fake.reserves) != 0 {
		t.Errorf("PDM Reserve should not have been called on mismatch: %+v", fake.reserves)
	}
	// No deployment row should have been stored.
	count := 0
	h.deployments.Range(func(_, _ any) bool { count++; return true })
	if count != 0 {
		t.Errorf("deployment row should not have been stored on mismatch (got %d rows)", count)
	}
}

// Issue #748 — happy path. A signed-in operator submitting a deployment
// whose req.OrgEmail matches the session.email proceeds normally (201
// Created). Case-insensitive comparison: the wizard pre-fills from the
// session whoami response which Keycloak emits canonical lowercase, but
// older test fixtures use mixed-case so the comparison must be EqualFold.
func TestCreateDeployment_AcceptsMatchingOrgEmail(t *testing.T) {
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghp_TEST_PLACEHOLDER_NOT_REAL")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	body, _ := json.Marshal(map[string]any{
		"sovereignFQDN":          "omantel.omani.works",
		"sovereignDomainMode":    "pool",
		"sovereignPoolDomain":    "omani.works",
		"sovereignSubdomain":     "omantel",
		"provider":               "hetzner",
		"credentials":            map[string]string{"hcloud_token": "tok", "hcloud_project_id": "proj"},
		"region":                 "fsn1",
		"orgName":                "Omantel",
		"bcpTopology":            "single-region",  // #4706 — implicit 1-region is rejected
		"orgEmail":               "Me@Example.com", // mixed-case match
		"sshPublicKey":           "ssh-ed25519 AAAA test",
		"objectStorageRegion":    "fsn1",
		"objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})

	w := httptest.NewRecorder()
	r := adminRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Email: "me@example.com", Tier: "owner"}))
	r.Header.Set("X-User-Email", "me@example.com")
	h.CreateDeployment(w, r)

	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d want 201 (matching orgEmail), body=%s", w.Code, w.Body.String())
	}
	// PDM Reserve should have been called — happy path proceeded.
	if len(fake.reserves) != 1 {
		t.Errorf("PDM Reserve should have been called once on match (got %d)", len(fake.reserves))
	}
	// Deployment row should have OwnerEmail stamped from the session.
	var resp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	val, ok := h.deployments.Load(resp.ID)
	if !ok {
		t.Fatalf("deployment %s missing from sync.Map", resp.ID)
	}
	dep := val.(*Deployment)
	if dep.OwnerEmail != "me@example.com" {
		t.Errorf("OwnerEmail = %q, want %q (session-derived, not request-derived)", dep.OwnerEmail, "me@example.com")
	}
}

// Issue #748 — list endpoint defaults to filtering by session.email.
// Two deployments owned by different operators are seeded; a session
// for operator A must see ONLY their own row. The other operator's
// row must not leak through.
func TestListDeployments_FiltersByOwnerSession(t *testing.T) {
	h := &Handler{log: slog.Default()}

	// Seed two deployments owned by different operators.
	mine := &Deployment{
		ID:         "mine-1",
		Status:     "ready",
		Request:    provisioner.Request{OrgEmail: "me@example.com", SovereignFQDN: "mine.omani.works"},
		StartedAt:  time.Now(),
		eventsCh:   make(chan provisioner.Event),
		done:       make(chan struct{}),
		OwnerEmail: "me@example.com",
	}
	close(mine.eventsCh)
	close(mine.done)
	h.deployments.Store(mine.ID, mine)

	theirs := &Deployment{
		ID:         "theirs-1",
		Status:     "ready",
		Request:    provisioner.Request{OrgEmail: "other@example.com", SovereignFQDN: "theirs.omani.works"},
		StartedAt:  time.Now(),
		eventsCh:   make(chan provisioner.Event),
		done:       make(chan struct{}),
		OwnerEmail: "other@example.com",
	}
	close(theirs.eventsCh)
	close(theirs.done)
	h.deployments.Store(theirs.ID, theirs)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/deployments", nil)
	r.Header.Set("X-User-Email", "me@example.com")
	h.ListDeployments(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200, body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Deployments []map[string]any `json:"deployments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Deployments) != 1 {
		t.Fatalf("got %d deployments, want exactly 1 (only the session-owner's)", len(resp.Deployments))
	}
	if resp.Deployments[0]["id"] != "mine-1" {
		t.Errorf("returned deployment id = %v, want %q", resp.Deployments[0]["id"], "mine-1")
	}
}

// Issue #748 — ?owner=<other-email> while session is me@example.com
// must return an empty list. We chose "200 + empty" rather than 403
// because the response shape itself must NOT differentiate "exists but
// not yours" from "doesn't exist" (mirrors the issue #689 404-not-403
// rule for /deployments/{id}). Returning 403 would let a hostile caller
// probe whether any other tenant has provisioned anything.
func TestListDeployments_OwnerQueryParam(t *testing.T) {
	h := &Handler{log: slog.Default()}

	// Seed a deployment owned by "other@example.com" so the test would
	// FAIL if cross-tenant access were ever allowed.
	theirs := &Deployment{
		ID:         "theirs-1",
		Status:     "ready",
		Request:    provisioner.Request{OrgEmail: "other@example.com", SovereignFQDN: "theirs.omani.works"},
		StartedAt:  time.Now(),
		eventsCh:   make(chan provisioner.Event),
		done:       make(chan struct{}),
		OwnerEmail: "other@example.com",
	}
	close(theirs.eventsCh)
	close(theirs.done)
	h.deployments.Store(theirs.ID, theirs)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/deployments?owner=other@example.com", nil)
	r.Header.Set("X-User-Email", "me@example.com")
	h.ListDeployments(w, r)

	// 200 with empty list — never leak existence via response code.
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 (empty list), body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Deployments []map[string]any `json:"deployments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Deployments) != 0 {
		t.Fatalf("got %d deployments, want 0 (cross-tenant ?owner must never leak)", len(resp.Deployments))
	}
}

// TestCreateDeployment_RejectsImplicitSingleRegion (#4706, founder
// 2026-07-03: "the fundamental requirement of 2 region mimicking
// agreement") — a POST with <2 regions and NO explicit bcpTopology is a
// 400 at admission. The floor lives HERE (not in Request.Validate) because
// Validate doubles as the store's legacy-record rehydration path.
func TestCreateDeployment_RejectsImplicitSingleRegion(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	body := map[string]any{
		"orgName":       "Implicit SR",
		"orgEmail":      "ops@implicit.test",
		"sovereignFQDN": "implicit.omani.works",
		"region":        "fsn1",
	}
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(b))
	w := httptest.NewRecorder()
	h.CreateDeployment(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("implicit single-region POST must 400 at admission, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "multi-region") {
		t.Fatalf("rejection must explain the multi-region BCP default, got: %s", w.Body.String())
	}
}

// SOV-810: a create reads the parent's own variables document once, before
// anything is stored, and decides the zone delegation and the Organization
// names from that one read; a read that fails refuses the create.
//
// Every create of this package reads the parent's document (CreateDeployment
// refuses an unwired reader with 503): the parent of these tests has none.
func init() {
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) {
		return upstream.Variables{}, false, nil
	}
}

// parentDocument is the document of a parent in mode mothership that serves
// its own registry.
func parentDocument() upstream.Variables {
	v := upstream.Served("t06.omani.works", upstream.Variables{
		LocalRegistryHost: "registry.t06.omani.works", PathCharts: "openova-io", PathRelease: "openova-io/release",
		PathProviderPacks: "openova-io/provider-packs", PathXpkg: "proxy-xpkg", PathTofuProviders: "openova-io/tofu-providers-2",
		PathNodeArtifacts: "node-artifacts", ProxyProjects: map[string]string{"ghcr.io": "proxy-ghcr"},
		ReleaseChannel: "stable", ReleasePublicKeyB64: upstream.ReleasePublicKeyB64(),
	})
	v.Mode, v.LocalRegistryHost, v.K3sVersion = "mothership", "registry.t07.omani.works", "v1.33.1+k3s1"
	v.MailMode, v.CloudCredentialMode = "local", "supplied"
	return v
}

// readsOf wires the reader of the parent's document for the test: the read
// numbered n (from 1) answers answer(n). It returns the count of reads. The
// reader is restored after every run the test started has ended, so it is
// set before createHandler, whose cleanup waits for those runs.
func readsOf(t *testing.T, answer func(n int32) (upstream.Variables, bool, error)) *atomic.Int32 {
	t.Helper()
	saved := provisioner.OwnVariables
	t.Cleanup(func() { provisioner.OwnVariables = saved })
	reads := &atomic.Int32{}
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) {
		return answer(reads.Add(1))
	}
	return reads
}

// A create whose read of the parent's document fails is answered 503 and
// stores nothing; the same create with the document readable passes, its zone
// delegation and Organization names agree, the stored record keeps no read,
// the run it starts reads nothing more, and a retry of the run reads the
// document again.
func TestACreateWhoseParentDocumentCannotBeReadIsRefused(t *testing.T) {
	reads := readsOf(t, func(n int32) (upstream.Variables, bool, error) {
		if n == 1 {
			return upstream.Variables{}, false, errors.New("the API server does not answer")
		}
		return parentDocument(), true, nil
	})
	h := createHandler(t, &fakePDM{})

	w := createOn(h, createBody("k8s.acme.io"))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"error":"variables-document-unreadable"`) ||
		!strings.Contains(w.Body.String(), "the API server does not answer") {
		t.Fatalf("create with an unreadable document: status=%d body=%s, want 503 variables-document-unreadable naming the cause", w.Code, w.Body.String())
	}
	if n := count(h); n != 0 {
		t.Fatalf("%d deployments stored after the refused create, want none", n)
	}

	dep := createAccepted(t, h, createBody("k8s.acme.io"))
	dep.mu.Lock()
	zone, kept := dep.Request.ZoneDelegation, dep.Request.OwnDoc
	dep.mu.Unlock()
	names := keptOrgNames(dep)
	if !zone.Delegated() || zone.Delegated() != names.Local {
		t.Fatalf("zone delegation %+v and Organization names %+v disagree, want both delegated and local", zone, names)
	}
	if !reflect.DeepEqual(names, local("omani.homes", false)) {
		t.Fatalf("the created deployment keeps %+v, want local names with the pool zone omani.homes", names)
	}
	if kept != nil {
		t.Fatalf("the stored deployment keeps the create's read %+v, want none: a later run reads again", kept)
	}
	if n := reads.Load(); n != 2 {
		t.Fatalf("%d reads after the second create, want 2 (one per create)", n)
	}
	waitForProvisioningRuns(t, h)
	if n := reads.Load(); n != 2 {
		t.Fatalf("%d reads after the create's run, want 2: the run uses the create's read", n)
	}

	if rr, body := postRetryPhase(t, h, dep.ID, "tofu-apply"); rr.Code != http.StatusOK {
		t.Fatalf("retry tofu-apply: status=%d body=%v, want 200", rr.Code, body)
	}
	waitForProvisioningRuns(t, h)
	if n := reads.Load(); n != 3 {
		t.Fatalf("%d reads after the retry, want 3: a retry is a new run and reads again", n)
	}
}

// A parent whose document says it is not a mothership refuses the create with
// 409, names SOVEREIGN_MODE, and stores nothing.
func TestACreateOnAParentThatIsNotAMothershipIsRefused(t *testing.T) {
	readsOf(t, func(int32) (upstream.Variables, bool, error) {
		v := parentDocument()
		v.Mode = "sovereign"
		return v, true, nil
	})
	h := createHandler(t, &fakePDM{})

	w := createOn(h, createBody("k8s.acme.io"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"error":"parent-not-a-mothership"`) ||
		!strings.Contains(w.Body.String(), `SOVEREIGN_MODE is \"sovereign\"`) {
		t.Fatalf("create on a sovereign parent: status=%d body=%s, want 409 parent-not-a-mothership naming SOVEREIGN_MODE", w.Code, w.Body.String())
	}
	if n := count(h); n != 0 {
		t.Fatalf("%d deployments stored after the refused create, want none", n)
	}
}
