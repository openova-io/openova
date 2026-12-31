package handoverjwt

import (
	"bytes"
	"crypto/rsa"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// stored returns a signer whose key lies in a folder, as in the process.
func stored(t *testing.T) (*Signer, string, string) {
	t.Helper()
	dir := t.TempDir()
	keyPath, pubPath := filepath.Join(dir, "private.pem"), filepath.Join(dir, "public.jwk")
	s, err := LoadOrGenerate(keyPath, pubPath, "https://console.site.example", 0)
	if err != nil {
		t.Fatal(err)
	}
	return s, keyPath, pubPath
}

func sign(t *testing.T, s *Signer) string {
	t.Helper()
	token, err := s.SignCustomClaims(jwt.MapClaims{"sub": "a@b.example"})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func verifies(token string, pub *rsa.PublicKey) bool {
	_, err := jwt.Parse(token, func(*jwt.Token) (any, error) { return pub, nil })
	return err == nil
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRenewReplacesTheKeyEverywhereItIsKept(t *testing.T) {
	s, keyPath, pubPath := stored(t)
	before, oldID := read(t, keyPath), s.KeyID()
	older := sign(t, s)

	for range 2 { // a repeat makes one more key
		present, ends := s.KeyID(), s.InUse()
		var published [][][]byte
		var inUse []string
		replaced, renewed, err := s.Renew(func(keys ...[]byte) error {
			published, inUse = append(published, keys), append(inUse, s.KeyID())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if replaced != present || renewed == present || renewed != s.KeyID() {
			t.Fatalf("Renew = %s, %s; the key was %s and is %s", replaced, renewed, present, s.KeyID())
		}
		next := read(t, pubPath)
		if len(published) != 2 || len(published[0]) != 2 || bytes.Equal(published[0][0], next) || !bytes.Equal(published[0][1], next) {
			t.Fatal("publish did not get the present and the new public key first")
		}
		if len(published[1]) != 1 || !bytes.Equal(published[1][0], next) {
			t.Fatal("publish did not get the new public key alone at the end")
		}
		if ends.Err() == nil || s.InUse().Err() != nil {
			t.Fatalf("the replaced key is in use: %v, the new one: %v", ends.Err() == nil, s.InUse().Err() == nil)
		}
		if inUse[0] != present || inUse[1] != renewed {
			t.Fatalf("published while signing with %v, want %s and then %s", inUse, present, renewed)
		}
	}

	if bytes.Equal(before, read(t, keyPath)) {
		t.Fatal("the stored key is the one from before")
	}
	pub, id := s.VerificationKey()
	if id == oldID || verifies(older, pub) {
		t.Fatal("a token of the replaced key still verifies")
	}
	if !verifies(sign(t, s), pub) {
		t.Fatal("a token of the new key does not verify")
	}
	restarted, err := LoadOrGenerate(keyPath, pubPath, "https://console.site.example", 0)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.KeyID() != id {
		t.Fatal("a restarted process does not load the new key")
	}
	files, err := os.ReadDir(filepath.Dir(keyPath))
	if err != nil || len(files) != 2 {
		t.Fatalf("the folder holds %v (%v), want the two key files only", files, err)
	}
	if st, err := os.Stat(keyPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode of the stored key: %v (%v)", st.Mode(), err)
	}
}

func TestRenewKeepsThePresentKeyWhenItFails(t *testing.T) {
	s, keyPath, _ := stored(t)
	before, id := read(t, keyPath), s.KeyID()
	if _, renewed, err := s.Renew(func(...[]byte) error { return errors.New("not published") }); err == nil || renewed != "" {
		t.Fatalf("Renew = %q, %v", renewed, err)
	}
	// The place of the new file is taken by a folder: it cannot be written.
	if err := os.MkdirAll(filepath.Join(keyPath+".new", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, renewed, err := s.Renew(nil); err == nil || renewed != "" {
		t.Fatalf("Renew = %q, %v", renewed, err)
	}
	if s.KeyID() != id || s.InUse().Err() != nil || !bytes.Equal(before, read(t, keyPath)) {
		t.Fatal("a failed renewal changed the key")
	}

	bare, err := New(before, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bare.Renew(nil); err == nil {
		t.Fatal("a signer without a stored key was renewed")
	}
}

// TestRenewWhileTokensAreSigned holds the named key and the signing key of a
// token together while the key changes; -race sees an unguarded read.
func TestRenewWhileTokensAreSigned(t *testing.T) {
	s, _, _ := stored(t)
	var mu sync.Mutex
	keys := map[string]*rsa.PublicKey{}
	note := func() {
		pub, id := s.VerificationKey()
		mu.Lock()
		keys[id] = pub
		mu.Unlock()
	}
	note()
	stop := make(chan struct{})
	var tokens []string
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				token, err := s.SignCustomClaimsWithKeyID(jwt.MapClaims{"sub": "x"})
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				tokens = append(tokens, token)
				mu.Unlock()
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	for range 3 {
		if _, _, err := s.Renew(nil); err != nil {
			t.Error(err)
		}
		note()
	}
	close(stop)
	wg.Wait()
	for _, token := range tokens {
		if _, err := jwt.Parse(token, func(tk *jwt.Token) (any, error) { return keys[tk.Header["kid"].(string)], nil }); err != nil {
			t.Fatalf("a token names a key that did not sign it: %v", err)
		}
	}
}
