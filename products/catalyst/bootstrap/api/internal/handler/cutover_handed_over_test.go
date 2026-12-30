package handler

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
)

// TestStatusHandedOver is the combination table of the hand-over gate: the
// cutover status records the hand-over only as phase HandedOver (written by
// markHandedOver) or Independent (the cutover is complete). Every other value,
// and no phase at all (Bootstrapping), keeps the gate closed.
func TestStatusHandedOver(t *testing.T) {
	cases := []struct {
		name   string
		status map[string]string
		want   bool
	}{
		{"nil status", nil, false},
		{"no phase key", map[string]string{"cutoverComplete": "false"}, false},
		{"empty phase", map[string]string{"phase": ""}, false},
		{"blank phase", map[string]string{"phase": "   "}, false},
		{"phase HandedOver", map[string]string{"phase": "HandedOver"}, true},
		{"phase HandedOver with spaces", map[string]string{"phase": " HandedOver "}, true},
		{"phase Independent", map[string]string{"phase": "Independent"}, true},
		{"phase Bootstrapping", map[string]string{"phase": "Bootstrapping"}, false},
		{"phase lower-case handedover", map[string]string{"phase": "handedover"}, false},
		{"phase unknown", map[string]string{"phase": "Converged"}, false},
		{"cutoverComplete true without phase", map[string]string{"cutoverComplete": "true"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := statusHandedOver(tc.status); got != tc.want {
				t.Fatalf("statusHandedOver(%v) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

// TestSovereignHandedOver covers the reader of the gate: no cutover chart,
// no status ConfigMap, the recorded phases, the write of markHandedOver, and
// a failed status read (an error, so the reconciler fails closed).
func TestSovereignHandedOver(t *testing.T) {
	statusCM := func(data map[string]string) k8sruntime.Object {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data:       data,
		}
	}
	cases := []struct {
		name    string
		noChart bool
		objs    []k8sruntime.Object
		mark    bool
		readErr bool
		want    bool
		wantErr bool
	}{
		{name: "no cutover chart", noChart: true, want: false},
		{name: "no status ConfigMap", want: false},
		{name: "status without phase", objs: []k8sruntime.Object{statusCM(map[string]string{"cutoverComplete": "false"})}, want: false},
		{name: "status phase HandedOver", objs: []k8sruntime.Object{statusCM(map[string]string{"phase": "HandedOver"})}, want: true},
		{name: "status phase Independent", objs: []k8sruntime.Object{statusCM(map[string]string{"phase": "Independent"})}, want: true},
		{name: "status phase Bootstrapping", objs: []k8sruntime.Object{statusCM(map[string]string{"phase": "Bootstrapping"})}, want: false},
		{name: "markHandedOver on no ConfigMap", mark: true, want: true},
		{name: "markHandedOver keeps an existing phase", objs: []k8sruntime.Object{statusCM(map[string]string{"phase": "Bootstrapping"})}, mark: true, want: false},
		{name: "status read fails", objs: []k8sruntime.Object{statusCM(map[string]string{"phase": "HandedOver"})}, readErr: true, want: false, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, client := fakeHandlerWithCutover(t, tc.objs...)
			if tc.noChart {
				h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return nil, errors.New("no cutover chart") })
			}
			if tc.mark {
				recordHandedOver(t, h)
			}
			if tc.readErr {
				client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, errors.New("apiserver unavailable")
				})
			}
			got, err := h.sovereignHandedOver(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("sovereignHandedOver error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("sovereignHandedOver = %v, want %v", got, tc.want)
			}
		})
	}
}
