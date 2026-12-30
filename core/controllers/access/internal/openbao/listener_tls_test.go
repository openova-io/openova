package openbao_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/openbao"
)

// writeCA writes der as a PEM certificate file and returns its path.
func writeCA(t *testing.T, der []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// otherCA is a self-signed certificate authority that signed nothing the test
// servers present.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// tlsTransit is the transit of transit, served on TLS, its client trusting
// the CA of caFile.
func tlsTransit(t *testing.T, o *bao, now *time.Time, ca func(*httptest.Server) string) openbao.Transit {
	t.Helper()
	srv := httptest.NewTLSServer(o)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(o.jwt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return openbao.Transit{Client: &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file, CAFile: ca(srv), Now: func() time.Time { return *now }}, Key: "access-recordings"}
}

func TestClientRefusesAServerTheCADidNotSign(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	o := &bao{jwt: "eyJhbGciOi.sa.token", sig: "vault:v1:MEUCIQ+abc/=="}
	tr := tlsTransit(t, o, &now, func(*httptest.Server) string { return writeCA(t, otherCA(t)) })
	_, err := tr.Sign(ctx, []byte("the manifest\n"))
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("a store the CA did not sign answered %v, want an unknown authority error", err)
	}
	if o.logins != 0 || o.calls != 0 {
		t.Fatalf("the store the CA did not sign saw %d logins and %d calls, want none", o.logins, o.calls)
	}
}

func TestClientTrustsTheListenerCA(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	o := &bao{jwt: "eyJhbGciOi.sa.token", sig: "vault:v1:MEUCIQ+abc/=="}
	tr := tlsTransit(t, o, &now, func(srv *httptest.Server) string { return writeCA(t, srv.Certificate().Raw) })
	sig, err := tr.Sign(ctx, []byte("the manifest\n"))
	if err != nil || sig != o.sig || o.logins != 1 {
		t.Fatalf("the store the CA signed gave %q %v after %d logins, want the signature after one login", sig, err, o.logins)
	}
}
