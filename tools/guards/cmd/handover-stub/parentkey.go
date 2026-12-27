package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"time"
)

// parentTokenLife is the life of a hand-over token, as the parent signs it.
const parentTokenLife = 5 * time.Minute

var b64 = base64.RawURLEncoding

// parentKey makes the hand-over key pair of the fixture parent: the private half as a PEM file
// and the public half as the JWK a parent publishes (RFC 7517), the value of the module input
// handover_jwt_public_key.
func parentKey(keyOut, jwkOut string) error {
	if keyOut == "" || jwkOut == "" {
		return errors.New("-key-out and -jwk-out are required")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	jwk, err := json.Marshal(map[string]string{
		"kty": "RSA", "use": "sig", "alg": "RS256",
		"n": b64.EncodeToString(key.N.Bytes()),
		"e": b64.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	})
	if err != nil {
		return err
	}
	if err := writeFile(keyOut, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))); err != nil {
		return err
	}
	return writeFile(jwkOut, string(jwk)+"\n")
}

// parentToken signs the token a parent sends with one hand-over request (RS256, RFC 7519): for one
// Sovereign (audience) and one route (purpose). It writes the request header to headerOut.
func parentToken(keyFile, fqdn, purpose, headerOut string) error {
	if keyFile == "" || fqdn == "" || purpose == "" || headerOut == "" {
		return errors.New("-key-file, -fqdn, -purpose and -header-out are required")
	}
	raw, err := os.ReadFile(keyFile) // #nosec G304 -- the key file the caller names
	if err != nil {
		return err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return fmt.Errorf("%s holds no PEM block", keyFile)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return fmt.Errorf("%s holds no RSA key", keyFile)
	}
	claims, err := json.Marshal(map[string]any{
		"iss": "handover-stub", "aud": fqdn, "purpose": purpose,
		"iat": now().Unix(), "exp": now().Add(parentTokenLife).Unix(),
	})
	if err != nil {
		return err
	}
	signed := b64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return err
	}
	return writeFile(headerOut, "Authorization: Bearer "+signed+"."+b64.EncodeToString(sig)+"\n")
}
