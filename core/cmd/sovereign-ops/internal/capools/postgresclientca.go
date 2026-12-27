package capools

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

// `sovereign-ops postgres-client-ca` is the birth of the client CA of the
// Substrate's database.
//
// The API server of the Substrate signs in with a certificate of the authority
// pool "postgres", whose key only the certificate controller holds. The database
// operator takes the client CA of a database as one Secret with ca.crt and
// ca.key, and signs its own replication certificate with that key. So ca.crt
// holds two authorities: first a small one of the database's own, whose key is
// ca.key, then the public roots of the pool, from the trust bundle that the
// certificate controller publishes. The key of the pool goes nowhere.
//
// The entry is created once. The pool is also created once and never replaced,
// so the roots in the entry stay the right ones.

// clientCAEntry is where the ExternalSecret of the chart reads the entry, in
// the mount "secret".
const clientCAEntry = "openova/apps/%s/%s"

type clientCAConfig struct {
	addr, role, jwtFile string
	namespace, name     string
	bundleFile          string
}

func clientCAConfigFrom(args []string, getenv func(string) string) (clientCAConfig, error) {
	c := clientCAConfig{
		addr:       strings.TrimRight(getenv("BAO_ADDR"), "/"),
		role:       getenv("BAO_ROLE"),
		jwtFile:    getenv("JWT_FILE"),
		namespace:  getenv("NAMESPACE"),
		name:       getenv("ENTRY_NAME"),
		bundleFile: getenv("TRUST_BUNDLE_FILE"),
	}
	if len(args) != 0 {
		return c, errors.New("usage: postgres-client-ca (no argument)")
	}
	if c.addr == "" || c.role == "" || c.jwtFile == "" || c.bundleFile == "" {
		return c, errors.New("BAO_ADDR, BAO_ROLE, JWT_FILE and TRUST_BUNDLE_FILE must be set")
	}
	if !dnsName.MatchString(c.namespace) || !dnsName.MatchString(c.name) {
		return c, fmt.Errorf("NAMESPACE %q, ENTRY_NAME %q: not a name", c.namespace, c.name)
	}
	return c, nil
}

// PostgresClientCAMain is the subcommand postgres-client-ca.
func PostgresClientCAMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := clientCAConfigFrom(args, os.Getenv)
	if err != nil {
		return nil, err
	}
	client := storetls.New(30*time.Second, os.Getenv("BAO_CACERT"))
	return untilDone(ctx, retry, stderr, func() ([]string, error) { return clientCAAttempt(ctx, c, client) })
}

func clientCAAttempt(ctx context.Context, c clientCAConfig, client *http.Client) ([]string, error) {
	s, err := login(ctx, client, c.addr, c.role, c.jwtFile)
	if err != nil {
		return nil, err
	}
	e := entry{mount: "secret", path: fmt.Sprintf(clientCAEntry, c.namespace, c.name)}
	line, err := createOnce(ctx, s, e, func() (map[string]string, error) {
		bundle, err := os.ReadFile(c.bundleFile)
		if err != nil {
			return nil, fmt.Errorf("the trust bundle of the authority pool: %w", err)
		}
		return newClientCA(time.Now(), bundle)
	})
	if err != nil {
		return nil, err
	}
	return []string{line}, nil
}

// newClientCA is the document: ca.key and, in ca.crt, the certificate of that
// key first (the operator reads the pair from the first block), then the roots.
func newClientCA(now time.Time, bundle []byte) (map[string]string, error) {
	roots, err := publicRoots(bundle)
	if err != nil {
		return nil, fmt.Errorf("the trust bundle of the authority pool: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "substrate database replication CA"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return map[string]string{
		"ca.crt": string(own) + string(roots),
		"ca.key": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
	}, nil
}

// publicRoots writes the bundle again from its parsed certificates: at least one,
// each a CA, and nothing else.
func publicRoots(bundle []byte) ([]byte, error) {
	var out bytes.Buffer
	for rest := bytes.TrimSpace(bundle); len(rest) > 0; {
		block, more := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("holds something that is not a certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if !cert.IsCA {
			return nil, fmt.Errorf("certificate %q is not an authority", cert.Subject)
		}
		if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}); err != nil {
			return nil, err
		}
		rest = bytes.TrimSpace(more)
	}
	if out.Len() == 0 {
		return nil, errors.New("holds no certificate yet")
	}
	return out.Bytes(), nil
}
