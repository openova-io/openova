package main

import (
	"crypto/rsa"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/openova-mcp/internal/tools"
)

func jwks(keys ...*rsa.PrivateKey) string {
	doc := `{"keys":[`
	for i, k := range keys {
		if i > 0 {
			doc += ","
		}
		doc += asJWK(&k.PublicKey)
	}
	return doc + "]}"
}

func bearerOf(t *testing.T, k *rsa.PrivateKey) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": "a@b.example", "email": "a@b.example", "typ": "session", "role": "sovereign-admin",
		"exp": time.Now().Add(time.Hour).Unix()}).SignedString(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestThePublishedSetIsTheWholeAnswer: a key that is in public.jwk but not in
// the published set verifies nothing; without a set public.jwk is used.
func TestThePublishedSetIsTheWholeAnswer(t *testing.T) {
	first, own := genKey(t), genKey(t)
	t.Setenv("OPENOVA_MCP_VERIFY", "rs256")
	t.Setenv("OPENOVA_MCP_RS256_PUBKEY_PEM", asJWK(&first.PublicKey))
	for name, c := range map[string]struct {
		set        string
		first, own bool
	}{
		"no set is published":        {"", true, false},
		"both keys are in the set":   {jwks(first, own), true, true},
		"the set holds one key":      {jwks(own), false, true},
		"a set that cannot be read":  {`{"keys":`, false, false},
		"a set without a usable key": {`{"keys":[]}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OPENOVA_MCP_RS256_PUBKEY_SET", c.set)
			r, err := buildResolver()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Resolve(bearerOf(t, first)); (err == nil) != c.first {
				t.Errorf("the key of public.jwk: %v", err)
			}
			if _, err := r.Resolve(bearerOf(t, own)); (err == nil) != c.own {
				t.Errorf("the Sovereign's own key: %v", err)
			}
		})
	}
}

// TestARunningServerFollowsTheKeySetFile: the stdio server takes a renewed key
// from the next call on and refuses the replaced one.
func TestARunningServerFollowsTheKeySetFile(t *testing.T) {
	older, renewed := genKey(t), genKey(t)
	file := filepath.Join(t.TempDir(), "signers.jwks")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENOVA_MCP_VERIFY", "rs256")
	t.Setenv("OPENOVA_MCP_RS256_PUBKEY_SET", jwks(older)) // what the launcher read at start
	t.Setenv(keySetFileVar, file)
	write(jwks(older))
	r, err := buildResolver()
	if err != nil {
		t.Fatal(err)
	}
	s := newStdioServer(tools.NewRegistry(nil), r, io.Discard)
	accepts := func(k *rsa.PrivateKey) bool {
		_, err := s.resolveBearer(bearerOf(t, k))
		return err == nil
	}
	if !accepts(older) || accepts(renewed) {
		t.Fatal("before the renewal the key in use is not the one that counts")
	}
	write(jwks(renewed))
	if accepts(older) || !accepts(renewed) {
		t.Fatal("the running server did not follow the renewed key set")
	}
	write("")
	if accepts(older) || !accepts(renewed) {
		t.Fatal("an empty file changed the keys in use")
	}
}
