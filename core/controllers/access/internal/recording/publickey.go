package recording

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// PublicKeys are the public keys of the transit key by version, so a party
// that cannot sign judges a recording outside the cluster. The file they are
// read from is the answer of `bao read -format=json transit/keys/<key>` (GET
// /v1/transit/keys/<key>), which read on that one path gives.
//
// The layout is OpenBao's own, v2.7.2 as platform/openbao pins it
// (sdk/helper/keysutil/policy.go): a signature is "vault:v<version>:" and the
// standard base64 of the signature's bytes; a key of type ed25519 that is not
// derived signs the input itself, pure Ed25519 of RFC 8032, which
// ed25519.Verify checks; its public key is the standard base64 of its 32
// bytes.
type PublicKeys map[int]ed25519.PublicKey

// ParsePublicKeys reads the public keys of a transit key of type ed25519 that
// is not derived. Any other key, or a version that has no 32-byte public key,
// is refused.
func ParsePublicKeys(b []byte) (PublicKeys, error) {
	var doc struct {
		Data struct {
			Type    string `json:"type"`
			Derived bool   `json:"derived"`
			Keys    map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("not the JSON of a transit key: %v", err)
	}
	if doc.Data.Type != "ed25519" || doc.Data.Derived {
		return nil, fmt.Errorf("the transit key is of type %q, derived %t: the manifests are signed by an ed25519 key that is not derived", doc.Data.Type, doc.Data.Derived)
	}
	if len(doc.Data.Keys) == 0 {
		return nil, errors.New("the transit key has no public keys")
	}
	keys := PublicKeys{}
	for n, k := range doc.Data.Keys {
		v, err := strconv.Atoi(n)
		if err != nil || v < 1 || strconv.Itoa(v) != n {
			return nil, fmt.Errorf("%q is not a key version", n)
		}
		pub, err := base64.StdEncoding.DecodeString(k.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("key version %d has no ed25519 public key", v)
		}
		keys[v] = pub
	}
	return keys, nil
}

// Verify checks a transit signature with the public key of the version it
// names. A key version the file does not hold is an error, not a finding: the
// file may be older than the key's last rotation.
func (k PublicKeys) Verify(_ context.Context, data []byte, signature string) (bool, error) {
	m := signatureForm.FindStringSubmatch(signature)
	if m == nil {
		return false, nil
	}
	v, _ := strconv.Atoi(m[1])
	pub, ok := k[v]
	if !ok {
		return false, fmt.Errorf("the public key file holds no key version %d", v)
	}
	raw, err := base64.StdEncoding.DecodeString(m[2])
	if err != nil {
		return false, nil
	}
	return ed25519.Verify(pub, data, raw), nil
}
