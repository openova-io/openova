package suite

// The fake world of the fingate gate checks PRD-G05 and PRD-G06: one TLS server that
// plays the realm (Keycloak) and fingate behind the console Gateway, and a kubectl that
// plays the Kubernetes API, OpenBao and kcadm.sh. Every key and certificate is made at
// run time; every message and sandbox value is restated here as a literal, so a change
// of the check is held to what the services answer, not to the check's own constants.
// A mode switches one behaviour of the world to the faulty one a test row names.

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
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

type fgfKeys struct {
	serverCA, partnerCA, otherCA, interCA             *x509.Certificate
	serverCAKey, partnerCAKey, otherCAKey, interCAKey *ecdsa.PrivateKey
	// serverTLS is under serverCA, the root of the fake's public trust; partnerTLS is
	// under the partner intermediate OpenBao signs with. The fake serves fingate's host
	// with partnerTLS and every other host with serverTLS, unless a mode swaps them.
	serverTLS, partnerTLS tls.Certificate
	realm, client, signer *rsa.PrivateKey
}

var (
	fgfOnce   sync.Once
	fgfKeyset *fgfKeys
	fgfKeyErr error
)

// fgfLoadKeys makes the keys of the fake once per test binary.
func fgfLoadKeys() (*fgfKeys, error) {
	fgfOnce.Do(func() { fgfKeyset, fgfKeyErr = fgfMakeKeys() })
	return fgfKeyset, fgfKeyErr
}

func fgfSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
}

// fgfCA makes a CA signed by parent, or a self-signed root when parent is nil.
func fgfCA(name string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	sn, err := fgfSerial()
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	signer, signerKey := tpl, k
	if parent != nil {
		signer, signerKey = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, signer, &k.PublicKey, signerKey)
	if err != nil {
		return nil, nil, err
	}
	c, err := x509.ParseCertificate(der)
	return c, k, err
}

func fgfMakeKeys() (*fgfKeys, error) {
	k := &fgfKeys{}
	var err error
	if k.serverCA, k.serverCAKey, err = fgfCA("gate server CA", nil, nil); err != nil {
		return nil, err
	}
	if k.partnerCA, k.partnerCAKey, err = fgfCA("gate partner root CA", nil, nil); err != nil {
		return nil, err
	}
	if k.otherCA, k.otherCAKey, err = fgfCA("gate foreign CA", nil, nil); err != nil {
		return nil, err
	}
	if k.interCA, k.interCAKey, err = fgfCA("gate region partner intermediate", k.partnerCA, k.partnerCAKey); err != nil {
		return nil, err
	}
	// Both leaves name every host, so only the root decides whether a host is trusted.
	if k.serverTLS, err = fgfServing(k.serverCA, k.serverCAKey); err != nil {
		return nil, err
	}
	if k.partnerTLS, err = fgfServing(k.interCA, k.interCAKey); err != nil {
		return nil, err
	}
	k.partnerTLS.Certificate = append(k.partnerTLS.Certificate, k.interCA.Raw)
	for _, p := range []**rsa.PrivateKey{&k.realm, &k.client, &k.signer} {
		if *p, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			return nil, err
		}
	}
	return k, nil
}

// fgfServing makes a serving certificate under ca for the authorization server and the
// fingate hosts of the fake.
func fgfServing(ca *x509.Certificate, caKey *ecdsa.PrivateKey) (tls.Certificate, error) {
	lk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	sn, err := fgfSerial()
	if err != nil {
		return tls.Certificate{}, err
	}
	tpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: "auth.sov.test"},
		DNSNames: []string{"auth.sov.test", "fingate.gate-prd-g05.org.test", "fingate.gate-prd-g06.org.test",
			"fingate.sub-gate-prd-g05.org.test", "fingate.gate-prd-g12.org.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &lk.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: lk}, nil
}

// fgfGrant is one authorisation in flight: pushed, signed in, decided, exchanged.
type fgfGrant struct {
	state, nonce, challenge, intent, redirect string
	loggedIn                                  bool
}

type fgfTx struct{ id, day, amount, ind string }

// fgfTxs are the sandbox transactions of acc-0001-01, restated.
var fgfTxs = []fgfTx{
	{"tx-0001-01-1", "2026-01-02", "2500.00", "Credit"},
	{"tx-0001-01-2", "2026-01-05", "750.00", "Debit"},
	{"tx-0001-01-3", "2026-01-09", "42.50", "Debit"},
	{"tx-0001-01-4", "2026-01-12", "64.30", "Debit"},
	{"tx-0001-01-5", "2026-01-15", "200.00", "Debit"},
}

const fgfAIS = "/open-banking/v4.0/aisp"

type fgfWorld struct {
	keys                             *fgfKeys
	org, realm, issuer, host, aud    string
	modes                            map[string]bool
	srv                              *httptest.Server
	mu                               sync.Mutex
	keyCalls, removes, nConsent      int
	loops, misses, orgReads          int
	saJWT, userPass                  string
	leaf                             *x509.Certificate
	installs, kcModes, secrets       []string
	unknown                          []string
	values                           map[string]any
	sandboxUp, fingateUp, valuesSeen bool
	saExists, saAtInstall            bool
	saOps                            []string
	published                        map[string]*rsa.PublicKey
	pars, sessions, codes            map[string]*fgfGrant
	consents                         map[string]string
	// scope is the one scope a client-credentials token carries; pis answers the payment
	// paths before the account paths, under mu.
	scope string
	pis   func(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) bool
}

func newFgfWorld(t *testing.T, org string, modes ...string) *fgfWorld {
	t.Helper()
	keys, err := fgfLoadKeys()
	if err != nil {
		t.Fatalf("making the keys of the fake: %v", err)
	}
	w := &fgfWorld{
		keys: keys, org: org, realm: "org-" + org, host: "fingate." + org + ".org.test", modes: map[string]bool{},
		published: map[string]*rsa.PublicKey{}, pars: map[string]*fgfGrant{}, sessions: map[string]*fgfGrant{},
		codes: map[string]*fgfGrant{}, consents: map[string]string{}, scope: "accounts",
	}
	w.issuer = "https://auth.sov.test/realms/" + w.realm
	for _, m := range modes {
		w.modes[m] = true
	}
	if w.modes["org-sub"] {
		w.host = "fingate.sub-" + org + ".org.test"
	}
	w.aud = "https://" + w.host
	w.saExists = w.modes["sa-exists"]
	w.srv = httptest.NewUnstartedServer(w)
	w.srv.TLS = &tls.Config{GetCertificate: w.certFor, ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	w.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	w.srv.StartTLS()
	t.Cleanup(w.srv.Close)
	return w
}

func (w *fgfWorld) fixture() *fgtFixture {
	return &fgtFixture{
		ensure:  w.ensure,
		remove:  w.remove,
		install: w.install,
		dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", w.srv.Listener.Addr().String())
		},
		public: func() (*x509.CertPool, error) {
			p := x509.NewCertPool()
			p.AddCert(w.keys.serverCA)
			return p, nil
		},
		newKey: w.newKey,
		wait:   300 * time.Millisecond,
		every:  5 * time.Millisecond,
	}
}

// certFor serves fingate's host under the partner intermediate and every other host
// under the public root. fingate-public serves fingate under the public root and
// auth-partner serves the other hosts under the partner intermediate.
func (w *fgfWorld) certFor(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
	partner := strings.EqualFold(h.ServerName, w.host)
	if (partner && w.modes["fingate-public"]) || (!partner && w.modes["auth-partner"]) {
		partner = !partner
	}
	if partner {
		return &w.keys.partnerTLS, nil
	}
	return &w.keys.serverTLS, nil
}

func (w *fgfWorld) urn() string { return "urn:openova:fingate-partner:" + w.org + ":gate-check.wallet" }

// cn is the client identifier of the partner application, <partner>.<application>.<namespace>.
func (w *fgfWorld) cn() string { return "gate-check.wallet." + w.org }

func (w *fgfWorld) ensure(_ context.Context, _ *CheckContext, slug string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if slug != w.org {
		return fmt.Errorf("the fake knows no Organization %s", slug)
	}
	if w.modes["ensure"] {
		return fmt.Errorf("the Organization %s did not become Ready", slug)
	}
	return nil
}

func (w *fgfWorld) remove(_ context.Context, _ *CheckContext, slug string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removes++
	if slug != w.org || w.modes["remove"] {
		return fmt.Errorf("the Organization %s was not deleted", slug)
	}
	return nil
}

func (w *fgfWorld) install(_ context.Context, _ *CheckContext, org, blueprint, name string, values map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.installs = append(w.installs, blueprint+"/"+name)
	if org != w.org {
		return fmt.Errorf("the fake knows no Organization %s", org)
	}
	switch blueprint {
	case "bp-fingate-sandbox":
		if values != nil {
			return errors.New("the sandbox takes no values")
		}
		if w.modes["install-sandbox"] {
			return errors.New("the HelmRelease bp-fingate-sandbox did not become Ready")
		}
		w.sandboxUp = !w.modes["sandbox-none"]
	case "bp-fingate":
		w.values, w.valuesSeen, w.saAtInstall = values, true, w.saExists
		w.fingateUp = !w.modes["gw-404"]
	default:
		return fmt.Errorf("the fake knows no Blueprint %s", blueprint)
	}
	return nil
}

func (w *fgfWorld) newKey() (*rsa.PrivateKey, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.keyCalls++
	switch w.keyCalls {
	case 1:
		return w.keys.client, nil
	case 2:
		return w.keys.signer, nil
	}
	return nil, errors.New("the fake has no third key")
}

// kubectl answers exactly the commands the checks run; anything else is recorded.
func (w *fgfWorld) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := strings.Join(args, " ")
	switch a {
	case "get organizations.orgs.openova.io -o json":
		return w.orgList()
	case "-n openbao get pods -l app.kubernetes.io/name=openbao,component=server --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		if w.modes["bao-nopod"] {
			return []byte(""), nil
		}
		return []byte("openbao-0 openbao-1"), nil
	case "-n " + w.org + " get serviceaccount fingate-registrar -o name --ignore-not-found":
		if w.modes["sa-get-error"] {
			return nil, errors.New(`serviceaccounts is forbidden: User "gate" cannot get resource "serviceaccounts"`)
		}
		if w.saExists {
			return []byte("serviceaccount/fingate-registrar\n"), nil
		}
		return []byte(""), nil
	case "-n " + w.org + " create serviceaccount fingate-registrar":
		if w.modes["sa-create-error"] {
			return nil, errors.New(`serviceaccounts is forbidden: User "gate" cannot create resource "serviceaccounts"`)
		}
		if w.saExists {
			return nil, errors.New(`serviceaccounts "fingate-registrar" already exists`)
		}
		w.saExists, w.saOps = true, append(w.saOps, "create")
		return []byte("serviceaccount/fingate-registrar created\n"), nil
	case "-n " + w.org + " delete serviceaccount fingate-registrar --ignore-not-found":
		if w.modes["sa-delete-error"] {
			return nil, errors.New(`serviceaccounts is forbidden: User "gate" cannot delete resource "serviceaccounts"`)
		}
		w.saExists, w.saOps = false, append(w.saOps, "delete")
		return []byte("serviceaccount \"fingate-registrar\" deleted\n"), nil
	case "-n " + w.org + " create token fingate-registrar --duration=10m --audience=openbao":
		if !w.saExists {
			return nil, errors.New(`serviceaccounts "fingate-registrar" not found`)
		}
		if w.modes["sa-token-empty"] {
			return []byte("\n"), nil
		}
		w.saJWT = "eyJhbGciOiJSUzI1NiJ9." + fgfRand() + "." + fgfRand()
		w.secrets = append(w.secrets, w.saJWT)
		return []byte(w.saJWT + "\n"), nil
	case "-n openbao exec -i openbao-0 -c openbao -- sh -s":
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if err := baoTLS(string(b)); err != nil {
			return nil, err
		}
		return w.bao(bytes.NewReader(b))
	case "-n " + w.org + " get services -l catalyst.openova.io/blueprint=bp-fingate-sandbox -o json":
		items := []any{}
		if w.sandboxUp {
			ports := []any{map[string]any{"name": "grpc", "port": 9090}}
			if w.modes["svc-noport"] {
				ports = []any{}
			}
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": "fingate-sandbox", "namespace": w.org},
				"spec":     map[string]any{"ports": ports},
			})
			if w.modes["svc-two"] {
				items = append(items, map[string]any{
					"metadata": map[string]any{"name": "fingate-sandbox-old", "namespace": w.org},
					"spec":     map[string]any{"ports": ports},
				})
			}
		}
		return json.Marshal(map[string]any{"items": items})
	case "-n keycloak exec -i keycloak-0 -c keycloak -- sh -s":
		return w.kcadm(stdin)
	}
	w.unknown = append(w.unknown, a)
	return nil, fmt.Errorf("the fake has no answer to kubectl %s", a)
}

func (w *fgfWorld) orgList() ([]byte, error) {
	hosts := []any{"console", "fingate"}
	if w.modes["org-no-host"] {
		hosts = []any{"console"}
	}
	cond := map[string]any{"type": "RealmProfileApplied", "status": "True", "reason": "Applied", "message": "the FAPI profile is applied"}
	if w.modes["profile-false"] {
		cond = map[string]any{"type": "RealmProfileApplied", "status": "False", "reason": "Pending", "message": "the FAPI profile is not applied yet"}
	}
	conds := []any{cond}
	if w.modes["profile-none"] {
		conds = []any{}
	}
	tenant := map[string]any{"parentDomain": "Org.Test", "passthroughHosts": hosts}
	if w.modes["org-nodomain"] {
		delete(tenant, "parentDomain")
	}
	if w.modes["org-sub"] {
		tenant["subdomain"] = "Sub-" + w.org
	}
	realm := map[string]any{"realmName": w.realm}
	if w.modes["org-norealm"] {
		realm = map[string]any{}
	}
	switch {
	case w.modes["org-read-error"]:
		return nil, errors.New("the server is currently unable to handle the request")
	case w.modes["org-read-json"]:
		return []byte("<html>"), nil
	}
	other := map[string]any{"metadata": map[string]any{"name": "other-org"}, "spec": map[string]any{"slug": "other-org"}}
	// org-gone: the Organization is deleted after the install and the names step read it.
	if w.orgReads++; w.modes["org-gone"] && w.orgReads > 2 {
		return json.Marshal(map[string]any{"items": []any{other}})
	}
	return json.Marshal(map[string]any{"items": []any{
		other,
		map[string]any{
			"metadata": map[string]any{"name": w.org},
			"spec":     map[string]any{"slug": w.org, "tenantPublic": tenant},
			"status":   map[string]any{"perOrgRealm": realm, "conditions": conds},
		},
	}})
}

var (
	fgfBaoVarRe = regexp.MustCompile(`(?ms)^(path|jwt|role|csr|cn|uri|ttl)='([^']*)'`)
	fgfKCVarRe  = regexp.MustCompile(`(?ms)^(k|REALM|MODE|NAME|BODY)='([^']*)'`)
)

// fgfVars reads the shell variables a script sets before its body; the first wins.
func fgfVars(re *regexp.Regexp, stdin io.Reader) (map[string]string, error) {
	if stdin == nil {
		return nil, errors.New("the fake got no script")
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return nil, err
	}
	v := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		if _, ok := v[m[1]]; !ok {
			v[m[1]] = m[2]
		}
	}
	return v, nil
}

// bao plays the signing script: log in with the service-account token, sign, revoke.
func (w *fgfWorld) bao(stdin io.Reader) ([]byte, error) {
	v, err := fgfVars(fgfBaoVarRe, stdin)
	if err != nil {
		return nil, err
	}
	if w.modes["bao-exec"] {
		return nil, fmt.Errorf("command terminated with exit code 2: login with jwt=%s refused", v["jwt"])
	}
	if w.modes["bao-login"] || w.saJWT == "" || v["jwt"] != w.saJWT || v["role"] != "fingate-registrar" {
		return []byte("login=denied\n"), nil
	}
	if w.modes["bao-denied"] {
		return []byte("login=ok result=denied revoked=yes\n"), nil
	}
	revoked := "yes"
	if w.modes["bao-unrevoked"] {
		revoked = "no"
	}
	if w.modes["bao-empty"] {
		return []byte("login=ok result=ok sign= revoked=yes\n"), nil
	}
	signed, err := w.signLeaf(v["csr"], v["cn"], v["uri"], v["ttl"])
	if err != nil || v["path"] != "pki-partner/sign/fingate-partner" {
		return []byte("login=ok result=error revoked=" + revoked + "\n"), nil
	}
	return []byte("login=ok result=ok sign=" + base64.StdEncoding.EncodeToString(signed) + " revoked=" + revoked + "\n"), nil
}

func fgfPEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// signLeaf plays pki-partner/sign/fingate-partner: a client certificate for two hours
// that names the client as its common name and the partner URI as its one alternative
// name, issued by the partner intermediate of the region.
func (w *fgfWorld) signLeaf(csrPEM, cn, uri, ttl string) ([]byte, error) {
	if cn != w.cn() || uri != w.urn() || ttl != "2h" {
		return nil, errors.New("the role allows only the client and its partner URI for 2h")
	}
	b, _ := pem.Decode([]byte(csrPEM))
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("no certificate request")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, err
	}
	if len(csr.URIs) != 1 || csr.URIs[0].String() != w.urn() || csr.Subject.CommonName != w.cn() {
		return nil, errors.New("the request names another client or URI")
	}
	sn, err := fgfSerial()
	if err != nil {
		return nil, err
	}
	name := w.cn()
	if w.modes["cert-cn"] {
		name = "gate-check.other." + w.org
	}
	tpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: name}, URIs: csr.URIs,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(2 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if w.modes["cert-server"] {
		tpl.ExtKeyUsage = append(tpl.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	}
	if w.modes["cert-dns"] {
		tpl.DNSNames = []string{"wallet.gate.invalid"}
	}
	if w.modes["cert-uri"] {
		tpl.URIs = append(tpl.URIs, &url.URL{Scheme: "https", Host: "wallet.gate.invalid"})
	}
	if w.modes["cert-noclient"] {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}
	}
	if w.modes["cert-email"] {
		tpl.EmailAddresses = []string{"wallet@gate.invalid"}
	}
	if w.modes["cert-ip"] {
		tpl.IPAddresses = []net.IP{net.IPv4(192, 0, 2, 7)}
	}
	if w.modes["cert-any"] {
		tpl.ExtKeyUsage = append(tpl.ExtKeyUsage, x509.ExtKeyUsageAny)
	}
	// OpenBao names the partner intermediate as the issuer and the chain up to the root.
	ca, caKey := w.keys.interCA, w.keys.interCAKey
	issuing, chain := fgfPEM(w.keys.interCA.Raw), []string{fgfPEM(w.keys.interCA.Raw), fgfPEM(w.keys.partnerCA.Raw)}
	if w.modes["cert-ca"] {
		ca, caKey = w.keys.otherCA, w.keys.otherCAKey
	}
	if w.modes["cert-issuer"] {
		// A role on the root mount: the root signs and names itself the issuer.
		ca, caKey = w.keys.partnerCA, w.keys.partnerCAKey
		issuing, chain = fgfPEM(w.keys.partnerCA.Raw), []string{fgfPEM(w.keys.partnerCA.Raw)}
	}
	if w.modes["cert-pem"] {
		issuing = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: w.keys.interCA.RawSubjectPublicKeyInfo}))
	}
	pub := csr.PublicKey
	if w.modes["cert-key"] {
		pub = &w.keys.realm.PublicKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, pub, caKey)
	if err != nil {
		return nil, err
	}
	if w.leaf, err = x509.ParseCertificate(der); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"data": map[string]any{
		"certificate": fgfPEM(der), "issuing_ca": issuing, "ca_chain": chain, "serial_number": "gate",
	}})
}

// kcadm plays the kcadm.sh script of the checks: the test customer and the signing key.
func (w *fgfWorld) kcadm(stdin io.Reader) ([]byte, error) {
	v, err := fgfVars(fgfKCVarRe, stdin)
	if err != nil {
		return nil, err
	}
	mode := v["MODE"]
	w.kcModes = append(w.kcModes, mode)
	no := []byte("done=no\n")
	if v["REALM"] != w.realm || v["k"] != fgtKCAdm {
		return no, nil
	}
	var body struct {
		Credentials []struct{ Value string } `json:"credentials"`
		Config      map[string][]string      `json:"config"`
	}
	if mode == "user-up" || mode == "key-up" {
		if err := json.Unmarshal([]byte(v["BODY"]), &body); err != nil {
			return no, nil
		}
	}
	pass, key := "", ""
	if len(body.Credentials) == 1 {
		pass = body.Credentials[0].Value
	}
	if len(body.Config["privateKey"]) == 1 {
		key = body.Config["privateKey"][0]
	}
	switch {
	case mode == "user-up" && v["NAME"] == "alice" && len(pass) >= 16:
		w.secrets = append(w.secrets, pass)
		if w.modes["kc-userup"] {
			return nil, fmt.Errorf("command terminated with exit code 1: create users alice %s", pass)
		}
		w.userPass = pass
	case mode == "user-down" && v["NAME"] == "alice":
		if w.modes["kc-userdown"] {
			return no, nil
		}
		w.userPass = ""
	case mode == "key-up" && v["NAME"] == "gate-prd-fingate":
		w.secrets = append(w.secrets, key)
		if strings.Join(body.Config["active"], ",") != "false" || strings.Join(body.Config["algorithm"], ",") != "PS256" {
			return no, nil
		}
		der, err := base64.StdEncoding.DecodeString(key)
		if err != nil {
			return no, nil
		}
		k, err := x509.ParsePKCS8PrivateKey(der)
		rk, ok := k.(*rsa.PrivateKey)
		if err != nil || !ok {
			return no, nil
		}
		if !w.modes["jwks-missing"] {
			w.published["kid-run"] = &rk.PublicKey
		}
	case mode == "key-down" && v["NAME"] == "gate-prd-fingate":
		if w.modes["kc-keydown"] {
			return no, nil
		}
		delete(w.published, "kid-run")
	default:
		return no, nil
	}
	return []byte("done=yes\n"), nil
}

func fgfRand() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func fgfThumb(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func fgfJWT(key *rsa.PrivateKey, kid string, claims map[string]any) string {
	h, _ := json.Marshal(map[string]any{"alg": "PS256", "kid": kid, "typ": "JWT"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		return ""
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func fgfJWK(kid string, k *rsa.PublicKey) map[string]any {
	return map[string]any{"kid": kid, "kty": "RSA", "alg": "PS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()), "e": "AQAB"}
}

func fgfJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(v)
}

func fgfKC(rw http.ResponseWriter, status int, e, desc string) {
	fgfJSON(rw, status, map[string]any{"error": e, "error_description": desc})
}

func fgfPage(rw http.ResponseWriter, status int, title, body string) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	_, _ = io.WriteString(rw, "<!DOCTYPE html><html><head><title>"+html.EscapeString(title)+"</title></head><body>"+body+"</body></html>")
}

func fgfFound(rw http.ResponseWriter, loc string) {
	rw.Header().Set("Location", loc)
	rw.WriteHeader(http.StatusFound)
}

func (w *fgfWorld) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	var peer *x509.Certificate
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		peer = r.TLS.PeerCertificates[0]
	}
	if peer != nil && !w.chainVerifies(r.TLS.PeerCertificates) {
		// The terminator trusts only the root, so a client that sends no intermediate has no identity.
		peer = nil
	}
	_ = r.ParseForm()
	switch strings.ToLower(host) {
	case "auth.sov.test":
		w.keycloak(rw, r, peer)
	case w.host:
		w.fingate(rw, r, peer)
	default:
		http.Error(rw, "unknown host", http.StatusMisdirectedRequest)
	}
}

// chainVerifies holds the client chain to the partner root alone, with the sent intermediates.
func (w *fgfWorld) chainVerifies(sent []*x509.Certificate) bool {
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(w.keys.partnerCA)
	for _, c := range sent[1:] {
		inter.AddCert(c)
	}
	_, err := sent[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err == nil
}

func (w *fgfWorld) keycloak(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) {
	p, ok := strings.CutPrefix(r.URL.Path, "/realms/"+w.realm)
	if !ok {
		fgfKC(rw, http.StatusNotFound, "not_found", "Realm does not exist")
		return
	}
	switch p {
	case "/.well-known/openid-configuration":
		iss := w.issuer
		if w.modes["disc-issuer"] {
			iss = "https://auth.sov.test/realms/other"
		}
		jwks := w.issuer + "/protocol/openid-connect/certs"
		if w.modes["disc-http"] {
			jwks = "http://auth.sov.test/realms/org-gate-prd-g05/protocol/openid-connect/certs"
		}
		if w.modes["disc-jwks"] {
			jwks = w.issuer + "/protocol/openid-connect/certs-other"
		}
		doc := map[string]any{
			"issuer":                                iss,
			"authorization_endpoint":                w.issuer + "/protocol/openid-connect/auth",
			"token_endpoint":                        w.issuer + "/protocol/openid-connect/token",
			"pushed_authorization_request_endpoint": w.issuer + "/protocol/openid-connect/ext/par/request",
			"jwks_uri":                              jwks,
		}
		aliases := map[string]any{
			"token_endpoint":                        w.issuer + "/mtls/token",
			"pushed_authorization_request_endpoint": w.issuer + "/mtls/par",
		}
		if w.modes["disc-nopar"] {
			// A realm without pushed authorisation names the endpoint nowhere.
			delete(doc, "pushed_authorization_request_endpoint")
			delete(aliases, "pushed_authorization_request_endpoint")
		}
		doc["mtls_endpoint_aliases"] = aliases
		fgfJSON(rw, http.StatusOK, doc)
	case "/protocol/openid-connect/certs":
		keys := []any{fgfJWK("realm-key", &w.keys.realm.PublicKey)}
		for kid, k := range w.published {
			keys = append(keys, fgfJWK(kid, k))
		}
		fgfJSON(rw, http.StatusOK, map[string]any{"keys": keys})
	case "/protocol/openid-connect/token", "/protocol/openid-connect/ext/par/request":
		fgfKC(rw, http.StatusUnauthorized, "invalid_client", "the client authenticates on the mutual-TLS alias")
	case "/mtls/token":
		w.tokenEndpoint(rw, r, peer)
	case "/mtls/par":
		w.parEndpoint(rw, r, peer)
	case "/protocol/openid-connect/auth":
		g, ok := w.pars[r.URL.Query().Get("request_uri")]
		if r.Method != http.MethodGet || !ok || r.URL.Query().Get("client_id") != w.cn() {
			fgfPage(rw, http.StatusBadRequest, "Invalid request", "")
			return
		}
		delete(w.pars, r.URL.Query().Get("request_uri"))
		if w.modes["auth-cb"] {
			fgfFound(rw, "https://wallet.gate.invalid/callback?state="+url.QueryEscape(g.state)+"&code=early")
			return
		}
		s := fgfRand()
		w.sessions[s] = g
		fgfFound(rw, w.issuer+"/login?session="+s)
	case "/login":
		w.login(rw, r)
	case "/consent":
		w.consentPage(rw, r)
	default:
		fgfKC(rw, http.StatusNotFound, "not_found", "no such endpoint")
	}
}

func (w *fgfWorld) clientOK(r *http.Request, peer *x509.Certificate) bool {
	return r.Method == http.MethodPost && peer != nil && len(peer.URIs) == 1 && peer.URIs[0].String() == w.urn() &&
		peer.Subject.CommonName == w.cn() && r.PostForm.Get("client_id") == w.cn()
}

func (w *fgfWorld) tokenEndpoint(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) {
	if !w.clientOK(r, peer) {
		fgfKC(rw, http.StatusUnauthorized, "invalid_client", "the client certificate does not authenticate "+w.cn())
		return
	}
	now := time.Now()
	at := map[string]any{
		"iss": w.issuer, "aud": []any{w.aud}, "exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(),
		"client_id": w.cn(), "azp": w.cn(), "cnf": map[string]any{"x5t#S256": fgfThumb(peer)},
	}
	f := r.PostForm
	switch f.Get("grant_type") {
	case "client_credentials":
		if w.modes["cc-refused"] {
			fgfKC(rw, http.StatusBadRequest, "unauthorized_client", "the client is disabled")
			return
		}
		if !slices.Contains(strings.Fields(f.Get("scope")), w.scope) {
			fgfKC(rw, http.StatusBadRequest, "invalid_scope", "the scope "+w.scope+" is missing")
			return
		}
		at["scope"] = w.scope
		if w.modes["cc-nocnf"] {
			delete(at, "cnf")
		}
		w.breakClientToken(at)
		w.issue(rw, at, nil)
	case "authorization_code":
		g, ok := w.codes[f.Get("code")]
		delete(w.codes, f.Get("code"))
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || f.Get("redirect_uri") != g.redirect || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || w.modes["code-refused"] {
			fgfKC(rw, http.StatusBadRequest, "invalid_grant", "the code, the redirect or the verifier does not match")
			return
		}
		at["scope"], at["openbanking_intent_id"] = "openid accounts", g.intent
		switch {
		case w.modes["at-intent"]:
			at["openbanking_intent_id"] = "aac-9999"
		case w.modes["at-iss"]:
			at["iss"] = "https://auth.sov.test/realms/other"
		case w.modes["at-aud"]:
			at["aud"] = []any{"https://other.test"}
		case w.modes["at-x5t"]:
			at["cnf"] = map[string]any{"x5t#S256": "AAAA"}
		}
		nonce := g.nonce
		if w.modes["idt-nonce"] {
			nonce = "not-the-nonce"
		}
		idt := map[string]any{
			"iss": w.issuer, "aud": w.cn(), "sub": "alice", "exp": at["exp"], "iat": at["iat"],
			"nonce": nonce, "openbanking_intent_id": g.intent,
		}
		switch {
		case w.modes["idt-iss"]:
			idt["iss"] = "https://auth.sov.test/realms/other"
		case w.modes["idt-aud"]:
			idt["aud"] = "other.wallet"
		case w.modes["idt-intent"]:
			idt["openbanking_intent_id"] = "aac-9999"
		}
		w.issue(rw, at, idt)
	default:
		fgfKC(rw, http.StatusBadRequest, "unsupported_grant_type", "the grant is not supported")
	}
}

// breakClientToken bends one claim of the client-credentials token when a
// cc-* mode asks for it.
func (w *fgfWorld) breakClientToken(at map[string]any) {
	switch {
	case w.modes["cc-client"]:
		at["client_id"], at["azp"] = "other.wallet", "other.wallet"
	case w.modes["cc-azp"]:
		at["azp"] = "gate-check.other." + w.org
	case w.modes["cc-noclient"]:
		delete(at, "client_id")
	case w.modes["cc-scope"]:
		at["scope"] = "openid"
	case w.modes["cc-iss"]:
		at["iss"] = "https://auth.sov.test/realms/other"
	case w.modes["cc-aud"]:
		at["aud"] = []any{"https://other.test"}
	case w.modes["cc-x5t"]:
		at["cnf"] = map[string]any{"x5t#S256": "AAAA"}
	}
}

func (w *fgfWorld) issue(rw http.ResponseWriter, at, idt map[string]any) {
	out := map[string]any{"token_type": "Bearer", "expires_in": 300}
	jws := fgfJWT(w.keys.realm, "realm-key", at)
	out["access_token"] = jws
	w.secrets = append(w.secrets, jws)
	if idt == nil && w.modes["cc-type"] {
		out["token_type"] = "DPoP"
	}
	if idt == nil && w.modes["cc-jws"] {
		out["access_token"] = "opaque-token"
	}
	if idt != nil {
		s := fgfJWT(w.keys.realm, "realm-key", idt)
		out["id_token"] = s
		w.secrets = append(w.secrets, s)
	}
	fgfJSON(rw, http.StatusOK, out)
}

func (w *fgfWorld) parEndpoint(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) {
	if !w.clientOK(r, peer) {
		fgfKC(rw, http.StatusUnauthorized, "invalid_client", "the client certificate does not authenticate "+w.cn())
		return
	}
	if w.modes["par-refused"] {
		fgfKC(rw, http.StatusBadRequest, "invalid_request", "the claims parameter is not allowed")
		return
	}
	f := r.PostForm
	var claims struct {
		IDToken map[string]struct {
			Value     string `json:"value"`
			Essential bool   `json:"essential"`
		} `json:"id_token"`
	}
	if json.Unmarshal([]byte(f.Get("claims")), &claims) != nil {
		fgfKC(rw, http.StatusBadRequest, "invalid_request", "the claims parameter is no JSON")
		return
	}
	c := claims.IDToken["openbanking_intent_id"]
	scope := strings.Fields(f.Get("scope"))
	if f.Get("response_type") != "code" || f.Get("redirect_uri") != "https://wallet.gate.invalid/callback" ||
		f.Get("code_challenge_method") != "S256" || f.Get("code_challenge") == "" || f.Get("state") == "" || f.Get("nonce") == "" ||
		!slices.Contains(scope, "openid") || !slices.Contains(scope, "accounts") || !c.Essential || w.consents[c.Value] == "" {
		fgfKC(rw, http.StatusBadRequest, "invalid_request", "the request lacks a parameter of the profile")
		return
	}
	uri := "urn:ietf:params:oauth:request_uri:" + fgfRand()
	w.pars[uri] = &fgfGrant{state: f.Get("state"), nonce: f.Get("nonce"), challenge: f.Get("code_challenge"), intent: c.Value, redirect: f.Get("redirect_uri")}
	w.secrets = append(w.secrets, uri)
	fgfJSON(rw, http.StatusCreated, map[string]any{"request_uri": uri, "expires_in": 60})
}

func (w *fgfWorld) login(rw http.ResponseWriter, r *http.Request) {
	s := r.URL.Query().Get("session")
	g, ok := w.sessions[s]
	if !ok {
		fgfPage(rw, http.StatusBadRequest, "Session expired", "")
		return
	}
	action := w.issuer + "/login?session=" + s
	if w.modes["login-action"] {
		action = "https://evil.gate.invalid/login"
	}
	// The page carries a locale form before the login form, and the login form a hidden
	// input without a name, as a themed page does; neither may reach the login POST.
	form := `<form id="kc-locale" action="https://evil.gate.invalid/locale" method="get"></form>` +
		`<form id="kc-form-login" class="form" action="` + html.EscapeString(action) + `" method="post">` +
		`<input type="hidden" name="tab_id" value="tab-1"><input type="hidden" value="keep"><input id="username" name="username" type="text">` +
		`<input id="password" name="password" type="password"><button type="submit">Sign in</button></form>`
	if r.Method == http.MethodGet {
		switch {
		case w.modes["login-noform"]:
			fgfPage(rw, http.StatusOK, "Sign-in is unavailable", "<p>Try again later.</p>")
			return
		case w.modes["login-loop"] && w.loops < 8:
			w.loops++
			fgfFound(rw, w.issuer+"/login?session="+s)
			return
		}
		fgfPage(rw, http.StatusOK, "Sign in to "+w.realm, form)
		return
	}
	f := r.PostForm
	_, nameless := f[""]
	if nameless || f.Get("tab_id") != "tab-1" || f.Get("username") != "alice" || w.userPass == "" || f.Get("password") != w.userPass {
		fgfPage(rw, http.StatusOK, "Invalid username or password", form)
		return
	}
	g.loggedIn = true
	switch {
	case w.modes["login-offhost"]:
		fgfFound(rw, "https://evil.gate.invalid/x")
		return
	case w.modes["login-cb"]:
		fgfFound(rw, "https://wallet.gate.invalid/callback?state="+url.QueryEscape(g.state)+"&code=early")
		return
	}
	fgfFound(rw, w.issuer+"/consent?session="+s)
}

func (w *fgfWorld) consentPage(rw http.ResponseWriter, r *http.Request) {
	s := r.URL.Query().Get("session")
	g, ok := w.sessions[s]
	if !ok || !g.loggedIn {
		fgfPage(rw, http.StatusBadRequest, "Not signed in", "")
		return
	}
	if r.Method == http.MethodGet {
		if w.modes["consent-noform"] {
			fgfPage(rw, http.StatusOK, "Access is not available", "<p>No account can be shared.</p>")
			return
		}
		accounts := []string{"acc-0001-01", "acc-0001-02"}
		if w.modes["consent-offers"] {
			accounts = []string{"acc-0001-02"}
		}
		var b strings.Builder
		b.WriteString(`<form id="fapi-consent-form" method="post" action="consent?session=` + s + `&amp;step=decide">`)
		b.WriteString(`<input type="hidden" name="consent_id" value="` + g.intent + `">`)
		for _, a := range accounts {
			b.WriteString(`<label><input type="radio" name="account" value="` + a + `"> ` + a + `</label>`)
		}
		b.WriteString(`<button type="submit">Authorise</button></form>`)
		fgfPage(rw, http.StatusOK, "Authorise access", b.String())
		return
	}
	f := r.PostForm
	if r.URL.Query().Get("step") != "decide" || f.Get("consent_id") != g.intent || f.Get("account") != "acc-0001-01" || f.Get("decision") != "authorise" {
		fgfPage(rw, http.StatusBadRequest, "Invalid decision", "")
		return
	}
	delete(w.sessions, s)
	if w.modes["decide-nocb"] {
		fgfPage(rw, http.StatusOK, "Thank you", "<p>You may close this window.</p>")
		return
	}
	q := url.Values{"state": {g.state}}
	if w.modes["cb-error"] {
		q.Set("error", "access_denied")
		q.Set("error_description", "alice declined")
	} else {
		if !w.modes["consent-stays"] {
			w.consents[g.intent] = "Authorised"
		}
		code := fgfRand()
		w.codes[code] = g
		w.secrets = append(w.secrets, code)
		q.Set("code", code)
		q.Set("iss", w.issuer)
		switch {
		case w.modes["cb-nocode"]:
			q.Del("code")
		case w.modes["cb-iss"]:
			q.Set("iss", "https://auth.sov.test/realms/other")
		}
	}
	if w.modes["cb-state"] {
		q.Set("state", "not-the-state")
	}
	fgfFound(rw, "https://wallet.gate.invalid/callback?"+q.Encode())
}

func (w *fgfWorld) refuse(rw http.ResponseWriter, status int, rule, msg string) {
	// The ref-* modes break the shape of the refusal of rule T8 alone, which
	// arrives after the gateway probe and the positive control have passed.
	odd := func(m string) bool { return rule == "T8" && w.modes[m] }
	if (status == http.StatusUnauthorized && !w.modes["gw-nochallenge"]) || odd("ref-challenge") {
		rw.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	}
	if odd("ref-iid") {
		rw.Header().Set("x-fapi-interaction-id", "fgf-other-interaction")
	}
	if odd("ref-text") {
		rw.WriteHeader(status)
		_, _ = rw.Write([]byte("forbidden"))
		return
	}
	one := map[string]any{"ErrorCode": "NARR", "Message": "rule " + rule + ": " + msg}
	if odd("ref-code") {
		one["ErrorCode"] = "UK.OBIE.Unexpected"
	}
	if odd("ref-msg") {
		one["Message"] = "rule T8: the scope is missing"
	}
	errs := []any{one}
	if odd("ref-two") {
		errs = append(errs, one)
	}
	fgfJSON(rw, status, map[string]any{"Code": "gate", "Message": "refused", "Errors": errs})
}

func (w *fgfWorld) fingateKey(kid string) *rsa.PublicKey {
	if kid == "realm-key" {
		return &w.keys.realm.PublicKey
	}
	if k, ok := w.published[kid]; ok && !w.modes["control-unknown"] {
		// control-late: fingate learns the key only on the third call, as a cache would.
		if w.modes["control-late"] && w.misses < 2 {
			w.misses++
			return nil
		}
		return k
	}
	return nil
}

func fgfAud(v any) []string {
	switch a := v.(type) {
	case string:
		return []string{a}
	case []any:
		var out []string
		for _, x := range a {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// verify plays the token rules of fingate in their order; a lax mode skips one rule.
func (w *fgfWorld) verify(r *http.Request, peer *x509.Certificate) (map[string]any, int, string, string) {
	auth := r.Header.Get("Authorization")
	query := r.URL.Query().Get("access_token")
	jws, ok := strings.CutPrefix(auth, "Bearer ")
	if ok && w.modes["lax-compact"] && strings.Count(jws, ".") == 1 {
		return map[string]any{}, 0, "", ""
	}
	switch {
	case ok:
	case w.modes["lax-scheme"] && strings.HasPrefix(auth, "DPoP "):
		jws, ok = strings.TrimPrefix(auth, "DPoP "), true
	case w.modes["lax-query"] && auth == "" && query != "":
		jws, ok = query, true
	case w.modes["lax-anon"] && auth == "" && query == "" && r.Method == http.MethodPost:
		return map[string]any{}, 0, "", ""
	}
	parts := strings.Split(jws, ".")
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if !ok || len(parts) != 3 || err != nil || json.Unmarshal(hb, &h) != nil {
		return nil, http.StatusUnauthorized, "T1", "the token is not a compact JWS"
	}
	allowed := map[string]bool{"PS256": true, "RS256": w.modes["lax-rs256"], "none": w.modes["lax-none"]}
	if !allowed[h.Alg] {
		return nil, http.StatusUnauthorized, "T1", fmt.Sprintf("algorithm %q is not allowed", h.Alg)
	}
	pub := w.fingateKey(h.Kid)
	if pub == nil && !w.modes["lax-kid"] {
		return nil, http.StatusUnauthorized, "T2", fmt.Sprintf("key %q is unknown", h.Kid)
	}
	if pub != nil && h.Alg != "none" && !w.modes["lax-sig"] {
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		var verr error
		if h.Alg == "RS256" {
			verr = rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig)
		} else {
			verr = rsa.VerifyPSS(pub, crypto.SHA256, sum[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthAuto})
		}
		if verr != nil {
			return nil, http.StatusUnauthorized, "T2", "the signature does not verify"
		}
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	var c map[string]any
	if err != nil || json.Unmarshal(pb, &c) != nil || c == nil {
		return nil, http.StatusUnauthorized, "T1", "the token is not a compact JWS"
	}
	if iss, _ := c["iss"].(string); iss != w.issuer && !w.modes["lax-iss"] {
		return nil, http.StatusUnauthorized, "T3", fmt.Sprintf("iss %q is not the issuer", iss)
	}
	if aud := fgfAud(c["aud"]); !slices.Contains(aud, w.aud) && !w.modes["lax-aud"] {
		return nil, http.StatusUnauthorized, "T4", fmt.Sprintf("aud %q does not contain %q", aud, w.aud)
	}
	exp, _ := c["exp"].(float64)
	if at := time.Unix(int64(exp), 0); !at.After(time.Now()) && !w.modes["lax-exp"] {
		return nil, http.StatusUnauthorized, "T5", "the token expired at " + at.UTC().Format(time.RFC3339)
	}
	cnf, _ := c["cnf"].(map[string]any)
	if x5t, _ := cnf["x5t#S256"].(string); (peer == nil || x5t != fgfThumb(peer)) && !w.modes["lax-cnf"] {
		return nil, http.StatusUnauthorized, "T6", "cnf x5t#S256 is not the thumbprint of the client certificate"
	}
	// fingate reads the client from client_id, or from azp when client_id is absent.
	cid, _ := c["client_id"].(string)
	if cid == "" {
		cid, _ = c["azp"].(string)
	}
	if cid != w.cn() && !w.modes["lax-client"] {
		return nil, http.StatusForbidden, "T7", fmt.Sprintf("client %q is no partner application", cid)
	}
	if sc, _ := c["scope"].(string); !slices.Contains(strings.Fields(sc), w.scope) && !w.modes["lax-scope"] {
		return nil, http.StatusForbidden, "T8", fmt.Sprintf("scope %q is missing", w.scope)
	}
	return c, 0, "", ""
}

func (w *fgfWorld) consentDoc(rw http.ResponseWriter, status int, id string) {
	self := w.aud + fgfAIS + "/account-access-consents/" + id
	if w.modes["consent-self"] {
		self = w.aud + "/other/" + id
	}
	fgfJSON(rw, status, map[string]any{
		"Data":  map[string]any{"ConsentId": id, "Status": w.consents[id], "Permissions": []any{"ReadAccountsDetail"}},
		"Links": map[string]any{"Self": self},
		"Meta":  map[string]any{},
	})
}

func (w *fgfWorld) fingate(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) {
	if !w.fingateUp {
		http.NotFound(rw, r)
		return
	}
	rw.Header().Set("x-fapi-interaction-id", r.Header.Get("x-fapi-interaction-id"))
	if w.pis != nil && w.pis(rw, r, peer) {
		return
	}
	p, ok := strings.CutPrefix(r.URL.Path, fgfAIS)
	if !ok {
		http.NotFound(rw, r)
		return
	}
	c, status, rule, msg := w.verify(r, peer)
	if status != 0 {
		w.refuse(rw, status, rule, msg)
		return
	}
	intent, _ := c["openbanking_intent_id"].(string)
	switch {
	case r.Method == http.MethodPost && p == "/account-access-consents":
		if intent != "" && !w.modes["lax-T10"] {
			w.refuse(rw, http.StatusForbidden, "T10", "a client-credentials operation was called with a consent claim")
			return
		}
		var body struct {
			Data struct{ Permissions []string }
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Data.Permissions) == 0 {
			w.refuse(rw, http.StatusBadRequest, "C1", "the consent names no permission")
			return
		}
		w.nConsent++
		id, status := fmt.Sprintf("aac-%04d", w.nConsent), http.StatusCreated
		switch {
		case w.modes["consent-code"]:
			status = http.StatusOK
		case w.modes["consent-iid"]:
			rw.Header().Set("x-fapi-interaction-id", "fgf-other-interaction")
		case w.modes["consent-id"]:
			id = fmt.Sprintf("con-%04d", w.nConsent)
		}
		w.consents[id] = "AwaitingAuthorisation"
		if w.modes["consent-status"] {
			w.consents[id] = "Authorised"
		}
		w.consentDoc(rw, status, id)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/account-access-consents/"):
		id := strings.TrimPrefix(p, "/account-access-consents/")
		if w.consents[id] == "" {
			w.refuse(rw, http.StatusNotFound, "C2", fmt.Sprintf("consent %q does not exist", id))
			return
		}
		if w.modes["consent-other"] {
			w.consents["aac-0002"] = w.consents[id]
			id = "aac-0002"
		}
		w.consentDoc(rw, http.StatusOK, id)
	case r.Method == http.MethodGet && (p == "/accounts" || strings.HasPrefix(p, "/accounts/")):
		if st := w.consents[intent]; st != "Authorised" && !w.modes["lax-T9"] {
			if st == "" {
				w.refuse(rw, http.StatusForbidden, "T9", fmt.Sprintf("consent %q does not exist", intent))
			} else {
				w.refuse(rw, http.StatusForbidden, "T9", fmt.Sprintf("consent %q is not authorised", intent))
			}
			return
		}
		w.ais(rw, r, p)
	default:
		w.refuse(rw, http.StatusNotFound, "R1", "no such resource")
	}
}

func fgfAccount(id, nick string) map[string]any {
	return map[string]any{
		"AccountId": id, "Status": "Enabled", "StatusUpdateDateTime": "2019-04-01T09:00:00Z", "Currency": "GBP",
		"AccountCategory": "Personal", "AccountTypeCode": "CACC", "Nickname": nick, "OpeningDate": "2019-04-01T13:00:00+04:00",
		"Account": []any{map[string]any{"SchemeName": "UK.OBIE.SortCodeAccountNumber", "Identification": "00000110000001", "Name": "Alice Sample"}},
	}
}

func fgfBalance(typ, amount string) map[string]any {
	return map[string]any{
		"AccountId": "acc-0001-01", "Type": typ, "CreditDebitIndicator": "Credit", "DateTime": "2026-01-15T08:00:00Z",
		"Amount": map[string]any{"Amount": amount, "Currency": "GBP"},
	}
}

func (w *fgfWorld) ais(rw http.ResponseWriter, r *http.Request, p string) {
	switch p {
	case "/accounts":
		accts := []any{fgfAccount("acc-0001-01", "Everyday")}
		if w.modes["acct-nick"] {
			accts[0] = fgfAccount("acc-0001-01", "Savings")
		}
		if w.modes["acct-two"] {
			accts = append(accts, fgfAccount("acc-0001-02", "Savings"))
		}
		a := accts[0].(map[string]any)
		switch {
		case w.modes["acct-500"]:
			http.Error(rw, "the ledger is unavailable", http.StatusInternalServerError)
			return
		case w.modes["acct-iid"]:
			rw.Header().Set("x-fapi-interaction-id", "fgf-other-interaction")
		case w.modes["acct-open"]:
			a["OpeningDate"] = "2019-04-02T09:00:00Z"
		case w.modes["acct-ids"]:
			a["Account"] = append(a["Account"].([]any), map[string]any{"SchemeName": "UK.OBIE.IBAN", "Identification": "GB00GATE00000110000001", "Name": "Alice Sample"})
		case w.modes["acct-name"]:
			a["Account"] = []any{map[string]any{"SchemeName": "UK.OBIE.SortCodeAccountNumber", "Identification": "00000110000001", "Name": "Bob Sample"}}
		case w.modes["acct-scheme"]:
			a["Account"] = []any{map[string]any{"SchemeName": "UK.OBIE.IBAN", "Identification": "00000110000001", "Name": "Alice Sample"}}
		case w.modes["acct-ident"]:
			a["Account"] = []any{map[string]any{"SchemeName": "UK.OBIE.SortCodeAccountNumber", "Identification": "00000110000002", "Name": "Alice Sample"}}
		case w.modes["ais-json"]:
			fgfPage(rw, http.StatusOK, "Accounts", "")
			return
		}
		w.bend(a, map[string][2]string{"acct-status": {"Status", "Disabled"}, "acct-cur": {"Currency", "EUR"},
			"acct-cat": {"AccountCategory", "Business"}, "acct-type": {"AccountTypeCode", "CASH"}, "acct-id": {"AccountId", "acc-0001-02"}})
		fgfJSON(rw, http.StatusOK, map[string]any{"Data": map[string]any{"Account": accts}, "Links": map[string]any{"Self": w.aud + fgfAIS + "/accounts"}, "Meta": map[string]any{}})
	case "/accounts/acc-0001-01/balances":
		amount := "2443.20"
		if w.modes["bal-short"] {
			amount = "2443.2"
		}
		bals := []any{fgfBalance("CLBD", amount), fgfBalance("ITAV", amount)}
		if w.modes["bal-amount"] {
			bals[1] = fgfBalance("ITAV", "2443.21")
		}
		if w.modes["bal-dup"] {
			bals = append(bals, fgfBalance("CLBD", amount))
		}
		if w.modes["bal-missing"] {
			bals = bals[:1]
		}
		w.bend(bals[0].(map[string]any), map[string][2]string{"bal-type": {"Type", "OPBD"}, "bal-acct": {"AccountId", "acc-0001-02"},
			"bal-cur": {"Amount.Currency", "EUR"}, "bal-ind": {"CreditDebitIndicator", "Debit"}})
		fgfJSON(rw, http.StatusOK, map[string]any{"Data": map[string]any{"Balance": bals}, "Meta": map[string]any{}})
	case "/accounts/acc-0001-01/transactions":
		w.transactions(rw, r)
	default:
		w.refuse(rw, http.StatusNotFound, "R1", "no such resource")
	}
}

// bend sets the field of doc that a mode names when the mode is on; a key a.b names
// the field b of the object a.
func (w *fgfWorld) bend(doc map[string]any, bends map[string][2]string) {
	for m, kv := range bends {
		if !w.modes[m] {
			continue
		}
		if outer, inner, ok := strings.Cut(kv[0], "."); ok {
			doc[outer].(map[string]any)[inner] = kv[1]
			continue
		}
		doc[kv[0]] = kv[1]
	}
}

// transactions pages the sandbox transactions two at a time.
func (w *fgfWorld) transactions(rw http.ResponseWriter, r *http.Request) {
	txs := slices.Clone(fgfTxs)
	if w.modes["tx-amount"] {
		txs[3].amount = "64.31"
	}
	if w.modes["tx-missing"] {
		txs = slices.Delete(txs, 2, 3)
	}
	if w.modes["tx-foreign"] {
		txs = append(txs, fgfTx{"tx-0002-01-1", "2026-01-20", "10.00", "Debit"})
	}
	first := w.aud + fgfAIS + "/accounts/acc-0001-01/transactions"
	page := 1
	if q := r.URL.Query().Get("page"); q != "" {
		page, _ = strconv.Atoi(q)
	}
	lo := min(max((page-1)*2, 0), len(txs))
	hi := min(lo+2, len(txs))
	list := []any{}
	for _, t := range txs[lo:hi] {
		list = append(list, map[string]any{
			"AccountId": "acc-0001-01", "TransactionId": t.id, "Status": "Booked", "BookingDateTime": t.day + "T08:00:00Z",
			"CreditDebitIndicator": t.ind, "Amount": map[string]any{"Amount": t.amount, "Currency": "GBP"},
		})
	}
	if page == 1 && len(list) > 0 {
		if w.modes["tx-dup"] {
			list = append(list, list[0])
		}
		w.bend(list[0].(map[string]any), map[string][2]string{"tx-acct": {"AccountId", "acc-0001-02"}, "tx-status": {"Status", "Pending"},
			"tx-date": {"BookingDateTime", "2026-01-03T08:00:00Z"}, "tx-cur": {"Amount.Currency", "EUR"}, "tx-ind": {"CreditDebitIndicator", "Debit"}})
	}
	links := map[string]any{"Self": first + "?page=" + strconv.Itoa(page)}
	if hi < len(txs) || (w.modes["tx-endless"] && page < 25) {
		links["Next"] = first + "?page=" + strconv.Itoa(page+1)
	}
	if w.modes["tx-loop"] && page == 2 {
		links["Next"] = first
	}
	if w.modes["tx-host"] && page == 1 {
		links["Next"] = "https://evil.gate.invalid" + fgfAIS + "/accounts/acc-0001-01/transactions?page=2"
	}
	fgfJSON(rw, http.StatusOK, map[string]any{"Data": map[string]any{"Transaction": list}, "Links": links, "Meta": map[string]any{}})
}
