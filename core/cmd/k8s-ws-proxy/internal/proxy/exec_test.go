package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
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
)

func TestParseExecPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want struct {
			ns, pod, container string
			ok                 bool
		}
	}{
		{
			name: "happy",
			in:   "/proxy/exec/default/web-7d8b/web",
			want: struct {
				ns, pod, container string
				ok                 bool
			}{"default", "web-7d8b", "web", true},
		},
		{
			name: "wrong-prefix",
			in:   "/api/v1/exec/default/web/web",
			want: struct {
				ns, pod, container string
				ok                 bool
			}{"", "", "", false},
		},
		{
			name: "missing-container",
			in:   "/proxy/exec/default/web",
			want: struct {
				ns, pod, container string
				ok                 bool
			}{"", "", "", false},
		},
		{
			name: "empty-segment",
			in:   "/proxy/exec/default//web",
			want: struct {
				ns, pod, container string
				ok                 bool
			}{"", "", "", false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns, pod, container, ok := parseExecPath(tc.in)
			if ok != tc.want.ok || ns != tc.want.ns || pod != tc.want.pod || container != tc.want.container {
				t.Fatalf("got (%q,%q,%q,%v), want (%q,%q,%q,%v)",
					ns, pod, container, ok,
					tc.want.ns, tc.want.pod, tc.want.container, tc.want.ok)
			}
		})
	}
}

func TestParseCommand_Defaults(t *testing.T) {
	got := parseCommand(nil)
	if len(got) != 1 || got[0] != "/bin/sh" {
		t.Fatalf("default cmd: got %v, want [/bin/sh]", got)
	}
	got = parseCommand(url.Values{"command": []string{"bash", "-l"}})
	if len(got) != 2 || got[0] != "bash" || got[1] != "-l" {
		t.Fatalf("explicit cmd: got %v, want [bash -l]", got)
	}
}

func TestWrapTmux_Wraps(t *testing.T) {
	got := wrapTmux([]string{"bash", "-l"})
	if len(got) != 3 || got[0] != "sh" || got[1] != "-c" {
		t.Fatalf("expected sh -c wrapper, got %v", got)
	}
	if !strings.Contains(got[2], "tmux attach -t catalyst-ops") {
		t.Fatalf("missing tmux attach: %q", got[2])
	}
	if !strings.Contains(got[2], "tmux new -s catalyst-ops") {
		t.Fatalf("missing tmux new: %q", got[2])
	}
}

func TestBuildExecURL_Shape(t *testing.T) {
	u, err := buildExecURL("https://kubernetes.default.svc:443",
		"default", "web-7d8b", "web", []string{"bash", "-l"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/api/v1/namespaces/default/pods/web-7d8b/exec" {
		t.Fatalf("path: %q", u.Path)
	}
	q := u.Query()
	if q.Get("container") != "web" {
		t.Fatalf("container: %q", q.Get("container"))
	}
	if q.Get("tty") != "true" {
		t.Fatalf("tty: %q", q.Get("tty"))
	}
	cmds := q["command"]
	if len(cmds) != 2 || cmds[0] != "bash" || cmds[1] != "-l" {
		t.Fatalf("commands: %v", cmds)
	}
}

// accessPKI is an access authority written to a file and one certificate
// it issued for the given URI name, ready for a TLS client.
type accessPKI struct {
	caFile string
	pool   *x509.CertPool
	leaf   *x509.Certificate
	pair   tls.Certificate
}

func newAccessPKI(t *testing.T, scope string) accessPKI {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pki"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(scope)
	tmpl = &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "session-1"}, URIs: []*url.URL{u},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(5 * time.Minute), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return accessPKI{caFile: caFile, pool: pool, leaf: leaf, pair: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}
}

func (p accessPKI) handler(t *testing.T, host string) http.Handler {
	t.Helper()
	h, err := New(HandlerOptions{
		RESTConfig:     &rest.Config{Host: host},
		AccessVerifier: auth.NewAccessVerifier(auth.NewAccessTrust(p.caFile), time.Now),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestNew_RequiresTheAccessVerifier: without the access verifier there is
// no credential at all, so the handler is never built.
func TestNew_RequiresTheAccessVerifier(t *testing.T) {
	if _, err := New(HandlerOptions{RESTConfig: &rest.Config{Host: "https://example"}}); err == nil ||
		!strings.Contains(err.Error(), "AccessVerifier is required") {
		t.Fatalf("New without the access verifier: err = %v", err)
	}
	p := newAccessPKI(t, "urn:openova:access:exec:acme:api-7d9f:main")
	if _, err := New(HandlerOptions{AccessVerifier: auth.NewAccessVerifier(auth.NewAccessTrust(p.caFile), time.Now)}); err == nil {
		t.Fatal("New without a RESTConfig: want an error")
	}
}

func TestServeHTTP_RejectsBadPath(t *testing.T) {
	srv := httptest.NewServer(newAccessPKI(t, "urn:openova:access:exec:acme:api-7d9f:main").handler(t, "https://example"))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/wrong/path")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status: %d", resp.StatusCode)
	}
}

// TestServeHTTP_HeadersAloneAreRefused: a request with no certificate is
// refused whatever headers it carries; no header opens a session.
func TestServeHTTP_HeadersAloneAreRefused(t *testing.T) {
	srv := httptest.NewServer(newAccessPKI(t, "urn:openova:access:exec:default:web:web").handler(t, "https://example"))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/proxy/exec/default/web/web", nil)
	req.Header.Set("X-Catalyst-Timestamp", "1700000000")
	req.Header.Set("Authorization", "Bearer anything")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status: %d", resp.StatusCode)
	}
}

// TestServeHTTP_UpgradeAndProtocolEcho asserts that a request presenting
// an access certificate over TLS advances past the auth and scope gates
// AND that the WebSocket upgrade negotiates the v4.channel.k8s.io
// subprotocol.
//
// The real apiserver dial is mocked via a stub RESTConfig that points
// nowhere; the test asserts the handshake completes (WS Upgrade succeeds
// + the agreed subprotocol comes back as v4.channel.k8s.io). The
// downstream SPDY connect WILL fail because the host is unreachable;
// that failure is logged and the WS is closed with an error frame —
// exactly the path the production code takes when the apiserver is
// down. The test asserts that error path closes cleanly.
func TestServeHTTP_UpgradeAndProtocolEcho(t *testing.T) {
	p := newAccessPKI(t, "urn:openova:access:exec:default:web:web")
	srv := httptest.NewUnstartedServer(p.handler(t, "https://127.0.0.1:1")) // unroutable
	srv.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: p.pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/proxy/exec/default/web/web"
	dialer := websocket.Dialer{
		Subprotocols:    []string{"v4.channel.k8s.io"},
		TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{p.pair}, MinVersion: tls.VersionTLS12},
	}

	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v (resp=%v)", err, resp)
	}
	defer conn.Close()

	if got := conn.Subprotocol(); got != "v4.channel.k8s.io" {
		t.Fatalf("subprotocol: got %q, want v4.channel.k8s.io", got)
	}

	// The bridge will fail to connect to the bogus apiserver; expect a
	// CloseInternalServerErr (1011) followed by a close frame.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			// any close error is acceptable — the handshake itself was
			// the assertion; subsequent transport error is the design.
			return
		}
	}
}

// TestServeHTTP_UpgradeWithoutTheCertificateIsRefused: the same TLS dial
// as above without the access certificate never reaches the upgrade.
func TestServeHTTP_UpgradeWithoutTheCertificateIsRefused(t *testing.T) {
	p := newAccessPKI(t, "urn:openova:access:exec:default:web:web")
	srv := httptest.NewUnstartedServer(p.handler(t, "https://127.0.0.1:1"))
	srv.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: p.pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/proxy/exec/default/web/web"
	dialer := websocket.Dialer{
		Subprotocols:    []string{"v4.channel.k8s.io"},
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	conn, resp, err := dialer.Dial(wsURL, nil)
	if err == nil {
		_ = conn.Close()
		t.Fatal("dial without the access certificate: want a refusal")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("dial without the access certificate: resp = %v, err = %v", resp, err)
	}
}

// TestServeHTTP_AccessCertificateScope: through both path forms the
// handler lets an access certificate in only for the namespace, pod and
// container it names; a request with no certificate is refused before any
// scope is read. 400 is the WebSocket upgrade refusing a plain request:
// the request passed every gate before it.
func TestServeHTTP_AccessCertificateScope(t *testing.T) {
	p := newAccessPKI(t, "urn:openova:access:exec:acme:api-7d9f:main")
	h := p.handler(t, "https://127.0.0.1:1")
	for _, c := range []struct {
		name, path string
		cert       bool
		want       int
	}{
		{"canonical form, in scope", "/proxy/exec/acme/api-7d9f/main", true, http.StatusBadRequest},
		{"API-server form, in scope", "/api/v1/namespaces/acme/pods/api-7d9f/exec?container=main&command=%2Fbin%2Fsh", true, http.StatusBadRequest},
		{"another pod", "/proxy/exec/acme/api-0000/main", true, http.StatusForbidden},
		{"another namespace", "/proxy/exec/catalyst-system/api-7d9f/main", true, http.StatusForbidden},
		{"another container", "/api/v1/namespaces/acme/pods/api-7d9f/exec?container=sidecar", true, http.StatusForbidden},
		{"no container", "/api/v1/namespaces/acme/pods/api-7d9f/exec", true, http.StatusForbidden},
		{"a workload alias", "/proxy/exec/acme/api/main", true, http.StatusForbidden},
		{"no certificate, in scope", "/proxy/exec/acme/api-7d9f/main", false, http.StatusUnauthorized},
		{"no certificate, the proxy's own namespace", "/proxy/exec/catalyst-system/k8s-ws-proxy/main", false, http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://proxy"+c.path, nil)
		if c.cert {
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{p.leaf}, VerifiedChains: [][]*x509.Certificate{{p.leaf}}}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body.String())
		}
	}
}

// ── the apiserver-shaped path parser ──────────────────────────────────

func TestParseAPIServerExecPath(t *testing.T) {
	cases := []struct {
		path        string
		ns, pod     string
		ok          bool
		explanation string
	}{
		{"/api/v1/namespaces/guacamole/pods/guacd-1/exec", "guacamole", "guacd-1", true, "the shape guacd emits"},
		{"/api/v1/namespaces/ns/pods/p/attach", "", "", false, "attach is a different subresource; answering it with exec would lie about the session"},
		{"/api/v1/namespaces/ns/pods/p/exec/extra", "", "", false, "trailing segment"},
		{"/api/v1/namespaces//pods/p/exec", "", "", false, "empty namespace"},
		{"/api/v1/namespaces/ns/pods//exec", "", "", false, "empty pod"},
		{"/api/v1/namespaces/ns/services/p/exec", "", "", false, "not the pods resource"},
		{"/api/v1/nodes/n/proxy", "", "", false, "unrelated apiserver path"},
		{"/proxy/exec/ns/pod/c", "", "", false, "the canonical route is handled elsewhere"},
	}
	for _, c := range cases {
		ns, pod, ok := parseAPIServerExecPath(c.path)
		if ok != c.ok || ns != c.ns || pod != c.pod {
			t.Fatalf("parseAPIServerExecPath(%q) = (%q,%q,%v), want (%q,%q,%v) — %s",
				c.path, ns, pod, ok, c.ns, c.pod, c.ok, c.explanation)
		}
	}
}

// TestBuildExecURL_OmitsEmptyContainer — forwarding container= (empty)
// asks the apiserver for a container literally named "", which 404s;
// buildExecURL omits the parameter instead.
func TestBuildExecURL_OmitsEmptyContainer(t *testing.T) {
	u, err := buildExecURL("https://api", "ns", "pod", "", []string{"/bin/sh"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := u.Query()["container"]; present {
		t.Fatalf("query carries an empty container parameter: %s", u.RawQuery)
	}
	u2, err := buildExecURL("https://api", "ns", "pod", "app", []string{"/bin/sh"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if u2.Query().Get("container") != "app" {
		t.Fatalf("a declared container was dropped: %s", u2.RawQuery)
	}
}
