package sessions

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

// ErrKeysUnavailable means that the realm's key set could not be fetched: the
// token is neither good nor bad.
var ErrKeysUnavailable = errors.New("sessions: the realm's key set cannot be reached")

// Verifier is the check of a session token. A field that is not set matches
// nothing: what is not configured is refused.
type Verifier struct {
	// Key and KeyID are the control-plane API's own public key, Issuer the
	// claim iss of the sessions and agent tokens it signs.
	Key    *rsa.PublicKey
	KeyID  string
	Issuer string
	// RealmKeys is the realm's key set, RealmIssuers the names under which the
	// realm issues tokens, RealmClient the console's client.
	RealmKeys    *JWKSCache
	RealmIssuers []string
	RealmClient  string
	// Ended is the record of sessions that ended before their expiry; nil = an
	// installation without one (endedsessions.FromEnvironment).
	Ended *endedsessions.Record
}

// Verify answers nil for a session: a token signed by the control-plane API or
// by the realm, held to the rule of the key that verified it (rules.go), whose
// session was not ended since. ErrKeysUnavailable and
// endedsessions.ErrUnavailable say that nobody could tell.
func (v Verifier) Verify(ctx context.Context, rawToken string) error {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return fmt.Errorf("sessions: malformed JWT (expected 3 parts, got %d)", len(parts))
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return fmt.Errorf("sessions: decode JWT header: %w", err)
	}
	var header struct {
		Kid string `json:"kid"`
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return fmt.Errorf("sessions: parse JWT header: %w", err)
	}
	if header.Alg != "RS256" {
		return fmt.Errorf("sessions: unsupported alg %s (expected RS256)", header.Alg)
	}

	key, own, err := v.keyFor(ctx, header.Kid)
	if err != nil {
		return err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("sessions: decode JWT signature: %w", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return fmt.Errorf("sessions: JWT signature invalid: %w", err)
	}

	// Issuer, kind, client or audience, and expiry.
	s, err := ReadStamp(rawToken)
	if err != nil {
		return err
	}
	if own {
		err = s.ownToken(v.Issuer, time.Now())
	} else {
		err = s.realmToken(v.RealmIssuers, v.RealmClient, time.Now())
	}
	if err != nil {
		return err
	}
	// The token is good; was its session ended since it was given?
	return v.Ended.Check(ctx, s.EndedSession(rawToken))
}

// keyFor chooses the key that has to verify a token whose header names kid,
// and tells whether it is the control-plane API's own.
//
// The API's sessions name no key, its agent tokens name its own: both are
// verified without a fetch of the realm's key set. A key that neither names is
// tried with the own key last (some signers stamp a key identifier).
func (v Verifier) keyFor(ctx context.Context, kid string) (key *rsa.PublicKey, own bool, err error) {
	if v.Key != nil && (kid == "" || kid == v.KeyID) {
		return v.Key, true, nil
	}
	if v.RealmKeys == nil {
		return nil, false, fmt.Errorf("sessions: no key verifies a token of kid %q", kid)
	}
	keys, err := v.RealmKeys.Keys(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}
	for _, k := range keys {
		if k.Kid != kid {
			continue
		}
		key, err := k.publicKey()
		if err != nil {
			return nil, false, fmt.Errorf("sessions: build RSA key from JWK: %w", err)
		}
		return key, false, nil
	}
	if v.Key != nil {
		return v.Key, true, nil
	}
	return nil, false, fmt.Errorf("sessions: no JWKS key for kid %q", kid)
}
