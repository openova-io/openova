package iacbootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCAFile writes der as a PEM certificate file and returns its path.
func writeCAFile(t *testing.T, der []byte) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "ca.crt")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// writeListenerCA writes the PEM of the certificate srv presents, the CA
// file of a listener whose certificate the CA signed.
func writeListenerCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return writeCAFile(t, srv.Certificate().Raw)
}

// unrelatedCA is a self-signed certificate authority that signed nothing
// the test servers present. Every httptest server presents the same
// certificate, so a second server is no unrelated CA.
func unrelatedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unrelated"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func newTLSStore(t *testing.T, addr, caFile string) *OpenBaoStore {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewOpenBaoStore(OpenBaoConfig{Addr: addr, Role: Role, TokenFile: f, CAFile: caFile})
}

// TestOpenBaoStoreRefusesAServerTheCADidNotSign: the store dials the TLS
// listener trusting the listener CA only. A server whose certificate that
// CA did not sign is refused before the login, and the store never falls
// back to skipping the verification (SEC-330).
func TestOpenBaoStoreRefusesAServerTheCADidNotSign(t *testing.T) {
	bao := &fakeBao{jwt: "sa-jwt", values: map[string][]string{}, deleted: map[string]string{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(bao.serve))
	t.Cleanup(srv.Close)

	store := newTLSStore(t, srv.URL, writeCAFile(t, unrelatedCA(t)))
	err := store.PutToken(context.Background(), "acme-iac-bot", "secret-plain")
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("PutToken against a server the CA did not sign: %v, want an unknown-authority error", err)
	}
	if len(bao.requests) != 0 {
		t.Fatalf("the server saw %v, want no request", bao.requests)
	}
	if strings.Contains(err.Error(), "secret-plain") {
		t.Fatalf("the error carries the token: %v", err)
	}
}

// TestOpenBaoStoreTrustsTheListenerCA: with the CA that signed the
// listener's certificate the round trip works over https.
func TestOpenBaoStoreTrustsTheListenerCA(t *testing.T) {
	bao := &fakeBao{jwt: "sa-jwt", values: map[string][]string{}, deleted: map[string]string{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(bao.serve))
	t.Cleanup(srv.Close)

	store := newTLSStore(t, srv.URL, writeListenerCA(t, srv))
	ctx := context.Background()
	if err := store.PutToken(ctx, "acme-iac-bot", "secret-plain"); err != nil {
		t.Fatalf("PutToken: %v", err)
	}
	if has, err := store.HasToken(ctx, "acme-iac-bot"); err != nil || !has {
		t.Fatalf("HasToken after PutToken: %v %v, want true", has, err)
	}
}
