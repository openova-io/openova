package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

// DocumentKey is the entry of the Secret catalyst-handover-jwt-public under
// which the control-plane API publishes its Document. The Secret holds public
// keys only; a service mounts this one entry as a file.
const DocumentKey = "session-check.json"

// realmKeysLifetime is how long the realm's key set is used before it is
// fetched again.
const realmKeysLifetime = 10 * time.Minute

// Document is the public half of the control-plane API's session check: what
// another service needs to decide as the API does. It holds no secret.
type Document struct {
	// Key is the API's own public key, Issuer the claim iss of what it signs.
	Key    *JWK   `json:"key,omitempty"`
	Issuer string `json:"issuer"`
	// RealmKeysURL is where the realm's key set is read inside the cluster.
	RealmKeysURL string   `json:"realmKeysURL"`
	RealmIssuers []string `json:"realmIssuers"`
	RealmClient  string   `json:"realmClient"`
}

// Document states the check for another service.
func (v Verifier) Document() Document {
	d := Document{Issuer: v.Issuer, RealmIssuers: v.RealmIssuers, RealmClient: v.RealmClient}
	if v.Key != nil {
		d.Key = jwkOf(v.Key, v.KeyID)
	}
	if v.RealmKeys != nil {
		d.RealmKeysURL = v.RealmKeys.url
	}
	return d
}

// NewVerifier is the check that raw, a Document in JSON, states, with the
// record of ended sessions the service reads itself. A document that names
// neither a key nor a key set is an error: it could verify nothing.
func NewVerifier(raw []byte, ended *endedsessions.Record) (Verifier, error) {
	var d Document
	if err := json.Unmarshal(raw, &d); err != nil {
		return Verifier{}, fmt.Errorf("sessions: read the session check: %w", err)
	}
	if d.Key == nil && d.RealmKeysURL == "" {
		return Verifier{}, errors.New("sessions: the session check names no key")
	}
	v := Verifier{Issuer: d.Issuer, RealmIssuers: d.RealmIssuers, RealmClient: d.RealmClient, Ended: ended}
	if d.Key != nil {
		key, err := d.Key.publicKey()
		if err != nil {
			return Verifier{}, fmt.Errorf("sessions: read the session check: %w", err)
		}
		v.Key, v.KeyID = key, d.Key.Kid
	}
	if d.RealmKeysURL != "" {
		v.RealmKeys = NewJWKSCache(d.RealmKeysURL, realmKeysLifetime)
	}
	return v, nil
}
