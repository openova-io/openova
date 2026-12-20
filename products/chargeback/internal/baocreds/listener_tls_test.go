package baocreds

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

// writePEM writes the DER certificate as PEM and returns the file.
func writePEM(t *testing.T, der []byte) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// otherCA is a CA that signed nothing the test server presents.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{CommonName: "not the listener CA"},
		NotBefore:             time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return writePEM(t, der)
}

// newTLSEnv is newEnv with OpenBao behind TLS.
func newTLSEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.srv = httptest.NewTLSServer(e.bao)
	t.Cleanup(e.srv.Close)
	e.cfg.Address = e.srv.URL
	return e
}

func TestNewRefusesAServerTheCADidNotSign(t *testing.T) {
	e := newTLSEnv(t)
	e.cfg.CAFile = otherCA(t)
	_, err := New(context.Background(), e.cfg)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("New against a server the CA did not sign: %v; want an unknown-authority error", err)
	}
	if logins, reads, requests := e.bao.count(); logins+reads+requests != 0 {
		t.Errorf("the server saw %d logins, %d reads, %d requests; want none", logins, reads, requests)
	}

	e.cfg.CAFile = writePEM(t, e.srv.Certificate().Raw)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatalf("New with the server's CA: %v", err)
	}
	if c := e.current(t, s); c.Username != "v-user-1" {
		t.Errorf("user %q; want v-user-1", c.Username)
	}
}

func TestNewReadsTheCAFileFromTheEnvironment(t *testing.T) {
	e := newTLSEnv(t)
	t.Setenv("OPENBAO_CA_FILE", otherCA(t))
	var unknown x509.UnknownAuthorityError
	if _, err := New(context.Background(), e.cfg); !errors.As(err, &unknown) {
		t.Fatalf("New with OPENBAO_CA_FILE naming another CA: %v; want an unknown-authority error", err)
	}
	t.Setenv("OPENBAO_CA_FILE", writePEM(t, e.srv.Certificate().Raw))
	if _, err := New(context.Background(), e.cfg); err != nil {
		t.Fatalf("New with OPENBAO_CA_FILE naming the server's CA: %v", err)
	}
}

func TestHTTPClient(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.crt")
	if _, err := httpClient("https://openbao.openbao.svc:8202", missing); err == nil || !strings.Contains(err.Error(), "listener CA") {
		t.Errorf("https with no CA file: %v; want an error naming the listener CA", err)
	}
	junk := filepath.Join(t.TempDir(), "junk.crt")
	if err := os.WriteFile(junk, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := httpClient("https://openbao.openbao.svc:8202", junk); err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Errorf("https with a file that holds no certificate: %v; want an error", err)
	}
	c, err := httpClient("http://openbao.openbao.svc:8200", missing)
	if err != nil || c.Transport != nil {
		t.Errorf("plain address: transport %v, error %v; want the default transport and no CA read", c.Transport, err)
	}
	c, err = httpClient("https://openbao.openbao.svc:8202", otherCA(t))
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil {
		t.Fatalf("https transport %T has no TLS config", c.Transport)
	}
	if tc := tr.TLSClientConfig; tc.InsecureSkipVerify || tc.RootCAs == nil || tc.MinVersion == 0 {
		t.Errorf("TLS config skip-verify %v, roots %v, min version %x; want verify, the CA alone, TLS 1.2", tc.InsecureSkipVerify, tc.RootCAs != nil, tc.MinVersion)
	}
	if c.Timeout != 10*time.Second {
		t.Errorf("timeout %v; want 10s", c.Timeout)
	}
}
