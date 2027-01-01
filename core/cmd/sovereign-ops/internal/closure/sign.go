package closure

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// The cosign signature format the release train writes (cosign sign --key):
// the tag sha256-<hex>.sig beside what it signs holds a manifest whose
// layers are simple-signing payloads, each with its signature in an
// annotation. The payload names the digest it signs.
const (
	sigAnnotation = "dev.cosignproject.cosign/signature"
	sigType       = "cosign container image signature"
)

// attachmentSuffixes are the tags cosign writes beside a digest: its
// signature, its attestation and its software bill of materials. They are
// tags, not OCI referrers, so the copy carries them by name.
var attachmentSuffixes = []string{".sig", ".att", ".sbom"}

// attachmentTag is the tag of the attachment suffix of digest d.
func attachmentTag(d, suffix string) string {
	return strings.Replace(d, ":", "-", 1) + suffix
}

// parseKey reads the release public key, base64 of its PEM (the variable
// RELEASE_PUBLIC_KEY_B64).
func parseKey(b64 string) (crypto.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || strings.TrimSpace(b64) == "" {
		return nil, errors.New("RELEASE_PUBLIC_KEY_B64 is empty or not base64: the release key is needed to verify the bill of materials")
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("RELEASE_PUBLIC_KEY_B64 holds no PEM block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("RELEASE_PUBLIC_KEY_B64 is not a public key: %w", err)
	}
	switch key.(type) {
	case *ecdsa.PublicKey, *rsa.PublicKey, ed25519.PublicKey:
		return key, nil
	}
	return nil, fmt.Errorf("RELEASE_PUBLIC_KEY_B64 holds a key of type %T, want ECDSA, RSA or Ed25519", key)
}

// verifyPayload checks sig over payload with key, as cosign signs it: the
// SHA-256 of the payload for ECDSA and RSA (PKCS #1 v1.5), the payload for
// Ed25519.
func verifyPayload(key crypto.PublicKey, payload, sig []byte) bool {
	sum := sha256.Sum256(payload)
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(k, sum[:], sig)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	case ed25519.PublicKey:
		return ed25519.Verify(k, payload, sig)
	}
	return false
}

// unproven is a digest without a signature of the release key that names it; every
// other error of verifySigned is a registry that could not be read.
type unproven struct{ text string }

func (e *unproven) Error() string { return e.text }

func isUnproven(err error) bool {
	var u *unproven
	return errors.As(err, &u)
}

// verifySigned holds that repo@d on r has a signature, at its cosign tag,
// that verifies with key and names d. It reads nothing but r: no
// transparency log and no other host is asked.
func verifySigned(ctx context.Context, r *registry, repo, d string, key crypto.PublicKey) error {
	tag := attachmentTag(d, ".sig")
	b, _, _, err := r.manifest(ctx, repo, tag)
	if errors.Is(err, errNotFound) {
		return &unproven{fmt.Sprintf("%s/%s@%s has no signature (no tag %s): refused, the release is signed and an unsigned one is not copied", r, repo, d, tag)}
	}
	if err != nil {
		return err
	}
	var m struct {
		Layers []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("%s/%s:%s is not a signature manifest: %w", r, repo, tag, err)
	}
	for _, l := range m.Layers {
		sig, serr := base64.StdEncoding.DecodeString(l.Annotations[sigAnnotation])
		if serr != nil || len(sig) == 0 || !digestRe.MatchString(l.Digest) {
			continue
		}
		payload, err := r.blobBytes(ctx, repo, l.Digest)
		if err != nil {
			return err
		}
		if !verifyPayload(key, payload, sig) {
			continue
		}
		var p struct {
			Critical struct {
				Type  string `json:"type"`
				Image struct {
					Digest string `json:"docker-manifest-digest"`
				} `json:"image"`
			} `json:"critical"`
		}
		if json.Unmarshal(payload, &p) == nil && p.Critical.Type == sigType && p.Critical.Image.Digest == d {
			return nil
		}
	}
	return &unproven{fmt.Sprintf("%s/%s@%s: no signature at %s verifies with the release key and names this digest: refused", r, repo, d, tag)}
}
