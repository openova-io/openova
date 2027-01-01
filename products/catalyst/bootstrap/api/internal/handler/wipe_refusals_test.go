// What a wipe refuses before anything is destroyed (CTL-847): the installation
// the program runs on, by every name its record can be asked for, and a second
// removal of one record, in this process, in another one and after a restart.
package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// hookedRecord is diskLeftRecord whose first destroy runs hook; calls counts the destroys.
func hookedRecord(t *testing.T, id string, hook func()) (h *Handler, dep *Deployment, st *store.Store, calls *atomic.Int32) {
	t.Helper()
	h, dep, st, _, _ = diskLeftRecord(t, id)
	dep.Request.Provider, dep.Request.Regions[0].Provider = wipeHookName, wipeHookName
	h.persistDeployment(dep)
	calls = new(atomic.Int32)
	counted := func() {
		if calls.Add(1) == 1 {
			hook()
		}
	}
	wipeHook.Store(&counted)
	return h, dep, st, calls
}

// replica is a second program on the store of st that has read the record of id.
// It starts none of the loops of a restored record.
func replica(t *testing.T, st *store.Store, id string) (*Handler, *Deployment) {
	t.Helper()
	own, err := store.New(st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := own.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.store = own
	dep := fromRecord(rec)
	dep.reapAfter = time.Hour
	dep.Request.Credentials = map[string]string{"token": "fixture-not-a-secret"}
	h.deployments.Store(id, dep)
	return h, dep
}

func recordBytes(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(st.Dir(), id+".json")) //nolint:gosec // a file of the test folder
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func wantReply(t *testing.T, what string, w *httptest.ResponseRecorder, code int, text string) {
	t.Helper()
	if w.Code != code || !strings.Contains(w.Body.String(), text) {
		t.Errorf("%s answered %d %s, want %d with %q", what, w.Code, w.Body, code, text)
	}
}

func TestWipe_RefusesTheInstallationItRunsOn(t *testing.T) {
	const id, name = "0a1b2c3d4e5f7a01", "t20.omani.works"
	type env = map[string]string
	for _, c := range []struct {
		name    string
		env     env
		ask     string // the id in the address, when it is not the record's
		record  string // the id of the record, when it is not id
		shape   func(dep *Deployment)
		allowed bool
	}{
		{name: "its id", env: env{"CATALYST_SELF_DEPLOYMENT_ID": id}},
		{name: "its id in other letters", env: env{"CATALYST_SELF_DEPLOYMENT_ID": id}, ask: strings.ToUpper(id)},
		{name: "a region of it", env: env{"CATALYST_SELF_DEPLOYMENT_ID": id}, ask: id + "-region-b"},
		{name: "its alias, with a record under it", env: env{"SOVEREIGN_FQDN": name}, record: "sovereign-" + name},
		{name: "its alias, without a record", env: env{"SOVEREIGN_FQDN": name}, ask: "sovereign-" + name},
		{name: "a record it took over later", env: env{"SOVEREIGN_FQDN": name}, shape: func(dep *Deployment) {
			at := time.Now().Add(-time.Hour)
			dep.Status, dep.AdoptedAt = "ready", &at
		}},
		{name: "its name in other letters", env: env{"SOVEREIGN_FQDN": "T20.Omani.Works."}},
		{name: "the parent's own record", env: env{"CATALYST_API_PUBLIC_URL": "https://console." + name + "/sovereign"}},
		{name: "a child on the parent", env: env{"CATALYST_API_PUBLIC_URL": "https://console." + name + "/sovereign"}, allowed: true,
			shape: func(dep *Deployment) { dep.Request.SovereignFQDN = "t21.omani.works" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"SOVEREIGN_FQDN", "CATALYST_OTECH_FQDN", "CATALYST_API_PUBLIC_URL", "CATALYST_SELF_DEPLOYMENT_ID"} {
				t.Setenv(k, c.env[k])
			}
			record := id
			if c.record != "" {
				record = c.record
			}
			h, dep, st, calls := hookedRecord(t, record, func() {})
			dep.Request.SovereignFQDN = name
			if c.shape != nil {
				c.shape(dep)
			}
			h.persistDeployment(dep)
			before, status := recordBytes(t, st, record), dep.Status

			ask := record
			if c.ask != "" {
				ask = c.ask
			}
			r := chi.NewRouter()
			r.Post("/api/v1/deployments/{id}/wipe", h.WipeDeployment)
			req := adminRequest(http.MethodPost, "/api/v1/deployments/"+ask+"/wipe?force=true", bytes.NewBufferString(hetznerWipeBody))
			req.Header.Set("X-Confirm-Sovereign-FQDN", dep.Request.SovereignFQDN) // confirmed and forced all the same
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if c.allowed {
				wantReply(t, "the wipe of a child", w, http.StatusAccepted, "")
				waitForWipeDone(t, dep, time.Minute)
				return
			}
			wantReply(t, "the wipe", w, http.StatusUnprocessableEntity, "the installation you are signed in to")
			time.Sleep(50 * time.Millisecond) // a wipe that had begun would show by now
			dep.mu.Lock()
			defer dep.mu.Unlock()
			if calls.Load() != 0 || dep.wipeInFlight || dep.Status != status || recordBytes(t, st, record) != before {
				t.Errorf("destroys %d, in flight %v, status %q: want nothing changed, in memory and on the disk", calls.Load(), dep.wipeInFlight, dep.Status)
			}
		})
	}
}

// While a wipe runs, nothing else removes the record: not a second wipe, a delete
// or a reap, here or in another process. When it is over the next wipe is accepted.
func TestWipe_RunsOnceForARecord(t *testing.T) {
	const id = "0a1b2c3d4e5f7a02"
	var h, other *Handler
	var st *store.Store
	h, dep, st, calls := hookedRecord(t, id, func() {
		rec, err := st.Load(id)
		if err != nil || rec.Removal == nil || rec.Removal.By != removal.ByWipe || rec.Removal.Since.IsZero() {
			t.Errorf("the record during a wipe: %+v (%v), want who removes it and since when", rec.Removal, err)
		}
		wantReply(t, "a second wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusConflict, "wipe already in progress for this deployment")
		wantReply(t, "a wipe in another process", callWipeDeployment(other, id, "", hetznerWipeBody), http.StatusConflict, "a wipe of this deployment is running, since")
		wantReply(t, "a delete in another process", deleteAnswer(other, id), http.StatusConflict, "a wipe of this deployment is running, since")
		if err := reapNow(other, id, "wiped-bookkeeping", t.TempDir()); !errors.Is(err, removal.ErrRuns) {
			t.Errorf("a reap in another process: %v, want ErrRuns", err)
		}
		if _, err := st.Load(id); err != nil {
			t.Errorf("the record is gone during its wipe: %v", err)
		}
	})
	other, second := replica(t, st, id)
	wantReply(t, "the first wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusAccepted, "")
	waitForWipeDone(t, dep, time.Minute)
	if calls.Load() != 1 {
		t.Errorf("%d destroys, want one", calls.Load())
	}
	if rec, err := st.Load(id); err != nil || rec.Removal != nil || rec.Status != "failed" {
		t.Errorf("the record after the wipe: %+v (%v), want failed and nobody removing it", rec, err)
	}

	wantReply(t, "the next wipe, in the other process", callWipeDeployment(other, id, "", hetznerWipeBody), http.StatusAccepted, "")
	waitForWipeDone(t, second, time.Minute)
	if calls.Load() != 2 {
		t.Errorf("%d destroys after the second wipe, want two", calls.Load())
	}
}

// Without a store the process is the only one that knows of its removals.
func TestWipe_RunsOnceWithoutAStore(t *testing.T) {
	const id = "0a1b2c3d4e5f7a08"
	var h *Handler
	h, dep, _, calls := hookedRecord(t, id, func() {
		wantReply(t, "a second wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusConflict, "a wipe of this deployment is running, since")
	})
	h.store = nil
	wantReply(t, "the first wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusAccepted, "")
	waitForWipeDone(t, dep, time.Minute)
	if calls.Load() != 1 {
		t.Errorf("%d destroys, want one", calls.Load())
	}
}

// After a restart the record still says that a wipe runs. Whether it does is
// answered by who holds its removal.
func TestWipe_AfterARestart(t *testing.T) {
	const id = "0a1b2c3d4e5f7a03"
	_, dep, st, calls := hookedRecord(t, id, func() {})
	rec := dep.toRecord()
	rec.Status, rec.Removal = "wiping", &store.Removal{By: removal.ByWipe, Since: time.Now().Add(-time.Hour)}
	if err := st.Save(rec); err != nil {
		t.Fatal(err)
	}
	h, restarted := replica(t, st, id)
	before := recordBytes(t, st, id)

	release, err := removal.Lock(st, id) // the first process still removes it
	if err != nil {
		t.Fatal(err)
	}
	wantReply(t, "a wipe while the first process still removes", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusConflict, "a wipe of this deployment is running, since")
	if calls.Load() != 0 || recordBytes(t, st, id) != before {
		t.Errorf("%d destroys, or the record changed: want nothing done", calls.Load())
	}
	release()
	wantReply(t, "a wipe once the first process ended", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusAccepted, "")
	waitForWipeDone(t, restarted, time.Minute)
	if calls.Load() != 1 {
		t.Errorf("%d destroys, want one", calls.Load())
	}
}

// Another process ended the deployment: what this one still knows of it starts nothing.
func TestWipe_RefusedForARecordEndedElsewhere(t *testing.T) {
	for _, status := range []string{"wiped", store.StatusReleased} {
		t.Run(status, func(t *testing.T) {
			const id = "0a1b2c3d4e5f7a04"
			h, dep, st, calls := hookedRecord(t, id, func() {})
			_, ended := replica(t, st, id)
			ended.Status = status
			if err := st.Save(ended.toRecord()); err != nil {
				t.Fatal(err)
			}
			before := recordBytes(t, st, id)
			wantReply(t, "the wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusConflict, "another process has ended this deployment")
			if dep.Status != "failed" || dep.wipeInFlight || calls.Load() != 0 || recordBytes(t, st, id) != before {
				t.Errorf("status %q, in flight %v, %d destroys: want nothing changed", dep.Status, dep.wipeInFlight, calls.Load())
			}
		})
	}
}

// The lock beside the record cannot be asked, so nobody knows whether a removal runs.
func TestWipe_RefusedWhenNobodyCanTellWhetherOneRuns(t *testing.T) {
	const id = "0a1b2c3d4e5f7a05"
	h, dep, st, calls := hookedRecord(t, id, func() {})
	if err := os.Mkdir(filepath.Join(st.Dir(), "."+id+".removal"), 0o700); err != nil {
		t.Fatal(err)
	}
	wantReply(t, "the wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusInternalServerError, "nothing was destroyed")
	if w := deleteAnswer(h, id); w.Code == http.StatusOK {
		t.Errorf("the delete answered %d %s", w.Code, w.Body)
	}
	if dep.Status != "failed" || dep.wipeInFlight || calls.Load() != 0 || !holdsRecord(h, dep) {
		t.Errorf("status %q, in flight %v, %d destroys: want nothing changed", dep.Status, dep.wipeInFlight, calls.Load())
	}
}

// A removal that the record cannot say is not begun, and the next one may be.
func TestWipe_RefusedWhenTheRecordCannotBeSaved(t *testing.T) {
	const id = "0a1b2c3d4e5f7a09"
	h, dep, st, calls := hookedRecord(t, id, func() {})
	path := filepath.Join(st.Dir(), id+".json")
	aside := filepath.Join(t.TempDir(), "record") // put back as it was: a record that is gone was removed by another process
	if err := errors.Join(os.Rename(path, aside), os.MkdirAll(filepath.Join(path, "in the way"), 0o700)); err != nil {
		t.Fatal(err)
	}
	wantReply(t, "the wipe", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusInternalServerError, "nothing was destroyed")
	dep.mu.Lock()
	if dep.Status != "failed" || dep.wipeInFlight || dep.removal != nil || calls.Load() != 0 {
		t.Errorf("status %q, in flight %v, %d destroys: want nothing changed", dep.Status, dep.wipeInFlight, calls.Load())
	}
	dep.mu.Unlock()
	if err := errors.Join(os.RemoveAll(path), os.Rename(aside, path)); err != nil {
		t.Fatal(err)
	}
	wantReply(t, "the wipe once it can", callWipeDeployment(h, id, "", hetznerWipeBody), http.StatusAccepted, "")
	waitForWipeDone(t, dep, time.Minute)
}

// While the clean-up removes at the cloud what a failed deployment left, the
// record says so and a delete and a wipe are refused with that reason: one removal.
func TestCleanUp_IsTheOnlyRemovalWhileItRuns(t *testing.T) {
	for name, fails := range map[string]error{"it ends well": nil, "it fails": errors.New("the cloud did not answer")} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			const id, reason = "0a1b2c3d4e5f7a06", "the clean-up is removing from the cloud what this deployment left, since"
			h, dep, st, root, kubeconfig := diskLeftRecord(t, id)
			dep.disksLeft = true
			other, _ := replica(t, st, id)
			h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) { return false, nil }
			destroys := 0
			h.janitorFailedDestroy = func(context.Context, *Deployment, string) error {
				destroys++
				rec, err := st.Load(id)
				if err != nil || rec.Removal == nil || rec.Removal.By != removal.ByCleanUp {
					t.Errorf("the record during the clean-up: %+v (%v), want that the clean-up removes it", rec.Removal, err)
				}
				if dep.State()["removal"] == nil {
					t.Error("the answer about the deployment does not say that it is being removed")
				}
				for who, at := range map[string]*Handler{"this process": h, "another process": other} {
					wantReply(t, "a delete in "+who, deleteAnswer(at, id), http.StatusConflict, reason)
					wantReply(t, "a wipe in "+who, callWipeDeployment(at, id, "", hetznerWipeBody), http.StatusConflict, reason)
				}
				wantKept(t, h, st, id, root, kubeconfig)
				return fails
			}
			h.runJanitorPass(root, 24*time.Hour, time.Hour)
			if destroys != 1 {
				t.Errorf("%d removals, want one", destroys)
			}
			if fails == nil {
				if got := kept(h, st, id, root, kubeconfig); got != [4]bool{} {
					t.Errorf("after the clean-up there is still: %v", got)
				}
				return
			}
			wantKept(t, h, st, id, root, kubeconfig)
			if rec, err := st.Load(id); err != nil || rec.Removal != nil {
				t.Errorf("the record after the clean-up: %+v (%v), want nobody removing it", rec.Removal, err)
			}
			wantReply(t, "a delete after it", deleteAnswer(h, id), http.StatusOK, "")
		})
	}
}

// The clean-up never destroys the installation it runs on, nor what another process removes.
func TestCleanUp_LeavesTheOwnInstallationAndARunningRemoval(t *testing.T) {
	const id = "0a1b2c3d4e5f7a07"
	for _, name := range []string{"its own installation", "a removal that runs elsewhere"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			h, dep, st, root, kubeconfig := diskLeftRecord(t, id)
			dep.disksLeft = true
			if name == "its own installation" {
				t.Setenv("SOVEREIGN_FQDN", dep.Request.SovereignFQDN)
			} else {
				release, err := removal.Lock(st, id)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) { return false, nil }
			h.janitorFailedDestroy = func(context.Context, *Deployment, string) error {
				t.Error("it was destroyed")
				return nil
			}
			h.runJanitorPass(root, 24*time.Hour, time.Hour)
			wantKept(t, h, st, id, root, kubeconfig)
		})
	}
}
