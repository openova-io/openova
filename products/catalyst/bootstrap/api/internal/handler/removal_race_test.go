// A removal that meets a wipe or a retry: whichever began first wins, and the
// record of what still stands at the cloud is never the one that loses.
package handler

import (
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

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const wipeHookName = "wipe-hook"

// wipeHookCloud calls the test in the middle of its destroy, which then leaves a disk.
type wipeHookCloud struct{ s5Fake }

var wipeHook atomic.Pointer[func()]

func (wipeHookCloud) Wipe(context.Context, providers.WipeSpec, func(string)) (*providers.WipeResult, error) {
	(*wipeHook.Load())()
	return &providers.WipeResult{TofuDestroyed: true, DisksLeft: true, Errors: []string{"disk vol-left is left"}, ProviderPurge: map[string][]string{}}, nil
}

func init() {
	providers.RegisterProvider(wipeHookName, wipeHookCloud{s5Fake{name: wipeHookName}})
}

// reapNow reaps the record in the state it has at this moment.
func reapNow(h *Handler, id, reason, tofuWorkDir string) error {
	return h.reapDeployment(judgedNow(h, id, reason), tofuWorkDir)
}

func judgedNow(h *Handler, id, reason string) reapTarget {
	target := reapTarget{ID: id, Reason: reason}
	if v, ok := h.deployments.Load(id); ok {
		dep := v.(*Deployment)
		dep.mu.Lock()
		target.Status, target.FinishedAt = dep.Status, dep.FinishedAt
		dep.mu.Unlock()
	}
	return target
}

func deleteAnswer(h *Handler, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	return w
}

func retriesEnded(t *testing.T, h *Handler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !h.Provisioning.Wait(ctx) {
		t.Error("a retry still runs after a minute")
	}
}

// wantKept wants the row, the record, the kubeconfig and the OpenTofu state.
func wantKept(t *testing.T, h *Handler, st *store.Store, id, root, kubeconfig string) {
	t.Helper()
	if got := kept(h, st, id, root, kubeconfig); got != keptWhole {
		t.Errorf("in memory, record, kubeconfig, working directory: %v, want all kept", got)
	}
}

// The wipe ends with a disk left: only the record says which, and only with the
// record can the wipe be asked again. Before the wipe and after it the removal is served.
func TestDeleteDeployment_RefusedWhileAWipeRuns(t *testing.T) {
	h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b01")
	dep.Request.Provider, dep.Request.Regions[0].Provider = wipeHookName, wipeHookName
	hook := func() {
		if w := deleteAnswer(h, dep.ID); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "a wipe of this deployment is running") {
			t.Errorf("the removal during a wipe answered %d %s, want 409 naming the wipe", w.Code, w.Body)
		}
	}
	wipeHook.Store(&hook)
	if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != http.StatusAccepted {
		t.Fatalf("wipe: %d %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	wantKept(t, h, st, dep.ID, root, kubeconfig)
	if rec, err := st.Load(dep.ID); err != nil || rec.Status != "failed" || !strings.Contains(rec.Error, "vol-left") {
		t.Errorf("stored record: status %q, error %q (%v); want failed with the disk's name", rec.Status, rec.Error, err)
	}
	if w := deleteAnswer(h, dep.ID); w.Code != http.StatusOK {
		t.Errorf("the removal after the wipe answered %d %s", w.Code, w.Body)
	}
}

// The janitor's own destroy of a failed record reads the state in the work folder as a
// wipe does: a removal and a wipe that arrive meanwhile are refused, and the state stays.
// Once the destroy has ended, also by a panic, the removal is served.
func TestDeleteDeployment_RefusedWhileTheJanitorDestroys(t *testing.T) {
	for name, panics := range map[string]bool{"a disk is left": false, "the destroy panics": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b05")
			dep.Request.Provider, dep.Request.Regions[0].Provider = wipeHookName, wipeHookName
			h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) { return true, nil }
			destroys := 0
			hook := func() {
				destroys++
				if w := deleteAnswer(h, dep.ID); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "the clean-up is removing") {
					t.Errorf("the removal during the janitor's destroy answered %d %s, want 409 naming the clean-up", w.Code, w.Body)
				}
				if _, err := os.Stat(filepath.Join(root, dep.ID, "terraform.tfstate")); err != nil {
					t.Errorf("the destroy finds no state to destroy from: %v", err)
				}
				if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != http.StatusConflict {
					t.Errorf("the wipe during the janitor's destroy answered %d %s, want 409", w.Code, w.Body)
				}
				if panics {
					panic("the adapter failed")
				}
			}
			wipeHook.Store(&hook)
			func() {
				defer func() {
					if got := recover(); (got != nil) != panics {
						t.Errorf("the pass ended with the panic %v", got)
					}
				}()
				h.runJanitorPass(root, 24*time.Hour, time.Hour)
			}()
			if destroys != 1 {
				t.Fatalf("the janitor destroyed %d times, want once", destroys)
			}
			wantKept(t, h, st, dep.ID, root, kubeconfig)
			if w := deleteAnswer(h, dep.ID); w.Code != http.StatusOK {
				t.Errorf("the removal after the janitor's destroy answered %d %s", w.Code, w.Body)
			}
		})
	}
}

// The removal and the janitor's destroy begin at the same moment: one of them wins, never both.
func TestDeleteDeployment_AndTheJanitorsDestroyAtOnce(t *testing.T) {
	t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
	for i := range 8 {
		h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b06")
		dep.Request.Provider, dep.Request.Regions[0].Provider = wipeHookName, wipeHookName
		answered := make(chan int, 1)
		h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) {
			go func() { answered <- deleteAnswer(h, dep.ID).Code }()
			time.Sleep(4 * time.Millisecond << i) // up to half a second: in the later rounds the removal can win
			return true, nil
		}
		destroys, code := 0, 0
		hook := func() {
			destroys++
			code = <-answered
			if _, err := os.Stat(filepath.Join(root, dep.ID, "terraform.tfstate")); err != nil {
				t.Errorf("round %d: the destroy finds no state to destroy from: %v", i, err)
			}
		}
		wipeHook.Store(&hook)
		h.runJanitorPass(root, 24*time.Hour, time.Hour)
		if destroys == 0 {
			code = <-answered
		}
		t.Logf("round %d: the removal answered %d, destroys %d", i, code, destroys)
		switch {
		case code == http.StatusConflict && destroys == 1:
			wantKept(t, h, st, dep.ID, root, kubeconfig)
		case code == http.StatusOK && destroys == 0:
		default:
			t.Errorf("round %d: the removal answered %d and the janitor destroyed %d times, want one of the two", i, code, destroys)
		}
	}
}

// The janitor asks the cloud for up to two minutes. A retry accepted meanwhile
// keeps its record and its state, also when the retry has already failed again.
func TestJanitor_KeepsARecordRetriedDuringItsProbe(t *testing.T) {
	for name, wait := range map[string]bool{"the retry runs": false, "the retry failed again": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "")
			h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b02")
			t.Cleanup(func() { retriesEnded(t, h) })
			h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) {
				w := httptest.NewRecorder()
				h.retryPhase0(w, dep, "tofu-apply")
				if w.Code != http.StatusOK {
					t.Errorf("the retry answered %d %s", w.Code, w.Body)
				}
				if wait {
					retriesEnded(t, h)
				}
				return false, nil
			}
			h.runJanitorPass(root, 24*time.Hour, time.Hour)
			retriesEnded(t, h)
			wantKept(t, h, st, dep.ID, root, kubeconfig)
		})
	}
}

// Every reap reads the record again before it removes anything.
func TestReap_RefusesARecordThatMovedSinceItWasJudged(t *testing.T) {
	moves := map[string]func(dep *Deployment){
		"a retry began":        func(dep *Deployment) { dep.Status, dep.FinishedAt = "provisioning", time.Time{} },
		"a retry failed again": func(dep *Deployment) { dep.FinishedAt = time.Now() },
		"a wipe runs":          func(dep *Deployment) { dep.wipeInFlight = true },
	}
	for _, reason := range []string{"failed-too-long", "wiped-bookkeeping", "ghost-record-infra-gone"} {
		for name, move := range moves {
			t.Run(reason+": "+name, func(t *testing.T) {
				h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b03")
				target := judgedNow(h, dep.ID, reason)
				dep.mu.Lock()
				move(dep)
				dep.mu.Unlock()
				if err := h.reapDeployment(target, root); err == nil {
					t.Error("the reap reported success")
				}
				wantKept(t, h, st, dep.ID, root, kubeconfig)
			})
		}
	}
}

// The state is asked again in the hold that drops the row: what began after the
// first look (here while the key's fingerprint was written) keeps the record.
func TestEndHold_IsRefusedOnceTheRecordMoved(t *testing.T) {
	h, dep, _ := heldDeployment(t)
	target := judgedNow(h, dep.ID, "")
	dep.mu.Lock()
	dep.Status, dep.wipeInFlight = "wiping", true
	dep.mu.Unlock()
	if !errors.Is(target.endHold(h, dep), errMoved) || !holdsRecord(h, dep) {
		t.Error("the row was dropped under a wipe that had begun")
	}
	dep.mu.Lock()
	dep.Status, dep.wipeInFlight = target.Status, false
	dep.mu.Unlock()
	if err := target.endHold(h, dep); err != nil || holdsRecord(h, dep) {
		t.Error("the row of an unchanged record was not dropped")
	}
}

// A retry or a wipe that found the deployment before its removal starts nothing after it.
func TestARemovedDeploymentIsNeitherRetriedNorWiped(t *testing.T) {
	h, dep, st, root, _ := diskLeftRecord(t, "0a1b2c3d4e5f6b04")
	if w := deleteAnswer(h, dep.ID); w.Code != http.StatusOK {
		t.Fatalf("the removal answered %d %s", w.Code, w.Body)
	}
	before := len(dep.eventsBuf)
	w := httptest.NewRecorder()
	h.retryPhase0(w, dep, "tofu-apply")
	retriesEnded(t, h)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "removed") {
		t.Errorf("the retry of a removed deployment answered %d %s, want 409", w.Code, w.Body)
	}
	if n := len(dep.eventsBuf); n != before {
		t.Errorf("the refused retry ran: %d new events", n-before)
	}
	for name, open := range map[string]func() bool{
		"events": func() bool { return isOpen(dep.eventsCh) },
		"done":   func() bool { return isOpen(dep.done) },
	} {
		if open() {
			t.Errorf("the channel %q of the refused retry is still open: a reader waits for ever", name)
		}
	}
	if markWipeAsked(h, dep, func() bool { return false }) == nil {
		t.Error("a wipe may start on a removed deployment")
	}
	if _, err := st.Load(dep.ID); err == nil {
		t.Error("the removed record is on the disk again")
	}
	// The removal took the work folder with the record (SOV-633); a retry or a wipe that began would make it again.
	if _, err := os.Stat(filepath.Join(root, dep.ID)); !os.IsNotExist(err) {
		t.Errorf("the work folder of the removed deployment is there: %v", err)
	}
}

func isOpen[T any](ch chan T) bool {
	select {
	case _, more := <-ch:
		return more
	default:
		return true
	}
}
