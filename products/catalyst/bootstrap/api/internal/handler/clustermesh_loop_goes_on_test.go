// clustermesh_loop_goes_on_test.go: the loop that links the regions ends when
// nothing is left to link or the server stops, never for a panic or a time (CTL-622).
package handler

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
)

// panicOnFirstClients makes the first n client look-ups for the record panic.
// Call it after the clients are installed and before a loop starts.
func panicOnFirstClients(t *testing.T, id string, n int32) {
	t.Helper()
	next := loadClusterMeshTestClientFactory()
	var asked atomic.Int32
	setClusterMeshTestClientFactory(func(path string) (kubernetes.Interface, bool) {
		if strings.Contains(path, id) && asked.Add(1) <= n {
			panic("the client is not there")
		}
		return next(path)
	})
	t.Cleanup(func() { setClusterMeshTestClientFactory(next) })
}

// A panic in an attempt ends that attempt: the import of the Sovereign's own
// record still links its regions, with no restart and no second import.
func TestDeploymentImport_FinishesAfterACaughtPanic(t *testing.T) {
	const id = "importpanic"
	h, logs, _, rec, _ := importLoopsSovereign(t, id)
	panicOnFirstClients(t, id, 1)

	importRecord(t, h, rec, "")

	logs.waitFor(t, "panic recovered", "id="+id, "the client is not there")
	logs.waitFor(t, "clustermesh: reconcile loop converged", "id="+id)
	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	sov340WantStanding(t, h, id, loopClusterMesh)
	if n := logs.count("panic recovered"); n != 1 {
		t.Fatalf("%d panics, want 1", n)
	}
}

// Regions that stay unlinked are tried again at the longest pause without an
// end. An attempt that ends as the one before adds no event to the record. Here
// each one fails before its first own line; what a whole pass tells is in
// TestMeshLoop_AnUnlinkedRegionAddsNoRepeats.
func TestMeshLoop_GoesOnAtItsLongestPauseAndSaysItOnce(t *testing.T) {
	const id = "importlongpause"
	h, logs, _, rec, _ := importLoopsSovereign(t, id)
	h.clusterMeshRetryInitialBackoff = 5 * time.Millisecond
	h.clusterMeshRetryMaxBackoff = 10 * time.Millisecond
	next := loadClusterMeshTestClientFactory()
	var linked atomic.Bool
	setClusterMeshTestClientFactory(func(path string) (kubernetes.Interface, bool) {
		if strings.Contains(path, id) && !linked.Load() {
			panic("the client is not there")
		}
		return next(path)
	})
	t.Cleanup(func() { setClusterMeshTestClientFactory(next) })

	importRecord(t, h, rec, "")
	logs.waitFor(t, "retrying at the longest pause", "id="+id, "attempt=12")
	dep := sov340Restored(t, h, id)
	dep.mu.Lock()
	events := len(dep.eventsBuf)
	dep.mu.Unlock()
	logs.waitFor(t, "retrying at the longest pause", "id="+id, "attempt=24")
	dep.mu.Lock()
	after := len(dep.eventsBuf)
	dep.mu.Unlock()
	if after != events {
		t.Errorf("the attempts at the longest pause added %d events, want none", after-events)
	}

	linked.Store(true)
	logs.waitFor(t, "clustermesh: reconcile loop converged", "id="+id)
}

// The stop of the server ends the loop in each of its three waits, and a loop
// that starts after it does not stay.
func TestStandingLoops_EndWithTheServer(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	for _, c := range []struct {
		name, reached string
		before        func(t *testing.T, h *Handler)
		loop          func(h *Handler) func(*Deployment)
	}{
		{"linking", "panic recovered",
			func(t *testing.T, h *Handler) {
				panicOnFirstClients(t, "serverstops", 1000)
				h.clusterMeshRetryInitialBackoff = time.Hour
				h.clusterMeshRetryMaxBackoff = time.Hour
			},
			func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }},
		{"healing", "steady-state heal phase started",
			func(*testing.T, *Handler) {},
			func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }},
		{"startup", "startup reconcile deferred",
			func(t *testing.T, h *Handler) {
				h.kubeconfigsDir = t.TempDir()
				h.clusterMeshStartupRetryInterval = time.Hour
				h.clusterMeshStartupRetryBudget = time.Hour
			},
			func(h *Handler) func(*Deployment) { return h.retryStartupClusterMeshReconcile }},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			child := sov340NewChild(t, "serverstops"+c.name, "t47.omani.works", dir, dir)
			sov340Install(t, child)
			h, logs := sov340Handler(t, dir)
			c.before(t, h)
			if c.name == "startup" {
				child.dep.Result.KubeconfigPath = ""
			}

			done := sov340Go(t, h, child.dep, c.loop(h))
			logs.waitFor(t, c.reached, "id="+child.dep.ID)
			sov340Standing(t, h, child.dep.ID)
			stopLinkLoops(t, h)
			sov340Ended(t, done, "the loop at the server's stop")
			sov340WantStanding(t, h, child.dep.ID)

			sov340Ended(t, sov340Go(t, h, child.dep, c.loop(h)), "a loop started after the server's stop")
		})
	}
}

func sov340Standing(t *testing.T, h *Handler, id string) {
	t.Helper()
	if got := h.standingLoops(id); len(got) != 1 {
		t.Fatalf("standingLoops(%s) = %v, want one loop", id, got)
	}
}

// An import that repeats writes the record's result while other goroutines ask
// for the deployment's address. The race detector is the judge.
func TestDeploymentFQDN_ReadsUnderTheRecordsLock(t *testing.T) {
	const id = "fqdnlocked"
	_, _, _, rec, _ := importLoopsSovereign(t, id)
	dep := fromRecord(rec)
	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		for range 200 {
			takeOverRecord(dep, rec)
		}
	}()
	go func() {
		defer both.Done()
		for range 200 {
			if got := deploymentFQDN(dep); got != importLoopsFQDN {
				t.Errorf("deploymentFQDN = %q, want %q", got, importLoopsFQDN)
				return
			}
		}
	}()
	both.Wait()
}
