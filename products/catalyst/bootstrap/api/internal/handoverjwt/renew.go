package handoverjwt

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"time"
)

// key returns the signing key in use. A caller takes it once per token, so
// the key identifier it names is the one of the key that signs.
func (s *Signer) key() *rsa.PrivateKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.privateKey
}

// VerificationKey returns the public key in use and its key identifier, read
// together. It returns nil and "" when the signer has no key.
func (s *Signer) VerificationKey() (*rsa.PublicKey, string) {
	key := s.key()
	if key == nil {
		return nil, ""
	}
	return &key.PublicKey, keyIDOf(&key.PublicKey)
}

// InUse returns the context of the key in use: it ends when Renew replaces
// that key. A caller takes it before it verifies a token, so a key replaced
// in between ends the context it holds.
func (s *Signer) InUse() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.inUse
}

// Renew replaces the signing key with one it makes now and returns the key
// identifiers of the replaced and of the new key.
//
// The new key is written beside the stored one and renamed over it, so the
// file holds a whole key at every moment, and the process takes it in the
// same call: every holder of the signer signs and verifies with the new key
// from then on, and the context InUse gave for the replaced key ends. The
// private key is neither returned nor logged.
//
// publish, when set, gets the public JWKs that a verifier outside this
// process must accept, the newest last: the key in use and the new one before
// the new one is stored, so no token of either is refused meanwhile, and the
// new one alone once this process signs with it.
//
// An error before the rename, one of publish included, leaves the present
// key stored and in use. An error after it names the new key as well: the
// replaced key is gone, and a second call makes one more key.
func (s *Signer) Renew(publish func(keys ...[]byte) error) (replaced, renewed string, err error) {
	s.renewal.Lock()
	defer s.renewal.Unlock()
	if s.keyPath == "" {
		return "", "", errors.New("handoverjwt: the signer has no stored key to renew")
	}
	privPEM, pubJWK, err := GenerateKeypair()
	if err != nil {
		return "", "", err
	}
	next, err := New(privPEM, s.issuer, s.ttl)
	if err != nil {
		return "", "", err
	}
	present, err := s.PublicJWK()
	if err != nil {
		return "", "", err
	}
	replaced = s.KeyID()
	if publish != nil {
		if err := publish(present, pubJWK); err != nil {
			return replaced, "", fmt.Errorf("handoverjwt: publish the new public key: %w", err)
		}
	}
	if err := replaceFile(s.keyPath, privPEM, 0o600); err != nil {
		return replaced, "", fmt.Errorf("handoverjwt: store the new private key: %w", err)
	}
	s.mu.Lock()
	end := s.replace
	s.privateKey, s.inUse, s.replace = next.privateKey, next.inUse, next.replace
	s.mu.Unlock()
	end() // the requests of the sessions the replaced key signed (internal/sessionend)
	renewed = next.KeyID()
	// The rename is durable once the folder is on disk: without it a crash
	// of the machine could bring the replaced file back.
	if err := syncDir(dirOf(s.keyPath)); err != nil {
		return replaced, renewed, fmt.Errorf("handoverjwt: store the new private key: %w", err)
	}
	if s.pubKeyPath != "" {
		if err := replaceFile(s.pubKeyPath, pubJWK, 0o644); err != nil {
			return replaced, renewed, fmt.Errorf("handoverjwt: store the new public JWK: %w", err)
		}
	}
	if publish != nil {
		if err := publish(pubJWK); err != nil {
			return replaced, renewed, fmt.Errorf("handoverjwt: withdraw the replaced public key: %w", err)
		}
	}
	return replaced, renewed, nil
}

// replaceFile writes data to path+".new" and renames it over path. The name
// is fixed, so what a broken run left is overwritten by the next one.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	next := path + ".new"
	f, err := os.OpenFile(next, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) // #nosec G304 -- the path is configuration: the key files of the signer
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(next, path)
	}
	if err != nil {
		_ = os.Remove(next)
	}
	return err
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- the folder of the signer's key file
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// jwkOf is the RFC 7517 object of pub, with the member kid when kid is set.
func jwkOf(pub *rsa.PublicKey, kid string) ([]byte, error) {
	jwk := map[string]any{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
	if kid != "" {
		jwk["kid"] = kid
	}
	return json.Marshal(jwk)
}

// loaded returns the signer of privPEM that can renew the key stored at
// keyPath.
func loaded(privPEM []byte, keyPath, pubKeyPath, issuer string, ttl time.Duration) (*Signer, error) {
	s, err := New(privPEM, issuer, ttl)
	if err != nil {
		return nil, err
	}
	s.keyPath, s.pubKeyPath = keyPath, pubKeyPath
	return s, nil
}
