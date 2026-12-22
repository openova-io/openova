package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// lateNameServer is a DelegationProbe that waits until the returned function is
// called, with a deadline of 100 ms for the delegation.
func lateNameServer(t *testing.T) (answer func()) {
	t.Helper()
	ready := make(chan struct{})
	probe, limit := provisioner.DelegationProbe, provisioner.DelegationDeadline
	provisioner.DelegationDeadline = 100 * time.Millisecond
	provisioner.DelegationProbe = func(ctx context.Context, _, _, _ string) error {
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return errors.New("no answer")
		}
	}
	t.Cleanup(func() { provisioner.DelegationProbe, provisioner.DelegationDeadline = probe, limit })
	return func() { close(ready) }
}

// owedDelegation is a held deployment with a delegation decided and not written.
func owedDelegation(t *testing.T, id, fqdn, status string) (*Handler, *Deployment, *delegationZoneClient) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	client := &delegationZoneClient{hosted: map[string]bool{"zone.test.": true}}
	h.SetPowerDNSZoneClient(client)
	dep := delegatedDeployment(id, fqdn, "byo", provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated})
	dep.Status, dep.eventsCh, dep.done = status, make(chan provisioner.Event, 256), make(chan struct{})
	h.deployments.Store(id, dep)
	t.Cleanup(func() { provisioner.StopDelegation(fqdn) })
	return h, dep, client
}

// within waits at most 5 s for ok.
func within(ok func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return false
}

func errorOf(dep *Deployment) string {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.Error
}

// The watch of the kit runs longer than the deadline: the delegation is still
// there when the name servers answer, and is written.
func TestDelegationOutlivesItsDeadlineWhileTheDeploymentIsInstalled(t *testing.T) {
	answer := lateNameServer(t)
	h, dep, client := owedDelegation(t, "late0000inst0000", "late.zone.test", "phase1-watching")
	startDelegation(h, dep, dep.Result)
	time.Sleep(600 * time.Millisecond)
	answer()
	if !within(func() bool { return len(client.calls()) == 1 }) {
		t.Fatal("no delegation was written after the name servers answered: the parent gave up while the deployment was being installed")
	}
	if got := errorOf(dep); got != "" {
		t.Fatalf("the error of the deployment is %q, want none", got)
	}
}

// A deployment that is no longer being installed keeps, held and stored, its
// own error and why its zone was not delegated.
func TestDelegationThatStoppedLeavesItsReasonOnTheDeployment(t *testing.T) {
	lateNameServer(t)
	h, dep, _ := owedDelegation(t, "stop0000fail0000", "stop.zone.test", "failed")
	dep.Error = "the watch ended"
	startDelegation(h, dep, dep.Result)
	want := "the watch ended | the delegation of stop.zone.test"
	if !within(func() bool { return strings.HasPrefix(errorOf(dep), want) }) {
		t.Fatalf("the error of the deployment is %q, want it to start with %q", errorOf(dep), want)
	}
	if !within(func() bool {
		rec, err := h.store.Load(dep.ID)
		return err == nil && strings.Contains(rec.Error, "a retry of the deployment starts the delegation again")
	}) {
		t.Fatal("the stored record does not say why the delegation stopped")
	}
}

// A record that was deleted meanwhile is not written back by its delegation.
func TestDelegationThatStoppedDoesNotBringADeletedRecordBack(t *testing.T) {
	lateNameServer(t)
	h, dep, _ := owedDelegation(t, "gone0000gone0000", "gone.zone.test", "phase1-watching")
	h.deployments.Delete(dep.ID)
	startDelegation(h, dep, dep.Result)
	time.Sleep(600 * time.Millisecond)
	if rec, err := h.store.Load(dep.ID); err == nil {
		t.Fatalf("the deleted record was stored again: %+v", rec)
	}
}

// The late kubeconfig that starts the watch again starts the delegation that
// stopped after the first watch had ended.
func TestALateKubeconfigTakesUpTheDelegationThatStopped(t *testing.T) {
	answer := lateNameServer(t)
	answer()
	h, _, id, bearer := makePutFixture(t, "failed")
	h.dynamicFactory = fakeDynamicFactoryFromObjects(makeReadyHR("bp-cilium"))
	h.phase1WatchTimeout = 3 * time.Second
	client := &delegationZoneClient{hosted: map[string]bool{"zone.test.": true}}
	h.SetPowerDNSZoneClient(client)
	val, _ := h.deployments.Load(id)
	dep := val.(*Deployment)
	owed := delegatedDeployment(id, "again.zone.test", "byo", provisioner.ZoneDelegation{Decision: provisioner.ZoneDelegated})
	finished := time.Now().UTC()
	dep.mu.Lock()
	dep.phase1Started = true
	dep.Request.ZoneDelegation = owed.Request.ZoneDelegation
	dep.Result.SovereignFQDN, dep.Result.NameServers = "again.zone.test", owed.Result.NameServers
	dep.Result.Phase1Outcome, dep.Result.Phase1FinishedAt = helmwatch.OutcomeKubeconfigMissing, &finished
	close(dep.eventsCh)
	close(dep.done)
	dep.mu.Unlock()
	t.Cleanup(func() { provisioner.StopDelegation("again.zone.test") })

	w := httptest.NewRecorder()
	h.PutKubeconfig(w, putReq(t, id, bearer, []byte("fake-kubeconfig: yaml")))
	if w.Code != http.StatusNoContent {
		t.Fatalf("PUT status %d: %s", w.Code, w.Body.String())
	}
	if !within(func() bool { return len(client.calls()) == 1 }) {
		t.Error("the watch started again, the delegation did not")
	}
	within(func() bool {
		dep.mu.Lock()
		defer dep.mu.Unlock()
		return dep.Status != "phase1-watching"
	})
}
