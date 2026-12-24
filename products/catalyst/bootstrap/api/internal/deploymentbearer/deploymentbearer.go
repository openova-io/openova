// Package deploymentbearer mints and checks the bearer that a new cluster
// presents when it posts back to the catalyst-api that created it (its
// kubeconfig, the kubeconfig of a secondary region, its first-boot log).
//
// Only the SHA-256 of the token is stored on the deployment record; the
// plaintext goes into the user data of that one cluster and nowhere else.
package deploymentbearer

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
)

// New mints a bearer: 32 bytes of crypto/rand as 64 hex characters, and the
// SHA-256 of that text, which is what the record keeps (issue #183, option D).
// It fails only when crypto/rand does; the caller answers with a 500, never
// with a weaker token.
func New() (plaintext, hashHex string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("crypto/rand: %w", err)
	}
	plaintext = hex.EncodeToString(raw)
	return plaintext, Hash(plaintext), nil
}

// Hash returns the hex SHA-256 of a bearer.
func Hash(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// Token returns the token of an Authorization header, or "" when the header
// carries none. The scheme is matched without regard to case (RFC 6750 §2.1).
func Token(header string) string {
	const prefix = "bearer "
	header = strings.TrimSpace(header)
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

// Refusal is the answer to a request whose bearer is not the deployment's.
type Refusal struct {
	Status int
	Body   map[string]string
}

// Check compares the bearer of header with storedHash in constant time. It
// returns nil when they match, a 401 when the header carries no bearer, and a
// 403 when the record holds no hash or another one. refusing completes the
// sentence for a record without a hash ("refusing <...>").
func Check(header, storedHash, refusing string) *Refusal {
	refuse := func(status int, code, detail string) *Refusal {
		return &Refusal{Status: status, Body: map[string]string{"error": code, "detail": detail}}
	}
	token := Token(header)
	if token == "" {
		return refuse(http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <token> header is required")
	}
	if storedHash == "" {
		return refuse(http.StatusForbidden, "no-bearer-hash", "this deployment has no bearer hash on record; refusing "+refusing)
	}
	if subtle.ConstantTimeCompare([]byte(Hash(token)), []byte(storedHash)) != 1 {
		return refuse(http.StatusForbidden, "invalid-bearer", "bearer token does not match the deployment's expected hash")
	}
	return nil
}
