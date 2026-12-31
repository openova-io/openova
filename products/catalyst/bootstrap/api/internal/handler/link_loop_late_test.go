package handler

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A link that is broken for seven hours after the hand-over comes back: the
// Sovereign's own loop still runs then, with no restart of the process. The
// clock of the test is the bubble's.
func TestALinkBrokenForSevenHoursAfterTheHandoverComesBack(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "tcm.example.io") // the Sovereign itself, not its parent
	synctest.Test(t, func(t *testing.T) {
		fx := newTestFixture(t, []bool{false, true}) // the first region names no peer
		t.Cleanup(installClusterMeshClientFactory(fx.clients))
		t.Cleanup(installClusterMeshDynamicClientFactory(fx.dynClients))
		logs := sov340Capture(fx.handler)
		sov340Stamp(fx.dep, true, true)
		sov340Go(t, fx.handler, fx.dep, fx.handler.runAutoEstablishClusterMesh)

		time.Sleep(7 * time.Hour)
		if logs.count("reconcile loop converged") != 0 {
			t.Fatal("precondition: the link was up before the first region named its peer")
		}
		if err := declareMeshPeers(t.Context(), fx.clients[fx.primaryKubeconfigPath], 0, 2); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * clusterMeshRetryMaxBackoffDefault)
		synctest.Wait()
		if logs.count("reconcile loop converged") != 1 {
			t.Fatalf("the link did not come back seven hours after the hand-over; the loops that run: %v", fx.handler.standingLoops(fx.dep.ID))
		}
	})
}

// The record that arrives again replaces the result while a request reads the
// domain name of the deployment (the race detector judges it).
func TestTheDomainNameIsReadUnderTheLockOfTheRecord(t *testing.T) {
	dep := &Deployment{ID: "fqdn0619race0000"}
	dep.Request.SovereignFQDN = "t619.omani.works"
	rec := delegatedDeployment(dep.ID, "t619.omani.works", "pool", dep.Request.ZoneDelegation).toRecord()
	var both sync.WaitGroup
	both.Go(func() {
		for range 200 {
			takeOverRecord(dep, rec)
		}
	})
	both.Go(func() {
		for range 200 {
			if got := deploymentFQDN(dep); got != "t619.omani.works" {
				t.Errorf("deploymentFQDN = %q", got)
				return
			}
		}
	})
	both.Wait()
}
