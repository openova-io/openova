package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/auth"
	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/proxy"
	wsruntime "github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/runtime"
)

// TestAccessLeg_OverTLS (ACC-104) assembles the binary's wiring (accessLeg,
// subjectRoots, listenerTLS, newMux) over a real TLS handshake: while the
// authority's file is absent its certificates fail the handshake; once it is
// written, an access certificate reaches the upgrade for its own scope only,
// the subject leg works as before, a certificate of the chart's own authority
// that names an access scope is refused, and a certificate of neither
// authority fails the handshake.
func TestAccessLeg_OverTLS(t *testing.T) {
	dir := t.TempDir()
	subjectCA, accessCA := newTestCA(t, "k8s-ws-proxy-ca"), newTestCA(t, "pki intermediate")
	srvCert, srvKey := subjectCA.issue(t, "k8s-ws-proxy", []string{"localhost"})
	cfg := wsruntime.Config{TLSCertFile: writeFile(t, dir, "tls.crt", srvCert), TLSKeyFile: writeFile(t, dir, "tls.key", srvKey),
		TLSClientCAFile: writeFile(t, dir, "ca.crt", subjectCA.pem), ClientCertSubjects: []string{testAllowedSubject}, AccessClientCAFile: dir + "/access-ca.crt"}
	trust, accessVerifier := accessLeg(cfg)
	tlsCfg, err := listenerTLS(cfg, trust)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := subjectRoots(cfg)
	if err != nil || roots == nil {
		t.Fatalf("the subject leg's own authority: %v, %v", roots, err)
	}
	hmacVerifier, _ := auth.NewVerifier([]byte(testHMACSecret), 0)
	certVerifier, _ := auth.NewCertVerifier(cfg.ClientCertSubjects)
	h, err := proxy.New(proxy.HandlerOptions{Verifier: hmacVerifier, CertVerifier: certVerifier, AccessVerifier: accessVerifier, SubjectRoots: roots,
		RESTConfig: &rest.Config{Host: "https://127.0.0.1:1"}, AllowedNamespaces: []string{testAllowedNS}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(newMux(h))
	srv.TLS = tlsCfg
	srv.StartTLS()
	defer srv.Close()
	// scoped is a client certificate of ca named session-1 whose URI name
	// opens acme/api-7d9f/main, as pki/issue/access-exec issues it.
	scoped := func(ca *testCA) *tls.Certificate {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		scope, _ := url.Parse("urn:openova:access:exec:acme:api-7d9f:main")
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "session-1"}, URIs: []*url.URL{scope},
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(5 * time.Minute), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
			ca.cert, &key.PublicKey, ca.key)
		if err != nil {
			t.Fatal(err)
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	}
	access, chartScoped := scoped(accessCA), scoped(subjectCA)
	pair := func(c, k []byte) *tls.Certificate { p, _ := tls.X509KeyPair(c, k); return &p }
	allowed, rogue := pair(subjectCA.issue(t, testAllowedSubject, nil)), pair(newTestCA(t, "rogue").issue(t, testAllowedSubject, nil))
	get := func(c *tls.Certificate, path string) int {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(subjectCA.pem)
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "localhost",
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return c, nil }}}}
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			return 0 // the handshake failed
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	if got := get(access, guacdPath("acme", "api-7d9f")+"?container=main"); got != 0 {
		t.Fatalf("an access certificate passed the handshake while the authority's file is absent: %d", got)
	}
	writeFile(t, dir, "access-ca.crt", accessCA.pem)
	for name, c := range map[string]struct {
		cert *tls.Certificate
		path string
		want int
	}{
		"access certificate, its scope":              {access, guacdPath("acme", "api-7d9f") + "?container=main", http.StatusBadRequest},
		"access certificate, another pod":            {access, guacdPath("acme", "api-0000") + "?container=main", http.StatusForbidden},
		"subject leg, allowed namespace":             {allowed, guacdPath(testAllowedNS, "k8s-ws-proxy"), http.StatusBadRequest},
		"subject leg, the access scope":              {allowed, guacdPath("acme", "api-7d9f") + "?container=main", http.StatusForbidden},
		"the chart's authority with an access scope": {chartScoped, guacdPath("acme", "api-7d9f") + "?container=main", http.StatusUnauthorized},
		"neither authority, the handshake":           {rogue, guacdPath("acme", "api-7d9f") + "?container=main", 0},
	} {
		if got := get(c.cert, c.path); got != c.want {
			t.Errorf("%s: status %d, want %d (0 is a failed handshake)", name, got, c.want)
		}
	}
}
