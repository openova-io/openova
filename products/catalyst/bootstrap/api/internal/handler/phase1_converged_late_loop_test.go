package handler

import (
	"context"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// lateFixture ends the Phase-1 watch of a two-region install in a timeout. The
// cluster converges only at the third census: no later event tells the parent.
// before changes the fixture ahead of that end.
func lateFixture(t *testing.T, id string, landed bool, before ...func(*gateFixture)) (*gateFixture, *atomic.Int32) {
	t.Helper()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	fx := newGateFixture(t, id, gateHR("bp-cilium", "True", "InstallSucceeded"))
	fx.h.suppressPostHandoverHooks = false
	fx.h.clusterMeshAttemptTimeout = time.Millisecond // each pass of the mesh loop ends at once: never meshed
	fx.h.convergedLateInterval = 20 * time.Millisecond
	fx.h.consoleProbe = func(string) error { return nil }
	fx.h.deployments.Store(id, fx.dep)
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

	for _, change := range before {
		change(fx)
	}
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

// countingCensus replaces the fixture's census; it returns the count of looks.
func countingCensus(look func(n int32) (ready, total int)) (*atomic.Int32, func(*gateFixture)) {
	var n atomic.Int32
	return &n, func(*gateFixture) {
		censusHelmReleases = func(string) (int, int, map[string]bool, error) {
			ready, total := look(n.Add(1))
			return ready, total, map[string]bool{}, nil
		}
	}
}

func lateWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 10 s: %s", what)
		}
	}
}

// A cluster that is not whole is not handed over, however often it is asked.
func TestConvergedLate_HoldsWhileTheClusterIsNotWhole(t *testing.T) {
	for name, look := range map[string]func(int32) (int, int){
		"one release of 66 is not Ready":   func(int32) (int, int) { return 65, 66 },
		"whole only at every second look":  func(n int32) (int, int) { return 66 - int(n%2), 66 },
		"every release Ready, but too few": func(int32) (int, int) { return 30, 30 },
	} {
		t.Run(name, func(t *testing.T) {
			looks, census := countingCensus(look)
			fx, _ := lateFixture(t, "latehold", true, census)
			lateWait(t, "eight looks", func() bool { return looks.Load() >= 8 })
			if status, fired := lateRecord(fx.dep); status != "failed" || fired {
				t.Errorf("status=%q handedOver=%v, want failed and held", status, fired)
			}
		})
	}
}

// The storage gate of the watch (#3971) is asked on this path too.
func TestConvergedLate_HoldsOnEphemeralStorage(t *testing.T) {
	var durable atomic.Bool
	looks, census := countingCensus(func(int32) (int, int) { return 66, 66 })
	fx, _ := lateFixture(t, "latestorage", true, census, func(fx *gateFixture) {
		fx.h.phase1StorageGate = func(context.Context, string) (helmwatch.DefaultStorageClassInfo, error) {
			return helmwatch.DefaultStorageClassInfo{Name: "sc", Provisioner: helmwatch.LocalPathProvisioner, Found: true, Ephemeral: !durable.Load()}, nil
		}
	})
	lateWait(t, "five looks", func() bool { return looks.Load() >= 5 })
	if status, fired := lateRecord(fx.dep); status != "failed" || fired {
		t.Fatalf("status=%q handedOver=%v over ephemeral storage, want failed and held", status, fired)
	}
	durable.Store(true)
	lateWait(t, "the hand-over after the repair", func() bool { _, fired := lateRecord(fx.dep); return fired })
}

// A deleted record ends its loop; nothing asks its cluster or writes it back.
func TestConvergedLate_EndsWithTheDeletedRecord(t *testing.T) {
	looks, census := countingCensus(func(int32) (int, int) { return 40, 66 })
	fx, _ := lateFixture(t, "latedeleted", true, census)
	lateWait(t, "the first look", func() bool { return looks.Load() >= 1 })
	fx.h.deployments.Delete(fx.dep.ID)
	lateWait(t, "the end of the loop", func() bool {
		return !slices.Contains(fx.h.loops.Standing(fx.dep.ID), "converged-late")
	})
}

// A record that is ready but never handed over (a restart during the
// certificate wait) is taken up as well.
func TestConvergedLate_TakesUpAReadyRecordNeverHandedOver(t *testing.T) {
	fx, _ := lateFixture(t, "lateready", false)
	fx.dep.mu.Lock()
	fx.dep.Status, fx.dep.Result.Phase1Outcome = "ready", helmwatch.OutcomeReady
	fx.dep.mu.Unlock()
	fx.dep.crossRegionLanded.Set()
	lateWait(t, "the hand-over", func() bool { _, fired := lateRecord(fx.dep); return fired })
}

// A deletion during the certificate wait wins over the hand-over.
func TestFireHandover_RecordDeletedDuringTheCertificateWait(t *testing.T) {
	fx := newGateFixture(t, "latedelwait")
	fx.h.handoverCertWaitTimeout = 400 * time.Millisecond
	fx.h.deployments.Store(fx.dep.ID, fx.dep)
	time.AfterFunc(100*time.Millisecond, func() { fx.h.deployments.Delete(fx.dep.ID) })
	fx.h.fireHandover(fx.dep)
	if _, fired := lateRecord(fx.dep); fired {
		t.Fatal("a deleted record was handed over")
	}
}

// A wipe that did not finish leaves the record failed over a cluster that may
// still look converged. Neither this process nor a restarted one hands it over.
func TestConvergedLate_AfterAnUnfinishedWipe(t *testing.T) {
	s5Reset(s5A)
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, t.TempDir())
	dep := s5Dep("0a1b2c3d4e5f6a7c", false)
	dep.Status = "failed"
	dep.Result = &provisioner.Result{Phase1Outcome: helmwatch.OutcomeTimeout}
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	h.deployments.Store(dep.ID, dep)
	h.persistDeployment(dep)
	if !convergedLateCandidate(dep) {
		t.Fatal("the record is no candidate before the wipe: this test proves nothing")
	}
	if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
		t.Fatalf("wipe: status %d: %s", w.Code, w.Body.String())
	}
	waitForWipeDone(t, dep, 60*time.Second)
	rec, err := st.Load(dep.ID)
	if err != nil || rec.Status != "failed" {
		t.Fatalf("stored record %q, %v: want failed after a wipe that did not finish", rec.Status, err)
	}
	if convergedLateCandidate(dep) {
		t.Error("this process would hand over a record whose wipe was asked")
	}
	if convergedLateCandidate(fromRecord(rec)) {
		t.Error("a restarted process would hand over a record whose wipe was asked")
	}
}
