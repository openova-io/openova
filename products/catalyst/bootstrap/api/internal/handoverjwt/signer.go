// Package handoverjwt handles the RSA-2048 signing keypair for the handover
// JWT flow (issue #605, Phase-8b).
//
// # Purpose
//
// When provisioning completes (Phase-1 watch terminates OutcomeReady),
// catalyst-api mints a signed RS256 JWT so the wizard can redirect the
// browser to:
//
//	https://console.<sovereignFqdn>/auth/handover?token=<jwt>
//
// The Sovereign-side catalyst-api (Agent C) validates the JWT using the
// public key distributed via cloud-init (see
// infra/hetzner/cloudinit-control-plane.tftpl). Single-use enforcement is
// Sovereign-side only — each Sovereign sees only one jti for itself, so a
// local consumed-set is sufficient and avoids cross-cluster RPC during auth.
//
// # Keypair lifecycle
//
//   - On first boot (key file absent), LoadOrGenerate() generates a fresh
//     RSA-2048 keypair and writes:
//   - private key PEM  → keyPath  (mode 0600)
//   - public JWK JSON  → pubKeyPath (mode 0644)
//   - Subsequent restarts load the existing files (idempotent).
//   - Renew() replaces the key, in the files and in the running process. The
//     cutover step parent-release asks for it once the parent has no access.
//
// # JWT shape (canonical — Agent C must accept exactly this)
//
//	{
//	  "iss":            "https://console.openova.io",
//	  "aud":            ["https://console.<sovereignFqdn>"],
//	  "sub":            "<openova-user-sub>",
//	  "email":          "<verified-email>",
//	  "email_verified": true,
//	  "sovereign_fqdn": "<deployment.SovereignFQDN>",
//	  "deployment_id":  "<deployment.ID>",
//	  "role":           "sovereign-admin",
//	  "jti":            "<uuid-v4>",
//	  "iat":            <unix>,
//	  "exp":            <unix + 300>
//	}
//
// Per docs/INVIOLABLE-PRINCIPLES.md:
//
//   - #4 (never hardcode): issuer URL and TTL are runtime-configurable via
//     CATALYST_HANDOVER_JWT_ISSUER / CATALYST_HANDOVER_JWT_TTL_SECONDS.
//   - #10 (credential hygiene): private key never logged; the only thing
//     that lands in structured logs is the RSA key-size and issuer URL.
package handoverjwt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
)

const (
	// RSAKeyBits — minimum 2048 per NIST SP 800-57 guidance for JWT signing.
	RSAKeyBits = 2048

	// DefaultTTL — 5-minute window per the JWT contract in the issue brief.
	DefaultTTL = 5 * time.Minute

	// mothershipIssuer — the Catalyst-Zero (mothership) console origin. This
	// is the LAST-RESORT fallback only: it keeps Catalyst-Zero byte-unchanged
	// when neither the caller nor the env supplies an issuer. A franchised
	// Sovereign post-bp-self-sovereign-cutover MUST NOT stamp this URL as the
	// `iss` claim — see DefaultIssuer() + #2940 (Pillar 5 anti-tether).
	mothershipIssuer = "https://console.openova.io"
)

// DefaultIssuer resolves the JWT issuer used when the caller passes an empty
// issuer to New / LoadOrGenerate.
//
// #2940 (Pillar 5): previously a bare `const DefaultIssuer =
// "https://console.openova.io"` — a mothership-tether hardcode. A franchised
// Sovereign that constructed a Signer without an explicit issuer would stamp
// the mothership origin as the `iss` claim, so downstream validation rejected
// the token as foreign-issuer. Now it reads CATALYST_HANDOVER_JWT_ISSUER
// first (the same env the chart api-deployment supplies from the per-Sovereign
// runtime-config / cutover Step-07 pivot) and only falls back to the
// mothership origin when that env is unset — keeping Catalyst-Zero unchanged.
func DefaultIssuer() string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_HANDOVER_JWT_ISSUER")); v != "" {
		return v
	}
	return mothershipIssuer
}

// variable reads one key of the variables document of the cluster the
// process runs in. Tests replace it.
var variable = sovvars.Value

// ParentIssuer returns the console origin of the parent that provisioned
// this Sovereign, so VERIFIERS can keep accepting a parent-minted token after
// the per-Sovereign override has pivoted DefaultIssuer() away from it:
// https://console.<ORIGIN_PARENT_FQDN>, the name read from the variables
// document (contract C5). A root Sovereign holds that name empty and has no
// parent: the answer is then empty. A cluster with no document was
// provisioned by the mothership: the answer is the mothership origin, and only
// for that answer. A document that cannot be read, or is invalid (the key
// absent, or not a host name), with no earlier answer kept gives an empty
// answer: only the Sovereign's own issuer is accepted until it can be read.
//
// #5614: a cut-over Sovereign sets CATALYST_HANDOVER_JWT_ISSUER, so
// DefaultIssuer() no longer returns the parent origin — but the Sovereign
// must still redeem the parent's post-provisioning handover (package doc
// above). A verifier that compares against DefaultIssuer() ALONE therefore
// trades one broken leg for another.
func ParentIssuer() string { return ParentIssuerOf(variable) }

// ParentIssuerOf is ParentIssuer read through value.
func ParentIssuerOf(value func(string) (string, bool, error)) string {
	fqdn, ok, err := value("ORIGIN_PARENT_FQDN")
	if err != nil {
		return ""
	}
	if !ok {
		return mothershipIssuer
	}
	if fqdn = strings.TrimSuffix(strings.ToLower(fqdn), "."); fqdn == "" {
		return ""
	}
	return "https://console." + fqdn
}

// OwnIssuer returns the console origin of the Sovereign this process runs
// on: https://console.<SOVEREIGN_FQDN>. A process without SOVEREIGN_FQDN is
// the mothership, whose own console origin is the mothership origin.
func OwnIssuer() string {
	fqdn := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))), ".")
	if fqdn == "" {
		return mothershipIssuer
	}
	return "https://console." + fqdn
}

// Claims is the exact JWT claim shape Agent C must accept.
// Custom fields use lowercase JSON keys per RFC 7519 §4 convention.
type Claims struct {
	jwt.RegisteredClaims

	// Email — verified email address forwarded by the OIDC proxy.
	Email string `json:"email"`

	// EmailVerified — always true; the OIDC proxy guarantees email
	// verification before requests reach catalyst-api.
	EmailVerified bool `json:"email_verified"`

	// SovereignFQDN — the new Sovereign's fully-qualified domain name.
	SovereignFQDN string `json:"sovereign_fqdn"`

	// DeploymentID — the Catalyst-Zero deployment record identifier.
	DeploymentID string `json:"deployment_id"`

	// Role — always "sovereign-admin" for this handover flow.
	Role string `json:"role"`
}

// Signer holds a loaded RSA private key + the signing configuration.
// Safe for concurrent use. Renew replaces the key in place, so every method
// takes the key through key().
type Signer struct {
	mu         sync.RWMutex // guards privateKey, inUse and replace
	privateKey *rsa.PrivateKey
	inUse      context.Context    // ends when privateKey is replaced
	replace    context.CancelFunc // ends inUse
	issuer     string
	ttl        time.Duration

	renewal             sync.Mutex // one Renew at a time
	keyPath, pubKeyPath string     // where LoadOrGenerate found the key; empty = no renewal
}

// New parses privPEM (PKCS#1 "RSA PRIVATE KEY" or PKCS#8 "PRIVATE KEY") and
// returns a Signer ready to mint tokens.
func New(privPEM []byte, issuer string, ttl time.Duration) (*Signer, error) {
	if issuer == "" {
		issuer = DefaultIssuer()
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	block, _ := pem.Decode(privPEM)
	if block == nil {
		return nil, errors.New("handoverjwt: failed to decode PEM block from private key")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("handoverjwt: parse PKCS1 private key: %w", err)
		}
		key = k
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("handoverjwt: parse PKCS8 private key: %w", err)
		}
		rsaKey, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("handoverjwt: PKCS8 private key is not RSA")
		}
		key = rsaKey
	default:
		return nil, fmt.Errorf("handoverjwt: unsupported PEM block type %q (expected RSA PRIVATE KEY or PRIVATE KEY)", block.Type)
	}
	if bits := key.N.BitLen(); bits < RSAKeyBits {
		return nil, fmt.Errorf("handoverjwt: RSA key too small (%d bits, minimum %d)", bits, RSAKeyBits)
	}
	s := &Signer{privateKey: key, issuer: issuer, ttl: ttl}
	s.inUse, s.replace = context.WithCancel(context.Background())
	return s, nil
}

// MintToken mints a single-use RS256 JWT for the given deployment + user
// identity. The jti is a freshly-generated UUID v4; single-use enforcement
// lives on the Sovereign side (Agent C).
//
// Parameters:
//   - sovereignFQDN: new Sovereign's FQDN (e.g. otech23.omani.works)
//   - deploymentID:  Catalyst-Zero deployment record ID
//   - sub:           OIDC subject (from X-Forwarded-User header)
//   - email:         verified email (from X-Forwarded-Email header)
func (s *Signer) MintToken(sovereignFQDN, deploymentID, sub, email string) (string, error) {
	now := time.Now().UTC()
	jti, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("handoverjwt: generate jti uuid: %w", err)
	}

	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Subject:   sub,
			Audience:  jwt.ClaimStrings{"https://console." + sovereignFQDN},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.ttl)),
			ID:        jti.String(),
		},
		Email:         email,
		EmailVerified: true,
		SovereignFQDN: sovereignFQDN,
		DeploymentID:  deploymentID,
		Role:          "sovereign-admin",
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(s.key())
	if err != nil {
		return "", fmt.Errorf("handoverjwt: sign token: %w", err)
	}
	return signed, nil
}

// PublicJWK returns the public key as a minimal RFC 7517 JSON Web Key (JWK)
// object suitable for embedding in the Sovereign's cloud-init and for serving
// via GET /api/v1/handover/public-key.
//
// The JWK contains: kty, use, alg, n, e (all fields required for RS256
// signature verification per RFC 7518 §6.3).
func (s *Signer) PublicJWK() ([]byte, error) {
	return jwkOf(&s.key().PublicKey, "")
}

// GenerateKeypair generates a fresh RSA-2048 keypair and returns:
//   - privPEM: PKCS#1 PEM-encoded private key (type "RSA PRIVATE KEY")
//   - pubJWK:  JSON Web Key bytes for the public half (RFC 7517)
func GenerateKeypair() (privPEM []byte, pubJWK []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, RSAKeyBits)
	if err != nil {
		return nil, nil, fmt.Errorf("handoverjwt: generate RSA-%d key: %w", RSAKeyBits, err)
	}

	privBytes := x509.MarshalPKCS1PrivateKey(key)
	privPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: privBytes,
	})

	tmp := &Signer{privateKey: key}
	pubJWK, err = tmp.PublicJWK()
	if err != nil {
		return nil, nil, err
	}
	return privPEM, pubJWK, nil
}

// LoadOrGenerate loads the signing key from keyPath (a PEM file). If the
// file is absent it generates a fresh keypair, writes the private key PEM to
// keyPath (mode 0600) and the public JWK JSON to pubKeyPath (mode 0644),
// then returns the loaded Signer.
//
// This is the entry point used by cmd/api/main.go. keyPath and pubKeyPath
// are the volume-mounted paths of the K8s Secret / ConfigMap that hold
// the keypair (see chart/templates/handover-signing-key-secret.yaml).
func LoadOrGenerate(keyPath, pubKeyPath, issuer string, ttl time.Duration) (*Signer, error) {
	privPEM, err := os.ReadFile(keyPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("handoverjwt: read private key %s: %w", keyPath, err)
		}
		// Key file absent → generate a fresh keypair.
		newPriv, newPub, genErr := GenerateKeypair()
		if genErr != nil {
			return nil, genErr
		}
		if mkErr := os.MkdirAll(dirOf(keyPath), 0o700); mkErr != nil {
			return nil, fmt.Errorf("handoverjwt: mkdir for key path %s: %w", keyPath, mkErr)
		}
		if wErr := os.WriteFile(keyPath, newPriv, 0o600); wErr != nil {
			return nil, fmt.Errorf("handoverjwt: write private key %s: %w", keyPath, wErr)
		}
		if pubKeyPath != "" {
			if mkErr := os.MkdirAll(dirOf(pubKeyPath), 0o700); mkErr != nil {
				return nil, fmt.Errorf("handoverjwt: mkdir for pubkey path %s: %w", pubKeyPath, mkErr)
			}
			if wErr := os.WriteFile(pubKeyPath, newPub, 0o644); wErr != nil {
				return nil, fmt.Errorf("handoverjwt: write public JWK %s: %w", pubKeyPath, wErr)
			}
		}
		privPEM = newPriv
	}
	return loaded(privPEM, keyPath, pubKeyPath, issuer, ttl)
}

// SignCustomClaims signs an arbitrary jwt.Claims implementation using the
// signer's RS256 private key. This is the extension point for the PIN-auth
// flow (issue #688): the handler builds its own session claims map and calls
// this method rather than MintToken (which is purpose-built for the
// handover flow's fixed claim shape).
//
// Per docs/INVIOLABLE-PRINCIPLES.md #10 the private key is never returned or
// logged by this package; the caller receives only the compact JWT string.
func (s *Signer) SignCustomClaims(claims jwt.Claims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(s.key())
	if err != nil {
		return "", fmt.Errorf("handoverjwt: sign custom claims: %w", err)
	}
	return signed, nil
}

// KeyID returns the key identifier of the signer: the RFC 7638 thumbprint
// of its public key: the SHA-256 of the JSON object {"e":<e>,"kty":"RSA",
// "n":<n>} with the members in that order and no white space, where <e>
// and <n> are the base64url strings of the key, as base64url without
// padding.
// Agent tokens name it in their header as kid; sessions name no key.
func (s *Signer) KeyID() string { return keyIDOf(&s.key().PublicKey) }

func keyIDOf(pub *rsa.PublicKey) string {
	n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
	sum := sha256.Sum256([]byte(`{"e":"` + e + `","kty":"RSA","n":"` + n + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// PublicJWKWithKeyID returns the object of PublicJWK with the member kid
// set to KeyID: the one key of the key set route
// GET /api/v1/auth/signers.jwks. PublicJWK does not change.
func (s *Signer) PublicJWKWithKeyID() ([]byte, error) {
	pub := &s.key().PublicKey
	return jwkOf(pub, keyIDOf(pub))
}

// SignCustomClaimsWithKeyID signs claims as SignCustomClaims does and sets
// the header member kid to KeyID. Agent tokens are signed this way;
// SignCustomClaims, which sessions use, does not change.
func (s *Signer) SignCustomClaimsWithKeyID(claims jwt.Claims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	key := s.key()
	token.Header["kid"] = keyIDOf(&key.PublicKey)
	signed, err := token.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("handoverjwt: sign custom claims with key id: %w", err)
	}
	return signed, nil
}

// PublicRSAKey returns the RSA public key for verifying tokens this Signer
// has produced. Used by the magic-validate endpoint to verify the token without
// requiring a separate public-key file read.
func (s *Signer) PublicRSAKey() (*rsa.PublicKey, error) {
	pub, _ := s.VerificationKey()
	if pub == nil {
		return nil, errors.New("handoverjwt: signer has no private key")
	}
	return pub, nil
}

// dirOf returns the directory component of a file path.
func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return "."
}
