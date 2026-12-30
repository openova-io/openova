package registrartest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Bao is a fake of OpenBao for the registrar of the Organization in Namespace: the Kubernetes
// sign-in of one role and one service-account token; the PKI role fingate-partner, templated to
// the namespace of the token that signs in, which signs only a common name under the namespace
// and a URI name under urn:openova:fingate-partner:<namespace>:, and adds the common name as a
// DNS name unless exclude_cn_from_sans is set, as OpenBao does; and the revocation by serial.
type Bao struct {
	*httptest.Server
	Role, JWT, Namespace string
	// Lease is the lease in seconds the sign-in answers; 0 makes the registrar sign in on every
	// call.
	Lease int

	// Answer, when set, answers a sign request in place of the role: it returns the status code
	// and the body, or handled false to sign as usual.
	Answer func(body map[string]any) (code int, resp any, handled bool)

	mu       sync.Mutex
	ca       *x509.Certificate
	caKey    crypto.Signer
	serial   int64
	tokens   []string
	requests []map[string]any
	logins   []map[string]any
}

// NewBao starts the fake, which accepts the jwt for role and signs for namespace.
func NewBao(t testing.TB, tlsServer bool, role, jwt, namespace string) *Bao {
	b := &Bao{Role: role, JWT: jwt, Namespace: namespace}
	key := P256(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test partner authority"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	if b.ca, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	b.caKey, b.serial = key, 1
	if tlsServer {
		b.Server = httptest.NewTLSServer(http.HandlerFunc(b.serve))
	} else {
		b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	}
	t.Cleanup(b.Close)
	return b
}

// SetJWT changes the service-account token the fake accepts, as a rotation does.
func (b *Bao) SetJWT(jwt string) { b.mu.Lock(); b.JWT = jwt; b.mu.Unlock() }

// SetAnswer sets the Answer hook while the fake serves.
func (b *Bao) SetAnswer(f func(body map[string]any) (int, any, bool)) {
	b.mu.Lock()
	b.Answer = f
	b.mu.Unlock()
}

// Authority is the test authority that signs.
func (b *Bao) Authority() *x509.Certificate { return b.ca }

// Requests returns the body of every sign request.
func (b *Bao) Requests() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.requests...)
}

// Logins returns the body of every sign-in.
func (b *Bao) Logins() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.logins...)
}

func (b *Bao) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
		answer(w, http.StatusBadRequest, errs("bad request"))
		return
	}
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		b.login(w, body)
		return
	}
	b.mu.Lock()
	known := false
	for _, t := range b.tokens {
		known = known || r.Header.Get("X-Vault-Token") == t
	}
	b.mu.Unlock()
	if !known {
		answer(w, http.StatusForbidden, errs("permission denied"))
		return
	}
	switch r.URL.Path {
	case "/v1/pki-partner/sign/fingate-partner":
		b.sign(w, body)
	default:
		answer(w, http.StatusNotFound, errs())
	}
}

// answer writes the body as JSON with the status code.
func answer(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func errs(e ...string) map[string][]string {
	return map[string][]string{"errors": append([]string{}, e...)}
}

func (b *Bao) login(w http.ResponseWriter, body map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.logins = append(b.logins, body)
	if body["role"] != b.Role || body["jwt"] != b.JWT {
		answer(w, http.StatusForbidden, errs("permission denied"))
		return
	}
	tok := "bao-token-" + strconv.Itoa(len(b.tokens)+1)
	b.tokens = append(b.tokens, tok)
	answer(w, http.StatusOK, map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": b.Lease}})
}

func (b *Bao) sign(w http.ResponseWriter, body map[string]any) {
	b.mu.Lock()
	b.requests = append(b.requests, body)
	hook := b.Answer
	b.mu.Unlock()
	if hook != nil {
		if code, resp, ok := hook(body); ok {
			answer(w, code, resp)
			return
		}
	}
	cn, _ := body["common_name"].(string)
	uri, _ := body["uri_sans"].(string)
	switch {
	case cn == "" || !strings.HasSuffix(cn, "."+b.Namespace):
		answer(w, http.StatusBadRequest, errs("common name "+cn+" not allowed by this role"))
		return
	case !strings.HasPrefix(uri, "urn:openova:fingate-partner:"+b.Namespace+":") || strings.Contains(uri, ","):
		answer(w, http.StatusBadRequest, errs("URI Subject Alternative Names "+uri+" not allowed by this role"))
		return
	}
	block, _ := pem.Decode([]byte(fmt.Sprint(body["csr"])))
	if block == nil {
		answer(w, http.StatusBadRequest, errs("csr contains no data"))
		return
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		answer(w, http.StatusBadRequest, errs("certificate request could not be parsed"))
		return
	}
	cert, serial, err := b.issue(csr.PublicKey, cn, uri, fmt.Sprint(body["ttl"]), body["exclude_cn_from_sans"] == true)
	if err != nil {
		answer(w, http.StatusInternalServerError, errs(err.Error()))
		return
	}
	answer(w, http.StatusOK, map[string]any{"data": map[string]any{"certificate": cert, "serial_number": serial,
		"issuing_ca": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b.ca.Raw}))}})
}

// issue signs a certificate for the key with the common name and the URI name, and the common
// name as a DNS name unless excludeCN.
func (b *Bao) issue(pub any, cn, uri, ttl string, excludeCN bool) (string, string, error) {
	life, err := time.ParseDuration(ttl)
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", err
	}
	b.mu.Lock()
	b.serial++
	n := b.serial
	b.mu.Unlock()
	now := time.Now().Truncate(time.Second)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: cn}, NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(life), URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if !excludeCN {
		tmpl.DNSNames = []string{cn}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, b.ca, pub, b.caKey)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), Serial(n), nil
}

// Serial is the colon-separated form OpenBao gives a serial number in.
func Serial(n int64) string {
	h := big.NewInt(n).Text(16)
	if len(h)%2 == 1 {
		h = "0" + h
	}
	var parts []string
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

// CSR returns a PEM certificate request made with the key from the template.
func CSR(t testing.TB, key crypto.Signer, tmpl *x509.CertificateRequest) string {
	t.Helper()
	if tmpl == nil {
		tmpl = &x509.CertificateRequest{}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// P256 returns a new P-256 key.
func P256(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
