package main

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

// TestReadMailRecords: the document is read where slot 95 installs the mail
// server; a missing one is an error, so the publisher tries again.
func TestReadMailRecords(t *testing.T) {
	const name = "mail-dns-records-required"
	prev := mailRecordsClient
	t.Cleanup(func() { mailRecordsClient = prev })
	cs := fake.NewClientset()
	mailRecordsClient = func() (kubernetes.Interface, error) { return cs, nil }
	if _, err := readMailRecords(context.Background(), name); err == nil {
		t.Error("a missing document was read")
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: name},
		Data:       map[string]string{"notify.json": "{}"},
	}
	if _, err := cs.CoreV1().ConfigMaps("platform").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if data, err := readMailRecords(context.Background(), name); err != nil || data["notify.json"] != "{}" {
		t.Errorf("read %v, %v", data, err)
	}
}
