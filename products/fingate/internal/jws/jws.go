// Package jws signs and verifies the detached signatures of the open-banking documents. A
// detached signature is a compact JWS with an empty payload part, carried in the
// x-jws-signature header, over the body of the request or of the answer it travels with.
//
// The header names its algorithm (PS256), its key, and the three critical claims of the
// standard: the time it was made (iat), the party that made it (iss) and the trust anchor of
// that party (tan). The payload is the body as it was sent, base64url-encoded in the signing
// input; the b64 header claim is refused.
//
// The resource server never holds its private key: a Signer returns the signature of a
// signing input, and Transit is the Signer of the OpenBao transit engine.
package jws

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The critical claims of every signature, in the order SignDetached writes them.
const (
	ClaimIssuedAt    = "http://openbanking.org.uk/iat"
	ClaimIssuer      = "http://openbanking.org.uk/iss"
	ClaimTrustAnchor = "http://openbanking.org.uk/tan"
)

// Algorithm is the only signing algorithm: RSASSA-PSS with SHA-256 and a salt of the hash's length.
const Algorithm = "PS256"

// Skew is how far ahead of the clock the iat claim of a verified signature may be.
const Skew = 60 * time.Second

// MaxAge is how far behind the clock the iat claim of a verified signature may be: the 24 hours
// an idempotency key is kept, so a signed request is never older than the key that replays it.
const MaxAge = 24 * time.Hour

var critical = []string{ClaimIssuedAt, ClaimIssuer, ClaimTrustAnchor}

// Error is a signature that is not valid. Rule names the check it failed: "form", "alg",
// "kid", "crit", "b64", "iss", "iat", "tan" or "signature".
type Error struct {
	Rule   string
	Reason string
}

func (e *Error) Error() string { return "jws: " + e.Rule + ": " + e.Reason }

func invalid(rule, format string, a ...any) *Error {
	return &Error{Rule: rule, Reason: fmt.Sprintf(format, a...)}
}

// Verify checks the detached signature compact over payload: its form, an algorithm that is
// PS256 and in algs, a key of keys, the three critical claims and no other, the issuer, an iat
// that is a whole number of seconds not more than Skew ahead of now nor MaxAge behind it, the
// trust anchor, and the signature itself. A signature that
// fails a check returns an *Error.
func Verify(compact string, payload []byte, keys map[string]*rsa.PublicKey, issuer, trustAnchor string, algs []string, now time.Time) error {
	parts := strings.Split(compact, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return invalid("form", "the signature is not a compact JWS")
	}
	if parts[1] != "" {
		return invalid("form", "the signature carries a payload; it must be detached")
	}
	rawHeader, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	sig, err2 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil {
		return invalid("form", "a part of the signature is not base64url")
	}
	var h map[string]json.RawMessage
	if json.Unmarshal(rawHeader, &h) != nil || h == nil {
		return invalid("form", "the header is not a JSON object")
	}
	var alg, kid string
	if text(h, "alg", &alg) != nil || alg != Algorithm || !slices.Contains(algs, alg) {
		return invalid("alg", "algorithm %q is not allowed", alg)
	}
	if text(h, "kid", &kid) != nil || kid == "" {
		return invalid("kid", "the header names no key")
	}
	key, ok := keys[kid]
	if !ok {
		return invalid("kid", "key %q is not in the partner's key set", kid)
	}
	if _, ok := h["b64"]; ok {
		return invalid("b64", "the header has b64, which is not supported")
	}
	var crit []string
	if json.Unmarshal(h["crit"], &crit) != nil || len(crit) != len(critical) {
		return invalid("crit", "crit must name exactly the claims %v", critical)
	}
	for _, c := range critical {
		if !slices.Contains(crit, c) {
			return invalid("crit", "crit must name exactly the claims %v", critical)
		}
		if _, ok := h[c]; !ok {
			return invalid("crit", "the header has no %s", c)
		}
	}
	var iss, tan string
	if text(h, ClaimIssuer, &iss) != nil || iss != issuer {
		return invalid("iss", "the issuer %q is not the client %q", iss, issuer)
	}
	// The header is valid JSON, so iat is an integer in seconds exactly when its text parses as
	// one: a string, a fraction, an exponent and a value past int64 are refused here, and a
	// negative value by the lower bound below.
	secs, err := strconv.ParseInt(string(h[ClaimIssuedAt]), 10, 64)
	if err != nil {
		return invalid("iat", "iat is not a whole number of seconds")
	}
	at := time.Unix(secs, 0)
	if at.After(now.Add(Skew)) {
		return invalid("iat", "iat is more than %s ahead", Skew)
	}
	if at.Before(now.Add(-MaxAge)) {
		return invalid("iat", "iat is more than %s behind", MaxAge)
	}
	if text(h, ClaimTrustAnchor, &tan) != nil || tan != trustAnchor {
		return invalid("tan", "the trust anchor %q is not %q", tan, trustAnchor)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload)))
	if rsa.VerifyPSS(key, crypto.SHA256, digest[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) != nil {
		return invalid("signature", "the signature does not verify over the body")
	}
	return nil
}

// text decodes the string header claim name into v; a missing claim is an error.
func text(h map[string]json.RawMessage, name string, v *string) error {
	raw, ok := h[name]
	if !ok {
		return fmt.Errorf("no %s", name)
	}
	return json.Unmarshal(raw, v)
}

// Signer makes the PS256 signature of a signing input: RSASSA-PSS over its SHA-256 digest with
// a salt of 32 bytes.
type Signer interface {
	KeyID() string // the key identifier the header names, under which the public key is published
	Sign(ctx context.Context, input []byte) ([]byte, error)
}

// SignDetached returns the detached signature of payload, made by s at now, naming issuer and
// trustAnchor.
func SignDetached(ctx context.Context, s Signer, payload []byte, issuer, trustAnchor string, now time.Time) (string, error) {
	h, err := json.Marshal(struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Typ  string   `json:"typ"`
		Cty  string   `json:"cty"`
		Iat  int64    `json:"http://openbanking.org.uk/iat"`
		Iss  string   `json:"http://openbanking.org.uk/iss"`
		Tan  string   `json:"http://openbanking.org.uk/tan"`
		Crit []string `json:"crit"`
	}{Algorithm, s.KeyID(), "JOSE", "application/json", now.Unix(), issuer, trustAnchor, critical})
	if err != nil {
		return "", err
	}
	head := base64.RawURLEncoding.EncodeToString(h)
	sig, err := s.Sign(ctx, []byte(head+"."+base64.RawURLEncoding.EncodeToString(payload)))
	if err != nil {
		return "", err
	}
	return head + ".." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Caller posts a body to a path of OpenBao with a token of the service and decodes the answer;
// *registrar.OpenBao is one.
type Caller interface {
	Call(ctx context.Context, rel string, body, out any) error
}

// Transit is the Signer of an RSA key of the OpenBao transit engine. The private key never
// leaves OpenBao: Sign sends the signing input and reads back the signature of the key version.
type Transit struct {
	Caller  Caller
	Key     string // the name of the transit key
	Version int    // the version of the key that signs
	Kid     string // the key identifier under which the public key of that version is published
}

// KeyID returns the key identifier of the signing version.
func (t *Transit) KeyID() string { return t.Kid }

// Sign asks the transit engine for the PS256 signature of input by the key version.
func (t *Transit) Sign(ctx context.Context, input []byte) ([]byte, error) {
	body := map[string]any{
		"input":                base64.StdEncoding.EncodeToString(input),
		"key_version":          t.Version,
		"signature_algorithm":  "pss",
		"salt_length":          "hash",
		"marshaling_algorithm": "jws",
	}
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := t.Caller.Call(ctx, "/v1/transit/sign/"+url.PathEscape(t.Key)+"/sha2-256", body, &out); err != nil {
		return nil, fmt.Errorf("jws: transit sign: %w", err)
	}
	rest, ok := strings.CutPrefix(out.Data.Signature, "vault:v"+strconv.Itoa(t.Version)+":")
	if !ok {
		return nil, fmt.Errorf("jws: transit sign: the answer is not a signature of key version %d", t.Version)
	}
	sig, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(sig) == 0 {
		return nil, fmt.Errorf("jws: transit sign: the signature of key version %d is not base64url", t.Version)
	}
	return sig, nil
}
