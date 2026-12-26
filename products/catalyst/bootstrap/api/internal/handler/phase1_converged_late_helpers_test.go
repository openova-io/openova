package handler

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

// The tests of #3319, #5253, #6082 and #7902 ask one look and its verdict. They
// go through these two helpers over the production functions; that the loop
// needs two looks in a row is tested in internal/latehandover.

func (h *Handler) shouldConvergedLateRescue(dep *Deployment) bool {
	_, ok := h.resolvePrimaryKubeconfigPath(dep)
	return ok && convergedLateCandidate(dep)
}

func (h *Handler) runConvergedLateRescue(dep *Deployment) {
	h.deployments.Store(dep.ID, dep)
	if convergedLateShort(h, dep) == "" {
		convergedLateHandOver(h, dep)
	}
}

// The certificate wait of the hand-over takes minutes. A wipe asked meanwhile
// wins: nothing is stamped on the record.
func TestFireHandover_WipeAskedDuringTheCertificateWait(t *testing.T) {
	fx := newGateFixture(t, "latewipewait", gateHR("bp-cilium", "True", "InstallSucceeded"))
	fx.h.handoverCertWaitTimeout = 400 * time.Millisecond
	fx.h.deployments.Store(fx.dep.ID, fx.dep)
	fx.dep.mu.Lock()
	fx.dep.Status, fx.dep.Result.Phase1Outcome = "ready", helmwatch.OutcomeReady
	fx.dep.mu.Unlock()
	time.AfterFunc(100*time.Millisecond, func() {
		now := time.Now()
		fx.dep.mu.Lock()
		fx.dep.wipeAskedAt = &now
		fx.dep.mu.Unlock()
	})
	fx.h.fireHandover(fx.dep)
	if _, fired := lateRecord(fx.dep); fired {
		t.Fatal("handed over although a wipe was asked during the certificate wait")
	}
}

// Between the look and the flip a wipe or a deletion can come: the flip reads
// both again under the lock.
func TestConvergedLateFlip_ReadsTheRecordAgain(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(h *Handler, dep *Deployment)
		want   bool
	}{
		{"nothing changed", func(*Handler, *Deployment) {}, true},
		{"wipe asked", func(_ *Handler, dep *Deployment) { dep.wipeAskedAt = &now }, false},
		{"record deleted", func(h *Handler, dep *Deployment) { h.deployments.Delete(dep.ID) }, false},
		{"record replaced", func(h *Handler, dep *Deployment) { h.deployments.Store(dep.ID, &Deployment{ID: dep.ID}) }, false},
		{"watched again", func(_ *Handler, dep *Deployment) { dep.Status = "phase1-watching" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newGateFixture(t, "lateflip")
			fx.dep.Status, fx.dep.Result.Phase1Outcome = "failed", helmwatch.OutcomeTimeout
			fx.h.deployments.Store(fx.dep.ID, fx.dep)
			tc.change(fx.h, fx.dep)
			if got := convergedLateFlip(fx.h, fx.dep, false, nil); got != tc.want {
				t.Errorf("flipped = %v, want %v (status %q)", got, tc.want, fx.dep.Status)
			}
		})
	}
}
