package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// AIP-321: the wipe of a deployment through its provider revokes the virtual key this
// Sovereign's model gateway gave the Sovereign wiped, as Destroy does on the fallback; a
// failed revoke is stated in the wipe's outcome and the wipe goes on.
func TestWipeRevokesTheModelKey(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		err           error
	}{
		{"revoked", "https://models.t1.example.org", nil},
		{"the revoke fails", "https://models.t1.example.org", errors.New("the gateway answered 503")},
		{"the offer went off before the wipe", "", nil},
		{"the offer went off and the revoke fails", "", errors.New("the registry moved")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.address)
			var mu sync.Mutex
			var revoked []string
			provisioner.SetModelKeyRevoker(func(_ context.Context, fqdn, deploymentID string) error {
				mu.Lock()
				defer mu.Unlock()
				revoked = append(revoked, fqdn+" "+deploymentID)
				return tc.err
			})
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(nil) })
			setStub5193Result(&providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true})
			t.Cleanup(func() { setStub5193Result(nil) })

			h := NewWithPDM(silentLogger(), &fakePDM{})
			dep := &Deployment{
				ID:        "aip321wipe0001",
				Status:    "failed",
				StartedAt: time.Now().Add(-45 * time.Minute),
				Request: provisioner.Request{
					SovereignFQDN:       "child.t1.example.org",
					DeploymentID:        "aip321wipe0001",
					SovereignDomainMode: "byo",
					Regions:             []provisioner.RegionSpec{{Provider: stub5193ProviderName, CloudRegion: "test"}},
				},
			}
			h.deployments.Store(dep.ID, dep)
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("wipe status=%d, want 202: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)

			mu.Lock()
			got := strings.Join(revoked, "; ")
			mu.Unlock()
			if got != "child.t1.example.org aip321wipe0001" {
				t.Fatalf("the wipe revoked %q, want the key of child.t1.example.org aip321wipe0001 once", got)
			}
			dep.mu.Lock()
			errs := strings.Join(dep.lastWipeReport.Errors, "; ")
			status := dep.Status
			dep.mu.Unlock()
			stated := strings.Contains(errs, "model key revoke: ")
			if tc.err == nil && stated {
				t.Fatalf("a revoked key is stated as failed: %s", errs)
			}
			if tc.err != nil && (!stated || !strings.Contains(errs, tc.err.Error())) {
				t.Fatalf("a failed revoke is not in the wipe's outcome: errors %q", errs)
			}
			if status != "wiped" {
				t.Fatalf("status = %q, want wiped: a failed revoke does not stop the wipe", status)
			}
		})
	}
}
