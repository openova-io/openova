package main

// A signed service-account-shaped JWT for the jwt auth method, which stands in for the
// kubernetes auth method here (there is no cluster in the lab). The key lives in /dev/shm
// of the lab container only.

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
	"os"
	"time"
)

const (
	jwtKeyPath = "/dev/shm/acc221-jwt.pem"
	jwtIssuer  = "https://kubernetes.default.svc"
	jwtSubject = "system:serviceaccount:lab:acc-session"
)

func newJWTKey() (string, error) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	priv := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	if err := os.WriteFile(jwtKeyPath, priv, 0o600); err != nil {
		return "", err
	}
	pub, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})), nil
}

func signJWT() (string, error) {
	raw, err := os.ReadFile(jwtKeyPath)
	if err != nil {
		return "", err
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		return "", errors.New("no pem block")
	}
	k, err := x509.ParsePKCS1PrivateKey(blk.Bytes)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	enc := base64.RawURLEncoding
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	c, _ := json.Marshal(map[string]any{
		"iss": jwtIssuer, "sub": jwtSubject, "aud": []string{"openbao"},
		"iat": now, "nbf": now - 5, "exp": now + 300,
	})
	in := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return in + "." + enc.EncodeToString(sig), nil
}
