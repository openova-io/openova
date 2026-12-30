package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// scramIterations is the PBKDF2 round count PostgreSQL itself uses for a SCRAM-SHA-256 verifier
// (scram_iterations, default 4096).
const scramIterations = 4096

// scramKeys are the stored key and the server key of a SCRAM-SHA-256 verifier (RFC 5802, 3;
// RFC 7677).
type scramKeys struct {
	stored []byte
	server []byte
}

func scramDerive(password string, salt []byte, rounds int) (scramKeys, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, rounds, sha256.Size)
	if err != nil {
		return scramKeys{}, err
	}
	clientKey := scramHMAC(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	return scramKeys{stored: stored[:], server: scramHMAC(salted, "Server Key")}, nil
}

func scramHMAC(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// scramVerifier is the value PostgreSQL stores in pg_authid.rolpassword for a password:
// SCRAM-SHA-256$<rounds>:<salt>$<StoredKey>:<ServerKey>. ALTER ROLE ... PASSWORD with this
// value sets the password without the password itself ever reaching the server, its statement
// log or its process list.
func scramVerifier(password string, salt []byte) (string, error) {
	if len(salt) == 0 {
		return "", fmt.Errorf("empty salt")
	}
	k, err := scramDerive(password, salt, scramIterations)
	if err != nil {
		return "", err
	}
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, b64(salt), b64(k.stored), b64(k.server)), nil
}
