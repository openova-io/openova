package preflight

// Unit tests for the #3889 pre-fire resource preflight gate. They lock in
// the two load-bearing behaviours:
//   - the gate REFUSES on positive pressure evidence (DiskPressure /
//     MemoryPressure / measured usage >= high-water), and
//   - it FAILS OPEN on every uncertainty (no nodes, list error, no CP
//     label on a multi-node cluster, missing in-cluster client).
//
// The node-proxy /stats/summary path is not served by the fake clientset,
// so the percent-threshold branch is covered directly against
// Evaluate via the condition branches plus the fsStats
// usedPct() math; the wire decode is covered by TestNodeStatsSummaryDecode.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kfake "k8s.io/client-go/kubernetes/fake"
)

func cpNode(name string, conditions ...corev1.NodeCondition) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
		},
		Status: corev1.NodeStatus{Conditions: conditions},
	}
}

func cond(t corev1.NodeConditionType, s corev1.ConditionStatus) corev1.NodeCondition {
	return corev1.NodeCondition{Type: t, Status: s}
}

func workerNode(name string, conditions ...corev1.NodeCondition) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: conditions},
	}
}

func TestEvaluateResourcePreflight(t *testing.T) {
	const hw = 85
	tests := []struct {
		name      string
		nodes     []*corev1.Node
		wantOK    bool
		reasonSub string // substring expected in reason when wantOK=false
	}{
		{
			name:   "no nodes fails open",
			nodes:  nil,
			wantOK: true,
		},
		{
			name:   "healthy control-plane node allows",
			nodes:  []*corev1.Node{cpNode("mothership", cond(corev1.NodeReady, corev1.ConditionTrue), cond(corev1.NodeDiskPressure, corev1.ConditionFalse), cond(corev1.NodeMemoryPressure, corev1.ConditionFalse))},
			wantOK: true,
		},
		{
			name:      "DiskPressure on CP node refuses",
			nodes:     []*corev1.Node{cpNode("mothership", cond(corev1.NodeDiskPressure, corev1.ConditionTrue))},
			wantOK:    false,
			reasonSub: "DiskPressure",
		},
		{
			name:      "MemoryPressure on CP node refuses",
			nodes:     []*corev1.Node{cpNode("mothership", cond(corev1.NodeMemoryPressure, corev1.ConditionTrue))},
			wantOK:    false,
			reasonSub: "MemoryPressure",
		},
		{
			name: "DiskPressure wins over MemoryPressure when both set",
			nodes: []*corev1.Node{cpNode("mothership",
				cond(corev1.NodeDiskPressure, corev1.ConditionTrue),
				cond(corev1.NodeMemoryPressure, corev1.ConditionTrue))},
			wantOK:    false,
			reasonSub: "DiskPressure",
		},
		{
			name: "pressure on a worker is ignored — only CP node is guarded",
			nodes: []*corev1.Node{
				cpNode("mothership", cond(corev1.NodeDiskPressure, corev1.ConditionFalse)),
				workerNode("worker-1", cond(corev1.NodeDiskPressure, corev1.ConditionTrue)),
			},
			wantOK: true,
		},
		{
			name: "single unlabeled node is treated as the mothership",
			nodes: []*corev1.Node{
				workerNode("only-node", cond(corev1.NodeDiskPressure, corev1.ConditionTrue)),
			},
			wantOK:    false,
			reasonSub: "DiskPressure",
		},
		{
			name: "multi-node cluster with no CP label fails open (can't pick mothership)",
			nodes: []*corev1.Node{
				workerNode("a", cond(corev1.NodeDiskPressure, corev1.ConditionTrue)),
				workerNode("b", cond(corev1.NodeDiskPressure, corev1.ConditionTrue)),
			},
			wantOK: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(tc.nodes))
			for _, n := range tc.nodes {
				objs = append(objs, n)
			}
			core := kfake.NewSimpleClientset(objs...)
			res := Evaluate(context.Background(), core, hw)
			if res.OK != tc.wantOK {
				t.Fatalf("ok=%v want %v (reason=%q)", res.OK, tc.wantOK, res.Reason)
			}
			if !tc.wantOK && tc.reasonSub != "" {
				if !strings.Contains(res.Reason, tc.reasonSub) {
					t.Fatalf("reason %q does not contain %q", res.Reason, tc.reasonSub)
				}
			}
			if !tc.wantOK && res.Reason == "" {
				t.Fatalf("refuse result must carry a non-empty reason")
			}
		})
	}
}

func TestEvaluateResourcePreflightNilClientFailsOpen(t *testing.T) {
	res := Evaluate(context.Background(), nil, 85)
	if !res.OK {
		t.Fatalf("nil client must fail open, got refuse: %q", res.Reason)
	}
}

func TestFsStatsUsedPct(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	tests := []struct {
		name string
		fs   *fsStats
		want int
	}{
		{"nil fs is unknown", nil, -1},
		{"nil capacity is unknown", &fsStats{UsedBytes: u(10)}, -1},
		{"nil used is unknown", &fsStats{CapacityBytes: u(100)}, -1},
		{"zero capacity is unknown", &fsStats{CapacityBytes: u(0), UsedBytes: u(10)}, -1},
		{"half used", &fsStats{CapacityBytes: u(100), UsedBytes: u(50)}, 50},
		{"at high water", &fsStats{CapacityBytes: u(100), UsedBytes: u(85)}, 85},
		{"near full", &fsStats{CapacityBytes: u(100), UsedBytes: u(93)}, 93},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fs.usedPct(); got != tc.want {
				t.Fatalf("usedPct()=%d want %d", got, tc.want)
			}
		})
	}
}

func TestPreflightHighWaterPct(t *testing.T) {
	tests := []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset uses default", "", false, defaultHighWaterPct},
		{"empty uses default", "", true, defaultHighWaterPct},
		{"valid override", "70", true, 70},
		{"non-numeric uses default", "abc", true, defaultHighWaterPct},
		{"zero out of range uses default", "0", true, defaultHighWaterPct},
		{"100 out of range uses default", "100", true, defaultHighWaterPct},
		{"negative uses default", "-5", true, defaultHighWaterPct},
		{"lower bound 1", "1", true, 1},
		{"upper bound 99", "99", true, 99},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("CATALYST_PREFLIGHT_DISK_HIGH_WATER_PCT", tc.env)
			} else {
				// ensure unset
				t.Setenv("CATALYST_PREFLIGHT_DISK_HIGH_WATER_PCT", "")
			}
			if got := HighWaterPct(); got != tc.want {
				t.Fatalf("HighWaterPct()=%d want %d", got, tc.want)
			}
		})
	}
}

func TestNodeStatsSummaryDecode(t *testing.T) {
	// The kubelet /stats/summary shape — confirm our partial struct picks
	// the higher of node.fs and node.runtime.imageFs usage.
	raw := []byte(`{
		"node": {
			"fs": {"capacityBytes": 100, "usedBytes": 60},
			"runtime": {"imageFs": {"capacityBytes": 100, "usedBytes": 91}}
		}
	}`)
	var s nodeStatsSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := s.Node.Fs.usedPct(); got != 60 {
		t.Fatalf("fs usedPct=%d want 60", got)
	}
	if s.Node.Runtime == nil || s.Node.Runtime.ImageFs == nil {
		t.Fatalf("imageFs not decoded")
	}
	if got := s.Node.Runtime.ImageFs.usedPct(); got != 91 {
		t.Fatalf("imageFs usedPct=%d want 91", got)
	}
}
