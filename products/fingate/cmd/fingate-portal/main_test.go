package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/portal"
)

const (
	issuer   = "https://sso.bank.example/realms/open-banking"
	clientID = "fingate-portal"
	profiles = "../../profiles/rw-4.0.0"
)

// output is the program's error output, safe to read while the program writes it.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// fakeDB is the portal's table in memory; ping is the answer of Ping.
type fakeDB struct {
	mu      sync.Mutex
	ping    error
	created []string
	closed  bool
}

func (f *fakeDB) Create(_ context.Context, by string, s portal.Submission) (portal.Request, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, by+" "+s.PartnerID+"."+s.Application.ID)
	return portal.Request{ID: int64(len(f.created)), PartnerID: s.PartnerID, State: "submitted"}, nil
}

func (f *fakeDB) Mine(context.Context, string) ([]portal.Request, error) { return nil, nil }

func (f *fakeDB) All(context.Context) ([]portal.AdminRequest, error) { return nil, nil }

func (f *fakeDB) Decide(context.Context, int64, string, string) error { return portal.ErrUnknown }

func (f *fakeDB) Dead(context.Context) ([]portal.Delivery, error) { return nil, portal.ErrNoLog }

func (f *fakeDB) Replay(context.Context, string) error { return portal.ErrNoLog }

func (f *fakeDB) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ping
}

func (f *fakeDB) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

// signer mints PS256 tokens and serves their key set over TLS.
type signer struct {
	key *rsa.PrivateKey
	srv *httptest.Server
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "use": "sig", "kid": "k1",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(doc) }))
	t.Cleanup(srv.Close)
	return &signer{key: key, srv: srv}
}

// caFile writes the key set server's certificate as the PEM file of --issuer-ca-file.
func (s *signer) caFile(t *testing.T, dir string) string {
	t.Helper()
	return write(t, dir, "issuer-ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.srv.Certificate().Raw}))
}

// mint signs the token of a realm user with roles; change replaces claims.
func (s *signer) mint(t *testing.T, change map[string]any, roles ...string) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": issuer, "aud": clientID, "sub": "user-7", "azp": clientID,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "realm_access": map[string]any{"roles": roles}}
	for k, v := range change {
		claims[k] = v
	}
	h, _ := json.Marshal(map[string]string{"alg": "PS256", "typ": "JWT", "kid": "k1"})
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPSS(rand.Reader, s.key, crypto.SHA256, d[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// csr returns a PEM certificate request signed by its own new key, with the empty subject the
// registrar asks for.
func csr(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// started is a running program.
type started struct {
	api, health string
	db          *fakeDB
	out         *output
	stop        context.CancelFunc
	code        chan int
	urlSeen     string
}

func start(t *testing.T, sig *signer, extra ...string) *started {
	t.Helper()
	dir := t.TempDir()
	s := &started{db: &fakeDB{}, out: &output{}, code: make(chan int, 1)}
	args := append([]string{"--database-url-file", write(t, dir, "db", []byte("postgres://portal.invalid/fingate\n")),
		"--profile-dir", profiles, "--issuer", issuer, "--jwks-url", sig.srv.URL + "/certs",
		"--issuer-ca-file", sig.caFile(t, dir), "--trial-url", "https://trial.bank.example:8443",
		"--listen", "127.0.0.1:0", "--health-listen", "127.0.0.1:0"}, extra...)
	addrs := make(chan [2]string, 1)
	var seen sync.Mutex
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	go func() {
		s.code <- run(ctx, args, s.out, deps{
			openStore: func(_ context.Context, url string) (database, error) {
				seen.Lock()
				s.urlSeen = url
				seen.Unlock()
				return s.db, nil
			},
			listening: func(api, health net.Addr) { addrs <- [2]string{api.String(), health.String()} },
		})
	}()
	select {
	case a := <-addrs:
		s.api, s.health = "http://"+a[0], "http://"+a[1]
	case code := <-s.code:
		t.Fatalf("the program ended with %d before it listened:\n%s", code, s.out.text())
	case <-time.After(10 * time.Second):
		t.Fatalf("the program did not listen within ten seconds:\n%s", s.out.text())
	}
	t.Cleanup(cancel)
	// The database is opened after the listeners are bound; wait for the start line.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(s.out.text(), "serving the portal") {
		if time.Now().After(deadline) {
			t.Fatalf("no start line within ten seconds:\n%s", s.out.text())
		}
		time.Sleep(10 * time.Millisecond)
	}
	seen.Lock()
	defer seen.Unlock()
	if s.urlSeen != "postgres://portal.invalid/fingate" {
		t.Fatalf("the database address = %q, want the file's trimmed content", s.urlSeen)
	}
	return s
}

func call(t *testing.T, method, address, bearer, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func TestRunServesThePortal(t *testing.T) {
	sig := newSigner(t)
	s := start(t, sig)

	if code, _, body := call(t, "GET", s.health+"/healthz", "", ""); code != 200 || body != "ok\n" {
		t.Fatalf("healthz = %d %q", code, body)
	}
	if code, _, body := call(t, "GET", s.health+"/readyz", "", ""); code != 200 || body != "ready\n" {
		t.Fatalf("readyz = %d %q", code, body)
	}
	s.db.mu.Lock()
	s.db.ping = errors.New("down")
	s.db.mu.Unlock()
	if code, _, _ := call(t, "GET", s.health+"/readyz", "", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with the database down = %d, want 503", code)
	}

	code, _, body := call(t, "GET", s.api+"/portal/v1/config", "", "")
	want := `{"clientId":"fingate-portal","issuer":"` + issuer + `","trialUrl":"https://trial.bank.example:8443"}`
	if code != 200 || strings.TrimSpace(body) != want {
		t.Fatalf("config = %d %s, want %s", code, body, want)
	}
	if code, _, _ := call(t, "GET", s.api+"/portal/v1/catalogue", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("catalogue without a token = %d, want 401", code)
	}
	developer := sig.mint(t, nil, "offline_access", "partner-developer")
	code, _, body = call(t, "GET", s.api+"/portal/v1/catalogue", developer, "")
	if code != 200 || !strings.Contains(body, `"profile":"rw-4.0.0"`) {
		t.Fatalf("catalogue with a developer's token = %d %.300s", code, body)
	}
	for name, tok := range map[string]string{
		"another audience":    sig.mint(t, map[string]any{"aud": "account"}, "partner-developer"),
		"another issuer":      sig.mint(t, map[string]any{"iss": "https://sso.bank.example/realms/master"}, "partner-developer"),
		"an expired token":    sig.mint(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}, "partner-developer"),
		"another key's token": newSigner(t).mint(t, nil, "partner-developer"),
	} {
		if code, _, _ := call(t, "GET", s.api+"/portal/v1/catalogue", tok, ""); code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, code)
		}
	}
	if code, _, _ := call(t, "GET", s.api+"/portal/v1/catalogue", sig.mint(t, nil, "offline_access"), ""); code != http.StatusForbidden {
		t.Fatalf("a user without the role = %d, want 403", code)
	}

	form, _ := json.Marshal(map[string]any{"partnerId": "acme-pay", "legalName": "Acme Pay Ltd", "contacts": []string{"dev@acmepay.example"},
		"application": map[string]any{"id": "wallet", "clientAuth": "tls_client_auth",
			"redirectUris": []string{"https://wallet.acmepay.example/callback"}, "products": []string{"accounts"},
			"certificateRequest": csr(t)}})
	code, _, body = call(t, "POST", s.api+"/portal/v1/requests", developer, string(form))
	if code != http.StatusCreated {
		t.Fatalf("submit = %d %s", code, body)
	}
	s.db.mu.Lock()
	created := strings.Join(s.db.created, "|")
	s.db.mu.Unlock()
	if created != "user-7 acme-pay.wallet" {
		t.Fatalf("stored %q, want one request of user-7", created)
	}

	code, header, body := call(t, "GET", s.api+"/", "", "")
	if code != 200 || !strings.Contains(header.Get("Content-Security-Policy"), "https://sso.bank.example https://trial.bank.example:8443") ||
		!strings.Contains(body, "<title>") {
		t.Fatalf("screens = %d %q %.200s", code, header.Get("Content-Security-Policy"), body)
	}
	admin := sig.mint(t, nil, "application-admin")
	if code, _, body := call(t, "GET", s.api+"/portal/v1/admin/config", admin, ""); code != http.StatusServiceUnavailable ||
		!strings.Contains(body, "the bank-admin screens are not configured") {
		t.Fatalf("admin config without the bank-admin flags = %d %s, want 503", code, body)
	}

	s.stop()
	select {
	case code := <-s.code:
		if code != 0 {
			t.Fatalf("stopped with %d, want 0:\n%s", code, s.out.text())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the program did not stop within fifteen seconds")
	}
	s.db.mu.Lock()
	defer s.db.mu.Unlock()
	if !s.db.closed || !strings.Contains(s.out.text(), "stopped") {
		t.Fatalf("closed=%v; output:\n%s", s.db.closed, s.out.text())
	}
}

func TestRunServesTheBankAdminScreens(t *testing.T) {
	sig := newSigner(t)
	s := start(t, sig, "--platform-url", "https://console.bank.example:8443/", "--sovereign", "bank",
		"--application", "fingate", "--namespace", "open-banking")
	admin := sig.mint(t, nil, "catalyst-admin")

	code, _, body := call(t, "GET", s.api+"/portal/v1/admin/config", admin, "")
	want := `{"application":"fingate","namespace":"open-banking","platformUrl":"https://console.bank.example:8443/","sovereign":"bank"}`
	if code != 200 || strings.TrimSpace(body) != want {
		t.Fatalf("admin config = %d %s, want %s", code, body, want)
	}
	if code, _, _ := call(t, "GET", s.api+"/portal/v1/admin/config", sig.mint(t, nil, "partner-developer"), ""); code != http.StatusForbidden {
		t.Fatalf("admin config with a developer's token = %d, want 403", code)
	}
	code, _, body = call(t, "GET", s.api+"/portal/v1/admin/deliveries", admin, "")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, portal.ErrNoLog.Error()) {
		t.Fatalf("deliveries before the relay keeps a log = %d %s, want 503 naming the missing log", code, body)
	}
	code, header, _ := call(t, "GET", s.api+"/", "", "")
	// The screens reach the platform through the portal's own origin, so the browser is never let
	// call the platform's.
	if code != 200 || !strings.Contains(header.Get("Content-Security-Policy"), "connect-src 'self' https://") ||
		strings.Contains(header.Get("Content-Security-Policy"), "console.bank.example") {
		t.Fatalf("screens = %d %q, want connect-src without the platform's origin", code, header.Get("Content-Security-Policy"))
	}
}

func TestRunRefusesABadStart(t *testing.T) {
	dir := t.TempDir()
	good := map[string]string{"--database-url-file": write(t, dir, "db", []byte("postgres://portal.invalid/db")),
		"--profile-dir": profiles, "--issuer": issuer, "--jwks-url": "https://sso.bank.example/certs",
		"--listen": "127.0.0.1:0", "--health-listen": "127.0.0.1:0"}
	empty, noPEM := write(t, dir, "empty", []byte("\n")), write(t, dir, "nopem", []byte("not a certificate\n"))
	cases := []struct {
		name   string
		change map[string]string
		extra  []string
		want   string
	}{
		{"missing flags", map[string]string{"--profile-dir": "", "--jwks-url": ""}, nil, "required: --profile-dir, --jwks-url"},
		{"no client", map[string]string{"--client-id": ""}, nil, "required: --client-id"},
		{"no database source", map[string]string{"--database-url-file": ""}, nil, "required: --database-url-file or --database-dir"},
		{"plain issuer", map[string]string{"--issuer": "http://sso.bank.example/realms/x"}, nil, `--issuer "http://sso.bank.example/realms/x" is not an https address`},
		{"plain key set", map[string]string{"--jwks-url": "http://sso.bank.example/certs"}, nil, "--jwks-url \"http://sso.bank.example/certs\" is not an https address"},
		{"plain trial", map[string]string{"--trial-url": "http://trial.bank.example"}, nil, "--trial-url \"http://trial.bank.example\" is not an https address"},
		{"part of the bank-admin flags", map[string]string{"--platform-url": "https://console.bank.example", "--sovereign": "bank"}, nil,
			"required: --platform-url, --sovereign, --application and --namespace together"},
		{"the Sovereign alone", map[string]string{"--sovereign": "bank"}, nil,
			"required: --platform-url, --sovereign, --application and --namespace together"},
		{"the bank-admin flags without the platform", map[string]string{"--sovereign": "bank", "--application": "fingate",
			"--namespace": "open-banking"}, nil, "required: --platform-url, --sovereign, --application and --namespace together"},
		{"plain platform", map[string]string{"--platform-url": "http://console.bank.example", "--sovereign": "bank", "--application": "fingate",
			"--namespace": "open-banking"}, nil, `--platform-url "http://console.bank.example" is not an https address`},
		{"issuer authority without a certificate", map[string]string{"--issuer-ca-file": noPEM}, nil, "holds no PEM certificate"},
		{"no profile", map[string]string{"--profile-dir": filepath.Join(dir, "absent")}, nil, "profile " + filepath.Join(dir, "absent")},
		{"empty database address", map[string]string{"--database-url-file": empty}, nil, "is empty"},
		{"two database sources", map[string]string{"--database-dir": dir}, nil, "exactly one of --database-url-file and --database-dir is required"},
		{"portal address", map[string]string{"--listen": "bad-address"}, nil, "bad-address"},
		{"health address", map[string]string{"--health-listen": "bad-address"}, nil, "bad-address"},
		{"argument", nil, []string{"extra"}, `unexpected argument "extra"`},
		{"unknown flag", map[string]string{"--partner": "acme"}, nil, "flag provided but not defined: -partner"},
	}
	for _, c := range cases {
		var args []string
		for k, v := range good {
			if nv, ok := c.change[k]; ok {
				v = nv
			}
			args = append(args, k, v)
		}
		for k, v := range c.change {
			if _, ok := good[k]; !ok {
				args = append(args, k, v)
			}
		}
		args = append(args, c.extra...)
		out := &output{}
		failStore := func(context.Context, string) (database, error) {
			t.Errorf("%s: the program opened the database", c.name)
			return nil, errors.New("the test refuses the database so a start it should have refused ends here")
		}
		if code := run(context.Background(), args, out, deps{openStore: failStore}); code != 2 || !strings.Contains(out.text(), c.want) {
			t.Errorf("%s: exit %d, want 2 and %q in:\n%s", c.name, code, c.want, out.text())
		}
	}

	out := &output{}
	down := func(context.Context, string) (database, error) { return nil, errors.New("connection refused") }
	var args []string
	for k, v := range good {
		args = append(args, k, v)
	}
	if code := run(context.Background(), args, out, deps{openStore: down}); code != 2 ||
		!strings.Contains(out.text(), "fingate-portal: the database: connection refused") {
		t.Errorf("a database that cannot be reached: exit %d, want 2:\n%s", code, out.text())
	}
}
