package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/services/shared/sessions"
)

// The document is published once the cluster answers, beside the other entries
// of the Secret, a service reads this API's key from it, and a second start
// writes nothing.
func TestPublishSessionCheck(t *testing.T) {
	t.Setenv("CATALYST_HANDOVER_PUBKEY_SECRET_NAMESPACE", "catalyst-system")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	stated := sessions.Verifier{
		Key: &key.PublicKey, KeyID: "own-kid", Issuer: "https://console.site.example",
		RealmKeys:    sessions.NewJWKSCache("http://keycloak.example/certs", time.Minute),
		RealmIssuers: []string{"https://auth.site.example/realms/sovereign"}, RealmClient: "catalyst-ui",
	}
	check := func() sessions.Verifier { return stated }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "catalyst-handover-jwt-public", Namespace: "catalyst-system"},
		Data:       map[string][]byte{"public.jwk": []byte("parent"), "signers.jwks": []byte("set")},
	}
	synctest.Test(t, func(t *testing.T) {
		cluster, calls := fake.NewSimpleClientset(secret), 0
		client := func() (kubernetes.Interface, error) {
			if calls++; calls == 1 {
				return nil, errors.New("the cluster does not answer")
			}
			return cluster, nil
		}
		publishSessionCheck(t.Context(), log, check, client)
		got, err := cluster.CoreV1().Secrets("catalyst-system").Get(t.Context(), "catalyst-handover-jwt-public", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if string(got.Data["public.jwk"]) != "parent" || string(got.Data["signers.jwks"]) != "set" {
			t.Errorf("the other entries changed: %q", got.Data)
		}
		read, err := sessions.NewVerifier(got.Data[sessions.DocumentKey], nil)
		if err != nil || !read.Key.Equal(&key.PublicKey) || read.KeyID != "own-kid" || read.Issuer != stated.Issuer {
			t.Errorf("the published check = %+v, %v; want this API's", read, err)
		}

		before := len(cluster.Actions())
		publishSessionCheck(t.Context(), log, check, client)
		for _, a := range cluster.Actions()[before:] {
			if a.GetVerb() != "get" {
				t.Errorf("a second start did %q on the Secret; want a read only", a.GetVerb())
			}
		}
	})
}

// A session key renewed while the document waits for the cluster, or while it
// is written, is the key of the document that stands in the end.
func TestPublishSessionCheckFollowsARenewedKey(t *testing.T) {
	t.Setenv("CATALYST_HANDOVER_PUBKEY_SECRET_NAMESPACE", "catalyst-system")
	var keys [3]*rsa.PrivateKey
	for i := range keys {
		var err error
		if keys[i], err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			t.Fatal(err)
		}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "catalyst-handover-jwt-public", Namespace: "catalyst-system"}}
	synctest.Test(t, func(t *testing.T) {
		cluster, inUse, calls := fake.NewSimpleClientset(secret), 0, 0
		cluster.PrependReactor("patch", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
			inUse = 2
			return false, nil, nil
		})
		publishSessionCheck(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)),
			func() sessions.Verifier {
				return sessions.Verifier{Key: &keys[inUse].PublicKey, KeyID: strconv.Itoa(inUse), Issuer: "https://console.site.example"}
			},
			func() (kubernetes.Interface, error) {
				if calls++; calls == 1 {
					inUse = 1
					return nil, errors.New("the cluster does not answer")
				}
				return cluster, nil
			})
		got, err := cluster.CoreV1().Secrets("catalyst-system").Get(t.Context(), "catalyst-handover-jwt-public", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if read, err := sessions.NewVerifier(got.Data[sessions.DocumentKey], nil); err != nil || read.KeyID != "2" || !read.Key.Equal(&keys[2].PublicKey) {
			t.Errorf("the published key is %q, %v; want the one in use", read.KeyID, err)
		}
	})
}

// A start that is told to stop does not go on trying.
func TestPublishSessionCheckStopsWithTheProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	publishSessionCheck(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), func() sessions.Verifier { return sessions.Verifier{} },
		func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") })
}

// The key of this API and the set of signers go into the Secret with one write
// that leaves the other entries; the key a Sovereign received from its parent
// stays; a second start writes nothing.
func TestTheSignersKeyIsPublishedWithOneWrite(t *testing.T) {
	t.Setenv("CATALYST_HANDOVER_PUBKEY_SECRET_NAMESPACE", "catalyst-system")
	const own, parent = `{"kty":"RSA","n":"b3du","e":"AQAB"}`, `{"kty":"RSA","n":"cGFyZW50","e":"AQAB"}`
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, c := range []struct{ name, fqdn, before, after string }{
		{"a Sovereign keeps the parent's key", "site.example", parent, parent},
		{"a Sovereign without a key takes its own", "site.example", "", own},
		{"the parent replaces an old key", "", parent, own},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "catalyst-handover-jwt-public", Namespace: "catalyst-system"},
				Data:       map[string][]byte{sessions.DocumentKey: []byte("check")},
			}
			if c.before != "" {
				secret.Data["public.jwk"] = []byte(c.before)
			}
			// A Sovereign that is not released from its parent.
			t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", filepath.Join(t.TempDir(), "private.pem"))
			cluster := fake.NewSimpleClientset(secret, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "self-sovereign-cutover-status", Namespace: "catalyst"},
			})
			for range 2 {
				writeHandoverPubkey(t.Context(), log, cluster, []byte(own))
			}
			var verbs []string
			for _, a := range cluster.Actions() {
				if a.GetResource().Resource == "secrets" {
					verbs = append(verbs, a.GetVerb())
				}
			}
			if !slices.Equal(verbs, []string{"get", "patch", "get"}) {
				t.Errorf("two starts did %v; want one write", verbs)
			}
			got, err := cluster.CoreV1().Secrets("catalyst-system").Get(t.Context(), "catalyst-handover-jwt-public", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Data["public.jwk"]) != c.after || string(got.Data[sessions.DocumentKey]) != "check" {
				t.Errorf("public.jwk = %q, the session check = %q", got.Data["public.jwk"], got.Data[sessions.DocumentKey])
			}
			signers := string(got.Data["signers.jwks"])
			if !strings.Contains(signers, "b3du") || strings.Contains(signers, "cGFyZW50") != (c.before != "") {
				t.Errorf("signers.jwks = %s; want this API's key and the one that was there", signers)
			}
		})
	}
}
