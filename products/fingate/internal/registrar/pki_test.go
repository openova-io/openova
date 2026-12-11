package registrar

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/registrar/registrartest"
)

func rsaKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func ecKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// p224CSR builds by hand a well-signed request for a P-224 key, a curve Go's request writer
// does not sign with but its reader accepts.
func p224CSR(t *testing.T) string {
	t.Helper()
	key := ecKey(t, elliptic.P224())
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	tbs, err := asn1.Marshal(struct {
		Version       int
		Subject       asn1.RawValue
		PublicKey     asn1.RawValue
		RawAttributes []asn1.RawValue `asn1:"tag:0"`
	}{Subject: asn1.RawValue{FullBytes: []byte{0x30, 0}}, PublicKey: asn1.RawValue{FullBytes: pub}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tbs)
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	der, err := asn1.Marshal(struct {
		TBS asn1.RawValue
		Alg pkix.AlgorithmIdentifier
		Sig asn1.BitString
	}{asn1.RawValue{FullBytes: tbs}, pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 2}},
		asn1.BitString{Bytes: sig, BitLength: len(sig) * 8}})
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func pemOf(typ string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

func derOf(t *testing.T, text string) []byte {
	t.Helper()
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		t.Fatal("no PEM block")
	}
	return block.Bytes
}

// TestCheckRequest walks the requests the registrar sends on and those it refuses before they
// reach the signing role.
func TestCheckRequest(t *testing.T) {
	p256 := registrartest.P256(t)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good := registrartest.CSR(t, p256, nil)
	badSig := derOf(t, good)
	badSig = append([]byte{}, badSig...)
	badSig[len(badSig)-1] ^= 0xff
	named := func(tmpl *x509.CertificateRequest) string { return registrartest.CSR(t, p256, tmpl) }
	keyPEM := func() string {
		der, err := x509.MarshalPKCS8PrivateKey(p256)
		if err != nil {
			t.Fatal(err)
		}
		return pemOf("PRIVATE KEY", der)
	}()
	const name = "the request carries a name"
	for _, c := range []struct {
		name, text, want string
	}{
		{"P-256", good, ""},
		{"P-256 with trailing space", good + "\n  \n", ""},
		{"P-384", registrartest.CSR(t, ecKey(t, elliptic.P384()), nil), ""},
		{"P-521", registrartest.CSR(t, ecKey(t, elliptic.P521()), nil), ""},
		{"Ed25519", registrartest.CSR(t, edKey, nil), ""},
		{"RSA 2048", registrartest.CSR(t, rsaKey(t, 2048), nil), ""},
		{"NEW CERTIFICATE REQUEST", pemOf("NEW CERTIFICATE REQUEST", derOf(t, good)), ""},
		{"RSA 1024", registrartest.CSR(t, rsaKey(t, 1024), nil), "the RSA key has 1024 bits, at least 2048 are needed"},
		{"P-224", p224CSR(t), "the elliptic curve is not P-256, P-384 or P-521"},
		{"common name", named(&x509.CertificateRequest{Subject: pkix.Name{CommonName: "acme"}}), name},
		{"country only", named(&x509.CertificateRequest{Subject: pkix.Name{Country: []string{"OM"}}}), name},
		{"DNS name", named(&x509.CertificateRequest{DNSNames: []string{"acme.example"}}), name},
		{"email", named(&x509.CertificateRequest{EmailAddresses: []string{"a@acme.example"}}), name},
		{"IP address", named(&x509.CertificateRequest{IPAddresses: []net.IP{net.IPv4(10, 0, 0, 1)}}), name},
		{"URI", named(&x509.CertificateRequest{URIs: []*url.URL{{Scheme: "urn", Opaque: "openova:partner-client:bank:fingate-registrar"}}}), name},
		{"private key alone", keyPEM, ErrPrivateKey.Error()},
		{"private key with the request", good + keyPEM, ErrPrivateKey.Error()},
		{"the words only", "my PRIVATE KEY is safe", ErrPrivateKey.Error()},
		{"two requests", good + good, "the request holds more than one PEM block"},
		{"request and text", good + "trailing", "the request holds more than one PEM block"},
		{"not PEM", "hello", "the request is not one PEM certificate request"},
		{"empty", "", "the request is not one PEM certificate request"},
		{"a certificate", pemOf("CERTIFICATE", derOf(t, good)), "the request is not one PEM certificate request"},
		{"bad signature", pemOf("CERTIFICATE REQUEST", badSig), "the certificate request's signature does not verify"},
		{"garbage", pemOf("CERTIFICATE REQUEST", []byte("garbage")), "the certificate request does not parse"},
	} {
		csr, err := CheckRequest(c.text)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want == "" && (csr == nil || csr.CheckSignature() != nil):
			t.Errorf("%s: no checked request returned", c.name)
		case c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)):
			t.Errorf("%s: error %v, want it to start %q", c.name, err, c.want)
		case c.want != "" && csr != nil:
			t.Errorf("%s: a refused request returned a request", c.name)
		}
		if c.want == ErrPrivateKey.Error() && !errors.Is(err, ErrPrivateKey) {
			t.Errorf("%s: %v is not ErrPrivateKey", c.name, err)
		}
		if c.want != ErrPrivateKey.Error() && errors.Is(err, ErrPrivateKey) {
			t.Errorf("%s: ErrPrivateKey for a request without a key", c.name)
		}
	}
}

const (
	pkiRole = "fingate-registrar"
	pkiJWT  = "jwt-text"
	pkiCN   = "acme.pay.bank"
	pkiURI  = "urn:openova:fingate-partner:bank:acme.pay"
	// regURI is the registrar's own workload name: it never appears in a partner's certificate.
	regURI = "urn:openova:partner-client:bank:fingate-registrar"
)

// pkiRequest is the request of the application pay of the partner acme.
func pkiRequest(text string) Request {
	return Request{ID: 1, PartnerID: "acme", ApplicationID: "pay", Text: text}
}

// newOpenBao returns the fake of the Organization bank and a client signed in with the fake's
// token from a file.
func newOpenBao(t *testing.T) (*registrartest.Bao, *OpenBao) {
	b := registrartest.NewBao(t, false, pkiRole, pkiJWT, "bank")
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, pkiJWT+"\n")
	return b, &OpenBao{URL: b.URL, Role: pkiRole, TokenFile: tokenFile, HTTP: b.Client()}
}

// newPKI returns the fake and a PKI of the Organization bank.
func newPKI(t *testing.T) (*registrartest.Bao, *PKI) {
	b, ob := newOpenBao(t)
	return b, &PKI{OpenBao: ob, Namespace: "bank", TTL: "2h"}
}

func checked(t *testing.T, key crypto.Signer) (string, *x509.CertificateRequest) {
	t.Helper()
	text := registrartest.CSR(t, key, nil)
	csr, err := CheckRequest(text)
	if err != nil {
		t.Fatal(err)
	}
	return text, csr
}

func TestNames(t *testing.T) {
	cn, uri := Names("bank", "acme", "pay")
	if cn != pkiCN || uri != pkiURI {
		t.Fatalf("names %s %s", cn, uri)
	}
	// Two partners, two applications and two Organizations never share a name.
	seen := map[string]bool{}
	for _, ns := range []string{"bank", "bank2"} {
		for _, p := range []string{"acme", "bolt"} {
			for _, a := range []string{"pay", "view"} {
				cn, uri := Names(ns, p, a)
				if seen[cn] || seen[uri] || strings.Contains(cn+uri, "fingate-registrar") {
					t.Fatalf("names %s %s", cn, uri)
				}
				seen[cn], seen[uri] = true, true
			}
		}
	}
}

func TestSignIssues(t *testing.T) {
	b, p := newPKI(t)
	text, csr := checked(t, registrartest.P256(t))
	before := time.Now()
	got, err := p.Sign(context.Background(), pkiRequest(text), csr)
	if err != nil {
		t.Fatal(err)
	}
	if want := []map[string]any{{"role": pkiRole, "jwt": pkiJWT}}; !reflect.DeepEqual(b.Logins(), want) {
		t.Fatalf("logins %v", b.Logins())
	}
	want := []map[string]any{{"csr": text, "common_name": pkiCN, "uri_sans": pkiURI, "exclude_cn_from_sans": true, "ttl": "2h"}}
	if !reflect.DeepEqual(b.Requests(), want) {
		t.Fatalf("sign requests %v", b.Requests())
	}
	cert, err := x509.ParseCertificate(derOf(t, got.PEM))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(b.Authority())
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("the certificate does not verify: %v", err)
	}
	if cert.Subject.CommonName != pkiCN || len(cert.URIs) != 1 || cert.URIs[0].String() != pkiURI || len(cert.DNSNames) != 0 {
		t.Fatalf("names %q %v %v", cert.Subject.CommonName, cert.URIs, cert.DNSNames)
	}
	if string(cert.RawSubjectPublicKeyInfo) != string(csr.RawSubjectPublicKeyInfo) {
		t.Fatal("the certificate is for another key")
	}
	sum := sha256.Sum256(cert.Raw)
	if got.SHA256 != base64.RawURLEncoding.EncodeToString(sum[:]) || len(got.SHA256) != 43 {
		t.Fatalf("pin %q", got.SHA256)
	}
	if got.Serial != registrartest.Serial(2) || got.Serial != "02" {
		t.Fatalf("serial %q", got.Serial)
	}
	if got.NotAfter.Location() != time.UTC || !got.NotAfter.Equal(cert.NotAfter) {
		t.Fatalf("not after %v, the certificate's %v", got.NotAfter, cert.NotAfter)
	}
	if d := got.NotAfter.Sub(before); d < 2*time.Hour-2*time.Second || d > 2*time.Hour+time.Second {
		t.Fatalf("valid for %v, want 2h", d)
	}
	if strings.Count(got.PEM, "BEGIN") != 1 || strings.Contains(got.PEM, "PRIVATE") {
		t.Fatalf("PEM %q", got.PEM)
	}
	// A lease of 0 signs in again on every call, so a rotated token is read.
	writeFile(t, p.OpenBao.TokenFile, "  rotated \n")
	b.SetJWT("rotated")
	if _, err := p.Sign(context.Background(), pkiRequest(text), csr); err != nil {
		t.Fatal(err)
	}
	if l := b.Logins(); len(l) != 2 || l[1]["jwt"] != "rotated" {
		t.Fatalf("logins %v", l)
	}
}

// otherCert is a certificate for a key that is not the request's.
func otherCert(t *testing.T) string {
	key := registrartest.P256(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf("CERTIFICATE", der)
}

// certNames are the names of a certificate a broken role would answer for the request's key.
type certNames struct {
	cn   string
	dns  []string
	uris []string
}

func namedCert(t *testing.T, pub any, n certNames) string {
	key := registrartest.P256(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: n.cn}, DNSNames: n.dns,
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	for _, u := range n.uris {
		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = append(tmpl.URIs, parsed)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf("CERTIFICATE", der)
}

// TestSignFailures checks which failures refuse the request for good and which leave it for a
// later pass, and that a certificate naming anything but the partner's application is never
// taken.
func TestSignFailures(t *testing.T) {
	type answer struct {
		code int
		body any
	}
	const wrongNames = "openbao: the certificate does not carry exactly the names " + pkiCN + " and " + pkiURI
	for _, c := range []struct {
		name    string
		change  func(*PKI)
		answer  *answer
		names   *certNames
		refused string // the reason of a refusal for good; empty for a failure that passes
		want    string // the start of the error of a failure that passes
	}{
		{name: "another Organization's names", change: func(p *PKI) { p.Namespace = "other" },
			refused: "common name acme.pay.other not allowed by this role"},
		{name: "the role's errors", answer: &answer{400, map[string][]string{"errors": {"ttl too long", "key too weak"}}},
			refused: "ttl too long; key too weak"},
		{name: "no errors listed", answer: &answer{400, map[string][]string{"errors": {}}}, refused: `{"errors":[]}`},
		{name: "not a list", answer: &answer{400, "plain"}, refused: `"plain"`},
		{name: "server error", answer: &answer{500, map[string][]string{"errors": {"internal error"}}},
			want: `openbao: sign: answered 500: {"errors":["internal error"]}`},
		{name: "unavailable", answer: &answer{503, nil}, want: "openbao: sign: answered 503"},
		{name: "forbidden", answer: &answer{403, nil}, want: "openbao: sign: answered 403"},
		{name: "not JSON", answer: &answer{200, "text"}, want: "openbao: sign: answer is not JSON"},
		{name: "no certificate", answer: &answer{200, map[string]any{"data": map[string]any{}}}, want: "openbao: the answer holds no certificate"},
		{name: "a request back", answer: &answer{200, map[string]any{"data": map[string]any{"certificate": "@csr"}}},
			want: "openbao: the answer holds no certificate"},
		{name: "garbage certificate", answer: &answer{200, map[string]any{"data": map[string]any{"certificate": pemOf("CERTIFICATE", []byte("x"))}}},
			want: "openbao: the certificate does not parse"},
		{name: "another key", answer: &answer{200, map[string]any{"data": map[string]any{"certificate": otherCert(t), "serial_number": "09"}}},
			want: "openbao: the certificate is not for the request's key"},
		{name: "a DNS name", names: &certNames{pkiCN, []string{pkiCN}, []string{pkiURI}}, want: wrongNames},
		{name: "another Organization's certificate", names: &certNames{"acme.pay.other", nil, []string{"urn:openova:fingate-partner:other:acme.pay"}}, want: wrongNames},
		{name: "another partner's certificate", names: &certNames{"bolt.pay.bank", nil, []string{"urn:openova:fingate-partner:bank:bolt.pay"}}, want: wrongNames},
		{name: "the registrar's name", names: &certNames{pkiCN, nil, []string{regURI}}, want: wrongNames},
		{name: "the registrar's name too", names: &certNames{pkiCN, nil, []string{pkiURI, regURI}}, want: wrongNames},
		{name: "no URI name", names: &certNames{pkiCN, nil, nil}, want: wrongNames},
		{name: "login refused", change: func(p *PKI) { p.OpenBao.Role = "other" }, want: `openbao: sign in: answered 403: {"errors":["permission denied"]}`},
		{name: "no token file", change: func(p *PKI) { p.OpenBao.TokenFile += ".missing" }, want: "openbao: read the service-account token"},
		{name: "unreachable", change: func(p *PKI) { p.OpenBao.URL = "http://127.0.0.1:1" }, want: "openbao: sign in: "},
	} {
		b, p := newPKI(t)
		text, csr := checked(t, registrartest.P256(t))
		if c.change != nil {
			c.change(p)
		}
		if c.answer != nil {
			a := *c.answer
			b.SetAnswer(func(map[string]any) (int, any, bool) {
				if m, ok := a.body.(map[string]any); ok && m["data"].(map[string]any)["certificate"] == "@csr" {
					return a.code, map[string]any{"data": map[string]any{"certificate": text}}, true
				}
				return a.code, a.body, true
			})
		}
		if c.names != nil {
			cert := namedCert(t, csr.PublicKey, *c.names)
			b.SetAnswer(func(map[string]any) (int, any, bool) {
				return 200, map[string]any{"data": map[string]any{"certificate": cert, "serial_number": "07"}}, true
			})
		}
		_, err := p.Sign(context.Background(), pkiRequest(text), csr)
		var refused *RefusedError
		isRefused := errors.As(err, &refused)
		switch {
		case err == nil:
			t.Errorf("%s: signed", c.name)
		case c.refused != "" && (!isRefused || refused.Reason != c.refused):
			t.Errorf("%s: error %v, want the refusal %q", c.name, err, c.refused)
		case c.refused != "" && err.Error() != "the signing role refused the request: "+c.refused:
			t.Errorf("%s: error text %q", c.name, err)
		case c.refused == "" && isRefused:
			t.Errorf("%s: refused for good: %v", c.name, err)
		case c.refused == "" && !strings.HasPrefix(err.Error(), c.want):
			t.Errorf("%s: error %q, want it to start %q", c.name, err, c.want)
		}
	}
}

func TestSignStopsWithTheContext(t *testing.T) {
	_, p := newPKI(t)
	text, csr := checked(t, registrartest.P256(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Sign(ctx, pkiRequest(text), csr)
	var refused *RefusedError
	if !errors.Is(err, context.Canceled) || errors.As(err, &refused) {
		t.Fatalf("error %v", err)
	}
}

// stub is an OpenBao that answers the sign-in with login and every other call with other.
type stub struct {
	*httptest.Server
	logins atomic.Int32
}

func newStub(t *testing.T, login, other http.HandlerFunc) (*stub, *OpenBao) {
	s := &stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/kubernetes/login" {
			s.logins.Add(1)
			login(w, r)
			return
		}
		other(w, r)
	}))
	t.Cleanup(s.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, "jwt")
	return s, &OpenBao{URL: s.URL, Role: "r", TokenFile: tokenFile, HTTP: s.Client()}
}

func reply(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code); _, _ = w.Write([]byte(body)) }
}

const signedIn = `{"auth":{"client_token":"t","lease_duration":3600}}`

// TestOpenBaoSignIn checks that the token is kept for half its lease, forgotten when OpenBao
// refuses it, that a failed sign-in never refuses a request for good, and that a caller waiting
// for another's sign-in gives up at its own deadline.
func TestOpenBaoSignIn(t *testing.T) {
	ctx := context.Background()
	b, ob := newOpenBao(t)
	b.Lease = 60
	now := time.Unix(1_000_000, 0)
	ob.Now = func() time.Time { return now }
	p := &PKI{OpenBao: ob, Namespace: "bank", TTL: "2h"}
	text, csr := checked(t, registrartest.P256(t))
	sign := func(p *PKI) error { _, err := p.Sign(ctx, pkiRequest(text), csr); return err }
	for range 2 {
		if err := sign(p); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(b.Logins()); n != 1 {
		t.Fatalf("%d sign-ins within the lease", n)
	}
	now = now.Add(31 * time.Second)
	if err := sign(p); err != nil {
		t.Fatal(err)
	}
	if n := len(b.Logins()); n != 2 {
		t.Fatalf("%d sign-ins past half the lease", n)
	}

	_, ob = newStub(t, reply(200, `{"auth":{}}`), reply(200, `{}`))
	if err := sign(&PKI{OpenBao: ob, Namespace: "bank", TTL: "2h"}); err == nil || !strings.Contains(err.Error(), "openbao: sign in: the answer holds no token") {
		t.Fatalf("error %v", err)
	}

	// A sign-in OpenBao answers 400 is the registrar's failure: the request is not refused.
	_, ob = newStub(t, reply(400, `{"errors":["missing role"]}`), reply(200, `{}`))
	err := sign(&PKI{OpenBao: ob, Namespace: "bank", TTL: "2h"})
	var refused *RefusedError
	if err == nil || errors.As(err, &refused) || !strings.HasPrefix(err.Error(), "openbao: sign in: answered 400") {
		t.Fatalf("error %v", err)
	}

	// A token OpenBao refuses is forgotten; any other failure keeps it.
	for code, want := range map[int]int32{403: 2, 500: 1} {
		s, ob := newStub(t, reply(200, signedIn), reply(code, `{"errors":["no"]}`))
		p := &PKI{OpenBao: ob, Namespace: "bank", TTL: "2h"}
		for range 2 {
			if err := sign(p); err == nil {
				t.Fatalf("%d: signed", code)
			}
		}
		if got := s.logins.Load(); got != want {
			t.Fatalf("answer %d: %d sign-ins, want %d", code, got, want)
		}
	}

	// One sign-in hangs: a second caller does not wait past its own deadline for it.
	release := make(chan struct{})
	_, ob = newStub(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		reply(200, signedIn)(w, r)
	}, reply(200, `{}`))
	defer close(release)
	held := make(chan struct{})
	go func() { _, _ = ob.login(context.Background()); close(held) }()
	time.Sleep(50 * time.Millisecond)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := ob.login(short); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > time.Second {
		t.Fatalf("a held sign-in: %v after %s", err, time.Since(began))
	}
}

func writeFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
