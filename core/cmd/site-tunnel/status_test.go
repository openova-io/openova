package main

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func verbsOf(c *fake.Clientset) []string {
	var out []string
	for _, a := range c.Actions() {
		out = append(out, a.GetVerb())
	}
	return out
}

func readStatus(t *testing.T, c *fake.Clientset) *corev1.ConfigMap {
	t.Helper()
	cm, err := c.CoreV1().ConfigMaps(testNS).Get(context.Background(), testCM, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

func TestStatusWriter(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset()
	w := configMapStatus{Client: c, Namespace: testNS, Name: testCM}
	st := Status{
		PublicKey:  "cHVibGljLWtleS1vZi10aGUtZ2F0ZXdheS1ub2RlPT0=",
		ListenPort: 51820,
		Ready:      true,
		Peers: []PeerStatus{{
			Name:            "region-b",
			PublicKey:       "cGVlci1rZXk=",
			LatestHandshake: "2026-12-01T11:59:50Z",
			HandshakeFresh:  true,
			PeerReachable:   true,
		}},
	}

	// Create.
	if err := w.Write(ctx, st); err != nil {
		t.Fatal(err)
	}
	if v := verbsOf(c); !slices.Equal(v, []string{"get", "create"}) {
		t.Errorf("verbs %q; want get, create", v)
	}
	cm := readStatus(t, c)
	want := map[string]string{
		"publicKey":  st.PublicKey,
		"listenPort": "51820",
		"ready":      "true",
		"reason":     "",
		"peers":      `[{"name":"region-b","publicKey":"cGVlci1rZXk=","latestHandshake":"2026-12-01T11:59:50Z","handshakeFresh":true,"peerReachable":true}]`,
	}
	if !mapsEq(cm.Data, want) {
		t.Errorf("data %v; want %v", cm.Data, want)
	}
	if cm.Labels[statusLabel] != "site-tunnel" {
		t.Errorf("labels %v", cm.Labels)
	}

	// Unchanged: a read only.
	c.ClearActions()
	if err := w.Write(ctx, st); err != nil {
		t.Fatal(err)
	}
	if v := verbsOf(c); !slices.Equal(v, []string{"get"}) {
		t.Errorf("verbs %q for an unchanged status; want get only", v)
	}

	// Changed: an update.
	c.ClearActions()
	st.Ready = false
	st.Peers = nil
	if err := w.Write(ctx, st); err != nil {
		t.Fatal(err)
	}
	if v := verbsOf(c); !slices.Equal(v, []string{"get", "update"}) {
		t.Errorf("verbs %q; want get, update", v)
	}
	if cm := readStatus(t, c); cm.Data["ready"] != "false" || cm.Data["peers"] != "[]" {
		t.Errorf("data %v; want ready false and peers []", cm.Data)
	}

	// The label is restored on a ConfigMap that lost it.
	cm = readStatus(t, c)
	cm.Labels = nil
	if _, err := c.CoreV1().ConfigMaps(testNS).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.ClearActions()
	if err := w.Write(ctx, st); err != nil {
		t.Fatal(err)
	}
	if v := verbsOf(c); !slices.Equal(v, []string{"get", "update"}) {
		t.Errorf("verbs %q; want get, update", v)
	}
	if cm := readStatus(t, c); cm.Labels[statusLabel] != "site-tunnel" {
		t.Errorf("labels %v; want the label restored", cm.Labels)
	}

	// Delete, twice: the second finds nothing and is not an error.
	for i := range 2 {
		if err := w.Delete(ctx); err != nil {
			t.Fatalf("delete %d: %v", i+1, err)
		}
	}
	if _, err := c.CoreV1().ConfigMaps(testNS).Get(ctx, testCM, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("after delete: %v; want not found", err)
	}
}

func mapsEq(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestStatusWriterReportsAForbiddenRead(t *testing.T) {
	c := fake.NewClientset()
	c.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, testCM, nil)
	})
	w := configMapStatus{Client: c, Namespace: testNS, Name: testCM}
	if err := w.Write(context.Background(), Status{}); err == nil {
		t.Fatal("a forbidden read was not reported")
	}
	if v := verbsOf(c); !slices.Equal(v, []string{"get"}) {
		t.Errorf("verbs %q; nothing is created after a failed read", v)
	}
}
