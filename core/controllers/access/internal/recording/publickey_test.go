package recording_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

// RFC 8032 section 7.1, TEST 1: a secret key, its public key and its
// signature of the empty message.
const (
	rfcSecret = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60" //nolint:gosec // G101: the public test vector of RFC 8032 section 7.1
	rfcPublic = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	rfcSig    = "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// keyFile is the answer of `bao read -format=json
// transit/keys/access-recordings`, with the public key of each version.
func keyFile(t *testing.T, typ string, derived bool, pubs map[string]string) []byte {
	t.Helper()
	keys := map[string]any{}
	for v, pub := range pubs {
		keys[v] = map[string]any{"name": "ed25519", "public_key": pub, "creation_time": "2026-11-20T09:00:00.000000000Z"}
	}
	b, err := json.Marshal(map[string]any{
		"request_id": "b6f1d2a4-3c1e-4f1a-9b55-0e6a1d0c2f11", "lease_id": "", "lease_duration": 0, "renewable": false,
		"data": map[string]any{"name": "access-recordings", "type": typ, "derived": derived, "exportable": false,
			"deletion_allowed": false, "latest_version": len(pubs), "min_decryption_version": 1,
			"supports_signing": true, "keys": keys},
		"warnings": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The known answer of RFC 8032 in the layout transit writes, checked by the
// key file alone.
func TestPublicKeysKnownAnswer(t *testing.T) {
	seed, pub, sig := unhex(t, rfcSecret), unhex(t, rfcPublic), unhex(t, rfcSig)
	priv := ed25519.NewKeyFromSeed(seed)
	if !bytes.Equal(priv.Public().(ed25519.PublicKey), pub) || !bytes.Equal(ed25519.Sign(priv, nil), sig) {
		t.Fatal("the RFC 8032 vector does not hold")
	}
	keys, err := recording.ParsePublicKeys(keyFile(t, "ed25519", false, map[string]string{"1": b64(pub)}))
	if err != nil {
		t.Fatal(err)
	}
	transit := "vault:v1:" + b64(sig)
	if ok, err := keys.Verify(ctx, nil, transit); !ok || err != nil {
		t.Fatalf("the vector in the transit layout: %t, %v", ok, err)
	}
	flipped := slices.Clone(sig)
	flipped[0] ^= 1
	for name, c := range map[string]struct {
		data []byte
		sig  string
	}{
		"a bit flipped":   {nil, "vault:v1:" + b64(flipped)},
		"another message": {[]byte("x"), transit},
		"no prefix":       {nil, b64(sig)},
		"no vault":        {nil, "v1:" + b64(sig)},
		"not base64":      {nil, "vault:v1:A"},
	} {
		if ok, err := keys.Verify(ctx, c.data, c.sig); ok || err != nil {
			t.Errorf("%s: %t, %v", name, ok, err)
		}
	}
	if ok, err := keys.Verify(ctx, nil, "vault:v2:"+b64(sig)); ok || err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Errorf("a version the file does not hold: %t, %v", ok, err)
	}
}

func TestParsePublicKeys(t *testing.T) {
	pub := unhex(t, rfcPublic)
	for name, b := range map[string][]byte{
		"an rsa key":      keyFile(t, "rsa-2048", false, map[string]string{"1": b64(pub)}),
		"a derived key":   keyFile(t, "ed25519", true, map[string]string{"1": b64(pub)}),
		"no keys":         keyFile(t, "ed25519", false, nil),
		"version 0":       keyFile(t, "ed25519", false, map[string]string{"0": b64(pub)}),
		"version 01":      keyFile(t, "ed25519", false, map[string]string{"01": b64(pub)}),
		"version x":       keyFile(t, "ed25519", false, map[string]string{"x": b64(pub)}),
		"a short key":     keyFile(t, "ed25519", false, map[string]string{"1": b64(pub[:31])}),
		"a key not  b64":  keyFile(t, "ed25519", false, map[string]string{"1": "*"}),
		"not JSON at all": []byte("vault:v1:"),
	} {
		if k, err := recording.ParsePublicKeys(b); err == nil {
			t.Errorf("%s: read %v", name, k)
		}
	}
	keys, err := recording.ParsePublicKeys(keyFile(t, "ed25519", false, map[string]string{"1": b64(pub), "2": b64(pub)}))
	if err != nil || len(keys) != 2 || !bytes.Equal(keys[2], pub) {
		t.Errorf("two versions: %v, %v", keys, err)
	}
}

// A recording sealed by a key made here verifies from a file of its public
// key alone, as an auditor outside the cluster holds it; the file of another
// key refuses it.
func TestVerifyPublicKeyFile(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	st := recorded(t)
	seal(t, st, &recordingtest.Signer{Key: priv})
	keys, err := recording.ParsePublicKeys(keyFile(t, "ed25519", false, map[string]string{"1": b64(pub)}))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := recording.Verify(ctx, st, keys, prefix); err != nil || m.Subject != "jane.roe@example.org" {
		t.Fatalf("verified by the public key: %v", err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	others, err := recording.ParsePublicKeys(keyFile(t, "ed25519", false, map[string]string{"1": b64(other)}))
	if err != nil {
		t.Fatal(err)
	}
	var ie *recording.IntegrityError
	if _, err := recording.Verify(ctx, st, others, prefix); !errors.As(err, &ie) {
		t.Fatalf("verified by another key's file: %v", err)
	}
}
