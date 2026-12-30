package openbao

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

func TestNewHTTPClientRefusesAServerTheCADidNotSign(t *testing.T) {
	srv := storeServer(t)
	ca := writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), unrelatedCA(t))
	_, err := get(t, NewHTTPClient(ca, time.Second), srv.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("a server the CA did not sign answered %v, want an unknown authority error", err)
	}
}

func TestNewHTTPClientTrustsTheListenerCA(t *testing.T) {
	srv := storeServer(t)
	ca := writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), srv.Certificate().Raw)
	if code, err := get(t, NewHTTPClient(ca, time.Second), srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("the server the CA signed answered %d %v, want 204", code, err)
	}
}

func TestNewHTTPClientLoadsACAThatArrivesLate(t *testing.T) {
	srv := storeServer(t)
	ca := filepath.Join(t.TempDir(), "ca.crt")
	c := NewHTTPClient(ca, time.Second)
	if _, err := get(t, c, srv.URL); err == nil || !strings.Contains(err.Error(), "read the listener CA") {
		t.Fatalf("before the CA is mounted the request answered %v, want the read error", err)
	}
	writeCert(t, ca, srv.Certificate().Raw)
	if code, err := get(t, c, srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("after the CA is mounted the request answered %d %v, want 204", code, err)
	}
}

func TestNewHTTPClientSendsPlainHTTPWithoutTheCA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := NewHTTPClient(filepath.Join(t.TempDir(), "not-mounted.crt"), time.Second)
	if code, err := get(t, c, srv.URL); err != nil || code != http.StatusNoContent {
		t.Fatalf("a plain http store at the stage both-clients-plain answered %d %v, want 204 without the CA", code, err)
	}
}

func TestNewHTTPClientWithoutACAUsesTheSystemRoots(t *testing.T) {
	c := NewHTTPClient("", 3*time.Second)
	if c.Transport != nil || c.Timeout != 3*time.Second {
		t.Fatalf("an empty CA file gave transport %v timeout %v, want the default transport and 3s", c.Transport, c.Timeout)
	}
	if _, err := get(t, c, storeServer(t).URL); err == nil {
		t.Fatal("the system roots trusted the test server's certificate")
	}
}

func TestListenerTLSRefusesAFileWithoutACertificate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenerTLS(path); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Fatalf("a file without a certificate answered %v, want the no-PEM error", err)
	}
}

func TestListenerTLSVerifiesWithTLS12AtLeast(t *testing.T) {
	cfg, err := ListenerTLS(writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), unrelatedCA(t)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InsecureSkipVerify || cfg.MinVersion != tls.VersionTLS12 || cfg.RootCAs == nil {
		t.Fatalf("the listener TLS is skip=%v min=%x roots=%v, want verification of TLS 1.2 against the CA", cfg.InsecureSkipVerify, cfg.MinVersion, cfg.RootCAs)
	}
}

func TestNewTrustsOnlyTheCAOfTheEnvironment(t *testing.T) {
	srv := storeServer(t)
	t.Setenv(CAFileEnv, writeCert(t, filepath.Join(t.TempDir(), "ca.crt"), unrelatedCA(t)))
	c := New(srv.URL, "token")
	if c.HTTP.Timeout != 15*time.Second {
		t.Fatalf("the store client's timeout is %v, want 15s", c.HTTP.Timeout)
	}
	_, err := get(t, c.HTTP, srv.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("New with an unrelated CA answered %v, want an unknown authority error", err)
	}
}
