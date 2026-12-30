// deployment_handover_import_loops_test.go: the import of the hand-over record starts
// the loop that keeps the links between the regions, with no restart of the process.
package handler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const importLoopsFQDN = "t99.omani.works"

// importLoopsSovereign is the running API of a new two-region Sovereign that has not
// yet received its record. The caller imports the returned record.
func importLoopsSovereign(t *testing.T, id string) (h *Handler, logs *sov340Log, st *store.Store, rec store.Record, dir string) {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", importLoopsFQDN)
	t.Setenv("CATALYST_OTECH_FQDN", importLoopsFQDN)
	dir = t.TempDir()
	child := sov340NewChild(t, id, importLoopsFQDN, dir, dir)
	sov340Stamp(child.dep, true, true)
	sov340Install(t, child)
	h, logs = sov340Handler(t, dir)
	st = retryCallStore(t, h)
	t.Cleanup(func() {
		if v, ok := h.deployments.Load(id); ok {
			sov340Release(t, h, v.(*Deployment))
		}
	})
	sov340WantStanding(t, h, id)
	return h, logs, st, child.dep.toRecord(), dir
}

func TestDeploymentImport_StartsTheLinkLoop(t *testing.T) {
	const id = "importstarts"
	h, logs, _, rec, _ := importLoopsSovereign(t, id)

	importRecord(t, h, rec, "")

	logs.waitFor(t, "clustermesh: reconcile loop converged", "id="+id)
	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	sov340WantStanding(t, h, id, loopClusterMesh)
}

// The second region's login reaches the Sovereign after the record: the loop is
// there already and its next attempt reads the login.
func TestDeploymentImport_WaitsForTheSecondRegionsLogin(t *testing.T) {
	const id = "importlatelogin"
	h, logs, _, rec, dir := importLoopsSovereign(t, id)
	peerKey := regionKeyFromSpec(rec.Request.ToProvisionerRequest().Regions[1], 1)
	login := filepath.Join(dir, id+"-"+peerKey+".yaml")
	if err := os.Remove(login); err != nil {
		t.Fatalf("the login must not be there yet: %v", err)
	}

	importRecord(t, h, rec, "")
	logs.waitFor(t, "region slot failed before fan-out", "id="+id, "kubeconfig path empty")
	logs.waitFor(t, "orchestrator completed", "id="+id, "fullyMeshed=0")
	sov340WantStanding(t, h, id, loopClusterMesh)
	if n := logs.count("reconcile loop converged"); n != 0 {
		t.Fatal("the loop converged without the second region's login")
	}

	if got := writeFakeKubeconfig(t, dir, id, peerKey); got != login {
		t.Fatalf("login written to %s, want %s", got, login)
	}
	logs.waitFor(t, "clustermesh: reconcile loop converged", "id="+id)
	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	sov340WantStanding(t, h, id, loopClusterMesh)
}

// A record that arrives again starts no second loop, and the standing loop works on
// the record that came last: what it saves is never the former one.
func TestDeploymentImport_TwiceStartsOneLoop(t *testing.T) {
	const id = "importtwice"
	h, logs, st, rec, _ := importLoopsSovereign(t, id)

	importRecord(t, h, rec, "")
	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	first := sov340Restored(t, h, id)

	again := rec
	again.OwnerEmail = "second@" + importLoopsFQDN
	importRecord(t, h, again, "")
	logs.waitFor(t, "establish loop already active", "id="+id)

	sov340WantStanding(t, h, id, loopClusterMesh)
	if n := logs.count("steady-state heal phase started", "id="+id); n != 1 {
		t.Fatalf("%d loops reached the heal phase, want 1", n)
	}
	if sov340Restored(t, h, id) != first {
		t.Fatal("the second import put another object beside the one the loop holds")
	}
	h.persistDeployment(first) // what the loop does with each of its events
	saved, err := st.Load(id)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if saved.OwnerEmail != again.OwnerEmail {
		t.Fatalf("the loop's save wrote the former record back: owner %q, want %q", saved.OwnerEmail, again.OwnerEmail)
	}
}

// An object that was only synthesised from the environment is no record: the import
// replaces it, and the loop starts on the record.
func TestDeploymentImport_ReplacesASynthesisedObject(t *testing.T) {
	const id = "importsynth"
	h, logs, _, rec, _ := importLoopsSovereign(t, id)
	synth := fromRecord(store.Record{ID: id, Status: "ready"})
	synth.StartedAt = time.Time{}
	h.deployments.Store(id, synth)

	importRecord(t, h, rec, "")

	logs.waitFor(t, "steady-state heal phase started", "id="+id)
	if got := sov340Restored(t, h, id); got == synth || len(got.Request.Regions) != 2 {
		t.Fatalf("the import kept the synthesised object (%d regions)", len(got.Request.Regions))
	}
}
