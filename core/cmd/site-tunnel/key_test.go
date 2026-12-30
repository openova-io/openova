package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"testing"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stesting "k8s.io/client-go/testing"
)

func TestKeyIsGeneratedOnceAndReused(t *testing.T) {
	r := newRig(t)
	for range 3 {
		r.reconcile()
	}
	// The process restarts and the link is gone, as after a reboot.
	r.host.mutate(func(h *fakeHost) { delete(h.links, testLink) })
	r.agent = r.newAgent(testGateway)
	for range 2 {
		r.reconcile()
	}

	writes := 0
	for _, c := range r.host.allCalls() {
		if strings.HasPrefix(c, "WriteFile "+testKey+" ") {
			writes++
			if c != "WriteFile "+testKey+" -rw-------" {
				t.Errorf("the key was written as %q; want mode 0600", c)
			}
		}
	}
	if writes != 1 {
		t.Errorf("the key was written %d times; want once", writes)
	}
	f, ok := r.host.file(testKey)
	if !ok || f.mode != 0o600 {
		t.Fatalf("key file %v, present %t; want mode 0600", f.mode, ok)
	}
	pub := r.nodeKey().PublicKey().String()
	if !strings.Contains(r.host.snapshot(), "device wg-site publicKey="+pub+" ") {
		t.Errorf("the device does not use the key of the file:\n%s", r.host.snapshot())
	}
	if cm, _ := r.statusMap(); cm.Data["publicKey"] != pub {
		t.Errorf("published key %q; want the public half of the key file %q", cm.Data["publicKey"], pub)
	}
}

// keyForms are the ways a key could be spelled out in a log line or an object.
func keyForms(k wgtypes.Key) []string {
	return []string{
		k.String(),
		base64.RawStdEncoding.EncodeToString(k[:]),
		base64.URLEncoding.EncodeToString(k[:]),
		base64.RawURLEncoding.EncodeToString(k[:]),
		hex.EncodeToString(k[:]),
		fmt.Sprintf("%v", k[:]),
		fmt.Sprintf("%v", [32]byte(k)),
	}
}

func TestPrivateKeyNeverLeaves(t *testing.T) {
	r := newRig(t)
	r.reconcile()
	priv := r.nodeKey()

	// Paths that log: a failing device call, a peer that does not answer, a
	// key file whose mode drifted, a link of the wrong type.
	r.host.mutate(func(h *fakeHost) {
		h.links[testLink].dev.peers = nil
		h.failConfigure = errors.New("operation not permitted")
	})
	r.agent.reconcileAndLog(context.Background())
	r.host.mutate(func(h *fakeHost) { h.failConfigure = nil })
	r.probes.set(testProbe, errors.New("connection refused"))
	r.host.mutate(func(h *fakeHost) {
		f := h.files[testKey]
		f.mode = 0o644
		h.files[testKey] = f
	})
	r.agent.reconcileAndLog(context.Background())
	r.host.mutate(func(h *fakeHost) {
		h.links[testLink] = &fakeLink{link: Link{Type: "dummy", MTU: 1500, Up: true}}
	})
	r.agent.reconcileAndLog(context.Background())

	logs := r.logs.String()
	for _, msg := range []string{
		"reconcile failed",
		"the peer does not answer through the tunnel",
		"corrected the mode of the private key file",
		"generated the private key of this node",
	} {
		if !strings.Contains(logs, msg) {
			t.Errorf("the log lacks %q; the leak check did not cover that path:\n%s", msg, logs)
		}
	}

	// Everything that left the agent: log lines, host calls, the node's
	// state as text, the cluster actions and every stored object.
	var surfaces []string
	for _, line := range strings.Split(logs, "\n") {
		surfaces = append(surfaces, "log: "+line)
	}
	for _, c := range r.host.allCalls() {
		surfaces = append(surfaces, "call: "+c)
	}
	snap := strings.ReplaceAll(r.host.snapshot(), "file "+testKey+" ", "keyfile ")
	surfaces = append(surfaces, "node: "+withoutKeyFileHash(snap))
	for _, a := range r.client.Actions() {
		surfaces = append(surfaces, fmt.Sprintf("action: %+v", a))
		// A create and an update both carry the whole object.
		if o, ok := a.(k8stesting.CreateAction); ok {
			surfaces = append(surfaces, "object: "+mustJSON(t, o.GetObject()))
		}
		if p, ok := a.(k8stesting.PatchAction); ok {
			surfaces = append(surfaces, "patch: "+string(p.GetPatch()))
		}
	}
	cms, err := r.client.CoreV1().ConfigMaps("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmText := mustJSON(t, cms)
	surfaces = append(surfaces, "configmaps: "+cmText)
	secrets, err := r.client.CoreV1().Secrets("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) != 0 {
		t.Errorf("%d Secrets were written; the agent writes none", len(secrets.Items))
	}
	surfaces = append(surfaces, "secrets: "+mustJSON(t, secrets))
	for _, a := range r.client.Actions() {
		if a.GetResource().Resource == "secrets" && a.GetVerb() != "list" {
			t.Errorf("the agent touched a Secret: %+v", a)
		}
	}

	for _, form := range keyForms(priv) {
		for _, s := range surfaces {
			if strings.Contains(s, form) {
				t.Fatalf("the private key (as %q) appears in %q", form, s)
			}
		}
	}

	// Positive control: the same scan finds the public key where it belongs.
	pub := priv.PublicKey().String()
	if !strings.Contains(logs, pub) {
		t.Error("the scan cannot see keys: the public key is not in the log")
	}
	if !strings.Contains(cmText, pub) {
		t.Error("the scan cannot see keys: the public key is not in the ConfigMaps")
	}
	cm, _ := r.statusMap()
	if len(cm.Data) != 5 {
		t.Errorf("status keys %v; want publicKey, listenPort, ready, reason and peers only", cm.Data)
	}
}

// withoutKeyFileHash keeps the hash of the key file out of the scanned text:
// a hash is not the key, and its hex could match by chance only in theory.
func withoutKeyFileHash(snap string) string {
	var out []string
	for _, l := range strings.Split(snap, "\n") {
		if strings.HasPrefix(l, "keyfile ") {
			l = "keyfile"
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnreadableKeyFileIsAnErrorAndIsKept(t *testing.T) {
	h := newFakeHost()
	garbage := []byte("this is not a key at all\n")
	h.files[testKey] = fakeFile{data: garbage, mode: 0o600}
	log := slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))
	_, err := ensureKey(h, testKey, log)
	if err == nil {
		t.Fatal("a key file that does not hold a key was accepted")
	}
	if strings.Contains(err.Error(), "not a key at all") {
		t.Errorf("the error repeats the content of the key file: %v", err)
	}
	if f, _ := h.file(testKey); string(f.data) != string(garbage) {
		t.Error("the key file was overwritten; a broken key is never replaced")
	}
	for _, c := range h.allCalls() {
		if strings.HasPrefix(c, "WriteFile") {
			t.Errorf("unexpected %q", c)
		}
	}
}

func TestKeyFileReadErrorIsAnError(t *testing.T) {
	h := &failingReadHost{fakeHost: newFakeHost()}
	log := slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))
	if _, err := ensureKey(h, testKey, log); err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error %v; want the read error", err)
	}
	if _, ok := h.file(testKey); ok {
		t.Error("a key was written although the file could not be read")
	}
}

type failingReadHost struct{ *fakeHost }

func (failingReadHost) ReadFile(path string) ([]byte, fs.FileMode, error) {
	return nil, 0, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
}
