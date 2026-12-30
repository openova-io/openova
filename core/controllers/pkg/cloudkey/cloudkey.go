// Package cloudkey names a cloud key without showing it. The mark "this key
// serves one Sovereign alone" is written by the parent and read by the
// Sovereign, and it speaks of one key only: it travels as a pair of the mark
// and the fingerprint of that key. Both sides compute the fingerprint here.
package cloudkey

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// label separates this use of a key's secret part from every other one.
const label = "openova cloud key fingerprint v1"

// Fingerprint is the HMAC-SHA256, in hexadecimal, of the label, the pack's
// name and the key id (empty where the pack's key has none), keyed with the
// secret part of the same key. Whoever holds the key computes the same value,
// with nothing to exchange, and nobody computes the key or its id from it. It
// is empty for credentials without a secret part: such a key cannot be told
// apart.
func Fingerprint(provider string, creds map[string]string) string {
	names := make([]string, 0, len(creds))
	for name, value := range creds {
		if strings.TrimSpace(value) != "" && !elsewhere(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var secret, id []string
	for _, name := range names {
		value := strings.TrimSpace(creds[name])
		if strings.Contains(name, "secret") || strings.Contains(name, "token") {
			secret = append(secret, value)
		} else {
			id = append(id, value)
		}
	}
	if provider == "" || len(secret) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(strings.Join(secret, "\n")))
	mac.Write([]byte(label + "\n" + provider + "\n" + strings.Join(id, "\n")))
	return hex.EncodeToString(mac.Sum(nil))
}

// Alone tells whether the mark says that the key creds serves one Sovereign
// alone: only when it is "false" and its fingerprint is the one of this key.
// No mark, another value, no fingerprint or the fingerprint of another key all
// mean that something else may use the key.
func Alone(mark, fingerprint, provider string, creds map[string]string) bool {
	own := Fingerprint(provider, creds)
	return mark == "false" && own != "" && hmac.Equal([]byte(own), []byte(fingerprint))
}

// elsewhere tells whether a credential field is no part of the cloud key
// itself. A project or a region says only where the key works, and two keys may
// share it; the object storage fields are a key pair of their own.
func elsewhere(name string) bool {
	return strings.HasSuffix(name, "project") || strings.HasSuffix(name, "project_id") || strings.HasSuffix(name, "region") ||
		strings.HasPrefix(name, "object_storage_")
}
