package orgboundary

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestObserve: the vCluster counts as up while only another part of the boundary
// is missing (NET-632), and an Organization being deleted is never Ready.
func TestObserve(t *testing.T) {
	for _, c := range []struct {
		name, vcluster, ready, reason string
		deleting                      bool
		phase                         string
		isReady, vclusterUp           bool
		step                          string
	}{
		{"not observed", "", "", "", false, "", false, false, "pending"},
		{"vCluster pending", "Pending", "False", "VClusterPending", false, PhasePending, false, false, "pending"},
		{"certificate missing", "Provisioning", "False", "ProvisioningIncomplete", false, PhaseProvisioning, false, true, "pending"},
		{"failed", "Failed", "False", "VClusterFailed", false, PhaseFailed, false, false, "failed"},
		{"ready", "Ready", "True", "Reconciled", false, PhaseReady, true, true, "done"},
		{"ready without a vCluster block", "", "True", "Reconciled", false, PhaseReady, true, true, "done"},
		{"deleting", "Ready", "True", "Reconciled", true, "Deleting", false, false, "pending"},
	} {
		t.Run(c.name, func(t *testing.T) {
			status := map[string]any{}
			if c.vcluster != "" {
				status["vcluster"] = map[string]any{"phase": c.vcluster}
			}
			if c.ready != "" {
				status["conditions"] = []any{map[string]any{"type": "Ready", "status": c.ready, "reason": c.reason}}
			}
			meta := map[string]any{"name": "acme"}
			if c.deleting {
				meta["deletionTimestamp"] = "2026-12-30T00:00:00Z"
			}
			phase, ready, up := Observe(&unstructured.Unstructured{Object: map[string]any{"metadata": meta, "status": status}})
			if phase != c.phase || ready != c.isReady || up != c.vclusterUp || StepFor(phase) != c.step {
				t.Fatalf("Observe = %q, %v, %v, step %q; want %q, %v, %v, %q", phase, ready, up, StepFor(phase), c.phase, c.isReady, c.vclusterUp, c.step)
			}
		})
	}
}
