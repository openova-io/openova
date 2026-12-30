package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestParentTokenVerifiesWithThePublishedKey reads the two files as a Sovereign does: the token of
// the header verifies with the JWK alone, and its claims name one Sovereign, one route and an
// expiry five minutes after its issue.
func TestParentTokenVerifiesWithThePublishedKey(t *testing.T) {
	d := t.TempDir()
	key, jwkFile, header := filepath.Join(d, "k.pem"), filepath.Join(d, "k.jwk"), filepath.Join(d, "header")
	if c := run([]string{"parent-key", "-key-out", key, "-jwk-out", jwkFile}); c != 0 {
		t.Fatalf("parent-key: exit %d", c)
	}
	if c := run([]string{"parent-token", "-key-file", key, "-fqdn", "alpha.example.test", "-purpose", "p1", "-header-out", header}); c != 0 {
		t.Fatalf("parent-token: exit %d", c)
	}
	for _, p := range []string{key, header} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v, want mode 0600", p, st, err)
		}
	}

	raw, err := os.ReadFile(jwkFile) // #nosec G304 -- a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	var jwk struct{ Kty, Alg, N, E string }
	if err := json.Unmarshal(raw, &jwk); err != nil || jwk.Kty != "RSA" || jwk.Alg != "RS256" {
		t.Fatalf("the JWK %s: %v", raw, err)
	}
	n, errN := b64.DecodeString(jwk.N)
	e, errE := b64.DecodeString(jwk.E)
	if errN != nil || errE != nil {
		t.Fatal(errN, errE)
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}

	line, err := os.ReadFile(header) // #nosec G304 -- a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	token, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "Authorization: Bearer ")
	parts := strings.Split(token, ".")
	if !ok || len(parts) != 3 {
		t.Fatal("the header file holds no bearer token of three parts")
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("the token does not verify with the JWK: %v", err)
	}
	body, err := b64.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Aud, Purpose string
		Iat, Exp     int64
	}
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != "alpha.example.test" || claims.Purpose != "p1" || time.Duration(claims.Exp-claims.Iat)*time.Second != parentTokenLife {
		t.Errorf("claims %s", body)
	}
}

func TestParentKeyAndTokenRefuse(t *testing.T) {
	d := t.TempDir()
	noKey := filepath.Join(d, "no-key")
	if err := os.WriteFile(noKey, []byte("no key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	header := filepath.Join(d, "header")
	for name, c := range map[string]struct {
		args []string
		want int
	}{
		"parent-key without -jwk-out":     {[]string{"parent-key", "-key-out", filepath.Join(d, "k")}, 1},
		"parent-key with an argument":     {[]string{"parent-key", "x"}, 2},
		"parent-token without -purpose":   {[]string{"parent-token", "-key-file", noKey, "-fqdn", "a.example.test", "-header-out", header}, 1},
		"parent-token without a key file": {[]string{"parent-token", "-key-file", filepath.Join(d, "none"), "-fqdn", "a.example.test", "-purpose", "p", "-header-out", header}, 1},
		"parent-token with no PEM block":  {[]string{"parent-token", "-key-file", noKey, "-fqdn", "a.example.test", "-purpose", "p", "-header-out", header}, 1},
	} {
		if got := run(c.args); got != c.want {
			t.Errorf("%s: exit %d, want %d", name, got, c.want)
		}
	}
	if _, err := os.Stat(header); err == nil {
		t.Error("a refused call wrote a header")
	}
}
