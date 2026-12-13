// main_test.go — end-to-end assertions over the REAL route table
// (newMux), the REAL TLS configuration (listenerTLS) and the REAL exec
// handler, with real certificates and a real TLS handshake.
//
// WHY HERE AND NOT IN internal/ (#5991). The access certificate is only
// worth anything if three separate things line up: the handler
// understands the apiserver-shaped path guacd emits, the mux ROUTES
// that path to the handler, and the TLS listener actually requests and
// verifies client certificates against the access authority. Testing
// any one of those in isolation is the "helper tested, call site
// unpinned" defect this repo keeps re-learning — a test of
// parseAPIServerExecPath passes happily while nothing routes /api/v1/...
// anywhere. So these tests assemble the binary's own wiring functions
// and drive them over TCP+TLS.
//
// How "authentication succeeded" is asserted without a kube-apiserver:
// the scope check runs AFTER authentication and BEFORE any apiserver
// dial. A certificate of the access authority for another pod returns
// 403; a request without one returns 401; a request in scope that is not
// a WebSocket upgrade returns 400 from the upgrader. One test drives the
// WebSocket upgrade itself, which proves the path runs all the way to
// the bridge on the access certificate alone.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/auth"
	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/proxy"
	wsruntime "github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/runtime"
)

// The scope the rig's access certificate opens, as pki/issue/access-exec
// names it: urn:openova:access:exec:<namespace>:<pod>:<container>.
const (
	testNS        = "acme"
	testPod       = "api-7d9f"
	testContainer = "main"
	testScopeURI  = "urn:openova:access:exec:" + testNS + ":" + testPod + ":" + testContainer
)

// ── certificate helpers ───────────────────────────────────────────────

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, cn string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue mints a serving leaf signed by ca for serverNames and loopback.
func (ca *testCA) issue(t *testing.T, cn string, serverNames []string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     serverNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

// scoped mints a client certificate of ca named session-1 whose URI name
// is scopeURI, as pki/issue/access-exec issues it.
func (ca *testCA) scoped(t *testing.T, scopeURI string) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(scopeURI)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "session-1"},
		URIs:         []*url.URL{u},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(5 * time.Minute),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// ── the rig ───────────────────────────────────────────────────────────

type rig struct {
	srv *httptest.Server
	// serverCA is the chart's own authority: it signs the serving
	// certificate and must open nothing.
	serverCA *testCA
	// accessCA is the access authority; its file is accessFile.
	accessCA   *testCA
	accessFile string
	// access opens testScopeURI; chartScoped names the same scope but is
	// signed by serverCA; rogue names it and is signed by neither.
	access, chartScoped, rogue *tls.Certificate
}

// newRig assembles the binary's own wiring: the config of LoadFromEnv's
// shape, the access trust and verifier main builds, listenerTLS over
// on-disk PEM files, proxy.New and newMux. withAuthority false leaves the
// authority's file absent, as before cert-manager writes it.
func newRig(t *testing.T, withAuthority bool) *rig {
	t.Helper()
	dir := t.TempDir()
	serverCA := newTestCA(t, "k8s-ws-proxy-ca")
	accessCA := newTestCA(t, "pki intermediate")

	srvCert, srvKey := serverCA.issue(t, "k8s-ws-proxy.catalyst-system.svc", []string{"localhost", "k8s-ws-proxy.catalyst-system.svc"})
	cfg := wsruntime.Config{
		TLSCertFile:        writeFile(t, dir, "tls.crt", srvCert),
		TLSKeyFile:         writeFile(t, dir, "tls.key", srvKey),
		AccessClientCAFile: filepath.Join(dir, "access-ca.crt"),
	}
	if withAuthority {
		writeFile(t, dir, "access-ca.crt", accessCA.pem)
	}
	trust := auth.NewAccessTrust(cfg.AccessClientCAFile)
	tlsCfg, err := listenerTLS(cfg, trust)
	if err != nil {
		t.Fatalf("listenerTLS: %v", err)
	}
	h, err := proxy.New(proxy.HandlerOptions{
		AccessVerifier: auth.NewAccessVerifier(trust, time.Now),
		RESTConfig:     &rest.Config{Host: "https://127.0.0.1:1"}, // unroutable on purpose
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewUnstartedServer(newMux(h))
	srv.TLS = tlsCfg
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return &rig{
		srv: srv, serverCA: serverCA, accessCA: accessCA, accessFile: cfg.AccessClientCAFile,
		access:      accessCA.scoped(t, testScopeURI),
		chartScoped: serverCA.scoped(t, testScopeURI),
		rogue:       newTestCA(t, "rogue").scoped(t, testScopeURI),
	}
}

// clientTLS builds the caller side. GetClientCertificate — rather than
// Certificates — is deliberate: Go's TLS client filters Certificates
// against the certificate_authorities the server advertises in its
// CertificateRequest, and silently sends NOTHING when nothing matches.
// That filtering would make the untrusted-CA controls pass for the wrong
// reason (the certificate never transmitted, so the request denied as
// "no credential" rather than as "bad chain"). Returning the certificate
// from the callback bypasses the filter, so the SERVER is the thing
// being tested.
func (r *rig) clientTLS(clientCert *tls.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(r.serverCA.pem)
	tc := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "localhost"}
	if clientCert != nil {
		tc.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return clientCert, nil
		}
	}
	return tc
}

func (r *rig) client(clientCert *tls.Certificate) *http.Client {
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: r.clientTLS(clientCert)},
		Timeout:   10 * time.Second,
	}
}

// status is the HTTP status of a GET of path with clientCert, or 0 when
// the TLS handshake failed.
func (r *rig) status(t *testing.T, clientCert *tls.Certificate, path string) int {
	t.Helper()
	resp, err := r.client(clientCert).Get(r.srv.URL + path)
	if err != nil {
		if !strings.Contains(err.Error(), "certificate") && !strings.Contains(err.Error(), "tls:") {
			t.Fatalf("connection failed, but not for a TLS certificate reason: %v", err)
		}
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// guacdPath is the URL guacd builds and cannot be told not to build:
// guacamole-server 1.5.5 src/protocols/kubernetes/url.c writes
// "/api/v1/namespaces/%s/pods/%s/exec" and appends the query itself.
func guacdPath(ns, pod string) string {
	return "/api/v1/namespaces/" + ns + "/pods/" + pod + "/exec"
}

// inScope is the guacd path of the rig's scope.
var inScope = guacdPath(testNS, testPod) + "?container=" + testContainer

// ── the assertions ────────────────────────────────────────────────────

// TestAccess_InScope_Authenticates is the load-bearing positive: the
// access certificate ALONE, with no header anywhere, gets past
// authentication and the scope check; the plain GET is then refused by
// the WebSocket upgrader (400), which runs after both.
func TestAccess_InScope_Authenticates(t *testing.T) {
	r := newRig(t, true)
	if got := r.status(t, r.access, inScope); got != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (authenticated, in scope, not an upgrade)", got)
	}
}

// TestAccess_OutOfScope_Forbidden — the same certificate for another pod
// of the same namespace: authenticated, then refused by its scope.
func TestAccess_OutOfScope_Forbidden(t *testing.T) {
	r := newRig(t, true)
	if got := r.status(t, r.access, guacdPath(testNS, "api-0000")+"?container="+testContainer); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a pod the certificate does not name", got)
	}
}

// TestAccess_ChartAuthority_FailsHandshake is THE control: a certificate
// of the chart's own authority (the one that signs the serving
// certificate) naming the very scope the access certificate names. The
// listener trusts the access authority only, so it never reaches a
// handler, whatever its subject or URI names say.
func TestAccess_ChartAuthority_FailsHandshake(t *testing.T) {
	r := newRig(t, true)
	if got := r.status(t, r.chartScoped, inScope); got != 0 {
		t.Fatalf("status = %d, want a failed handshake: the chart's authority opens nothing", got)
	}
}

// TestAccess_RogueCA_FailsHandshake — the scope named by a certificate of
// an authority the proxy does not know, FORCED onto the wire (see
// clientTLS): rejected by the TLS stack before any handler runs.
func TestAccess_RogueCA_FailsHandshake(t *testing.T) {
	r := newRig(t, true)
	if got := r.status(t, r.rogue, inScope); got != 0 {
		t.Fatalf("status = %d, want a failed handshake for an unknown authority", got)
	}
}

// TestAccess_NoCredential_Denied — TLS, no client certificate: 401.
func TestAccess_NoCredential_Denied(t *testing.T) {
	r := newRig(t, true)
	if got := r.status(t, nil, inScope); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for a request carrying no credential", got)
	}
}

// TestAccess_AuthorityWrittenAfterStart — cert-manager may write the
// authority's file after the proxy started: while it is absent every
// presented certificate fails the handshake; once written, the next
// handshake trusts it, with no restart.
func TestAccess_AuthorityWrittenAfterStart(t *testing.T) {
	r := newRig(t, false)
	if got := r.status(t, r.access, inScope); got != 0 {
		t.Fatalf("status = %d, want a failed handshake while the authority's file is absent", got)
	}
	if err := os.WriteFile(r.accessFile, r.accessCA.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.status(t, r.access, inScope); got != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 once the authority's file is written", got)
	}
}

// TestMux_RoutesAPIServerShapedPath is the CALL-SITE pin. parseAPIServer
// ExecPath being correct is worth nothing if newMux never sends
// /api/v1/... to the handler; this asserts the route table itself, and
// it is the assertion that fails if someone removes the mux.Handle line.
func TestMux_RoutesAPIServerShapedPath(t *testing.T) {
	r := newRig(t, true)
	// No credential ⇒ 401 from the exec handler. A path that reached no
	// handler at all would 404 from the mux instead, so 401 proves the
	// route exists AND lands on the exec handler.
	got := r.status(t, nil, guacdPath(testNS, testPod))
	if got == http.StatusNotFound {
		t.Fatal("mux returned 404 for the apiserver-shaped path — the route is not registered")
	}
	if got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from the exec handler", got)
	}

	// …and the health endpoints answer over TLS with no certificate,
	// which is what the kubelet's HTTPS probes present.
	for _, p := range []string{"/healthz", "/readyz"} {
		if got := r.status(t, nil, p); got != http.StatusOK {
			t.Fatalf("%s = %d, want 200", p, got)
		}
	}
}

// TestAccess_ReachesWebSocketUpgrade drives the whole path on the access
// certificate alone: guacd's URL shape, guacd's subprotocol
// (v4.channel.k8s.io, guacamole-server 1.5.5 kubernetes.h
// GUAC_KUBERNETES_LWS_PROTOCOL) and no header. A 101 upgrade means
// authentication, the scope check and subprotocol negotiation all
// succeeded — everything up to the apiserver dial, which is deliberately
// unroutable here.
func TestAccess_ReachesWebSocketUpgrade(t *testing.T) {
	r := newRig(t, true)
	dialer := websocket.Dialer{
		Subprotocols:     []string{"v4.channel.k8s.io"},
		TLSClientConfig:  r.clientTLS(r.access),
		HandshakeTimeout: 10 * time.Second,
	}
	wsURL := "wss" + strings.TrimPrefix(r.srv.URL, "https") + inScope + "&command=%2Fbin%2Fsh&stdin=true&stdout=true&tty=true"
	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("ws dial with the access certificate failed: %v (http status %d)", err, code)
	}
	defer func() { _ = conn.Close() }()
	if got := conn.Subprotocol(); got != "v4.channel.k8s.io" {
		t.Fatalf("subprotocol = %q, want v4.channel.k8s.io (what guacd requests)", got)
	}
}

// TestListenerTLS_ClientCAsNeverNil — the pool the listener verifies
// against is never nil, at start or per handshake: a nil pool makes the
// TLS stack verify presented certificates against the host's system
// roots, which would let any public CA's client certificate through.
func TestListenerTLS_ClientCAsNeverNil(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, "ca")
	c, k := ca.issue(t, "srv", []string{"localhost"})
	cfg := wsruntime.Config{
		TLSCertFile:        writeFile(t, dir, "tls.crt", c),
		TLSKeyFile:         writeFile(t, dir, "tls.key", k),
		AccessClientCAFile: filepath.Join(dir, "absent.crt"),
	}
	tlsCfg, err := listenerTLS(cfg, auth.NewAccessTrust(cfg.AccessClientCAFile))
	if err != nil {
		t.Fatal(err)
	}
	perHandshake, err := tlsCfg.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*tls.Config{"listener": tlsCfg, "handshake": perHandshake} {
		if c.ClientAuth != tls.VerifyClientCertIfGiven {
			t.Errorf("%s: ClientAuth = %v, want VerifyClientCertIfGiven", name, c.ClientAuth)
		}
		if c.ClientCAs == nil {
			t.Errorf("%s: ClientCAs is nil — the system roots would verify client certificates", name)
		}
	}
}

// TestBuildTLSConfig_UnusableKeypair_Fails — a missing or non-PEM server
// keypair must fail startup.
func TestBuildTLSConfig_UnusableKeypair_Fails(t *testing.T) {
	dir := t.TempDir()
	cfg := wsruntime.Config{
		TLSCertFile: writeFile(t, dir, "tls.crt", []byte("not a certificate")),
		TLSKeyFile:  writeFile(t, dir, "tls.key", []byte("not a key")),
	}
	if _, err := buildTLSConfig(cfg); err == nil {
		t.Fatal("buildTLSConfig accepted a keypair file containing no certificate")
	}
}
