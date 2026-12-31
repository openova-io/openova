package handler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// stopLinkLoops ends the loops of h as the stop of the server does.
func stopLinkLoops(t *testing.T, h *Handler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !StopLinkLoops(ctx, h) {
		t.Error("a loop that keeps the links did not end when the server stopped")
	}
}

// The stop of the server ends the loop in each of its waits, and none starts
// after it.
func TestTheStopOfTheServerEndsTheLoopsThatKeepTheLinks(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	for name, c := range map[string]struct {
		peers []bool
		loop  func(*Handler) func(*Deployment)
		in    string // the log line of the wait the stop meets
	}{
		"not linked yet":            {[]bool{false, true}, func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }, ""},
		"linked":                    {[]bool{true, true}, func(h *Handler) func(*Deployment) { return h.runAutoEstablishClusterMesh }, "steady-state heal phase started"},
		"no login to the first yet": {[]bool{true, true}, func(h *Handler) func(*Deployment) { return h.retryStartupClusterMeshReconcile }, "startup reconcile deferred"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fx := newTestFixture(t, c.peers)
				t.Cleanup(installClusterMeshClientFactory(fx.clients))
				t.Cleanup(installClusterMeshDynamicClientFactory(fx.dynClients))
				h, loop := fx.handler, c.loop(fx.handler)
				logs := sov340Capture(h)
				if c.in == "startup reconcile deferred" {
					h.kubeconfigsDir, fx.dep.Result.KubeconfigPath = t.TempDir(), ""
				}
				sov340Go(t, h, fx.dep, loop)
				time.Sleep(time.Hour)
				synctest.Wait()
				if len(h.standingLoops(fx.dep.ID)) != 1 || c.in != "" && logs.count(c.in) != 1 {
					t.Fatalf("precondition: the loops that run are %v", h.standingLoops(fx.dep.ID))
				}
				before := time.Now()
				stopLinkLoops(t, h)
				if waited := time.Since(before); waited != 0 {
					t.Errorf("the stop waited %s for a loop that was only waiting", waited)
				}
				sov340WantStanding(t, h, fx.dep.ID)
				loop(fx.dep) // returns at once, or the test never ends
				sov340WantStanding(t, h, fx.dep.ID)
			})
		})
	}
}

// A record that was deleted ends its loop: nothing else would.
func TestADeletedRecordEndsTheLoopThatKeepsItsLinks(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	synctest.Test(t, func(t *testing.T) {
		fx := newTestFixture(t, []bool{false, true})
		t.Cleanup(installClusterMeshClientFactory(fx.clients))
		t.Cleanup(installClusterMeshDynamicClientFactory(fx.dynClients))
		sov340Go(t, fx.handler, fx.dep, fx.handler.runAutoEstablishClusterMesh)
		time.Sleep(time.Hour)
		fx.handler.deployments.Delete(fx.dep.ID)
		time.Sleep(2 * clusterMeshRetryMaxBackoffDefault)
		synctest.Wait()
		sov340WantStanding(t, fx.handler, fx.dep.ID)
	})
}
