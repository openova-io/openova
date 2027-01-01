package handler

// The gate as CreateDeployment calls it. Its rules are tested in
// internal/preflight.

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestCheckResourcePreflightDisableBreakGlass(t *testing.T) {
	t.Setenv("CATALYST_PREFLIGHT_DISABLE", "1")
	h := &Handler{}
	// With the break-glass set, the gate must return nil even though no
	// sovereignDepsFactory is wired (it must short-circuit before the
	// client build).
	if err := h.checkResourcePreflight(context.Background()); err != nil {
		t.Fatalf("break-glass disable must allow, got %v", err)
	}
}

func TestCheckResourcePreflightRefusesViaFakeDeps(t *testing.T) {
	h := &Handler{}
	core := kfake.NewSimpleClientset(cpNode("mothership", cond(corev1.NodeDiskPressure, corev1.ConditionTrue)))
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
		return &sovereignDeps{core: core}, nil
	})
	err := h.checkResourcePreflight(context.Background())
	if err == nil {
		t.Fatalf("expected refuse on DiskPressure, got nil")
	}
	if !containsSub(err.Error(), "DiskPressure") {
		t.Fatalf("error %q missing DiskPressure", err.Error())
	}
}

func TestCheckResourcePreflightAllowsHealthyViaFakeDeps(t *testing.T) {
	h := &Handler{}
	core := kfake.NewSimpleClientset(cpNode("mothership", cond(corev1.NodeDiskPressure, corev1.ConditionFalse), cond(corev1.NodeMemoryPressure, corev1.ConditionFalse)))
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) {
		return &sovereignDeps{core: core}, nil
	})
	if err := h.checkResourcePreflight(context.Background()); err != nil {
		t.Fatalf("healthy node must allow, got %v", err)
	}
}

// containsSub is a tiny substring helper kept local to avoid importing
// strings into the test for a single use (the package already imports a
// great deal; this keeps the diff minimal).
func containsSub(s, sub string) bool {
	if sub == "" {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
