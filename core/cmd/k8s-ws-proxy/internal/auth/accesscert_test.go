package auth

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
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var accNow = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

const accScope = AccessURIPrefix + "acme:api-7d9f:main"

type accCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// sign makes a certificate of tmpl signed by ca, or self-signed with ca nil.
func sign(t *testing.T, tmpl *x509.Certificate, ca *accCA) *accCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	parent, signer := tmpl, key
	if ca != nil {
		parent, signer = ca.cert, ca.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &accCA{cert: cert, key: key}
}

func newAccCA(t *testing.T, cn string) *accCA {
	return sign(t, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: accNow.Add(-24 * time.Hour),
		NotAfter: accNow.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil)
}

// leaf is a certificate of ca named cn with the URI names uris, valid from
// accNow+from to accNow+to, for the extended key usage eku.
func (ca *accCA) leaf(t *testing.T, cn string, uris []string, from, to time.Duration, eku x509.ExtKeyUsage) *http.Request {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: accNow.Add(from), NotAfter: accNow.Add(to),
		ExtKeyUsage: []x509.ExtKeyUsage{eku}, KeyUsage: x509.KeyUsageDigitalSignature}
	for _, u := range uris {
		parsed, _ := url.Parse(u)
		tmpl.URIs = append(tmpl.URIs, parsed)
	}
	c := sign(t, tmpl, ca).cert
	r := httptest.NewRequest(http.MethodGet, "https://proxy/proxy/exec/x/y/z", nil)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{c}, VerifiedChains: [][]*x509.Certificate{{c}}} // as the handshake sets them
	return r
}

// accRig is an authorizer of the access leg (CA access); others is the
// proxy's own CA, which no longer opens anything.
func accRig(t *testing.T) (*Authorizer, *accCA, *accCA, string) {
	t.Helper()
	access, others := newAccCA(t, "pki intermediate"), newAccCA(t, "k8s-ws-proxy-ca")
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: access.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	authz, err := NewAuthorizer(NewAccessVerifier(NewAccessTrust(file), func() time.Time { return accNow }))
	if err != nil {
		t.Fatal(err)
	}
	return authz, access, others, file
}

// allowed is the whole rule: the access leg authenticates the request and
// one scope equals its namespace, pod and container.
func allowed(a *Authorizer, r *http.Request, ns, pod, container string) bool {
	d, err := a.Decide(r)
	return err == nil && d.Mode == ModeAccessCert && Allows(d.Scopes, ns, pod, container)
}

// TestAccessScope_EveryCombination: every certificate shape against every
// request whose namespace, pod and container each equal the certificate's,
// extend it, or are cut from it. Only the all-equal request of the two valid
// shapes is allowed; every other cell is refused.
func TestAccessScope_EveryCombination(t *testing.T) {
	a, access, others, _ := accRig(t)
	c, s, m := x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth, time.Minute
	shapes := []struct {
		name  string
		req   *http.Request
		valid bool
	}{
		{"one URI name", access.leaf(t, "s", []string{accScope}, -m, 4*m, c), true},
		{"two URI names, the request's second", access.leaf(t, "s", []string{AccessURIPrefix + "zz-other:zz-pod:zz-c", accScope}, -m, 4*m, c), true},
		{"no URI name", access.leaf(t, "s", nil, -m, 4*m, c), false},
		{"a malformed name beside a valid one", access.leaf(t, "s", []string{accScope, AccessURIPrefix + "acme:api-7d9f"}, -m, 4*m, c), false},
		{"a foreign URI beside a valid one", access.leaf(t, "s", []string{accScope, "spiffe://cluster.local/ns/acme/sa/api"}, -m, 4*m, c), false},
		{"a wildcard pod", access.leaf(t, "s", []string{AccessURIPrefix + "acme:*:main"}, -m, 4*m, c), false},
		{"an empty pod segment", access.leaf(t, "s", []string{AccessURIPrefix + "acme::main"}, -m, 4*m, c), false},
		{"an upper-case namespace", access.leaf(t, "s", []string{AccessURIPrefix + "Acme:api-7d9f:main"}, -m, 4*m, c), false},
		{"expired", access.leaf(t, "s", []string{accScope}, -6*m, -m, c), false},
		{"not yet valid", access.leaf(t, "s", []string{accScope}, m, 6*m, c), false},
		{"signed by another issuer", others.leaf(t, "s", []string{accScope}, -m, 4*m, c), false},
		{"a server certificate of the authority", access.leaf(t, "s", []string{accScope}, -m, 4*m, s), false},
	}
	values := [3][3]string{{"acme", "acme-prod", "acm"}, {"api-7d9f", "api-7d9f-x", "api-7d9"}, {"main", "main2", "mai"}}
	cells := 0
	for _, sh := range shapes {
		for i, ns := range values[0] {
			for j, pod := range values[1] {
				for k, container := range values[2] {
					if got, want := allowed(a, sh.req, ns, pod, container), sh.valid && i+j+k == 0; got != want {
						t.Errorf("%s, request %s:%s:%s: allowed %v, want %v", sh.name, ns, pod, container, got, want)
					} else if got {
						cells++
					}
				}
			}
		}
	}
	if cells != 2 {
		t.Fatalf("%d cells are allowed, want the all-equal request of the two valid shapes", cells)
	}
	two := access.leaf(t, "s", []string{accScope, AccessURIPrefix + "billing:db-0:psql"}, -m, 4*m, c)
	if !allowed(a, two, "acme", "api-7d9f", "main") || !allowed(a, two, "billing", "db-0", "psql") || allowed(a, two, "billing", "api-7d9f", "main") {
		t.Fatal("a certificate with two URI names does not open exactly its two targets")
	}
}

// TestAccessLeg_IsTheOnlyCredential: a request is accepted only with a
// valid certificate of the access authority. The proxy's own CA (the
// authority of the removed client certificate), a certificate named as the
// guacd subject the proxy once allow-listed, request headers and no
// credential at all are each refused, and so is everything while the
// authority's file is gone.
func TestAccessLeg_IsTheOnlyCredential(t *testing.T) {
	a, access, others, file := accRig(t)
	c, m, guacd := x509.ExtKeyUsageClientAuth, time.Minute, "guacd.guacamole.svc.cluster.local"
	plain := func() *http.Request { return httptest.NewRequest(http.MethodGet, "http://proxy/proxy/exec/x/y/z", nil) }
	headers := plain()
	headers.Header.Set("X-Catalyst-Timestamp", "1")
	for _, k := range []struct {
		name string
		req  *http.Request
		mode Mode
		want error
	}{
		{"no credential", plain(), ModeNone, ErrAccessCertMissing},
		{"request headers only", headers, ModeNone, ErrAccessCertMissing},
		{"the proxy CA's certificate named as guacd", others.leaf(t, guacd, nil, -m, time.Hour, c), ModeNone, ErrAccessCertMissing},
		{"the proxy CA's certificate with an access URI name", others.leaf(t, guacd, []string{accScope}, -m, time.Hour, c), ModeNone, ErrAccessCertMissing},
		{"an access certificate named as guacd, with no scope", access.leaf(t, guacd, nil, -m, time.Hour, c), ModeNone, ErrAccessCertNoScope},
		{"an expired access certificate", access.leaf(t, "s", []string{accScope}, -time.Hour, -m, c), ModeNone, ErrAccessCertNotValid},
		{"an access certificate with a bad scope", access.leaf(t, "s", []string{AccessURIPrefix + "a:b"}, -m, time.Hour, c), ModeNone, ErrAccessCertBadScope},
		{"a valid access certificate", access.leaf(t, "s", []string{accScope}, -m, time.Hour, c), ModeAccessCert, nil},
	} {
		d, err := a.Decide(k.req)
		if d.Mode != k.mode || !errors.Is(err, k.want) || (k.want == nil) != (err == nil) || (k.mode != ModeAccessCert && len(d.Scopes) > 0) {
			t.Errorf("%s: mode %q, scopes %v, error %v; want mode %q, error %v", k.name, d.Mode, d.Scopes, err, k.mode, k.want)
		}
	}
	// Without the authority's file nothing is accepted; then it is written again.
	_ = os.Remove(file)
	req := access.leaf(t, "s", []string{accScope}, -m, time.Hour, c)
	if d, err := a.Decide(req); !errors.Is(err, ErrAccessCertMissing) || d.Mode != ModeNone {
		t.Fatalf("without the authority's file an access certificate gave mode %q, error %v", d.Mode, err)
	}
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: access.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if !allowed(a, req, "acme", "api-7d9f", "main") {
		t.Fatal("the authority's file written again is not read")
	}
	// An authorizer with no access leg cannot be built, and a nil one refuses.
	if _, err := NewAuthorizer(nil); !errors.Is(err, ErrNoVerifier) {
		t.Fatalf("NewAuthorizer(nil) = %v, want ErrNoVerifier", err)
	}
	var none *Authorizer
	if mode, err := none.Authorize(req); mode != ModeNone || !errors.Is(err, ErrNoVerifier) {
		t.Fatalf("a nil authorizer gave mode %q, error %v", mode, err)
	}
}
