package release

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// readersWithReport is readersRec whose reader has the report of the cloud
// controller that reads it.
const readersWithReport = `[{"namespace":"kube-system","secret":"routes","fields":{"access_key":"HW_AK","secret_key":"HW_SK"},` +
	`"report":{"configMap":"kube-system/cc-status","keys":["gateway"],"refusals":["status 401: "]}}]`

// TestOwnKeyRefusedByTheCloudWritesNothing: an own key the cloud rejects is
// found before any bring-up Secret is written; the bootstrap key stays in
// every region, valid, and is not even recorded.
func TestOwnKeyRefusedByTheCloudWritesNothing(t *testing.T) {
	for mode, want := range map[string]string{
		"minted":   "the cloud refuses the own key (a probe with it is rejected): no bring-up Secret is written and the bootstrap key stays valid",
		"supplied": "the cloud huawei refuses the Sovereign's own key at secret/catalyst/cloud/huawei/sovereign",
	} {
		f := newFixture(t, mode)
		f.identity.refuse = map[string]bool{"own-ak": true}
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), want) || f.calls != 0 {
			t.Fatalf("%s: run: %v", mode, err)
		}
		if strings.Contains(strings.Join(*f.log, "|"), "update") || f.store.data[pivot.BootRecordPath("huawei")] != nil {
			t.Fatalf("%s: written: %q, record %v", mode, *f.log, f.store.data[pivot.BootRecordPath("huawei")])
		}
		for _, c := range []*fakeCluster{f.own, f.peer} {
			if c.data[bootPath]["huawei-ak"] != "boot-ak" || c.driversOn() != "boot" {
				t.Fatalf("%s: region %s: %v", mode, c.name, c.data[bootPath])
			}
		}
	}
}

// TestDriversRefuseTheOwnKeyRollBack: the cloud controller of the peer, rolled
// onto the own key, reports the cloud refuses it. The step records the
// refusal, writes the bootstrap key back into every region, waits until the
// drivers run on it again, revokes nothing and ends with the reason. A later
// run with the same own key stops before it writes the own key anywhere; a
// run with another own key goes on.
func TestDriversRefuseTheOwnKeyRollBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	f.status()[pivot.KeyBringUpReaders] = readersWithReport
	f.peer.refusedAK = "own-ak"
	_, err := run(ctx, f.cfg, f.d)
	if !errors.Is(err, rotation.ErrRefused) || errors.Is(err, ops.ErrTransient) ||
		!strings.Contains(err.Error(), "region r2: Secret kube-system/routes and the workloads that read it: CredentialRefused") ||
		!strings.Contains(err.Error(), "status 401: ") ||
		!strings.Contains(err.Error(), "the bootstrap key is written back in every region, the drivers run on it again and it stays valid") {
		t.Fatalf("run: %v", err)
	}
	if f.identity.revoked || strings.Contains(strings.Join(f.identity.calls, ","), "revoke") {
		t.Fatalf("revoked: %v", f.identity.calls)
	}
	for _, c := range []*fakeCluster{f.own, f.peer} {
		if c.data[bootPath]["huawei-ak"] != "boot-ak" || c.driversOn() != "boot" {
			t.Fatalf("region %s after the rollback: %v, drivers on %s", c.name, c.data[bootPath], c.driversOn())
		}
	}
	if !strings.HasPrefix(f.status()[keyRefused], bringUpFP("own-ak", "own-sk")+" ") || f.status()[subKey("credential-revoke")] != "" {
		t.Fatalf("status %v", f.status())
	}
	// The same own key again: no write of it, the same reason, no loop.
	writes := strings.Count(strings.Join(*f.log, "|"), "update")
	_, err = run(ctx, f.cfg, f.d)
	if !errors.Is(err, rotation.ErrRefused) || !strings.Contains(err.Error(), "refused this own key in an earlier run") ||
		strings.Count(strings.Join(*f.log, "|"), "update") != writes {
		t.Fatalf("second run: %v, log %q", err, *f.log)
	}
	// Another own key, which the drivers accept: the hand-over goes on.
	f.store.data["catalyst/cloud/huawei/sovereign"] = map[string]interface{}{"credentials": map[string]interface{}{"access_key": "own2-ak", "secret_key": "own2-sk"}}
	if _, err := run(ctx, f.cfg, f.d); err != nil || !f.identity.revoked {
		t.Fatalf("a run with another own key: %v", err)
	}
	if f.own.data[bootPath]["huawei-ak"] != "own2-ak" || f.peer.data["kube-system/routes"]["HW_AK"] != "own2-ak" {
		t.Fatalf("after the third run: %v %v", f.own.data[bootPath], f.peer.data["kube-system/routes"])
	}
}

func bringUpFP(ak, sk string) string {
	return bringup.Fingerprint(map[string]string{"access_key": ak, "secret_key": sk})
}
