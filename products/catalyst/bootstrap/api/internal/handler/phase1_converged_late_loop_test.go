package handler

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

// lateFixture ends the Phase-1 watch of a two-region install in a timeout. The
// cluster converges only at the third census: no later event tells the parent.
func lateFixture(t *testing.T, id string, landed bool) (*gateFixture, *atomic.Int32) {
	t.Helper()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	fx := newGateFixture(t, id, gateHR("bp-cilium", "True", "InstallSucceeded"))
	fx.h.suppressPostHandoverHooks = false
	fx.h.clusterMeshRetryBudget = time.Millisecond
	fx.h.convergedLateInterval = 20 * time.Millisecond
	fx.h.consoleProbe = func(string) error { return nil }
	if landed {
		fx.dep.crossRegionLanded.Set()
	}

	var asked atomic.Int32
	orig := censusHelmReleases
	censusHelmReleases = func(string) (int, int, map[string]bool, error) {
		if asked.Add(1) < 3 {
			return 40, 66, map[string]bool{}, nil
		}
		return 66, 66, map[string]bool{}, nil
	}
	t.Cleanup(func() {
		// Release the loops the way a wipe does, then give the seam back.
		fx.dep.mu.Lock()
		fx.dep.Status = "wiped"
		fx.dep.mu.Unlock()
		for end := time.Now().Add(15 * time.Second); len(fx.h.loops.Standing(id)) > 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			fx.h.loops.Wake(id)
		}
		censusHelmReleases = orig
	})

	fx.h.markPhase1Done(fx.dep, map[string]string{
		"cilium":            helmwatch.StateInstalled,
		"catalyst-platform": helmwatch.StateInstalling,
	}, helmwatch.OutcomeTimeout)
	return fx, &asked
}

func lateRecord(dep *Deployment) (status string, handedOver bool) {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.Status, dep.Result.HandoverFiredAt != nil
}

// An install that converges after its budget reaches its hand-over while the
// same process of the parent runs.
func TestConvergedLate_HandsOverWithoutARestart(t *testing.T) {
	fx, asked := lateFixture(t, "lateloop", true)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if status, fired := lateRecord(fx.dep); status == "ready" && fired {
			return
		}
	}
	status, fired := lateRecord(fx.dep)
	t.Fatalf("status=%q handedOver=%v after %d looks at the cluster, want ready and handed over", status, fired, asked.Load())
}

// The hand-over ends the parent's link loop: without the link it must wait.
func TestConvergedLate_WaitsForTheLinkBetweenTheRegions(t *testing.T) {
	fx, asked := lateFixture(t, "latelink", false)
	time.Sleep(300 * time.Millisecond)
	if status, fired := lateRecord(fx.dep); status != "failed" || fired || asked.Load() != 0 {
		t.Fatalf("status=%q handedOver=%v looks=%d, want failed and no look before the link stands", status, fired, asked.Load())
	}
	fx.dep.crossRegionLanded.Set()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if status, fired := lateRecord(fx.dep); status == "ready" && fired {
			return
		}
	}
	t.Fatal("no hand-over after the link landed")
}
