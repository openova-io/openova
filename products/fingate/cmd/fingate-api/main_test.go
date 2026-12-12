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
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/authz"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/ledgertest"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

const (
	testNS   = "open-banking"
	host     = "api.bank.example"
	issuer   = "https://sso.bank.example/realms/open-banking"
	clientID = "acme-pay.wallet." + testNS
	consents = "/open-banking/v4.0/aisp/account-access-consents"
	accounts = "/open-banking/v4.0/aisp/accounts"
)

// authority is a certificate authority of the test.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// partnerCA and sharedCA are the common names of the two intermediates OpenBao makes in a region:
// the partner one of pki-partner/ and the shared one of pki/.
const (
	partnerCA = "bank.example region-a partner intermediate"
	sharedCA  = "bank.example region-a intermediate"
)

// newRoot returns a self-signed root authority.
func newRoot(t *testing.T, name string) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &authority{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// newAuthority returns an intermediate authority with the common name given, under a root of its own.
func newAuthority(t *testing.T, name string) *authority {
	t.Helper()
	return newRoot(t, name+" root").intermediate(t, name)
}

// intermediate returns an authority with the common name given that a signs.
func (a *authority) intermediate(t *testing.T, name string) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &authority{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// partnerURI is the URI name of the test partner's client certificates.
var partnerURI, _ = url.Parse(token.PartnerURI(testNS, "acme-pay", "wallet"))

// issue returns a certificate for 127.0.0.1 with the usage given, and its key, both PEM. A client
// certificate carries the URI name of client acme-pay.wallet of the test Organization.
func (a *authority) issue(t *testing.T, serial int64, usage x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "fingate-api test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	if usage == x509.ExtKeyUsageClientAuth {
		tmpl.URIs = []*url.URL{partnerURI}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certPEM, keyPEM
}

// issueRSA returns a server certificate for 127.0.0.1 with an RSA key, and the key, both PEM: the
// FAPI cipher suites of TLS 1.2 need a server key of RSA.
func (a *authority) issueRSA(t *testing.T) ([]byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: "fingate-api test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// lines is the program's error output, split into lines that a test can wait for.
type lines struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	all  strings.Builder
	next chan string
}

func newLines() *lines { return &lines{next: make(chan string, 256)} }

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all.Write(p)
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			l.buf.WriteString(line)
			return len(p), nil
		}
		l.next <- strings.TrimSuffix(line, "\n")
	}
}

func (l *lines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.String()
}

// waitFor returns the first line that starts with prefix, and fails after ten seconds.
func (l *lines) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line := <-l.next:
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-deadline:
			t.Fatalf("no line %q within ten seconds; output:\n%s", prefix, l.text())
			return ""
		}
	}
}

// memory is the in-memory store with the two methods the program needs of a database.
type memory struct{ *store.Memory }

func (memory) Ping(context.Context) error { return nil }
func (memory) Close()                     {}

func definitionsDoc(thumbprint, state, hostName, target string) string {
	return `profile: rw-4.0.0
host: ` + hostName + `
ledger: {target: "` + target + `"}
products: [accounts]
partners:
  - id: acme-pay
    legalName: Acme Pay Ltd
    state: ` + state + `
    applications:
      - id: wallet
        clientAuth: tls_client_auth
        redirectUris: ["https://wallet.acmepay.example/callback"]
        certificates: [{sha256: "` + thumbprint + `", notAfter: "2027-11-12"}]
        products: [accounts]
`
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

// mint signs a token bound to the certificate with the thumbprint. A consentID that is not
// empty makes it the token of a customer who authorised that consent.
func (s *signer) mint(t *testing.T, thumbprint, consentID string) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": issuer, "aud": "https://" + host, "exp": now.Add(5 * time.Minute).Unix(),
		"iat": now.Unix(), "client_id": clientID, "scope": "openid accounts", "cnf": map[string]string{"x5t#S256": thumbprint}}
	if consentID != "" {
		claims[token.ConsentClaim] = consentID
	}
	return s.sign(t, claims)
}

// consentStep signs the token of Keycloak's consent step: the realm's issuer, the audience and
// the subject of package authz, a lifetime of authz.MaxLifetime. change replaces claims.
func (s *signer) consentStep(t *testing.T, change map[string]any) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": issuer, "aud": authz.Audience, "sub": authz.Subject, "azp": authz.Subject,
		"iat": now.Unix(), "exp": now.Add(authz.MaxLifetime).Unix()}
	for k, v := range change {
		claims[k] = v
	}
	return s.sign(t, claims)
}

// sign signs the claims with PS256 and the key of the key set.
func (s *signer) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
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

// newLedger serves the in-memory ledger of package ledgertest over gRPC and TLS on a local port,
// with a certificate that ca issued for 127.0.0.1, and returns its target in the form of the
// definitions' ledger.target.
func newLedger(t *testing.T, ca *authority) string {
	t.Helper()
	pair, _, _ := ca.issue(t, 5, x509.ExtKeyUsageServerAuth)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}})))
	ledgerv1.RegisterLedgerServer(srv, ledgertest.NewMemory(ledgertest.FullCapabilities()))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return "dns:///" + lis.Addr().String()
}

// fakeTable is the registrar's table of a test: every row is active until the test takes them back.
type fakeTable struct{ revoked atomic.Bool }

func (f *fakeTable) Active(context.Context, string, string) (bool, error) {
	return !f.revoked.Load(), nil
}
func (f *fakeTable) Close() {}

// started is one running program.
type started struct {
	api, authz, health string
	client             *fake.Clientset
	store              *store.Memory
	table              *fakeTable
	out                *lines
	stop               func() int
}

// start writes the files of a valid start into dir and runs the program with them. ledgerCA is
// the authority the program trusts for the certificate of the ledger adapter. A test that wants
// a server certificate of its own writes tls.crt and tls.key into dir first.
func start(t *testing.T, dir string, ca, ledgerCA *authority, sig *signer, configMapData map[string]string) *started {
	t.Helper()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if _, err := os.Stat(certFile); err != nil {
		_, serverCert, serverKey := ca.issue(t, 2, x509.ExtKeyUsageServerAuth)
		write(t, dir, "tls.crt", serverCert)
		write(t, dir, "tls.key", serverKey)
	}
	jwksCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sig.srv.Certificate().Raw})
	args := []string{"--listen", "127.0.0.1:0", "--authz-listen", "127.0.0.1:0", "--health-listen", "127.0.0.1:0",
		"--cert-file", certFile, "--key-file", keyFile,
		"--client-ca-file", write(t, dir, "client-ca.crt", ca.pem),
		"--database-url-file", write(t, dir, "database-url", []byte("postgres://unused.invalid/fingate\n")),
		"--namespace", testNS, "--profiles-dir", "../../profiles",
		"--issuer", issuer, "--jwks-url", sig.srv.URL + "/certs", "--issuer-ca-file", write(t, dir, "issuer-ca.crt", jwksCA),
		"--ledger-ca-file", write(t, dir, "ledger-ca.crt", ledgerCA.pem)}
	s := &started{client: fake.NewClientset(), store: store.NewMemory(nil), table: &fakeTable{}, out: newLines()}
	if configMapData != nil {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: definitions.ConfigMapName, Namespace: testNS}, Data: configMapData}
		if _, err := s.client.CoreV1().ConfigMaps(testNS).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	addrs := make(chan [3]string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, args, s.out, deps{
			kube:      func() (kubernetes.Interface, error) { return s.client, nil },
			openStore: func(context.Context, string) (database, error) { return memory{s.store}, nil },
			openTable: func(context.Context, string) (table, error) { return s.table, nil },
			listening: func(a, z, h net.Addr) { addrs <- [3]string{a.String(), z.String(), h.String()} },
		})
	}()
	select {
	case a := <-addrs:
		s.api, s.authz, s.health = a[0], a[1], a[2]
	case c := <-code:
		cancel()
		t.Fatalf("run returned %d before it listened:\n%s", c, s.out.text())
	}
	var once sync.Once
	result := 0
	s.stop = func() int {
		once.Do(func() { cancel(); result = <-code })
		return result
	}
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *started) updateDefinitions(t *testing.T, doc string) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: definitions.ConfigMapName, Namespace: testNS},
		Data: map[string]string{definitions.DataKey: doc}}
	if _, err := s.client.CoreV1().ConfigMaps(testNS).Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, address string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// tlsClient returns a client that trusts ca and presents cert; a zero cert presents none.
func tlsClient(ca *authority, cert tls.Certificate) *http.Client {
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if cert.Certificate != nil {
		cfg.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

func call(t *testing.T, c *http.Client, method, address, jws, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if jws != "" {
		req.Header.Set("Authorization", "Bearer "+jws)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, address, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

const consentBody = `{"Data":{"Permissions":["ReadAccountsBasic"],"ExpirationDateTime":"2099-01-01T00:00:00+00:00"},"Risk":{}}`

// authorised creates a consent over the connection, has the customer cust-alice of the
// in-memory ledger authorise it for the account acc-1001, and returns the customer's token.
func (s *started) authorised(t *testing.T, partner *http.Client, sig *signer, thumb string) string {
	t.Helper()
	resp, body := call(t, partner, http.MethodPost, "https://"+s.api+consents, sig.mint(t, thumb, ""), consentBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var created struct {
		Data struct {
			ConsentID string `json:"ConsentId"`
		}
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Data.ConsentID == "" {
		t.Fatalf("create: %s", body)
	}
	if _, err := s.store.Authorise(context.Background(), created.Data.ConsentID, "cust-alice", []string{"acc-1001"}); err != nil {
		t.Fatal(err)
	}
	return sig.mint(t, thumb, created.Data.ConsentID)
}

func TestRunServesTheRoutesWithMutualTLS(t *testing.T) {
	ca, other, sig := newAuthority(t, partnerCA), newAuthority(t, "unknown authority"), newSigner(t)
	ledgerCA := newAuthority(t, "ledger authority")
	target := newLedger(t, ledgerCA)
	clientPair, _, _ := ca.issue(t, 3, x509.ExtKeyUsageClientAuth)
	strangerPair, _, _ := other.issue(t, 4, x509.ExtKeyUsageClientAuth)
	thumb := token.Thumbprint(clientPair.Certificate[0])
	s := start(t, t.TempDir(), ca, ledgerCA, sig, map[string]string{definitions.DataKey: definitionsDoc(thumb, "approved", host, target)})
	s.out.waitFor(t, "fingate-api: serving the resource server on "+s.api+" with mutual TLS, profile rw-4.0.0, host "+host+", ledger "+target+";")
	if c := get(t, "http://"+s.health+"/healthz"); c != http.StatusOK {
		t.Fatalf("/healthz: %d", c)
	}
	if c := get(t, "http://"+s.health+"/readyz"); c != http.StatusOK {
		t.Fatalf("/readyz: %d", c)
	}
	base := "https://" + s.api
	partner := tlsClient(ca, clientPair)

	// The handshake refuses a caller without a client certificate, one from an unknown authority and
	// one of the shared authority of pki/, though it carries the partner's own URI name.
	sharedPair, _, _ := newAuthority(t, sharedCA).issue(t, 5, x509.ExtKeyUsageClientAuth)
	for name, c := range map[string]*http.Client{"no certificate": tlsClient(ca, tls.Certificate{}),
		"unknown authority": tlsClient(ca, strangerPair), "shared authority": tlsClient(ca, sharedPair)} {
		req, _ := http.NewRequest(http.MethodGet, base+consents+"/x", nil)
		if resp, err := c.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: the call reached the server with status %d", name, resp.StatusCode)
		}
	}

	// Every route checks the token: no token is 401 with the challenge.
	resp, body := call(t, partner, http.MethodGet, base+accounts, "", "")
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != token.Challenge {
		t.Fatalf("no token: %d %q %s", resp.StatusCode, resp.Header.Get("WWW-Authenticate"), body)
	}

	// A consent is created over the real connection; the certificate bound in the token is the one presented.
	resp, body = call(t, partner, http.MethodPost, base+consents, sig.mint(t, thumb, ""), consentBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var created struct {
		Data struct {
			ConsentID string `json:"ConsentId"`
		}
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Data.ConsentID == "" {
		t.Fatalf("create: %s", body)
	}
	if c, ok, err := s.store.Get(context.Background(), created.Data.ConsentID); err != nil || !ok || c.ClientID != clientID {
		t.Fatalf("stored: %+v %v %v", c, ok, err)
	}
	resp, body = call(t, partner, http.MethodGet, base+consents+"/"+created.Data.ConsentID, sig.mint(t, thumb, ""), "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"Status":"AWAU"`) {
		t.Fatalf("read: %d %s", resp.StatusCode, body)
	}

	// An account operation reads the ledger adapter of the definitions, over TLS: the customer of
	// an authorised consent sees the account the consent names, as the ledger holds it.
	resp, body = call(t, partner, http.MethodGet, base+accounts, s.authorised(t, partner, sig, thumb), "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"AccountId":"acc-1001"`) || strings.Contains(body, "acc-1002") {
		t.Fatalf("accounts from the ledger: %d %s", resp.StatusCode, body)
	}

	// A row of the registrar's table taken back refuses the next call at once, and restored, serves it.
	s.table.revoked.Store(true)
	if resp, body := call(t, partner, http.MethodPost, base+consents, sig.mint(t, thumb, ""), consentBody); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked row: %d %s", resp.StatusCode, body)
	}
	s.table.revoked.Store(false)
	if resp, body := call(t, partner, http.MethodPost, base+consents, sig.mint(t, thumb, ""), consentBody); resp.StatusCode != http.StatusCreated {
		t.Fatalf("restored row: %d %s", resp.StatusCode, body)
	}

	// A suspended partner is refused on the next call.
	s.updateDefinitions(t, definitionsDoc(thumb, "suspended", host, target))
	s.out.waitFor(t, "fingate-api: definitions: loaded")
	if resp, body := call(t, partner, http.MethodPost, base+consents, sig.mint(t, thumb, ""), consentBody); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("suspended partner: %d %s", resp.StatusCode, body)
	}

	// A change of the host, and a change of the ledger, is refused until a restart.
	s.updateDefinitions(t, definitionsDoc(thumb, "approved", "other.bank.example", target))
	if l := s.out.waitFor(t, "fingate-api: definitions: refused"); !strings.Contains(l, "a restart applies profile rw-4.0.0, host other.bank.example, ledger "+target) {
		t.Fatalf("host change: %q", l)
	}
	s.updateDefinitions(t, definitionsDoc(thumb, "approved", host, "dns:///other-adapter:8443"))
	if l := s.out.waitFor(t, "fingate-api: definitions: refused"); !strings.Contains(l, "a restart applies profile rw-4.0.0, host "+host+", ledger dns:///other-adapter:8443") {
		t.Fatalf("ledger change: %q", l)
	}

	if code := s.stop(); code != 0 || !strings.Contains(s.out.text(), "fingate-api: stopped\n") {
		t.Fatalf("stop: exit %d\n%s", code, s.out.text())
	}
}

// The listener of --authz-listen, apart from the resource server's, serves the internal
// authorisation API to Keycloak's consent step over TLS without a client certificate: it answers
// the consent step's token, reading the consents of the program's store and the customers of its
// ledger, and refuses any other token with 401. The resource server refuses the consent step's token.
func TestRunServesTheAuthorisationAPIToTheConsentStep(t *testing.T) {
	ca, sig := newAuthority(t, partnerCA), newSigner(t)
	ledgerCA := newAuthority(t, "ledger authority")
	target := newLedger(t, ledgerCA)
	clientPair, _, _ := ca.issue(t, 3, x509.ExtKeyUsageClientAuth)
	thumb := token.Thumbprint(clientPair.Certificate[0])
	// Go's server refuses TLS 1.0 and 1.1 by itself; tls10server=1 lifts that, so that only the
	// listener's own floor can refuse them.
	t.Setenv("GODEBUG", strings.TrimPrefix(os.Getenv("GODEBUG")+",tls10server=1", ","))
	dir := t.TempDir()
	serverCert, serverKey := ca.issueRSA(t)
	write(t, dir, "tls.crt", serverCert)
	write(t, dir, "tls.key", serverKey)
	s := start(t, dir, ca, ledgerCA, sig, map[string]string{definitions.DataKey: definitionsDoc(thumb, "approved", host, target)})
	s.out.waitFor(t, "fingate-api: serving the resource server on "+s.api+" with mutual TLS, profile rw-4.0.0, host "+host+
		", ledger "+target+"; the authorisation API on "+s.authz+" with TLS; health on "+s.health)
	partner := tlsClient(ca, clientPair)
	resp, body := call(t, partner, http.MethodPost, "https://"+s.api+consents, sig.mint(t, thumb, ""), consentBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var created struct {
		Data struct {
			ConsentID string `json:"ConsentId"`
		}
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Data.ConsentID == "" {
		t.Fatalf("create: %s", body)
	}
	id := created.Data.ConsentID
	consentStep := tlsClient(ca, tls.Certificate{}) // Keycloak presents no client certificate
	base := "https://" + s.authz + "/internal/v1/authorisations/"
	read := base + id + "?client_id=" + clientID

	// The consent step's token reads the consent the resource server created, and names its
	// customer through the ledger adapter of the definitions.
	resp, body = call(t, consentStep, http.MethodGet, read, sig.consentStep(t, nil), "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"consentId":"`+id+`"`) || !strings.Contains(body, `"state":"awaiting"`) {
		t.Fatalf("read: %d %s", resp.StatusCode, body)
	}
	resp, body = call(t, consentStep, http.MethodPost, base+id+"/customer", sig.consentStep(t, nil),
		`{"identity":{"scheme":"kit","subject":"alice","attributes":{}}}`)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"customerId":"cust-alice"`) || !strings.Contains(body, `"id":"acc-1001"`) {
		t.Fatalf("customer: %d %s", resp.StatusCode, body)
	}
	if resp, body := call(t, consentStep, http.MethodGet, base+"unknown?client_id="+clientID, sig.consentStep(t, nil), ""); resp.StatusCode != http.StatusNotFound ||
		!strings.Contains(body, "consent-not-found") {
		t.Fatalf("unknown consent: %d %s", resp.StatusCode, body)
	}

	// Any other token is refused with 401 and the challenge, the resource server's included.
	for name, jws := range map[string]string{
		"no token":                       "",
		"a token of the resource server": sig.mint(t, thumb, id),
		"another subject":                sig.consentStep(t, map[string]any{"sub": clientID}),
		"a lifetime of ten minutes":      sig.consentStep(t, map[string]any{"exp": time.Now().Add(10 * time.Minute).Unix()}),
		"another issuer":                 sig.consentStep(t, map[string]any{"iss": "https://sso.bank.example/realms/other"}),
		"another key":                    newSigner(t).consentStep(t, nil),
	} {
		resp, body := call(t, consentStep, http.MethodGet, read, jws, "")
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != token.Challenge || strings.Contains(body, id) {
			t.Errorf("%s: %d %q %s", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), body)
		}
	}
	// A refusal reaches the program's log: the listener is given its log function.
	s.out.waitFor(t, `fingate-api: authz: GET "/internal/v1/authorisations/`+id+`": `)

	// The listener's floor is TLS 1.2 and it speaks only the two FAPI cipher suites of TLS 1.2.
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	hello := func(lowest, highest, suite uint16) error {
		cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		// The client offers exactly the versions under test, TLS 1.1 included.
		cfg.MinVersion, cfg.MaxVersion = lowest, highest
		if suite != 0 {
			cfg.CipherSuites = []uint16{suite}
		}
		conn, err := tls.Dial("tcp", s.authz, cfg)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := hello(tls.VersionTLS10, tls.VersionTLS11, 0); err == nil || !strings.Contains(err.Error(), "protocol version not supported") {
		t.Errorf("TLS 1.1 on the authorisation listener: %v", err)
	}
	var spoken []string
	for _, c := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
		if slices.Contains(c.SupportedVersions, tls.VersionTLS12) && hello(tls.VersionTLS12, tls.VersionTLS12, c.ID) == nil {
			spoken = append(spoken, c.Name)
		}
	}
	slices.Sort(spoken)
	if want := []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"}; !slices.Equal(spoken, want) {
		t.Errorf("the authorisation listener speaks %v over TLS 1.2, want %v", spoken, want)
	}

	// The authorisation listener asks for no client certificate: of the five values of
	// tls.ClientAuthType only NoClientCert sends no certificate request, so a client whose
	// GetClientCertificate is never called met ClientAuth == tls.NoClientCert. The resource
	// server's listener keeps tls.RequireAndVerifyClientCert with the partner authority: it asks
	// for a certificate of that authority and refuses both a client without a certificate
	// (VerifyClientCertIfGiven takes it) and one with a certificate of another authority
	// (RequireAnyClientCert takes it).
	other, _, _ := ledgerCA.issue(t, 3, x509.ExtKeyUsageClientAuth)
	handshake := func(address string, cert *tls.Certificate) (asked bool, authorities [][]byte, err error) {
		cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		// Over TLS 1.2 the server refuses a client certificate inside the handshake; over TLS 1.3
		// only after the client's handshake has ended.
		cfg.MaxVersion = tls.VersionTLS12
		cfg.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked, authorities = true, info.AcceptableCAs
			if cert == nil {
				return &tls.Certificate{}, nil
			}
			return cert, nil
		}
		conn, err := tls.Dial("tcp", address, cfg)
		if err == nil {
			_ = conn.Close()
		}
		return asked, authorities, err
	}
	if asked, _, err := handshake(s.authz, nil); asked || err != nil {
		t.Errorf("the authorisation listener asked for a client certificate: %v, handshake: %v", asked, err)
	}
	asked, authorities, err := handshake(s.api, &clientPair)
	if !asked || err != nil || !slices.ContainsFunc(authorities, func(name []byte) bool { return string(name) == string(ca.cert.RawSubject) }) {
		t.Errorf("the resource server with the partner's certificate: asked %v, %d authorities, handshake: %v", asked, len(authorities), err)
	}
	for name, cert := range map[string]*tls.Certificate{"no certificate": nil, "a certificate of another authority": &other} {
		if _, _, err := handshake(s.api, cert); err == nil {
			t.Errorf("the resource server's listener took a client with %s", name)
		}
	}

	// The listener serves only the authorisation API: a route of the resource server is not there.
	if resp, body := call(t, consentStep, http.MethodGet, "https://"+s.authz+accounts, sig.consentStep(t, nil), ""); resp.StatusCode != http.StatusNotFound ||
		!strings.Contains(body, "no-route") {
		t.Fatalf("a resource route on the authorisation listener: %d %s", resp.StatusCode, body)
	}

	// The resource server's listener refuses the consent step's token.
	if resp, body := call(t, partner, http.MethodGet, "https://"+s.api+consents+"/"+id, sig.consentStep(t, nil), ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the consent step's token on the resource server: %d %s", resp.StatusCode, body)
	}

	if code := s.stop(); code != 0 || !strings.Contains(s.out.text(), "fingate-api: stopped\n") {
		t.Fatalf("stop: exit %d\n%s", code, s.out.text())
	}
}

// The program trusts only the authorities of --ledger-ca-file for the ledger adapter: with
// another authority there, the adapter's certificate is refused and a read of the ledger is a
// server error, while the consent operations, which do not read the ledger, still answer.
func TestRunVerifiesTheLedgersCertificate(t *testing.T) {
	ca, sig := newAuthority(t, partnerCA), newSigner(t)
	target := newLedger(t, newAuthority(t, "ledger authority"))
	clientPair, _, _ := ca.issue(t, 3, x509.ExtKeyUsageClientAuth)
	thumb := token.Thumbprint(clientPair.Certificate[0])
	s := start(t, t.TempDir(), ca, newAuthority(t, "another authority"), sig,
		map[string]string{definitions.DataKey: definitionsDoc(thumb, "approved", host, target)})
	s.out.waitFor(t, "fingate-api: serving the resource server on "+s.api)
	partner := tlsClient(ca, clientPair)
	resp, body := call(t, partner, http.MethodGet, "https://"+s.api+accounts, s.authorised(t, partner, sig, thumb), "")
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "acc-1001") {
		t.Fatalf("accounts from a ledger with an untrusted certificate: %d %s", resp.StatusCode, body)
	}
}

func TestRunWaitsForTheDefinitions(t *testing.T) {
	ca, sig := newAuthority(t, partnerCA), newSigner(t)
	s := start(t, t.TempDir(), ca, ca, sig, map[string]string{definitions.DataKey: "profile: rw-4.0.0\n"})
	s.out.waitFor(t, "fingate-api: definitions: refused")
	if c := get(t, "http://"+s.health+"/readyz"); c != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before the definitions: %d", c)
	}
	if c := get(t, "http://"+s.health+"/healthz"); c != http.StatusOK {
		t.Fatalf("/healthz: %d", c)
	}
	if code := s.stop(); code != 0 || !strings.Contains(s.out.text(), "stopped before the definitions were loaded") {
		t.Fatalf("stop: exit %d\n%s", code, s.out.text())
	}
}

func TestRunRefusesABadStart(t *testing.T) {
	dir := t.TempDir()
	ca := newAuthority(t, partnerCA)
	_, cert, key := ca.issue(t, 2, x509.ExtKeyUsageServerAuth)
	good := map[string]string{"--cert-file": write(t, dir, "tls.crt", cert), "--key-file": write(t, dir, "tls.key", key),
		"--client-ca-file": write(t, dir, "ca.crt", ca.pem), "--database-url-file": write(t, dir, "db", []byte("postgres://x.invalid/db")),
		"--namespace": testNS, "--profiles-dir": "../../profiles", "--issuer": issuer, "--jwks-url": "https://sso.bank.example/certs",
		"--listen": "127.0.0.1:0", "--authz-listen": "127.0.0.1:0", "--health-listen": "127.0.0.1:0"}
	empty, noPEM := write(t, dir, "empty", []byte("\n")), write(t, dir, "nopem", []byte("not a certificate\n"))
	cases := []struct {
		name   string
		change map[string]string
		extra  []string
		want   string
	}{
		{"missing flags", map[string]string{"--namespace": "", "--jwks-url": ""}, nil, "required: --namespace, --jwks-url"},
		{"plain issuer", map[string]string{"--issuer": "http://sso.bank.example/realms/x"}, nil, `--issuer "http://sso.bank.example/realms/x" is not an https address`},
		{"plain key set", map[string]string{"--jwks-url": "http://sso.bank.example/certs"}, nil, "is not an https address"},
		{"no server key", map[string]string{"--key-file": filepath.Join(dir, "absent")}, nil, "no such file"},
		{"authority without a certificate", map[string]string{"--client-ca-file": noPEM}, nil, "holds no PEM certificate"},
		{"issuer authority without a certificate", map[string]string{"--issuer-ca-file": noPEM}, nil, "holds no PEM certificate"},
		{"ledger authority without a certificate", map[string]string{"--ledger-ca-file": noPEM}, nil, "holds no PEM certificate"},
		{"empty database address", map[string]string{"--database-url-file": empty}, nil, "is empty"},
		{"two database sources", map[string]string{"--database-dir": dir}, nil, "exactly one of --database-url-file and --database-dir is required"},
		{"no database source", map[string]string{"--database-url-file": ""}, nil, "required: --database-url-file or --database-dir"},
		{"a binding without its keys", map[string]string{"--database-url-file": "", "--database-dir": filepath.Join(dir, "absent")}, nil, "no readable key type"},
		{"empty ConfigMap name", map[string]string{"--definitions-configmap": ""}, nil, "--definitions-configmap is empty"},
		{"authorisation address", map[string]string{"--authz-listen": "bad-address"}, nil, "bad-address"},
		{"argument", nil, []string{"extra"}, `unexpected argument "extra"`},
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
		out := newLines()
		failStore := func(context.Context, string) (database, error) {
			t.Errorf("%s: the program opened the database", c.name)
			return memory{store.NewMemory(nil)}, nil
		}
		if code := run(context.Background(), args, out, deps{openStore: failStore}); code != 2 || !strings.Contains(out.text(), c.want) {
			t.Errorf("%s: exit %d, want 2 and %q in:\n%s", c.name, code, c.want, out.text())
		}
	}
}
