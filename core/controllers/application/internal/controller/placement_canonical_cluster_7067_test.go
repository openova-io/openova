package controller

import (
	"testing"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// A Topology Save carries the console's cluster ids; the HelmRelease identity
// must stay `<app>-rtz-a` / `<app>-rtz-b` (Refs #7067). Since NET-227 the
// canonical id is the region alone (A, B), and it still names those releases.
func TestCanonicalizeTargetClusters(t *testing.T) {
	reg, err := regions.Parse(`[{"cloudRegion":"hw-me-east-215-a-rtz-prod"},{"cloudRegion":"hw-me-east-215-b-rtz-prod"}]`)
	if err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Cfg: Config{Regions: reg}}
	in := []bpv1alpha1.PlacementTarget{
		{Region: "hw-me-east-215-a-rtz-prod", Cluster: "9a1f230f320d7ff9", Role: "Standby"},
		{Region: "hw-me-east-215-b-rtz-prod", Cluster: "9a1f230f320d7ff9-me-east-215-b-1", Role: "Primary"},
		{Region: "hw-me-east-215-a-rtz-prod", Cluster: "mgmt-A"},
		{Region: "elsewhere", Cluster: "x"},
		// A target's tier no longer changes the id (NET-223): before, this
		// was rewritten to mgmt-B.
		{Region: "hw-me-east-215-b-rtz-prod", Cluster: "9a1f230f320d7ff9-me-east-215-b-1", VCluster: "mgmt", Role: "Standby"},
		// A target stored before NET-227 keeps its prefixed id.
		{Region: "hw-me-east-215-b-rtz-prod", Cluster: "rtz-B"},
	}
	out := r.canonicalizeTargetClusters(in)
	want := []struct{ cluster, release string }{
		{"A", "app-rtz-a"},
		{"B", "app-rtz-b"},
		{"mgmt-A", "app-mgmt-a"},
		{"x", "app-x"},
		{"B", "app-rtz-b"},
		{"rtz-B", "app-rtz-b"},
	}
	if len(out) != len(want) {
		t.Fatalf("canonicalizeTargetClusters returned %d targets, want %d", len(out), len(want))
	}
	for i, w := range want {
		if out[i].Cluster != w.cluster {
			t.Errorf("target %d cluster = %q, want %q", i, out[i].Cluster, w.cluster)
		}
		if got := topo.HRNameFor("app", out[i].Cluster); got != w.release {
			t.Errorf("target %d release = %q, want today's %q", i, got, w.release)
		}
	}
	if in[0].Cluster != "9a1f230f320d7ff9" {
		t.Errorf("input mutated")
	}
}
