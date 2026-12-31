package handler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The guards of the late hand-over (docs/adr/0047): who may take a record away
// from it, and what must be on disk before anything is destroyed.

func guardStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := storeDirForBackgroundWriters(t)
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st, dir
}

func markedForWipe(dep *Deployment) bool {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.wipeAskedAt != nil
}

func locked(dep *Deployment, change func()) {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	change()
}

// The certificate wait takes minutes. What happens to the record meanwhile wins.
func TestFireHandover_RecordChangedDuringTheCertificateWait(t *testing.T) {
	earlier := time.Now().Add(-time.Minute).UTC()
	for _, tc := range []struct {
		name   string
		change func(dep *Deployment)
		want   *time.Time
	}{
		{"nothing", func(*Deployment) {}, nil},
		{"retry", func(dep *Deployment) { dep.Status = "provisioning" }, nil},
		{"wipe", func(dep *Deployment) { now := time.Now(); dep.wipeAskedAt = &now }, nil},
		{"handed over", func(dep *Deployment) { dep.Result.HandoverFiredAt = &earlier }, &earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newGateFixture(t, "lateguard", gateHR("bp-cilium", "True", "InstallSucceeded"))
			fx.h.handoverCertWaitTimeout = 400 * time.Millisecond
			fx.h.deployments.Store(fx.dep.ID, fx.dep)
			locked(fx.dep, func() { fx.dep.Status, fx.dep.Result.Phase1Outcome = "ready", helmwatch.OutcomeReady })
			time.AfterFunc(100*time.Millisecond, func() { locked(fx.dep, func() { tc.change(fx.dep) }) })
			fx.h.fireHandover(fx.dep)
			var got *time.Time
			locked(fx.dep, func() { got = fx.dep.Result.HandoverFiredAt })
			if tc.name == "nothing" {
				if got == nil {
					t.Fatal("an unchanged record was not handed over: the other cases prove nothing")
				}
				return
			}
			if got != tc.want {
				t.Fatalf("stamp %v, want %v", got, tc.want)
			}
		})
	}
}

// A refused hand-over is reported as such: the loop goes on, and nothing that
// is meant for a handed-over record runs.
func TestConvergedLateHandOver_ReportsARefusal(t *testing.T) {
	fx := newGateFixture(t, "laterefused", gateHR("bp-cilium", "True", "InstallSucceeded"))
	fx.h.handoverCertWaitTimeout = 400 * time.Millisecond
	fx.h.deployments.Store(fx.dep.ID, fx.dep)
	locked(fx.dep, func() { fx.dep.Status, fx.dep.Result.Phase1Outcome = "failed", helmwatch.OutcomeTimeout })
	time.AfterFunc(100*time.Millisecond, func() {
		locked(fx.dep, func() { now := time.Now(); fx.dep.wipeAskedAt = &now })
	})
	if convergedLateHandOver(fx.h, fx.dep) {
		t.Fatal("a refused hand-over was reported as done")
	}
}

// The late path hands over a record it holds; one that is gone it never does,
// also when it left before the hand-over began.
func TestFireHandoverOf_RecordGoneBeforeItBegins(t *testing.T) {
	fx := newGateFixture(t, "lategone", gateHR("bp-cilium", "True", "InstallSucceeded"))
	locked(fx.dep, func() { fx.dep.Status = "ready" })
	fx.h.deployments.Delete(fx.dep.ID)
	fireHandoverOf(fx.h, fx.dep, true)
	if _, fired := lateRecord(fx.dep); fired {
		t.Fatal("handed over a record that is no longer held")
	}
}

type onLog struct {
	slog.Handler
	msg  string
	then func()
}

func (l onLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == l.msg {
		l.then()
	}
	return nil
}

// Whoever still holds the record must read that it is gone before its file is.
func TestDeleteDeployment_LeavesTheMapBeforeTheFile(t *testing.T) {
	st, dir := guardStore(t)
	h := &Handler{store: st}
	dep := newDepForDelete("dep-order", "failed", "", nil)
	h.deployments.Store(dep.ID, dep)
	// A folder in place of the file makes the removal fail, which is logged.
	if err := os.MkdirAll(filepath.Join(dir, dep.ID+".json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	seen, held := false, false
	var first sync.Once // the line comes again while the removal goes on by itself
	h.log = slog.New(onLog{slog.NewTextHandler(io.Discard, nil), "delete-deployment: store delete failed", func() {
		first.Do(func() { seen, held = true, holdsRecord(h, dep) })
	}})
	routerForDelete(h).ServeHTTP(httptest.NewRecorder(), adminRequest(http.MethodDelete, "/api/v1/deployments/"+dep.ID, nil))
	if !seen || held {
		t.Fatalf("file removal seen %v, record still held at that time %v", seen, held)
	}
	// The removal goes on until the file is gone: let it end with the test.
	if err := os.RemoveAll(filepath.Join(dir, dep.ID+".json")); err != nil {
		t.Fatal(err)
	}
	waitForRegistrations(t)
}

func TestConvergedLate_ATimeoutHandedOverLateHasNoError(t *testing.T) {
	fx, _ := lateFixture(t, "latenoerror", true)
	lateWait(t, "the hand-over", func() bool { _, fired := lateRecord(fx.dep); return fired })
	locked(fx.dep, func() {
		if fx.dep.Error != "" {
			t.Errorf("a ready record says %q", fx.dep.Error)
		}
	})
}

// A record saved before the mark existed says in its error that a wipe began.
func TestFromRecord_AnUnfinishedWipeIsMarked(t *testing.T) {
	for text, want := range map[string]bool{"wipe not complete: run it again: x": false, "Phase 1 watch timed out": true} {
		dep := &Deployment{ID: "old", Status: "failed", Error: text, FinishedAt: time.Now(), Result: &provisioner.Result{Phase1Outcome: helmwatch.OutcomeTimeout}}
		if got := convergedLateCandidate(fromRecord(dep.toRecord())); got != want {
			t.Errorf("%q: candidate %v, want %v", text, got, want)
		}
	}
}

func TestReadyNotHandedOver(t *testing.T) {
	fx := newGateFixture(t, "lateready", gateHR("bp-cilium", "True", "InstallSucceeded"))
	locked(fx.dep, func() { fx.dep.Status = "ready" })
	if !readyNotHandedOver(fx.h, fx.dep) {
		t.Fatal("a ready record without its hand-over is not seen")
	}
	now := time.Now()
	locked(fx.dep, func() { fx.dep.wipeAskedAt = &now })
	if readyNotHandedOver(fx.h, fx.dep) {
		t.Error("a record whose wipe was asked would be handed over")
	}
	locked(fx.dep, func() { fx.dep.wipeAskedAt, fx.dep.AdoptedAt = nil, &now })
	if readyNotHandedOver(fx.h, fx.dep) {
		t.Error("an adopted record would be handed over")
	}
	locked(fx.dep, func() { fx.dep.AdoptedAt = nil })
	fx.h.handoverSigner = nil
	if readyNotHandedOver(fx.h, fx.dep) {
		t.Error("a parent without a signer would try without end")
	}
}

// Three regions asked for, one follower's file here: the third is not judged by
// its absence.
func TestConvergedLateShort_WaitsForEveryKubeconfig(t *testing.T) {
	fx := newGateFixture(t, "latethree", gateHR("bp-cilium", "True", "InstallSucceeded"))
	orig := censusHelmReleases
	t.Cleanup(func() { censusHelmReleases = orig })
	censusHelmReleases = func(string) (int, int, map[string]bool, error) { return 66, 66, map[string]bool{}, nil }
	if short := convergedLateShort(fx.h, fx.dep); short != "" {
		t.Fatalf("two regions of two: %q", short)
	}
	locked(fx.dep, func() { fx.dep.Request.Regions = append(fx.dep.Request.Regions, provisioner.RegionSpec{}) })
	if short := convergedLateShort(fx.h, fx.dep); !strings.Contains(short, "1 of 2 other regions") {
		t.Errorf("two regions of three: %q", short)
	}
}

// A new phase 0 builds the cluster again; the outcome of the old watch must not
// make the record a candidate when the new run fails before its own watch.
func TestRetryPhase0_ClearsTheOldOutcome(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	retryCallStore(t, h)
	dep := makeTimedOutDeployment(t, h, "lateretry", true)
	dep.retries.Start()
	dep.Request.GitopsBranch = "not a branch!" // ends the retry at its validation
	if !convergedLateCandidate(dep) {
		t.Fatal("no candidate before the retry: this test proves nothing")
	}
	if rr, _ := postRetryPhase(t, h, dep.ID, "tofu-apply"); rr.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body.String())
	}
	h.Provisioning.Wait(context.Background())
	if status, _ := lateRecord(dep); status != "failed" {
		t.Fatalf("status %q after a retry that cannot start, want failed", status)
	}
	if convergedLateCandidate(dep) {
		t.Error("the failed retry would be handed over on the old watch's outcome")
	}
}

func TestRetryPhase_RefusedOnceAWipeWasAsked(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	retryCallStore(t, h)
	dep := makeTimedOutDeployment(t, h, "latewiperetry", true)
	now := time.Now()
	dep.wipeAskedAt = &now
	for _, phase := range []string{"tofu-apply", "cilium", "phase1-watch"} {
		rr, body := postRetryPhase(t, h, dep.ID, phase)
		if status, _ := lateRecord(dep); rr.Code != http.StatusConflict || !strings.Contains(body["error"], "run the wipe again") || status != "failed" {
			t.Errorf("%s: %d %q, status %s", phase, rr.Code, body["error"], status)
		}
	}
}

// The janitor destroys a failed record's cloud only while the record is still
// failed and its mark is on disk.
func TestJanitorDestroy_MarksTheRecordFirst(t *testing.T) {
	for _, tc := range []struct {
		name            string
		probing         func(h *Handler, dep *Deployment, dir string)
		destroy, marked bool
	}{
		{"still failed", func(*Handler, *Deployment, string) {}, true, true},
		{"handed over meanwhile", func(_ *Handler, dep *Deployment, _ string) { locked(dep, func() { dep.Status = "ready" }) }, false, false},
		{"wiped meanwhile", func(_ *Handler, dep *Deployment, _ string) { locked(dep, func() { dep.wipeInFlight = true }) }, false, false},
		{"replaced meanwhile", func(h *Handler, dep *Deployment, _ string) { h.deployments.Store(dep.ID, &Deployment{ID: dep.ID}) }, false, false},
		{"mark not saved", func(_ *Handler, _ *Deployment, dir string) { _ = os.RemoveAll(dir) }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			f := makeFailedReapFixture(t, "latejanitor", "failed")
			st, dir := guardStore(t)
			f.h.store = st
			val, _ := f.h.deployments.Load(f.id)
			dep := val.(*Deployment)
			f.h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) {
				tc.probing(f.h, dep, dir)
				return true, nil
			}
			destroyed := false
			f.h.janitorFailedDestroy = func(context.Context, *Deployment, string) error {
				destroyed = true
				if rec, err := st.Load(f.id); err != nil || !markedForWipe(fromRecord(rec)) {
					t.Errorf("destroying without the mark on disk (%v)", err)
				}
				return context.DeadlineExceeded
			}
			f.runPass()
			if destroyed != tc.destroy || markedForWipe(dep) != tc.marked || !f.recordPresent() {
				t.Errorf("destroyed %v, marked %v, record present %v", destroyed, markedForWipe(dep), f.recordPresent())
			}
			// The janitor takes its own mark back on every path, and never that of a wipe a person started.
			if want := tc.name == "wiped meanwhile"; dep.wipeInFlight != want {
				t.Errorf("a wipe in flight after the pass: %v, want %v", dep.wipeInFlight, want)
			}
		})
	}
}

func TestWipe_StopsWhenItsMarkIsNotSaved(t *testing.T) {
	s5Reset()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	st, dir := guardStore(t)
	h := NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, t.TempDir())
	dep := s5Dep("0a1b2c3d4e5f6a7d", false)
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	h.deployments.Store(dep.ID, dep)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody)
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if w.Code != http.StatusInternalServerError || dep.Status != "failed" || dep.wipeInFlight || dep.wipeAskedAt != nil {
		t.Errorf("wipe: %d %s; record %s, in flight %v, marked %v", w.Code, w.Body.String(), dep.Status, dep.wipeInFlight, dep.wipeAskedAt)
	}
}
