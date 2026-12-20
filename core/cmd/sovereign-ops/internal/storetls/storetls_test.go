package storetls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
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

// storeServer is a TLS server that answers 204, as the store's listener.
func storeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeCert writes der as a PEM certificate file and returns its path.
func writeCert(t *testing.T, path string, der []byte) string {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// unrelatedCA is a self-signed certificate authority that signed nothing the
// test servers present.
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

// get sends a GET to url through c and answers its status or its error.
func get(t *testing.T, c *http.Client, url string) (int, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

func TestNewRefusesAServerTheCADidNotSign(t *testing.T) {
	srv := storeServer(t)
	ca := writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), unrelatedCA(t))
	_, err := get(t, New(time.Second, ca), srv.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("a server the CA did not sign answered %v, want an unknown authority error", err)
	}
}

func TestNewTrustsTheListenerCA(t *testing.T) {
	srv := storeServer(t)
	ca := writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), srv.Certificate().Raw)
	if code, err := get(t, New(time.Second, ca), srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("the server the CA signed answered %d %v, want 204", code, err)
	}
}

func TestNewTrustsAPeerCA(t *testing.T) {
	srv := storeServer(t)
	dir := t.TempDir()
	own := writeCert(t, filepath.Join(dir, "own.crt"), unrelatedCA(t))
	peer := writeCert(t, filepath.Join(dir, "peer.crt"), srv.Certificate().Raw)
	if code, err := get(t, New(time.Second, own, peer), srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("the peer the peer CA signed answered %d %v, want 204", code, err)
	}
}

func TestNewRefusesAPeerWhoseCAIsNotFetched(t *testing.T) {
	srv := storeServer(t)
	dir := t.TempDir()
	own := writeCert(t, filepath.Join(dir, "own.crt"), unrelatedCA(t))
	_, err := get(t, New(time.Second, own, filepath.Join(dir, "not-fetched.crt")), srv.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("a peer without its CA answered %v, want an unknown authority error", err)
	}
}

func TestNewLoadsACAThatArrivesLate(t *testing.T) {
	srv := storeServer(t)
	ca := filepath.Join(t.TempDir(), "ca.crt")
	c := New(time.Second, ca)
	if _, err := get(t, c, srv.URL); err == nil || !strings.Contains(err.Error(), "read the listener CA") {
		t.Fatalf("before the CA is mounted the request answered %v, want the read error", err)
	}
	writeCert(t, ca, srv.Certificate().Raw)
	if code, err := get(t, c, srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("after the CA is mounted the request answered %d %v, want 204", code, err)
	}
}

func TestNewSendsPlainHTTPWithoutTheCA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := New(time.Second, filepath.Join(t.TempDir(), "not-mounted.crt"))
	if code, err := get(t, c, srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("a plain http store at the stage both-clients-plain answered %d %v, want 204 without the CA", code, err)
	}
}

func TestNewWithoutACAUsesTheSystemRoots(t *testing.T) {
	c := New(3*time.Second, "")
	if c.Transport != nil || c.Timeout != 3*time.Second {
		t.Fatalf("an empty CA file gave transport %v timeout %v, want the default transport and 3s", c.Transport, c.Timeout)
	}
}

func TestConfigRefusesAFileWithoutACertificate(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.crt")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Config(bad); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Fatalf("an own CA without a certificate answered %v, want the no-PEM error", err)
	}
	own := writeCert(t, filepath.Join(dir, "own.crt"), unrelatedCA(t))
	if _, err := Config(own, bad); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Fatalf("a peer CA without a certificate answered %v, want the no-PEM error", err)
	}
}

func TestConfigVerifiesWithTLS12AtLeast(t *testing.T) {
	cfg, err := Config(writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), unrelatedCA(t)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InsecureSkipVerify || cfg.MinVersion != tls.VersionTLS12 || cfg.RootCAs == nil {
		t.Fatalf("the listener TLS is skip=%v min=%x roots=%v, want verification of TLS 1.2 against the CA", cfg.InsecureSkipVerify, cfg.MinVersion, cfg.RootCAs)
	}
}
