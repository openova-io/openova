// A record that was removed stays removed: no writer that still holds the
// deployment brings its file back, so the next start does not list it again.
package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const heldID = "held00000000cafe"

// heldDeployment is a saved deployment whose installation ended, with its console not yet answering.
func heldDeployment(t *testing.T) (*Handler, *Deployment, string) {
	t.Helper()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", t.TempDir())
	h, dir := makeStoreHandler(t)
	h.kubeconfigsDir = t.TempDir()
	dep := newDepForDelete(heldID, "ready", "", nil)
	dep.Result = &provisioner.Result{ConsoleDegraded: true}
	h.deployments.Store(dep.ID, dep)
	h.persistDeployment(dep)
	if !recordOnDisk(t, dir) {
		t.Fatal("the record of a held deployment was not saved")
	}
	return h, dep, dir
}

func recordOnDisk(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, heldID+".json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func deleteHeld(h *Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+heldID, nil))
	return w
}

// wantStaysRemoved also starts a second handler on the same directory, as a restart does.
func wantStaysRemoved(t *testing.T, dir string) {
	t.Helper()
	if recordOnDisk(t, dir) {
		t.Error("the removed record is on the disk again")
	}
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, back := NewWithStore(silentLogger(), &fakePDM{}, st).deployments.Load(heldID); back {
		t.Error("the removed deployment is in the list again after a restart")
	}
}

// The console check begins before the removal and ends after it.
func TestDeleteDeployment_StaysRemovedWhenABackgroundCheckEnds(t *testing.T) {
	h, dep, dir := heldDeployment(t)
	h.consoleProbe = func(string) error {
		if w := deleteHeld(h); w.Code != http.StatusOK {
			t.Errorf("the removal answered %d: %s", w.Code, w.Body.String())
		}
		return nil
	}
	h.runConsoleReachabilityReprobe(dep)
	wantStaysRemoved(t, dir)
}

// Each writer holds the deployment from before its removal.
func TestDeleteDeployment_NoWriterBringsTheRecordBack(t *testing.T) {
	writers := map[string]func(h *Handler, dep *Deployment){
		"an event":          func(h *Handler, dep *Deployment) { h.emitWatchEvent(dep, provisioner.Event{Phase: "component"}) },
		"the Phase-1 state": func(h *Handler, dep *Deployment) { h.setPhase1Substate(dep, "watching") },
		"the held record": func(h *Handler, dep *Deployment) {
			updateHeld(h, dep, func(cur *Deployment) { cur.Error = "late" })
		},
		"a retry call": func(h *Handler, dep *Deployment) {
			RecordRetryCall(h, dep, "", retrycall.RouteNetworkRegistry, "late", httptest.NewRequest(http.MethodPost, "/", nil))
		},
		"the wipe mark": func(h *Handler, dep *Deployment) {
			if markWipeAsked(h, dep, func() bool { return false }) == nil {
				t.Error("a wipe mark that is not on the disk was reported as saved")
			}
		},
		"the reservation release": func(h *Handler, dep *Deployment) { h.releaseOrphanedReservation(dep.ID, "omani.works", "held") },
		"the release token": func(h *Handler, dep *Deployment) {
			if _, err := mintReleaseToken(h, dep.ID); err == nil {
				t.Error("a release token was minted for a removed deployment")
			}
		},
		"the key comparison": func(h *Handler, dep *Deployment) {
			if Custody(h).CompareKeys(dep.ID) == nil {
				t.Error("a comparison that was not saved was reported as saved")
			}
		},
		"the terminal state": func(h *Handler, dep *Deployment) { h.persistDeployment(dep) },
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			h, dep, dir := heldDeployment(t)
			if w := deleteHeld(h); w.Code != http.StatusOK {
				t.Fatalf("the removal answered %d: %s", w.Code, w.Body.String())
			}
			write(h, dep)
			wantStaysRemoved(t, dir)
		})
	}
}

// Writers that never pause, against both ways a record is removed.
func TestRemovedRecordStaysRemovedUnderConcurrentWriters(t *testing.T) {
	removals := map[string]func(t *testing.T, h *Handler){
		"the delete route": func(t *testing.T, h *Handler) {
			if w := deleteHeld(h); w.Code != http.StatusOK {
				t.Errorf("the removal answered %d: %s", w.Code, w.Body.String())
			}
		},
		"the janitor": func(t *testing.T, h *Handler) {
			if err := reapNow(h, heldID, "wiped-bookkeeping", t.TempDir()); err != nil {
				t.Error(err)
			}
		},
	}
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			h, dep, dir := heldDeployment(t)
			stop := make(chan struct{})
			var wg, started sync.WaitGroup
			for range 4 {
				started.Add(1)
				wg.Go(func() {
					h.persistDeployment(dep)
					started.Done()
					for {
						select {
						case <-stop:
							return
						default:
							h.persistDeployment(dep)
						}
					}
				})
			}
			started.Wait()
			remove(t, h)
			time.Sleep(20 * time.Millisecond) // the writers go on after the removal
			close(stop)
			wg.Wait()
			wantStaysRemoved(t, dir)
		})
	}
}

// A new installation under the name, and even under the id, of a removed one is
// saved; a writer of the removed one does not overwrite it.
func TestDeleteDeployment_ANewInstallationOfTheSameNameIsSaved(t *testing.T) {
	h, old, dir := heldDeployment(t)
	if w := deleteHeld(h); w.Code != http.StatusOK {
		t.Fatalf("the removal answered %d: %s", w.Code, w.Body.String())
	}
	for _, id := range []string{"held00000000beef", heldID} {
		next := newDepForDelete(id, "ready", "next@example.org", nil)
		next.Request.SovereignFQDN = old.Request.SovereignFQDN
		h.deployments.Store(id, next)
		h.persistDeployment(next)
		h.persistDeployment(old)
		st, err := store.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		if rec, err := st.Load(id); err != nil || rec.OwnerEmail != "next@example.org" {
			t.Errorf("record %s after the new installation: owner %q, err %v", id, rec.OwnerEmail, err)
		}
	}
}

// A release of the child runs when the removal is asked: the removal waits, and
// then finds the tombstone, which it refuses to remove.
func TestDeleteDeployment_WaitsForARunningRelease(t *testing.T) {
	h, dep, dir := heldDeployment(t)
	unlock := lifecycle.LockRelease(heldID)
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- deleteHeld(h) }()
	select {
	case w := <-answered:
		t.Errorf("the removal answered %d while a release ran", w.Code)
		answered <- w
	case <-time.After(100 * time.Millisecond):
	}
	err := Custody(h).Release(heldID, lifecycle.Tombstone(dep.toRecord(), time.Now(), 7, relLineage))
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if w := <-answered; w.Code != http.StatusConflict {
		t.Errorf("the removal of a released child answered %d, want 409", w.Code)
	}
	if !recordOnDisk(t, dir) {
		t.Error("the tombstone is not on the disk")
	}
}
