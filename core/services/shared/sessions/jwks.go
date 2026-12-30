package sessions

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"
)

// JWK is one public RSA key as a key set states it.
type JWK struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// keySetClient bounds one fetch: the cache is locked while it runs.
var keySetClient = &http.Client{Timeout: 5 * time.Second}

// JWKSCache is a thread-safe cache for JWKS keys with a configurable TTL.
// On first access or after TTL expiry, it re-fetches the keys from the
// configured JWKS URL.
type JWKSCache struct {
	mu        sync.RWMutex
	url       string
	keys      []JWK
	fetchedAt time.Time
	ttl       time.Duration
}

// NewJWKSCache returns a new JWKSCache that fetches from jwksURL and caches
// for ttl duration. The cache is lazy — keys are fetched on first call to Keys.
func NewJWKSCache(jwksURL string, ttl time.Duration) *JWKSCache {
	return &JWKSCache{url: jwksURL, ttl: ttl}
}

// Keys returns the cached JWKS keys, re-fetching if the TTL has expired.
func (c *JWKSCache) Keys(ctx context.Context) ([]JWK, error) {
	// Fast path: cache is fresh.
	c.mu.RLock()
	if len(c.keys) > 0 && time.Since(c.fetchedAt) < c.ttl {
		keys := c.keys
		c.mu.RUnlock()
		return keys, nil
	}
	c.mu.RUnlock()

	// Slow path: need to refresh.
	c.mu.Lock()
	defer c.mu.Unlock()

	// Double-check after acquiring write lock.
	if len(c.keys) > 0 && time.Since(c.fetchedAt) < c.ttl {
		return c.keys, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, fmt.Errorf("jwks: build req: %w", err)
	}

	resp, err := keySetClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jwks: fetch %s: %w", c.url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks: unexpected status %d from %s", resp.StatusCode, c.url)
	}

	var body struct {
		Keys []JWK `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("jwks: decode response: %w", err)
	}

	c.keys = body.Keys
	c.fetchedAt = time.Now()
	return c.keys, nil
}

// publicKey converts a JWK (n, e in base64url) to an *rsa.PublicKey.
func (k JWK) publicKey() (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, fmt.Errorf("decode JWK n: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, fmt.Errorf("decode JWK e: %w", err)
	}
	// Pad eBytes to 4 bytes for binary.BigEndian.Uint32
	if len(eBytes) < 4 {
		padded := make([]byte, 4)
		copy(padded[4-len(eBytes):], eBytes)
		eBytes = padded
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(nBytes),
		E: int(binary.BigEndian.Uint32(eBytes)),
	}, nil
}

// jwkOf states key under the identifier kid.
func jwkOf(key *rsa.PublicKey, kid string) *JWK {
	return &JWK{
		Kid: kid, Kty: "RSA", Alg: "RS256", Use: "sig",
		N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}
