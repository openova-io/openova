package main

import (
	"testing"

	"github.com/openova-io/openova/core/controllers/application/internal/controller"
)

// TestManagerOptions_OneWriter: with leader election on, the replicas elect
// one writer with the Lease application-controller.apps.openova.io in the
// namespace LEADER_ELECT_NS names (the chart's Role grants get, create and
// update on leases there), the lock kind is the library default (leases),
// the holder releases the Lease when it stops, and the resync period is the
// library default.
func TestManagerOptions_OneWriter(t *testing.T) {
	o := managerOptions(":8080", ":8081", true, "catalyst-system")
	if !o.LeaderElection || o.LeaderElectionID != controller.LeaseName || controller.LeaseName != "application-controller.apps.openova.io" {
		t.Errorf("leader election = %v with Lease %q, want on with application-controller.apps.openova.io", o.LeaderElection, o.LeaderElectionID)
	}
	if o.LeaderElectionNamespace != "catalyst-system" {
		t.Errorf("Lease namespace = %q, want the namespace LEADER_ELECT_NS names", o.LeaderElectionNamespace)
	}
	if o.LeaderElectionResourceLock != "" {
		t.Errorf("lock kind = %q, want the library default (leases)", o.LeaderElectionResourceLock)
	}
	if !o.LeaderElectionReleaseOnCancel {
		t.Error("the Lease is not released when the process stops")
	}
	if o.Cache.SyncPeriod != nil {
		t.Errorf("resync period = %v, want the library default", *o.Cache.SyncPeriod)
	}
	if o.Metrics.BindAddress != ":8080" || o.HealthProbeBindAddress != ":8081" {
		t.Errorf("addresses = %q, %q", o.Metrics.BindAddress, o.HealthProbeBindAddress)
	}
	if off := managerOptions(":8080", ":8081", false, "x"); off.LeaderElection {
		t.Error("--leader-elect=false still elects")
	}
}
