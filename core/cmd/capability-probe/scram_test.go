package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"regexp"
	"strconv"
	"testing"
)

func b64d(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 %q: %v", s, err)
	}
	return b
}

// scramProofHolds says whether proof is a valid client proof for keys and authMessage: the client
// key it carries hashes to the stored key (RFC 5802, 3).
func scramProofHolds(keys scramKeys, authMessage string, proof []byte) bool {
	sig := scramHMAC(keys.stored, authMessage)
	if len(proof) != len(sig) {
		return false
	}
	clientKey := make([]byte, len(proof))
	for i := range proof {
		clientKey[i] = proof[i] ^ sig[i]
	}
	sum := sha256.Sum256(clientKey)
	return hmac.Equal(sum[:], keys.stored)
}

// TestScramDeriveMatchesRFC7677 checks the derivation against the exchange of RFC 7677, 3 (user
// "user", password "pencil"): the client's proof must verify against the stored key and the server
// signature must be the one the RFC gives.
func TestScramDeriveMatchesRFC7677(t *testing.T) {
	const authMessage = "n=user,r=rOprNGfwEbeRWgbNEkqO," +
		"r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096," +
		"c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
	keys, err := scramDerive("pencil", b64d(t, "W22ZaJ0SNY7soEsUEjb6gQ=="), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !scramProofHolds(keys, authMessage, b64d(t, "dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")) {
		t.Error("the client proof of RFC 7677 does not verify against the derived stored key")
	}
	if got := base64.StdEncoding.EncodeToString(scramHMAC(keys.server, authMessage)); got != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Errorf("server signature %s, want the one of RFC 7677", got)
	}
	other, err := scramDerive("pencil2", b64d(t, "W22ZaJ0SNY7soEsUEjb6gQ=="), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if scramProofHolds(other, authMessage, b64d(t, "dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")) {
		t.Error("the RFC's proof verifies against the keys of another password")
	}
}

var verifierShape = regexp.MustCompile(`^SCRAM-SHA-256\$([0-9]+):([A-Za-z0-9+/=]+)\$([A-Za-z0-9+/=]+):([A-Za-z0-9+/=]+)$`)

// verifierMatches says whether a verifier as PostgreSQL stores it in pg_authid belongs to password.
func verifierMatches(t *testing.T, verifier, password string) bool {
	t.Helper()
	m := verifierShape.FindStringSubmatch(verifier)
	if m == nil {
		t.Fatalf("verifier %q is not SCRAM-SHA-256$<rounds>:<salt>$<StoredKey>:<ServerKey>", verifier)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	keys, err := scramDerive(password, b64d(t, m[2]), n)
	if err != nil {
		t.Fatal(err)
	}
	return hmac.Equal(keys.stored, b64d(t, m[3])) && hmac.Equal(keys.server, b64d(t, m[4]))
}

func TestScramVerifierIsWhatPostgreSQLStores(t *testing.T) {
	salt := []byte("0123456789abcdef")
	v, err := scramVerifier(testSecret, salt)
	if err != nil {
		t.Fatal(err)
	}
	m := verifierShape.FindStringSubmatch(v)
	if m == nil || m[1] != "4096" || string(b64d(t, m[2])) != string(salt) {
		t.Fatalf("verifier %q: want 4096 rounds and the salt given", v)
	}
	if !verifierMatches(t, v, testSecret) {
		t.Error("the verifier does not belong to its password")
	}
	if verifierMatches(t, v, testSecret+"x") {
		t.Error("the verifier belongs to another password too")
	}
	if regexp.MustCompile(regexp.QuoteMeta(testSecret)).MatchString(v) {
		t.Error("the verifier holds the password")
	}
	again, err := scramVerifier(testSecret, []byte("fedcba9876543210"))
	if err != nil || again == v {
		t.Errorf("another salt gave %q (err %v), want another verifier", again, err)
	}
	if _, err := scramVerifier(testSecret, nil); err == nil {
		t.Error("an empty salt made a verifier")
	}
}
