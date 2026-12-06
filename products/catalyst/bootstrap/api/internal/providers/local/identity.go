// identity.go: the cloud identity of a Sovereign on the local pack
// (providers.IdentityManager), kept by the machine driver.
//
// The pack has no cloud account, so the machine driver is its identity
// service. The identity of a deployment is named namePrefix (the module's
// name prefix). Each key of it is one volume of the machine driver named
// <identity>-identity-<slot>, slot 1 or 2, whose labels hold the identity,
// the key id, the SHA-256 of the key's secret and the request id that made
// it. The secret itself is never stored: it is told once, in the answer of
// the call that makes it. A volume name is unique, so the two slots bound an
// identity to two keys even when two calls race, and the wipe of the
// deployment (its sweep of the volumes of the prefix) retires the identity.
//
// Who may do what. mint is signed by the operator credential of the pack,
// the address of the machine driver (runner_socket). rotate and revoke are
// signed by a key of the identity (access_key and secret_key). probe of
// credentials without a key asks whether the machine driver answers; with a
// key, whether that key is live.

package local

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.IdentityManager = (*Provider)(nil)

// Credential keys of a key of the identity.
const (
	credAccessKey = "access_key"
	credSecretKey = "secret_key"
)

// Labels of a key volume.
const (
	labelIdentity = "catalyst.openova.io/identity"
	labelKeyID    = "catalyst.openova.io/key-id"
	labelKeyHash  = "catalyst.openova.io/key-sha256"
	labelRequest  = "catalyst.openova.io/request-id"
)

// keySlots are the slots of an identity's keys: at most two keys, the old
// and the new one of a rotation.
var keySlots = []string{"1", "2"}

// identityKey is one key of an identity, read from its volume.
type identityKey struct {
	volume, identity, keyID, hash, request string
}

// slot is the slot of k: the part of its volume name after the last dash.
func (k identityKey) slot() string { return k.volume[strings.LastIndex(k.volume, "-")+1:] }

// keyVolume is the volume name of slot of identity.
func keyVolume(identity, slot string) string { return identity + "-identity-" + slot }

// MintIdentity implements providers.IdentityManager: the identity of the
// deployment and its first key. A repeat of the request id of the identity's
// key replaces that key; an identity that holds a key of another request is
// refused.
func (p *Provider) MintIdentity(ctx context.Context, in providers.IdentityInput) (providers.IdentityOutput, error) {
	identity, err := identityName(in)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	e, err := p.engine(runnerSocket(in.Creds))
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	keys, err := e.identityKeys(ctx, identity)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	if k, ok := byRequest(keys, in.RequestID); ok {
		return e.replaceKey(ctx, in, k)
	}
	if len(keys) > 0 {
		return providers.IdentityOutput{}, fmt.Errorf("local: the identity %s already holds %d key(s) of another request; a new key of it is made by rotate, signed with one of them", identity, len(keys))
	}
	return e.makeKey(ctx, in, identity, keys)
}

// RotateKey implements providers.IdentityManager: a second key of the
// identity whose key signs the call. A repeat of the request id replaces the
// key that request made; an identity that holds two keys is refused, so a
// third key never exists.
func (p *Provider) RotateKey(ctx context.Context, in providers.IdentityInput) (providers.IdentityOutput, error) {
	identity, err := identityName(in)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	e, err := p.engine(runnerSocket(in.Creds))
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	signer, err := e.signer(ctx, in.Creds)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	if signer.identity != identity {
		return providers.IdentityOutput{}, fmt.Errorf("local: the key that signs the call is a key of the identity %s, not of %s", signer.identity, identity)
	}
	keys, err := e.identityKeys(ctx, identity)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	if k, ok := byRequest(keys, in.RequestID); ok {
		if k.keyID == signer.keyID {
			return providers.IdentityOutput{}, fmt.Errorf("local: the request id %s made the key that signs the call; a rotation needs a request id of its own", in.RequestID)
		}
		return e.replaceKey(ctx, in, k)
	}
	if len(keys) >= len(keySlots) {
		return providers.IdentityOutput{}, fmt.Errorf("local: the identity %s holds %d keys; revoke the old key before the next rotation", identity, len(keys))
	}
	return e.makeKey(ctx, in, identity, keys)
}

// RevokeKey implements providers.IdentityManager: deletes the key KeyID of
// the identity whose key signs the call. A key the identity does not hold
// (already revoked) is done. The signing key may revoke itself: the revoke
// of the last key retires the identity.
func (p *Provider) RevokeKey(ctx context.Context, in providers.IdentityInput) error {
	if strings.TrimSpace(in.KeyID) == "" {
		return errors.New("local: revoke needs the id of the key to delete")
	}
	e, err := p.engine(runnerSocket(in.Creds))
	if err != nil {
		return err
	}
	signer, err := e.signer(ctx, in.Creds)
	if err != nil {
		return err
	}
	keys, err := e.identityKeys(ctx, signer.identity)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.keyID == in.KeyID {
			if err := e.remove(ctx, kindVolumes, k.volume); err != nil {
				return fmt.Errorf("local: revoke the key %s: %w", in.KeyID, err)
			}
			return nil
		}
	}
	return nil
}

// ProbeKey implements providers.KeyProber. Credentials without a key: true
// when the machine driver answers its ping. With a key: true when a volume
// of that key id holds the hash of the secret, false when none does. An
// error of the machine driver is "not known".
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	id, secret := strings.TrimSpace(creds.Get(credAccessKey)), creds.Get(credSecretKey)
	e, err := p.engine(runnerSocket(creds))
	if err != nil {
		return false, err
	}
	if id == "" && secret == "" {
		if err := e.ping(ctx); err != nil {
			return false, fmt.Errorf("local: the machine driver does not answer: %w", err)
		}
		return true, nil
	}
	if id == "" || secret == "" {
		return false, fmt.Errorf("local: a key is the pair %s and %s; one of them is empty", credAccessKey, credSecretKey)
	}
	keys, err := e.keyVolumes(ctx, labelKeyID+"="+id)
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if sameHash(k.hash, secret) {
			return true, nil
		}
	}
	return false, nil
}

// identityName is the identity of the deployment of in. It refuses a call
// without a request id: idempotency needs one.
func identityName(in providers.IdentityInput) (string, error) {
	if strings.TrimSpace(in.RequestID) == "" {
		return "", errors.New("local: the request id is required")
	}
	return namePrefix(in.SovereignFQDN, in.DeploymentID)
}

// byRequest returns the key of keys that request made.
func byRequest(keys []identityKey, request string) (identityKey, bool) {
	for _, k := range keys {
		if k.request == request {
			return k, true
		}
	}
	return identityKey{}, false
}

// sameHash reports whether hash is the SHA-256 of secret, in constant time.
func sameHash(hash, secret string) bool {
	sum := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare([]byte(hash), []byte(hex.EncodeToString(sum[:]))) == 1
}

// signer is the key in creds: refused unless both halves are given and a
// key volume of that id holds the hash of the secret.
func (e *engine) signer(ctx context.Context, creds providers.ProviderCreds) (identityKey, error) {
	id, secret := strings.TrimSpace(creds.Get(credAccessKey)), creds.Get(credSecretKey)
	if id == "" || secret == "" {
		return identityKey{}, fmt.Errorf("local: the call is signed by a key of the identity: credentials %s and %s", credAccessKey, credSecretKey)
	}
	keys, err := e.keyVolumes(ctx, labelKeyID+"="+id)
	if err != nil {
		return identityKey{}, err
	}
	for _, k := range keys {
		if sameHash(k.hash, secret) {
			return k, nil
		}
	}
	return identityKey{}, errors.New("local: the key that signs the call is not accepted")
}

// makeKey makes a key of identity for in in the first slot keys leaves
// free.
func (e *engine) makeKey(ctx context.Context, in providers.IdentityInput, identity string, keys []identityKey) (providers.IdentityOutput, error) {
	used := map[string]bool{}
	for _, k := range keys {
		used[k.slot()] = true
	}
	for _, slot := range keySlots {
		if !used[slot] {
			return e.claim(ctx, in, identity, slot)
		}
	}
	return providers.IdentityOutput{}, fmt.Errorf("local: the identity %s has no free key slot", identity)
}

// replaceKey removes k, the key of a repeated request whose answer the
// caller does not hold, and makes the key of that request again in its
// slot.
func (e *engine) replaceKey(ctx context.Context, in providers.IdentityInput, k identityKey) (providers.IdentityOutput, error) {
	if err := e.remove(ctx, kindVolumes, k.volume); err != nil {
		return providers.IdentityOutput{}, fmt.Errorf("local: replace the key of request %s: %w", in.RequestID, err)
	}
	return e.claim(ctx, in, k.identity, k.slot())
}

// claim makes a new key in slot of identity. The volume is created and read
// back: when another call took the slot first, the volume carries its key
// and the call is refused.
func (e *engine) claim(ctx context.Context, in providers.IdentityInput, identity, slot string) (providers.IdentityOutput, error) {
	keyID, err := randomHex(10)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	keyID = "lk" + keyID
	secret, err := randomHex(32)
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	sum := sha256.Sum256([]byte(secret))
	name := keyVolume(identity, slot)
	body, err := json.Marshal(map[string]any{"Name": name, "Labels": map[string]string{
		labelIdentity: identity, labelKeyID: keyID, labelKeyHash: hex.EncodeToString(sum[:]), labelRequest: in.RequestID,
	}})
	if err != nil {
		return providers.IdentityOutput{}, err
	}
	if _, err := e.send(ctx, http.MethodPost, "/volumes/create", nil, body); err != nil {
		return providers.IdentityOutput{}, fmt.Errorf("local: make a key of %s: %w", identity, err)
	}
	got, err := e.do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil)
	if err != nil {
		return providers.IdentityOutput{}, fmt.Errorf("local: read back the key of %s: %w", identity, err)
	}
	var v struct {
		Labels map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal(got, &v); err != nil {
		return providers.IdentityOutput{}, fmt.Errorf("local: read back the key of %s: %w", identity, err)
	}
	if v.Labels[labelKeyID] != keyID {
		return providers.IdentityOutput{}, fmt.Errorf("local: the key slot %s of %s was taken by another call at the same time", slot, identity)
	}
	creds := map[string]string{credAccessKey: keyID, credSecretKey: secret}
	if s := strings.TrimSpace(in.Creds.Get(credRunnerSocket)); s != "" {
		creds[credRunnerSocket] = s
	}
	return providers.IdentityOutput{Identity: identity, KeyID: keyID, Creds: providers.ProviderCreds{Raw: creds}}, nil
}

// randomHex is n random bytes in hex.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("local: random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// identityKeys lists the keys of identity.
func (e *engine) identityKeys(ctx context.Context, identity string) ([]identityKey, error) {
	keys, err := e.keyVolumes(ctx, labelIdentity+"="+identity)
	if err != nil {
		return nil, err
	}
	var out []identityKey
	for _, k := range keys {
		if k.identity == identity {
			out = append(out, k)
		}
	}
	return out, nil
}

// keyVolumes lists the key volumes that carry the label filter label
// ("<key>=<value>").
func (e *engine) keyVolumes(ctx context.Context, label string) ([]identityKey, error) {
	f, err := json.Marshal(map[string][]string{"label": {label}})
	if err != nil {
		return nil, err
	}
	body, err := e.do(ctx, http.MethodGet, "/volumes", url.Values{"filters": {string(f)}})
	if err != nil {
		return nil, fmt.Errorf("local: list the keys: %w", err)
	}
	var vols struct {
		Volumes []struct {
			Name   string            `json:"Name"`
			Labels map[string]string `json:"Labels"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(body, &vols); err != nil {
		return nil, fmt.Errorf("local: list the keys: %w", err)
	}
	var out []identityKey
	for _, v := range vols.Volumes {
		k := identityKey{volume: v.Name, identity: v.Labels[labelIdentity], keyID: v.Labels[labelKeyID],
			hash: v.Labels[labelKeyHash], request: v.Labels[labelRequest]}
		if k.keyID != "" && k.hash != "" && k.identity != "" && slices.Contains(keySlots, k.slot()) && k.volume == keyVolume(k.identity, k.slot()) {
			out = append(out, k)
		}
	}
	return out, nil
}
