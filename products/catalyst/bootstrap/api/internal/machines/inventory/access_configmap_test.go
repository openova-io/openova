package inventory

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// caKey is the public key of an SSH CA in the authorized_keys form OpenBao serves.
func testCAKey(t *testing.T, seed byte) string {
	t.Helper()
	s := make([]byte, ed25519.SeedSize)
	s[0] = seed
	pub, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(s).Public())
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(pub))
}

func TestAccessData(t *testing.T) {
	key := testCAKey(t, 1)
	data, err := AccessData([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string][]string
	if err := json.Unmarshal([]byte(data), &got); err != nil {
		t.Fatal(err)
	}
	if keys := got[AccessVariable]; len(got) != 1 || len(keys) != 1 || keys[0] != strings.TrimSpace(key) {
		t.Fatalf("the module variables are %s", data)
	}
	for name, bad := range map[string]string{"two keys": key + testCAKey(t, 2), "not a key": "ssh-ed25519 AAAA\n", "empty": ""} {
		if _, err := AccessData([]byte(bad)); err == nil {
			t.Errorf("%s: gave module variables", name)
		}
	}
}

// The publisher creates the ConfigMap the virtual machine modules read, leaves it alone
// while the CA is the same and updates it when the CA changes. A CA that does not answer
// leaves the published key in place.
func TestAccessPublisherPublishesTheCA(t *testing.T) {
	key, status := testCAKey(t, 1), http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/ssh/public_key" || r.Header.Get("X-Vault-Token") != "" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(key))
	}))
	defer srv.Close()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	p := &AccessPublisher{Client: c, Reader: c, OpenBao: srv.URL}
	read := func() *corev1.ConfigMap {
		cm := &corev1.ConfigMap{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: AccessNamespace, Name: AccessConfigMap}, cm); err != nil {
			t.Fatal(err)
		}
		return cm
	}
	if err := p.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := read()
	if want, _ := AccessData([]byte(key)); first.Data[AccessKey] != want {
		t.Fatalf("the ConfigMap holds %q, want %q", first.Data[AccessKey], want)
	}
	if err := p.Publish(context.Background()); err != nil || read().ResourceVersion != first.ResourceVersion {
		t.Fatalf("an unchanged CA rewrote the ConfigMap: %v", err)
	}
	key = testCAKey(t, 2)
	if err := p.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	published, _ := AccessData([]byte(key))
	if read().Data[AccessKey] != published {
		t.Fatal("a changed CA was not published")
	}
	status = http.StatusServiceUnavailable
	if err := p.Publish(context.Background()); err == nil || read().Data[AccessKey] != published {
		t.Fatalf("an unanswering CA did not fail or changed the key to %q: %v", read().Data[AccessKey], err)
	}
	status, key = http.StatusOK, "not a key"
	if err := p.Publish(context.Background()); err == nil || read().Data[AccessKey] != published {
		t.Fatalf("a broken answer did not fail or changed the key to %q: %v", read().Data[AccessKey], err)
	}
}

// Without a key of the CA the ConfigMap still exists, with the variable empty, so the
// varFile the Compositions name is there and a machine is created without first-boot
// trust: without OpenBao (replacing a key published before), and when the CA cannot be
// read before anything was published, in which case the error is still returned.
func TestAccessPublisherPublishesNoKeyWithoutOne(t *testing.T) {
	var empty map[string][]string
	if err := json.Unmarshal([]byte(NoAccessData), &empty); err != nil || len(empty) != 1 || empty[AccessVariable] == nil || len(empty[AccessVariable]) != 0 {
		t.Fatalf("NoAccessData is %s: %v", NoAccessData, err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	published, err := AccessData([]byte(testCAKey(t, 1)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		openBao string
		before  string // the content of an existing ConfigMap; "": none
		fails   bool
	}{
		"no OpenBao":                 {openBao: ""},
		"no OpenBao, a key before":   {openBao: "", before: published},
		"an unanswering CA":          {openBao: srv.URL, fails: true},
		"an unanswering CA, a key":   {openBao: srv.URL, before: published, fails: true},
		"a CA that is not reachable": {openBao: "http://127.0.0.1:1", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(scheme)
			if tc.before != "" {
				b = b.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: AccessNamespace, Name: AccessConfigMap}, Data: map[string]string{AccessKey: tc.before}})
			}
			c := b.Build()
			p := &AccessPublisher{Client: c, Reader: c, OpenBao: tc.openBao, HTTP: &http.Client{Timeout: 5 * time.Second}}
			if err := p.Publish(context.Background()); (err != nil) != tc.fails {
				t.Fatalf("publish gave %v", err)
			}
			cm := &corev1.ConfigMap{}
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: AccessNamespace, Name: AccessConfigMap}, cm); err != nil {
				t.Fatal(err)
			}
			want := NoAccessData
			if tc.fails && tc.before != "" {
				want = tc.before
			}
			if cm.Data[AccessKey] != want {
				t.Fatalf("the ConfigMap holds %q, want %q", cm.Data[AccessKey], want)
			}
		})
	}
}

func TestAccessPublisherStopsWithItsContext(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build() // a failed round writes NoAccessData
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (&AccessPublisher{Client: c, Reader: c, OpenBao: "http://127.0.0.1:1", Interval: time.Hour, HTTP: &http.Client{Timeout: time.Second}}).Start(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the publisher did not stop")
	}
}

// Enumeration neither clears nor replaces a quarantine for a changed identity.
func TestSetQuarantineKeepsAnIdentityQuarantine(t *testing.T) {
	st := &v1alpha1.MachineStatus{Conditions: []metav1.Condition{{Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonIdentityMismatch, Message: "the machine offered an SSH host key that is not pinned"}}}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if SetQuarantine(st, nil, now) || SetQuarantine(st, &Finding{Reason: "DuplicateIdentity", Message: "x"}, now) {
		t.Fatal("enumeration changed an identity quarantine")
	}
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined); c == nil || c.Reason != v1alpha1.ReasonIdentityMismatch {
		t.Fatalf("the condition is %+v", c)
	}
	other := &v1alpha1.MachineStatus{Conditions: []metav1.Condition{{Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue, Reason: "DuplicateIdentity"}}}
	if !SetQuarantine(other, nil, now) {
		t.Fatal("enumeration did not clear its own quarantine")
	}
}
