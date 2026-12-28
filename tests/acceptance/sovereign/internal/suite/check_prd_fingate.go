package suite

// Gate checks PRD-G05 and PRD-G06 (slice B1, PRD-506): fingate, the open-banking
// gateway of an Organization, walked from the outside as a partner would (ADR-0034).
//
// Both checks set up the same way: a test Organization with its own realm and the
// passthrough host fingate.<subdomain>.<parentDomain>; a partner certificate that
// OpenBao signs at run time through the role of the fingate registrar (PKI role
// fingate-partner at pki-partner/, after a login with the kubernetes auth role
// fingate-registrar as the service account fingate-registrar, which the check makes
// for the signing when the namespace has none and removes right after it) for the
// client gate-check.wallet.<namespace>, named by its common name and by the URI
// urn:openova:fingate-partner:<namespace>:gate-check.wallet, whose key never leaves
// this process; the sandbox ledger bp-fingate-sandbox; and bp-fingate with
// definitions that pin that certificate for the partner application gate-check.wallet.
// No key, password or test account is in the repository: each is made for the run and
// removed after it.
//
// PRD-G05 walks the sandbox journey: Keycloak is the only authorization server; a
// client-credentials token bound to the certificate (cnf x5t#S256) creates an
// account-access consent; a pushed authorisation request with PKCE and the essential
// ID-token claim openbanking_intent_id takes the test customer alice through the login
// and the consent page; the code exchange returns tokens naming the consent; the
// consent is Authorised; and accounts, balances and every page of transactions return
// exactly the sandbox data of acc-0001-01.
//
// PRD-G06 proves the token negatives: with a passive PS256 key made for the run in the
// realm, a token signed with it is accepted (the positive control), and tokens that
// break one rule each are refused with the HTTP status, the rule and the message of
// fingate. The kinds: a missing or non-Bearer credential, a token in the query, a
// Bearer token that is not a compact JWS (two dot-separated parts), an algorithm
// other than PS256 (RS256, and alg none), a forged signature, a foreign issuer or
// audience, an expired token, a foreign certificate binding, an unknown client, a
// missing scope, a consent claim on a client-credentials operation, an unknown
// consent and an unknown key.
//
// A token, a password, a key or a URL carrying a code is never put into an error or the
// evidence; a failing exec into OpenBao or Keycloak is reported without its output.

import (
	"bytes"
	"context"
	"crypto"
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
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	fgtG05ID = "PRD-G05"
	fgtG06ID = "PRD-G06"

	fgtBP         = "bp-fingate"
	fgtApp        = "fingate"
	fgtSandboxBP  = "bp-fingate-sandbox"
	fgtSandboxApp = "fingate-sandbox"
	fgtProfile    = "rw-4.0.0"
	fgtBase       = "/open-banking/v4.0/aisp"

	fgtPartner  = "gate-check"
	fgtAppID    = "wallet"
	fgtRedirect = "https://wallet.gate.invalid/callback"
	fgtUser     = "alice"
	fgtAccount  = "acc-0001-01"
	fgtScope    = "accounts"

	fgtBaoRole     = "fingate-registrar" // the kubernetes auth role of the registrar
	fgtBaoAudience = "openbao"           // the audience the kubernetes auth role of OpenBao accepts
	fgtSA          = "fingate-registrar" // the service account that role binds, in any namespace
	fgtSignPath    = "pki-partner/sign/fingate-partner"
	fgtIssuingCN   = " partner intermediate" // the suffix of the partner CA fingate trusts
	fgtTTL         = "2h"
	fgtKCAdm       = "/opt/bitnami/keycloak/bin/kcadm.sh" // kcadm.sh in the Keycloak image

	fgtIIDHeader      = "x-fapi-interaction-id"
	fgtChallenge      = `Bearer error="invalid_token"`
	fgtIntent         = "openbanking_intent_id"
	fgtLabel          = "fingate"
	fgtKeyName        = "gate-prd-fingate"
	fgtUnknownKid     = "fgt-gate-unknown"
	fgtUnknownConsent = "aac-gate-unknown"
	fgtBadIss         = "https://gate.invalid/realms/x"
	fgtBadAud         = "https://gate.invalid"
	fgtRequestURI     = "urn:ietf:params:oauth:request_uri:"
	fgtCompact        = "the token is not a compact JWS"
	fgtBlueprintLabel = "catalyst.openova.io/blueprint"
	fgtConsents       = "/account-access-consents"

	fgtConsentBody = `{"Data":{"Permissions":["ReadAccountsDetail","ReadBalances","ReadTransactionsCredits","ReadTransactionsDebits","ReadTransactionsDetail"],"ExpirationDateTime":"2099-01-01T00:00:00+00:00"},"Risk":{}}`
)

// fgtClientID is the client of the partner application in namespace ns, in the form
// <partner>.<application>.<namespace> the token rules read it.
func fgtClientID(ns string) string { return fgtPartner + "." + fgtAppID + "." + ns }

// fgtGhostID is a client of the partner whose application the definitions do not hold.
func fgtGhostID(ns string) string { return fgtPartner + ".ghost." + ns }

// fgtURN is the URI name of the partner certificate of the application in namespace ns.
func fgtURN(ns string) string {
	return "urn:openova:fingate-partner:" + ns + ":" + fgtPartner + "." + fgtAppID
}

// fgtFixture holds what the checks reach outside the cluster objects; the tests swap it.
type fgtFixture struct {
	ensure, remove func(ctx context.Context, cc *CheckContext, slug string) error
	install        func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any) error
	dial           func(ctx context.Context, network, addr string) (net.Conn, error)
	// public is the trust of the Sovereign's public hosts: the system trust store, the
	// one the suite's other cloud checks use (check_front_doors.go, http.DefaultTransport
	// "with the public roots"). fingate's host is never trusted through it.
	public      func() (*x509.CertPool, error)
	newKey      func() (*rsa.PrivateKey, error)
	wait, every time.Duration
}

var fgtLive = fgtFixture{
	ensure:  EnsureOrganization,
	remove:  RemoveOrganization,
	install: InstallBlueprint,
	dial:    (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
	public:  x509.SystemCertPool,
	newKey:  func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) },
	wait:    5 * time.Minute,
	every:   10 * time.Second,
}

type fgtCheck struct {
	id, org string
	kubectl kubectlFunc
	fx      *fgtFixture
}

func (c fgtCheck) ID() string { return c.id }

func init() {
	RegisterCheck(fgtCheck{id: fgtG05ID, org: "gate-prd-g05", kubectl: kube.Region.Run})
	RegisterCheck(fgtCheck{id: fgtG06ID, org: "gate-prd-g06", kubectl: kube.Region.Run})
}

type fgtStep func(name string, fn func(ev Evidence) error) bool

func (c fgtCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &fgtLive
	}
	r := &fgtRun{c: c, fx: fx, cc: cc, region: cc.Regions[0]}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, c.id, n, name, fn)
	}
	defer step("the test Organization "+c.org+" is removed", func(Evidence) error {
		return fx.remove(context.WithoutCancel(ctx), cc, c.org)
	})
	defer r.close()
	if !r.setUp(ctx, step) {
		return nil
	}
	if c.id == fgtG05ID {
		r.journey(ctx, step)
	} else {
		r.negatives(ctx, step)
	}
	return nil
}

type fgtGrant struct{ requestURI, code, verifier, nonce, state string }

type fgtRun struct {
	c      fgtCheck
	fx     *fgtFixture
	cc     *CheckContext
	region kube.Region

	fqdn, realm, host, issuer, audience string
	svc                                 string
	port                                int

	key     *rsa.PrivateKey
	leaf    *x509.Certificate
	issuing *x509.Certificate
	chain   []*x509.Certificate
	thumb   string
	// partner holds only the issuing CA and the chain OpenBao returned; public is the
	// Sovereign's public trust. trust chooses between them for every connection.
	partner, public *x509.CertPool
	tr              *http.Transport
	client          *http.Client

	authEP, tokenEP, jwksEP, parEP string
	clientAT, userAT, consent      string
	pass                           string
	grant                          fgtGrant

	signer *rsa.PrivateKey
	kid    string
}

func (r *fgtRun) close() {
	if r.tr != nil {
		r.tr.CloseIdleConnections()
	}
}

func (r *fgtRun) setUp(ctx context.Context, step fgtStep) bool {
	org := r.c.org
	return step("the test Organization "+org+" is ready", func(Evidence) error { return r.fx.ensure(ctx, r.cc, org) }) &&
		step("OpenBao signs a partner certificate for "+fgtClientID(org)+" through the role of the fingate registrar", func(ev Evidence) error { return r.certificate(ctx, ev) }) &&
		step("the sandbox ledger "+fgtSandboxBP+" is installed in "+org, func(ev Evidence) error { return r.sandbox(ctx, ev) }) &&
		step(fgtBP+" is installed in "+org+" with the partner certificate pinned", func(ev Evidence) error { return r.install(ctx, ev) }) &&
		step("the Organization "+org+" names its realm and the passthrough host "+fgtLabel, func(ev Evidence) error { return r.names(ctx, ev) }) &&
		step(fgtBP+" answers at its host through the console Gateway", func(ev Evidence) error { return r.gateway(ctx, ev) })
}

// install reads where the Organization publishes its hosts, fingate.<subdomain>.<parent
// domain> with the slug as the subdomain when it names none, and installs fingate for
// that host. The parent domain is written when the Organization is made; the label of
// the passthrough host is written by this install, so names waits for it afterwards.
func (r *fgtRun) install(ctx context.Context, ev Evidence) error {
	o, err := r.orgObject(ctx)
	if err != nil {
		return err
	}
	if o == nil {
		return errors.New("no Organization object of " + r.c.org)
	}
	parent := strings.ToLower(strings.TrimSpace(o.Str("spec", "tenantPublic", "parentDomain")))
	if parent == "" {
		return fmt.Errorf("the Organization object of %s names no spec.tenantPublic.parentDomain, so the host of fingate is unknown", r.c.org)
	}
	sub := strings.ToLower(nonEmpty(strings.TrimSpace(o.Str("spec", "tenantPublic", "subdomain")), r.c.org))
	r.host = fgtLabel + "." + sub + "." + parent
	r.audience = "https://" + r.host
	if err := r.fx.install(ctx, r.cc, r.c.org, fgtBP, fgtApp, r.values()); err != nil {
		return fmt.Errorf("installing %s: %w", fgtBP, err)
	}
	ev["host"] = r.host
	return nil
}

// names waits until the Organization names its realm, its parent domain and the
// passthrough host of fingate, and reads the realm.
func (r *fgtRun) names(ctx context.Context, ev Evidence) error {
	r.fqdn = strings.ToLower(sovereignFQDN(r.cc.Prior))
	if r.fqdn == "" {
		return errors.New("step D0.1 named no Sovereign FQDN, so the issuer of the realm is unknown")
	}
	var o kube.Object
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		obj, detail, err := r.organization(ctx)
		if err != nil || detail != "" {
			return false, detail, err
		}
		o = obj
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the Organization object of %s is not ready for fingate: %w", r.c.org, err)
	}
	r.realm = strings.TrimSpace(o.Str("status", "perOrgRealm", "realmName"))
	r.issuer = "https://auth." + r.fqdn + "/realms/" + r.realm
	ev["realm"], ev["issuer"] = r.realm, r.issuer
	return nil
}

// orgObject reads the Organization object of the check; nil when there is none.
func (r *fgtRun) orgObject(ctx context.Context) (kube.Object, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "get", "organizations.orgs.openova.io", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("reading the Organization objects: %w", err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("the Organization list is not JSON: %v", err)
	}
	for _, o := range l.Items {
		if o.Str("spec", "slug") == r.c.org || o.Name() == r.c.org {
			return o, nil
		}
	}
	return nil, nil
}

// organization returns the Organization object of the check, or what it still lacks.
func (r *fgtRun) organization(ctx context.Context) (kube.Object, string, error) {
	o, err := r.orgObject(ctx)
	if err != nil {
		return nil, "", err
	}
	if o == nil {
		return nil, "no Organization object of " + r.c.org, nil
	}
	var lacks []string
	if strings.TrimSpace(o.Str("status", "perOrgRealm", "realmName")) == "" {
		lacks = append(lacks, "status.perOrgRealm.realmName")
	}
	if strings.TrimSpace(o.Str("spec", "tenantPublic", "parentDomain")) == "" {
		lacks = append(lacks, "spec.tenantPublic.parentDomain")
	}
	hosts, _ := o.Get("spec", "tenantPublic", "passthroughHosts").([]any)
	if !slices.ContainsFunc(hosts, func(h any) bool { s, _ := h.(string); return strings.EqualFold(strings.TrimSpace(s), fgtLabel) }) {
		lacks = append(lacks, "the label "+fgtLabel+" in spec.tenantPublic.passthroughHosts")
	}
	if len(lacks) > 0 {
		return nil, "the Organization object of " + r.c.org + " lacks " + strings.Join(lacks, ", "), nil
	}
	return o, "", nil
}

// certificate has OpenBao sign a request for a key made here and builds the client.
func (r *fgtRun) certificate(ctx context.Context, ev Evidence) error {
	key, err := r.fx.newKey()
	if err != nil {
		return fmt.Errorf("generating the client key: %v", err)
	}
	cn, urn := fgtClientID(r.c.org), fgtURN(r.c.org)
	u, err := url.Parse(urn)
	if err != nil {
		return fmt.Errorf("the partner URI %q does not parse: %v", urn, err)
	}
	// The request names the client and the URI itself, so the role signs the same names
	// whether it takes them from the request or from the parameters of the signing.
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn}, URIs: []*url.URL{u}}, key)
	if err != nil {
		return fmt.Errorf("building the certificate request: %v", err)
	}
	signed, err := r.sign(ctx, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), cn, urn)
	if err != nil {
		return err
	}
	leaf, issuing, chain, err := fgtParseSigned(signed)
	if err != nil {
		return err
	}
	if err := fgtCheckLeaf(leaf, issuing, &key.PublicKey, cn, urn); err != nil {
		return err
	}
	r.key, r.leaf, r.issuing, r.chain = key, leaf, issuing, chain
	sum := sha256.Sum256(leaf.Raw)
	r.thumb = base64.RawURLEncoding.EncodeToString(sum[:])
	public, err := r.fx.public()
	if err != nil {
		return fmt.Errorf("reading the Sovereign's public trust: %v", err)
	}
	if public == nil {
		public = x509.NewCertPool()
	}
	r.public, r.partner = public, x509.NewCertPool()
	cert := tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key, Leaf: leaf}
	for _, c := range append([]*x509.Certificate{issuing}, chain...) {
		r.partner.AddCert(c)
		self := bytes.Equal(c.RawIssuer, c.RawSubject)
		if !self && !slices.ContainsFunc(cert.Certificate, func(b []byte) bool { return bytes.Equal(b, c.Raw) }) {
			cert.Certificate = append(cert.Certificate, c.Raw)
		}
	}
	// Every connection of the run is made by dialTLS, which asks trust for the roots of
	// its host; the transport has no TLS configuration of its own.
	r.tr = &http.Transport{
		DialTLSContext: r.dialTLS(cert),
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("the run speaks only TLS, so it does not connect to %s in the clear", addr)
		},
		ResponseHeaderTimeout: time.Minute,
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return fmt.Errorf("creating the cookie jar: %v", err)
	}
	r.client = &http.Client{
		Transport:     r.tr,
		Jar:           jar,
		Timeout:       time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ev["client"], ev["uri"], ev["thumbprint"], ev["notAfter"] = cn, urn, r.thumb, leaf.NotAfter.UTC().Format(time.RFC3339)
	return nil
}

// trust returns the roots a host is verified against. fingate's host is trusted only
// through the issuing CA and the chain OpenBao returned with the partner certificate,
// never through the system trust store, so a fingate under any other root is refused.
// Every other host (the authorization server and whatever its discovery names) is
// verified against the Sovereign's public trust, the one the suite's other cloud checks
// use (check_front_doors.go), and never through the partner chain.
func (r *fgtRun) trust(host string) *x509.CertPool {
	if strings.EqualFold(host, r.host) {
		return r.partner
	}
	return r.public
}

// dialTLS opens every connection of the run: it dials, verifies the server against the
// roots trust chooses for the host, and presents the partner certificate when asked.
func (r *fgtRun) dialTLS(cert tls.Certificate) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		raw, err := r.fx.dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, &tls.Config{
			MinVersion:           tls.VersionTLS12,
			ServerName:           host,
			RootCAs:              r.trust(host),
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil },
			NextProtos:           []string{"http/1.1"},
		})
		hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := conn.HandshakeContext(hctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	}
}

// sign has OpenBao sign the request as the fingate registrar of the Organization
// namespace would and returns the JSON answer of the signing. No portal takes a
// partner's certificate request yet, so the check logs in as the service account the
// registrar's role binds. When the namespace has no such account the check makes it for
// the signing and removes it before it returns, so that the install of bp-fingate can
// own it; a removal that fails fails the step.
func (r *fgtRun) sign(ctx context.Context, csr, cn, urn string) (signed string, err error) {
	made, err := r.registrarAccount(ctx)
	if err != nil {
		return "", err
	}
	if made {
		defer func() {
			if _, derr := r.c.kubectl(r.region, context.WithoutCancel(ctx), nil, "-n", r.c.org, "delete", "serviceaccount", fgtSA, "--ignore-not-found"); derr != nil {
				err = errors.Join(err, fmt.Errorf("removing the service account %s/%s made for the signing: %w", r.c.org, fgtSA, derr))
			}
		}()
	}
	return r.signAs(ctx, csr, cn, urn)
}

// fgtSignInput is the standard input of `sh -s` for the signing: the assignments, then
// fgtSignScript.
func fgtSignInput(sa, csr, cn, urn string) string {
	return strings.Join([]string{
		"path=" + shellQuote(fgtSignPath),
		"jwt=" + shellQuote(sa),
		"role=" + shellQuote(fgtBaoRole),
		"csr=" + shellQuote(csr),
		"cn=" + shellQuote(cn),
		"uri=" + shellQuote(urn),
		"ttl=" + shellQuote(fgtTTL),
		fgtSignScript,
	}, "\n")
}

// registrarAccount makes the service account of the registrar's role in the
// Organization namespace when it is absent, and reports whether it made it.
func (r *fgtRun) registrarAccount(ctx context.Context) (bool, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", r.c.org, "get", "serviceaccount", fgtSA, "-o", "name", "--ignore-not-found")
	if err != nil {
		return false, fmt.Errorf("reading the service account %s/%s: %w", r.c.org, fgtSA, err)
	}
	if strings.TrimSpace(string(out)) != "" {
		return false, nil
	}
	if _, err := r.c.kubectl(r.region, ctx, nil, "-n", r.c.org, "create", "serviceaccount", fgtSA); err != nil {
		return false, fmt.Errorf("making the service account %s/%s for the signing: %w", r.c.org, fgtSA, err)
	}
	return true, nil
}

// signAs runs the signing in an OpenBao server pod, logged in with a token of the
// service account of the registrar's role, and returns the JSON answer of the signing.
func (r *fgtRun) signAs(ctx context.Context, csr, cn, urn string) (string, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", secScopeBaoNS, "get", "pods", "-l", secScopeBaoPods,
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return "", fmt.Errorf("listing the OpenBao server pods: %w", err)
	}
	pods := strings.Fields(string(out))
	if len(pods) == 0 {
		return "", fmt.Errorf("no running OpenBao server pod in namespace %s", secScopeBaoNS)
	}
	jwt, err := r.c.kubectl(r.region, ctx, nil, "-n", r.c.org, "create", "token", fgtSA, "--duration=10m", "--audience="+fgtBaoAudience)
	if err != nil {
		return "", fmt.Errorf("creating a token of %s/%s: %w", r.c.org, fgtSA, err)
	}
	sa := strings.TrimSpace(string(jwt))
	if strings.Count(sa, ".") != 2 {
		return "", fmt.Errorf("the API server returned no token for %s/%s", r.c.org, fgtSA)
	}
	res, err := r.c.kubectl(r.region, ctx, strings.NewReader(secBaoEnv+fgtSignInput(sa, csr, cn, urn)), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
	if err != nil {
		return "", fmt.Errorf("the signing script in %s/%s failed; its output is not shown because it may hold a token or a key", secScopeBaoNS, pods[0])
	}
	p := parseProbe(res)
	switch {
	case p.one("login") != "ok":
		return "", fmt.Errorf("the token of %s/%s could not log in to OpenBao with role %s", r.c.org, fgtSA, fgtBaoRole)
	case p.one("result") == "denied":
		return "", fmt.Errorf("OpenBao denied role %s the signing of %s at %s (HTTP 403)", fgtBaoRole, cn, fgtSignPath)
	case p.one("result") != "ok":
		return "", fmt.Errorf("OpenBao did not sign the request of %s at %s; its error is not shown because it may hold a token", cn, fgtSignPath)
	case p.one("revoked") != "yes":
		return "", errors.New("the OpenBao login of the signing was not revoked")
	}
	raw, err := base64.StdEncoding.DecodeString(p.one("sign"))
	if err != nil || len(raw) == 0 {
		return "", errors.New("the signing script returned no readable answer of " + fgtSignPath)
	}
	return string(raw), nil
}

func fgtParseSigned(raw string) (leaf, issuing *x509.Certificate, chain []*x509.Certificate, err error) {
	var out struct {
		Data struct {
			Certificate string   `json:"certificate"`
			IssuingCA   string   `json:"issuing_ca"`
			CAChain     []string `json:"ca_chain"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil, nil, nil, errors.New("the answer of " + fgtSignPath + " is not JSON")
	}
	if leaf, err = fgtParsePEM(out.Data.Certificate, "data.certificate"); err != nil {
		return nil, nil, nil, err
	}
	if issuing, err = fgtParsePEM(out.Data.IssuingCA, "data.issuing_ca"); err != nil {
		return nil, nil, nil, err
	}
	for i, s := range out.Data.CAChain {
		c, err := fgtParsePEM(s, fmt.Sprintf("data.ca_chain[%d]", i))
		if err != nil {
			return nil, nil, nil, err
		}
		chain = append(chain, c)
	}
	return leaf, issuing, chain, nil
}

func fgtParsePEM(s, field string) (*x509.Certificate, error) {
	b, _ := pem.Decode([]byte(s))
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s of %s holds no PEM certificate", field, fgtSignPath)
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s of %s does not parse: %v", field, fgtSignPath, err)
	}
	return c, nil
}

// fgtCheckLeaf holds the signed certificate to what fingate honours (rule T7): our key,
// the client as the common name, exactly the partner URI and no other name, client
// authentication only, signed by the partner intermediate CA of the region.
func fgtCheckLeaf(leaf, issuing *x509.Certificate, pub *rsa.PublicKey, cn, urn string) error {
	if !pub.Equal(leaf.PublicKey) {
		return errors.New("the signed certificate does not carry the public key of the request")
	}
	var uris []string
	for _, u := range leaf.URIs {
		uris = append(uris, u.String())
	}
	if len(uris) != 1 || uris[0] != urn {
		return fmt.Errorf("the signed certificate names the URIs %q, want exactly %s", uris, urn)
	}
	if leaf.Subject.CommonName != cn {
		return fmt.Errorf("the signed certificate names the common name %q, want %s", leaf.Subject.CommonName, cn)
	}
	if len(leaf.DNSNames) > 0 || len(leaf.EmailAddresses) > 0 || len(leaf.IPAddresses) > 0 {
		return fmt.Errorf("the signed certificate names more than its client and URI: DNS %q, email %q, IP %v",
			leaf.DNSNames, leaf.EmailAddresses, leaf.IPAddresses)
	}
	if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return errors.New("the signed certificate lacks the client-authentication key usage")
	}
	if slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return errors.New("the signed certificate also allows server authentication; a partner certificate is client-only")
	}
	if err := leaf.CheckSignatureFrom(issuing); err != nil {
		return fmt.Errorf("the signed certificate is not signed by data.issuing_ca: %v", err)
	}
	if !strings.HasSuffix(issuing.Subject.CommonName, fgtIssuingCN) {
		return fmt.Errorf("data.issuing_ca is %q, not a partner intermediate; fingate trusts only the authority of pki-partner/", issuing.Subject.CommonName)
	}
	return nil
}

// sandbox installs the sandbox ledger and reads its Service.
func (r *fgtRun) sandbox(ctx context.Context, ev Evidence) error {
	if err := r.fx.install(ctx, r.cc, r.c.org, fgtSandboxBP, fgtSandboxApp, nil); err != nil {
		return fmt.Errorf("installing %s: %w", fgtSandboxBP, err)
	}
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", r.c.org, "get", "services", "-l", fgtBlueprintLabel+"="+fgtSandboxBP, "-o", "json")
	if err != nil {
		return fmt.Errorf("reading the Services of %s: %w", r.c.org, err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return fmt.Errorf("the Service list of %s is not JSON: %v", r.c.org, err)
	}
	if len(l.Items) != 1 {
		return fmt.Errorf("%d Services in %s carry the label %s=%s, want exactly one", len(l.Items), r.c.org, fgtBlueprintLabel, fgtSandboxBP)
	}
	svc := l.Items[0]
	ports := svc.Objects("spec", "ports")
	if len(ports) == 0 || ports[0].Int("port") <= 0 {
		return fmt.Errorf("the Service %s/%s names no port", r.c.org, svc.Name())
	}
	r.svc, r.port = svc.Name(), ports[0].Int("port")
	ev["ledger"] = r.ledgerTarget()
	return nil
}

func (r *fgtRun) ledgerTarget() string {
	return fmt.Sprintf("dns:///%s.%s.svc.cluster.local:%d", r.svc, r.c.org, r.port)
}

// values are the definitions of fingate: the host, the sandbox ledger and the partner
// application whose certificate is pinned by its thumbprint.
func (r *fgtRun) values() map[string]any {
	return map[string]any{"definitions": map[string]any{
		"profile":  fgtProfile,
		"host":     r.host,
		"ledger":   map[string]any{"target": r.ledgerTarget(), "serverName": r.svc + "." + r.c.org + ".svc"},
		"products": []any{fgtScope},
		"partners": []any{map[string]any{
			"id":        fgtPartner,
			"legalName": "Gate Check",
			"contacts":  []any{"gate-check@acceptance.invalid"},
			"state":     "approved",
			"applications": []any{map[string]any{
				"id":           fgtAppID,
				"clientAuth":   "tls_client_auth",
				"redirectUris": []any{fgtRedirect},
				"certificates": []any{map[string]any{"sha256": r.thumb, "notAfter": r.leaf.NotAfter.UTC().Format(time.DateOnly)}},
				"products":     []any{fgtScope},
			}},
		}},
	}}
}

// gateway waits until fingate's host refuses a call without a token.
func (r *fgtRun) gateway(ctx context.Context, ev Evidence) error {
	u := r.audience + fgtBase + "/accounts"
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		res, err := r.fingate(ctx, http.MethodGet, u, "", nil)
		if err == nil {
			err = fgtRefusal(res, http.StatusUnauthorized, "T1", fgtCompact)
		}
		if err != nil {
			return false, err.Error(), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the console Gateway does not pass %s through to fingate: %w", r.host, err)
	}
	ev["probe"] = "GET " + fgtBase + "/accounts without a token: HTTP 401, rule T1"
	return nil
}

// journey is PRD-G05: the sandbox journey of a customer through a partner application.
func (r *fgtRun) journey(ctx context.Context, step fgtStep) {
	if !(step("the realm carries the FAPI profile (condition RealmProfileApplied True)", func(ev Evidence) error { return r.profile(ctx, ev) }) &&
		step("Keycloak publishes the discovery document of the realm", func(ev Evidence) error { return r.discovery(ctx, ev) }) &&
		step("Keycloak issues "+fgtClientID(r.c.org)+" a client-credentials token bound to its certificate", func(ev Evidence) error { return r.clientToken(ctx, ev) }) &&
		step("fingate creates an account-access consent awaiting authorisation", func(ev Evidence) error { return r.createConsent(ctx, ev) })) {
		return
	}
	defer step("the test customer "+fgtUser+" is removed from the realm", func(Evidence) error {
		return r.kcadm(context.WithoutCancel(ctx), "user-down", fgtUser, nil)
	})
	_ = step("the test customer "+fgtUser+" exists in the realm with a password made for this run", func(ev Evidence) error { return r.userUp(ctx, ev) }) &&
		step("Keycloak accepts a pushed authorisation request naming the consent", func(ev Evidence) error { return r.par(ctx, ev) }) &&
		step(fgtUser+" signs in and authorises "+fgtAccount+" on the consent page", func(ev Evidence) error { return r.authorise(ctx, ev) }) &&
		step("the code exchange returns tokens naming the consent, bound to the certificate", func(ev Evidence) error { return r.exchange(ctx, ev) }) &&
		step("the consent is Authorised", func(ev Evidence) error { return r.authorised(ctx, ev) }) &&
		step("the accounts call returns exactly "+fgtAccount+" with its sandbox details", func(ev Evidence) error { return r.accounts(ctx, ev) }) &&
		step("the balances of "+fgtAccount+" are exactly its sandbox balances", func(ev Evidence) error { return r.balances(ctx, ev) }) &&
		step("every page of transactions of "+fgtAccount+" together holds exactly its sandbox transactions", func(ev Evidence) error { return r.transactions(ctx, ev) })
}

func (r *fgtRun) profile(ctx context.Context, ev Evidence) error {
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		o, detail, err := r.organization(ctx)
		if err != nil || detail != "" {
			return false, detail, err
		}
		st, reason, msg, ok := o.Condition("RealmProfileApplied")
		if !ok {
			return false, "the Organization object of " + r.c.org + " has no condition RealmProfileApplied", nil
		}
		if st != "True" {
			return false, fmt.Sprintf("RealmProfileApplied is %s (%s): %s", st, reason, trunc(msg, 200)), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the realm %s does not carry the FAPI profile: %w", r.realm, err)
	}
	ev["condition"] = "RealmProfileApplied True"
	return nil
}

type fgtDiscovery struct {
	Issuer  string `json:"issuer"`
	Auth    string `json:"authorization_endpoint"`
	TokenEP string `json:"token_endpoint"`
	PAR     string `json:"pushed_authorization_request_endpoint"`
	JWKS    string `json:"jwks_uri"`
	Aliases struct {
		TokenEP string `json:"token_endpoint"`
		PAR     string `json:"pushed_authorization_request_endpoint"`
	} `json:"mtls_endpoint_aliases"`
}

func (r *fgtRun) discovery(ctx context.Context, ev Evidence) error {
	var d fgtDiscovery
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		res, b, err := r.get(ctx, r.issuer+"/.well-known/openid-configuration")
		switch {
		case err != nil:
			return false, err.Error(), nil
		case res.StatusCode != http.StatusOK:
			return false, fmt.Sprintf("HTTP %d: %s", res.StatusCode, fgtHint(b)), nil
		case json.Unmarshal(b, &d) != nil:
			return false, "the discovery document is not JSON: " + fgtHint(b), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the discovery document of %s is not served: %w", r.issuer, err)
	}
	if d.Issuer != r.issuer {
		return fmt.Errorf("the discovery document names the issuer %q, want %q", d.Issuer, r.issuer)
	}
	r.authEP, r.jwksEP = d.Auth, d.JWKS
	r.tokenEP = nonEmpty(d.Aliases.TokenEP, d.TokenEP)
	r.parEP = nonEmpty(d.Aliases.PAR, d.PAR)
	// No address is built when the document leaves one out: the check reads every
	// endpoint from the document that the realm serves.
	for _, e := range [][2]string{{"authorization_endpoint", r.authEP}, {"token_endpoint", r.tokenEP}, {"pushed_authorization_request_endpoint", r.parEP}, {"jwks_uri", r.jwksEP}} {
		if e[1] == "" {
			return fmt.Errorf("the discovery document of %s names no %s, so the realm does not offer it", r.issuer, e[0])
		}
		if p, err := url.Parse(e[1]); err != nil || p.Scheme != "https" || p.Host == "" {
			return fmt.Errorf("the discovery document names the %s %q, want an https URL", e[0], e[1])
		}
	}
	ev["tokenEndpoint"], ev["parEndpoint"], ev["jwks"] = r.tokenEP, r.parEP, r.jwksEP
	return nil
}

type fgtTokens struct {
	Access string `json:"access_token"`
	IDT    string `json:"id_token"`
	Kind   string `json:"token_type"`
}

// token posts a grant to the token endpoint; a refusal comes back as a detail.
func (r *fgtRun) token(ctx context.Context, form url.Values) (fgtTokens, string) {
	res, b, err := r.post(ctx, r.tokenEP, form)
	if err != nil {
		return fgtTokens{}, err.Error()
	}
	if res.StatusCode != http.StatusOK {
		return fgtTokens{}, fgtKCError(res.StatusCode, b)
	}
	var t fgtTokens
	if json.Unmarshal(b, &t) != nil || t.Access == "" {
		return fgtTokens{}, "the token answer holds no access_token"
	}
	if t.Kind != "Bearer" {
		return fgtTokens{}, fmt.Sprintf("the token_type is %q, want Bearer", t.Kind)
	}
	return t, ""
}

func (r *fgtRun) clientToken(ctx context.Context, ev Evidence) error {
	client := fgtClientID(r.c.org)
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {client}, "scope": {fgtScope}}
	var t fgtTokens
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		var detail string
		t, detail = r.token(ctx, form)
		return detail == "", detail, nil
	}); err != nil {
		return fmt.Errorf("no client-credentials token from Keycloak for %s over mutual TLS: %w", client, err)
	}
	c, err := r.checkAT(t.Access)
	if err != nil {
		return err
	}
	// fingate reads the client from client_id, or from azp when client_id is absent, and
	// refuses a token whose two claims differ (rule T7).
	cid, _ := c["client_id"].(string)
	azp, _ := c["azp"].(string)
	if nonEmpty(cid, azp) != client || (azp != "" && azp != client) {
		return fmt.Errorf("the access token names client_id %q and azp %q, want %s", cid, azp, client)
	}
	if scope, _ := c["scope"].(string); !slices.Contains(strings.Fields(scope), fgtScope) {
		return fmt.Errorf("the access token has the scope %q, want it to contain %s", scope, fgtScope)
	}
	r.clientAT = t.Access
	ev["client"], ev["binding"] = client, "cnf x5t#S256 is the thumbprint of the client certificate"
	return nil
}

// checkAT holds an access token to the realm, the fingate audience and the certificate.
func (r *fgtRun) checkAT(at string) (map[string]any, error) {
	c, err := fgtClaims(at)
	if err != nil {
		return nil, fmt.Errorf("the access token: %v", err)
	}
	if s, _ := c["iss"].(string); s != r.issuer {
		return nil, fmt.Errorf("the access token names the issuer %q, want %q", s, r.issuer)
	}
	if aud := fgtAud(c["aud"]); !slices.Contains(aud, r.audience) {
		return nil, fmt.Errorf("the access token names the audience %q, want it to contain %q", aud, r.audience)
	}
	cnf, _ := c["cnf"].(map[string]any)
	x5t, _ := cnf["x5t#S256"].(string)
	if x5t == "" {
		return nil, errors.New("the access token carries no cnf x5t#S256: Keycloak did not bind it to the client certificate")
	}
	if x5t != r.thumb {
		return nil, fmt.Errorf("the access token has cnf x5t#S256 %q, want the thumbprint %q of the client certificate", x5t, r.thumb)
	}
	return c, nil
}

func fgtClaims(jws string) (map[string]any, error) {
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		return nil, errors.New("it is not a compact JWS")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("its payload is not base64url")
	}
	var c map[string]any
	if json.Unmarshal(b, &c) != nil || c == nil {
		return nil, errors.New("its payload is not a JSON object")
	}
	return c, nil
}

func fgtAud(v any) []string {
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

func (r *fgtRun) createConsent(ctx context.Context, ev Evidence) error {
	res, err := r.fingate(ctx, http.MethodPost, r.audience+fgtBase+fgtConsents, "Bearer "+r.clientAT, []byte(fgtConsentBody))
	if err != nil {
		return err
	}
	id, err := r.consentAnswer(res, http.StatusCreated, "AwaitingAuthorisation")
	if err != nil {
		return err
	}
	r.consent = id
	ev["consentId"] = id
	return nil
}

func (r *fgtRun) consentAnswer(res fgtResponse, status int, want string) (string, error) {
	if res.status != status {
		return "", fmt.Errorf("HTTP %d (want %d): %s", res.status, status, fgtHint(res.body))
	}
	if got := res.header.Get(fgtIIDHeader); got != res.iid {
		return "", fmt.Errorf("the answer echoes %s %q, want %q", fgtIIDHeader, got, res.iid)
	}
	var c struct {
		Data struct {
			ConsentID string `json:"ConsentId"`
			Status    string `json:"Status"`
		} `json:"Data"`
		Links struct {
			Self string `json:"Self"`
		} `json:"Links"`
	}
	if json.Unmarshal(res.body, &c) != nil {
		return "", fmt.Errorf("the consent answer is not JSON: %s", fgtHint(res.body))
	}
	id := c.Data.ConsentID
	if c.Data.Status != want {
		return "", fmt.Errorf("the consent has Status %q, want %s", c.Data.Status, want)
	}
	if !strings.HasPrefix(id, "aac-") {
		return "", fmt.Errorf("the consent has ConsentId %q, want an aac- identifier", id)
	}
	if self := r.audience + fgtBase + fgtConsents + "/" + id; c.Links.Self != self {
		return "", fmt.Errorf("the consent links Self %q, want %q", c.Links.Self, self)
	}
	return id, nil
}

func (r *fgtRun) userUp(ctx context.Context, ev Evidence) error {
	r.pass = fgtRandom(24)
	if err := r.kcadm(ctx, "user-up", fgtUser, fgtUserBody(fgtUser, r.pass)); err != nil {
		return err
	}
	ev["user"] = fgtUser
	return nil
}

// par pushes the authorisation request: PKCE S256, and the essential ID-token claim
// that names the consent.
func (r *fgtRun) par(ctx context.Context, ev Evidence) error {
	r.grant = fgtGrant{verifier: fgtRandom(32), nonce: fgtRandom(16), state: fgtRandom(16)}
	sum := sha256.Sum256([]byte(r.grant.verifier))
	claims, err := json.Marshal(map[string]any{"id_token": map[string]any{fgtIntent: map[string]any{"value": r.consent, "essential": true}}})
	if err != nil {
		return fmt.Errorf("encoding the claims request: %v", err)
	}
	form := url.Values{
		"client_id":             {fgtClientID(r.c.org)},
		"response_type":         {"code"},
		"redirect_uri":          {fgtRedirect},
		"scope":                 {"openid " + fgtScope},
		"state":                 {r.grant.state},
		"nonce":                 {r.grant.nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"claims":                {string(claims)},
	}
	res, b, err := r.post(ctx, r.parEP, form)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusCreated {
		return fmt.Errorf("the pushed authorisation request was refused: %s", fgtKCError(res.StatusCode, b))
	}
	var p struct {
		RequestURI string `json:"request_uri"`
	}
	if json.Unmarshal(b, &p) != nil || !strings.HasPrefix(p.RequestURI, fgtRequestURI) {
		return fmt.Errorf("the pushed authorisation request returned no request_uri starting %s", fgtRequestURI)
	}
	r.grant.requestURI = p.RequestURI
	ev["claims"] = "id_token." + fgtIntent + " essential, the consent " + r.consent
	return nil
}

// authorise signs the test customer in and authorises the account on the consent page.
func (r *fgtRun) authorise(ctx context.Context, ev Evidence) error {
	u := r.authEP + "?" + url.Values{"client_id": {fgtClientID(r.c.org)}, "request_uri": {r.grant.requestURI}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errors.New("the authorisation request could not be built")
	}
	page, at, cb, err := r.browse(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		return errors.New("the authorisation endpoint redirected to the callback without a login")
	}
	login, ok := fgtFindForm(page, "kc-form-login")
	if !ok {
		return fmt.Errorf("the authorisation endpoint shows no login form: %s", fgtHint(page))
	}
	vals := login.hidden
	vals.Set("username", fgtUser)
	vals.Set("password", r.pass)
	if page, at, cb, err = r.submit(ctx, at, login, vals); err != nil {
		return err
	}
	if cb != nil {
		return errors.New("the login redirected to the callback without the consent page")
	}
	consent, ok := fgtFindForm(page, "fapi-consent-form")
	if !ok {
		return fmt.Errorf("after the login the realm shows no consent form: %s", fgtHint(page))
	}
	if !slices.Contains(consent.choices["account"], fgtAccount) {
		return fmt.Errorf("the consent form offers the accounts %q, want it to offer %s", consent.choices["account"], fgtAccount)
	}
	vals = consent.hidden
	vals.Set("account", fgtAccount)
	vals.Set("decision", "authorise")
	if _, _, cb, err = r.submit(ctx, at, consent, vals); err != nil {
		return err
	}
	if cb == nil {
		return errors.New("the consent decision did not redirect to the callback")
	}
	q := cb.Query()
	switch {
	case q.Get("error") != "":
		return fmt.Errorf("the callback carries the error %q: %q", q.Get("error"), trunc(q.Get("error_description"), 200))
	case q.Get("state") != r.grant.state:
		return errors.New("the callback carries a state other than the one sent")
	case q.Get("iss") != "" && q.Get("iss") != r.issuer:
		return fmt.Errorf("the callback names the issuer %q, want %q", q.Get("iss"), r.issuer)
	case q.Get("code") == "":
		return errors.New("the callback carries no code")
	}
	r.grant.code = q.Get("code")
	ev["account"] = fgtAccount
	return nil
}

// browse sends a request and follows redirects on the host of the issuer; it stops at
// the callback, whose URL it returns instead of a page.
func (r *fgtRun) browse(ctx context.Context, req *http.Request) (page []byte, at, callback *url.URL, err error) {
	auth, err := url.Parse(r.issuer)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the issuer %q does not parse: %v", r.issuer, err)
	}
	for hops := 0; ; hops++ {
		res, b, err := r.send(req)
		if err != nil {
			return nil, nil, nil, err
		}
		if res.StatusCode < 300 || res.StatusCode > 399 {
			if res.StatusCode != http.StatusOK {
				return nil, nil, nil, fmt.Errorf("%s %s answered HTTP %d: %s", req.Method, fgtWhere(req.URL), res.StatusCode, fgtHint(b))
			}
			return b, req.URL, nil, nil
		}
		loc := res.Header.Get("Location")
		next, perr := req.URL.Parse(loc)
		if loc == "" || perr != nil {
			return nil, nil, nil, fmt.Errorf("%s %s redirected without a readable Location", req.Method, fgtWhere(req.URL))
		}
		if fgtWhere(next) == fgtRedirect {
			return nil, nil, next, nil
		}
		if next.Scheme != "https" || !strings.EqualFold(next.Host, auth.Host) {
			return nil, nil, nil, fmt.Errorf("%s %s redirected to %s, neither the realm nor the callback", req.Method, fgtWhere(req.URL), next.Scheme+"://"+next.Host)
		}
		if hops >= 5 {
			return nil, nil, nil, fmt.Errorf("%s %s redirected more than 5 times", req.Method, fgtWhere(req.URL))
		}
		if req, err = http.NewRequestWithContext(ctx, http.MethodGet, next.String(), nil); err != nil {
			return nil, nil, nil, errors.New("a redirect of the realm could not be followed")
		}
	}
}

func (r *fgtRun) submit(ctx context.Context, at *url.URL, f fgtForm, vals url.Values) ([]byte, *url.URL, *url.URL, error) {
	act, err := at.Parse(f.action)
	if err != nil || act.Scheme != "https" || !strings.EqualFold(act.Host, at.Host) || f.method != http.MethodPost {
		return nil, nil, nil, fmt.Errorf("the form %s does not post to the host of the realm", f.id)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, act.String(), strings.NewReader(vals.Encode()))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the form %s could not be submitted", f.id)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r.browse(ctx, req)
}

var (
	fgtFormRe  = regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	fgtAttrRe  = regexp.MustCompile(`(?is)([a-z_:-]+)\s*=\s*("([^"]*)"|'([^']*)')`)
	fgtInputRe = regexp.MustCompile(`(?is)<(input|button)\b([^>]*)>`)
	fgtTitleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

type fgtForm struct {
	id, action, method string
	hidden             url.Values
	choices            map[string][]string
}

func fgtAttrs(s string) map[string]string {
	m := map[string]string{}
	for _, a := range fgtAttrRe.FindAllStringSubmatch(s, -1) {
		v := a[3]
		if strings.HasPrefix(a[2], "'") {
			v = a[4]
		}
		m[strings.ToLower(a[1])] = html.UnescapeString(v)
	}
	return m
}

// fgtFindForm finds the form with the id; it keeps the hidden fields and the values
// offered by checkboxes and radio buttons.
func fgtFindForm(page []byte, id string) (fgtForm, bool) {
	for _, m := range fgtFormRe.FindAllSubmatch(page, -1) {
		a := fgtAttrs(string(m[1]))
		if a["id"] != id {
			continue
		}
		f := fgtForm{id: id, action: a["action"], method: strings.ToUpper(nonEmpty(a["method"], "GET")), hidden: url.Values{}, choices: map[string][]string{}}
		for _, in := range fgtInputRe.FindAllStringSubmatch(string(m[2]), -1) {
			ia := fgtAttrs(in[2])
			if ia["name"] == "" {
				continue
			}
			switch strings.ToLower(ia["type"]) {
			case "hidden":
				f.hidden.Add(ia["name"], ia["value"])
			case "checkbox", "radio":
				f.choices[ia["name"]] = append(f.choices[ia["name"]], ia["value"])
			}
		}
		return f, true
	}
	return fgtForm{}, false
}

// exchange trades the code for tokens and holds both to the consent.
func (r *fgtRun) exchange(ctx context.Context, ev Evidence) error {
	client := fgtClientID(r.c.org)
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {client},
		"code":          {r.grant.code},
		"redirect_uri":  {fgtRedirect},
		"code_verifier": {r.grant.verifier},
	}
	r.grant.code = ""
	t, detail := r.token(ctx, form)
	if detail != "" {
		return fmt.Errorf("the code exchange was refused: %s", detail)
	}
	idc, err := fgtClaims(t.IDT)
	if err != nil {
		return fmt.Errorf("the ID token: %v", err)
	}
	if s, _ := idc["nonce"].(string); s != r.grant.nonce {
		return errors.New("the ID token carries a nonce other than the one sent")
	}
	if s, _ := idc["iss"].(string); s != r.issuer {
		return fmt.Errorf("the ID token names the issuer %q, want %q", s, r.issuer)
	}
	if aud := fgtAud(idc["aud"]); !slices.Contains(aud, client) {
		return fmt.Errorf("the ID token names the audience %q, want it to contain %s", aud, client)
	}
	if s, _ := idc[fgtIntent].(string); s != r.consent {
		return fmt.Errorf("the ID token names %s %q, want the consent %q", fgtIntent, s, r.consent)
	}
	c, err := r.checkAT(t.Access)
	if err != nil {
		return err
	}
	if s, _ := c[fgtIntent].(string); s != r.consent {
		return fmt.Errorf("the access token names %s %q, want the consent %q", fgtIntent, s, r.consent)
	}
	r.userAT = t.Access
	ev[fgtIntent] = r.consent
	return nil
}

func (r *fgtRun) authorised(ctx context.Context, ev Evidence) error {
	res, err := r.fingate(ctx, http.MethodGet, r.audience+fgtBase+fgtConsents+"/"+r.consent, "Bearer "+r.clientAT, nil)
	if err != nil {
		return err
	}
	id, err := r.consentAnswer(res, http.StatusOK, "Authorised")
	if err != nil {
		return err
	}
	if id != r.consent {
		return fmt.Errorf("the answer names the consent %q, want %q", id, r.consent)
	}
	ev["status"] = "Authorised"
	return nil
}

// ais calls an account endpoint with the customer token and decodes the answer.
func (r *fgtRun) ais(ctx context.Context, u string, into any) error {
	res, err := r.fingate(ctx, http.MethodGet, u, "Bearer "+r.userAT, nil)
	if err != nil {
		return err
	}
	if res.status != http.StatusOK {
		return fmt.Errorf("GET %s answered HTTP %d (want 200): %s", strings.TrimPrefix(u, r.audience), res.status, fgtHint(res.body))
	}
	if got := res.header.Get(fgtIIDHeader); got != res.iid {
		return fmt.Errorf("GET %s echoes %s %q, want %q", strings.TrimPrefix(u, r.audience), fgtIIDHeader, got, res.iid)
	}
	if err := json.Unmarshal(res.body, into); err != nil {
		return fmt.Errorf("GET %s answered no JSON: %s", strings.TrimPrefix(u, r.audience), fgtHint(res.body))
	}
	return nil
}

type fgtAmount struct{ Amount, Currency string }

// fgtSame compares two decimal amounts by value.
func fgtSame(a, b string) bool {
	x, ok1 := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	return ok1 && ok2 && x.Cmp(y) == 0
}

// fgtAt compares a date-time with an instant.
func fgtAt(s string, want time.Time) bool {
	t, err := time.Parse(time.RFC3339, s)
	return err == nil && t.Equal(want)
}

func fgtField(what, field, got, want string) error {
	return fmt.Errorf("%s has %s %q, want %q", what, field, got, want)
}

func (r *fgtRun) accounts(ctx context.Context, ev Evidence) error {
	var doc struct {
		Data struct {
			Account []struct {
				AccountID       string `json:"AccountId"`
				Status          string
				Currency        string
				AccountCategory string
				AccountTypeCode string
				Nickname        string
				OpeningDate     string
				Account         []struct{ SchemeName, Identification, Name string }
			}
		}
	}
	if err := r.ais(ctx, r.audience+fgtBase+"/accounts", &doc); err != nil {
		return err
	}
	if n := len(doc.Data.Account); n != 1 {
		return fmt.Errorf("the accounts call returns %d accounts, want exactly %s, the one authorised", n, fgtAccount)
	}
	a := doc.Data.Account[0]
	for _, f := range [][3]string{
		{"AccountId", a.AccountID, fgtAccount}, {"Status", a.Status, "Enabled"}, {"Currency", a.Currency, "GBP"},
		{"AccountCategory", a.AccountCategory, "Personal"}, {"AccountTypeCode", a.AccountTypeCode, "CACC"}, {"Nickname", a.Nickname, "Everyday"},
	} {
		if f[1] != f[2] {
			return fgtField("the account", f[0], f[1], f[2])
		}
	}
	if !fgtAt(a.OpeningDate, time.Date(2019, 4, 1, 9, 0, 0, 0, time.UTC)) {
		return fgtField("the account", "OpeningDate", a.OpeningDate, "2019-04-01T09:00:00Z")
	}
	if len(a.Account) != 1 {
		return fmt.Errorf("the account lists %d account identifications, want exactly one", len(a.Account))
	}
	for _, f := range [][3]string{
		{"SchemeName", a.Account[0].SchemeName, "UK.OBIE.SortCodeAccountNumber"},
		{"Identification", a.Account[0].Identification, "00000110000001"},
		{"Name", a.Account[0].Name, "Alice Sample"},
	} {
		if f[1] != f[2] {
			return fgtField("the account identification", f[0], f[1], f[2])
		}
	}
	ev["account"] = fgtAccount + " CACC Everyday GBP"
	return nil
}

func (r *fgtRun) balances(ctx context.Context, ev Evidence) error {
	var doc struct {
		Data struct {
			Balance []struct {
				AccountID            string `json:"AccountId"`
				Type                 string
				CreditDebitIndicator string
				Amount               fgtAmount
			}
		}
	}
	if err := r.ais(ctx, r.audience+fgtBase+"/accounts/"+fgtAccount+"/balances", &doc); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, b := range doc.Data.Balance {
		what := "the balance " + b.Type
		switch {
		case b.Type != "CLBD" && b.Type != "ITAV":
			return fmt.Errorf("the balances list the type %q, want only CLBD and ITAV", b.Type)
		case seen[b.Type]:
			return fmt.Errorf("the balances list %s twice", b.Type)
		case b.AccountID != fgtAccount:
			return fgtField(what, "AccountId", b.AccountID, fgtAccount)
		case !fgtSame(b.Amount.Amount, "2443.20"):
			return fgtField(what, "Amount", b.Amount.Amount, "2443.20")
		case b.Amount.Currency != "GBP":
			return fgtField(what, "Currency", b.Amount.Currency, "GBP")
		case b.CreditDebitIndicator != "Credit":
			return fgtField(what, "CreditDebitIndicator", b.CreditDebitIndicator, "Credit")
		}
		seen[b.Type] = true
	}
	if !seen["CLBD"] || !seen["ITAV"] {
		return fmt.Errorf("the balances list %d entries, want exactly CLBD and ITAV", len(doc.Data.Balance))
	}
	ev["balances"] = "CLBD and ITAV 2443.20 GBP Credit"
	return nil
}

type fgtTx struct{ id, day, amount, indicator string }

// fgtTransactions are the sandbox transactions of acc-0001-01.
var fgtTransactions = []fgtTx{
	{"tx-0001-01-1", "2026-01-02", "2500.00", "Credit"},
	{"tx-0001-01-2", "2026-01-05", "750.00", "Debit"},
	{"tx-0001-01-3", "2026-01-09", "42.50", "Debit"},
	{"tx-0001-01-4", "2026-01-12", "64.30", "Debit"},
	{"tx-0001-01-5", "2026-01-15", "200.00", "Debit"},
}

func (r *fgtRun) transactions(ctx context.Context, ev Evidence) error {
	want := map[string]fgtTx{}
	for _, t := range fgtTransactions {
		want[t.id] = t
	}
	got := map[string]bool{}
	visited := map[string]bool{}
	u := r.audience + fgtBase + "/accounts/" + fgtAccount + "/transactions"
	pages := 0
	for u != "" {
		if pages++; pages > 20 {
			return errors.New("the transactions span more than 20 pages")
		}
		visited[u] = true
		var doc struct {
			Data struct {
				Transaction []struct {
					AccountID            string `json:"AccountId"`
					TransactionID        string `json:"TransactionId"`
					Status               string
					BookingDateTime      string
					CreditDebitIndicator string
					Amount               fgtAmount
				}
			}
			Links struct{ Next string }
		}
		if err := r.ais(ctx, u, &doc); err != nil {
			return err
		}
		for _, t := range doc.Data.Transaction {
			w, ok := want[t.TransactionID]
			what := "the transaction " + t.TransactionID
			day, _ := time.Parse(time.DateOnly, w.day)
			switch {
			case !ok:
				return fmt.Errorf("the transactions list %q, which is not a sandbox transaction of %s", t.TransactionID, fgtAccount)
			case got[t.TransactionID]:
				return fmt.Errorf("the transactions list %s twice", t.TransactionID)
			case t.AccountID != fgtAccount:
				return fgtField(what, "AccountId", t.AccountID, fgtAccount)
			case t.Status != "Booked":
				return fgtField(what, "Status", t.Status, "Booked")
			case !fgtAt(t.BookingDateTime, day.Add(8*time.Hour)):
				return fgtField(what, "BookingDateTime", t.BookingDateTime, w.day+"T08:00:00Z")
			case !fgtSame(t.Amount.Amount, w.amount):
				return fgtField(what, "Amount", t.Amount.Amount, w.amount)
			case t.Amount.Currency != "GBP":
				return fgtField(what, "Currency", t.Amount.Currency, "GBP")
			case t.CreditDebitIndicator != w.indicator:
				return fgtField(what, "CreditDebitIndicator", t.CreditDebitIndicator, w.indicator)
			}
			got[t.TransactionID] = true
		}
		u = ""
		if doc.Links.Next != "" {
			next, err := url.Parse(doc.Links.Next)
			if err != nil || next.Scheme != "https" || !strings.EqualFold(next.Host, r.host) {
				return fmt.Errorf("the transactions link Next %q is not on %s", doc.Links.Next, r.host)
			}
			if u = next.String(); visited[u] {
				return fmt.Errorf("the transactions link Next %q points back at a page already read", doc.Links.Next)
			}
		}
	}
	for _, t := range fgtTransactions {
		if !got[t.id] {
			return fmt.Errorf("the transactions lack %s, booked on %s", t.id, t.day)
		}
	}
	ev["transactions"] = fmt.Sprintf("%d transactions over %d pages", len(got), pages)
	return nil
}

// negatives is PRD-G06: a token that breaks one rule is refused, with its rule.
func (r *fgtRun) negatives(ctx context.Context, step fgtStep) {
	if !step("Keycloak publishes the discovery document of the realm", func(ev Evidence) error { return r.discovery(ctx, ev) }) {
		return
	}
	defer step("the signing key "+fgtKeyName+" is removed from the realm", func(Evidence) error {
		return r.kcadm(context.WithoutCancel(ctx), "key-down", fgtKeyName, nil)
	})
	if !step("a passive PS256 key made for this run is published in the JWKS of the realm", func(ev Evidence) error { return r.keyUp(ctx, ev) }) ||
		!step("fingate creates a consent with a token signed by that key (positive control)", func(ev Evidence) error { return r.control(ctx, ev) }) {
		return
	}
	for _, n := range r.negativeCases(time.Now().Truncate(time.Second)) {
		step(fmt.Sprintf("%s is refused with HTTP %d, rule %s", n.name, n.status, n.rule), func(ev Evidence) error { return r.refused(ctx, n, ev) })
	}
}

func (r *fgtRun) keyUp(ctx context.Context, ev Evidence) error {
	k, err := r.fx.newKey()
	if err != nil {
		return fmt.Errorf("generating the signing key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return fmt.Errorf("encoding the signing key: %v", err)
	}
	if err := r.kcadm(ctx, "key-up", fgtKeyName, fgtKeyBody(fgtKeyName, base64.StdEncoding.EncodeToString(der))); err != nil {
		return err
	}
	n := base64.RawURLEncoding.EncodeToString(k.N.Bytes())
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		res, b, err := r.get(ctx, r.jwksEP)
		if err != nil {
			return false, err.Error(), nil
		}
		var set struct {
			Keys []struct{ Kid, Kty, N string } `json:"keys"`
		}
		if res.StatusCode != http.StatusOK || json.Unmarshal(b, &set) != nil {
			return false, fmt.Sprintf("the JWKS answered HTTP %d: %s", res.StatusCode, fgtHint(b)), nil
		}
		for _, key := range set.Keys {
			if key.Kty == "RSA" && key.N == n && key.Kid != "" {
				r.kid = key.Kid
				return true, "", nil
			}
		}
		return false, fmt.Sprintf("the JWKS lists %d keys, none of them the key %s", len(set.Keys), fgtKeyName), nil
	}); err != nil {
		return fmt.Errorf("the key %s is not published: %w", fgtKeyName, err)
	}
	r.signer = k
	ev["kid"] = r.kid
	return nil
}

// claims are the claims of a client-credentials token that fingate accepts.
func (r *fgtRun) claims(now time.Time) map[string]any {
	return map[string]any{
		"iss":       r.issuer,
		"aud":       []string{r.audience},
		"exp":       now.Add(5 * time.Minute).Unix(),
		"iat":       now.Unix(),
		"jti":       fgtRandom(8),
		"client_id": fgtClientID(r.c.org),
		"azp":       fgtClientID(r.c.org),
		"scope":     fgtScope,
		"cnf":       map[string]any{"x5t#S256": r.thumb},
	}
}

func (r *fgtRun) control(ctx context.Context, ev Evidence) error {
	unknown := fmt.Sprintf("key %q is unknown", r.kid)
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		jws, err := fgtJWS("PS256", r.kid, r.signer, r.claims(time.Now()))
		if err != nil {
			return false, "", err
		}
		res, err := r.fingate(ctx, http.MethodPost, r.audience+fgtBase+fgtConsents, "Bearer "+jws, []byte(fgtConsentBody))
		if err != nil {
			return false, err.Error(), nil
		}
		if fgtRefusal(res, http.StatusUnauthorized, "T2", unknown) == nil {
			return false, "fingate does not know the key yet (rule T2)", nil
		}
		if _, err := r.consentAnswer(res, http.StatusCreated, "AwaitingAuthorisation"); err != nil {
			return false, "", err
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("fingate does not accept a token signed with the key %s of the realm: %w", r.kid, err)
	}
	ev["control"] = "HTTP 201 AwaitingAuthorisation"
	return nil
}

// fgtNegative is one token or call that breaks exactly one rule.
type fgtNegative struct {
	name   string
	status int
	rule   string
	msg    string
	// carry is how the token travels: Bearer, DPoP, query or none.
	carry string
	alg   string
	kid   string
	forge bool
	// malformed sends a present Bearer token of two dot-separated parts.
	malformed bool
	claims    func(c map[string]any)
	// get calls the accounts of the customer instead of creating a consent.
	get bool
}

func (r *fgtRun) negativeCases(now time.Time) []fgtNegative {
	expired := now.Add(-10 * time.Minute)
	other := sha256.Sum256([]byte("another certificate"))
	ghost := fgtGhostID(r.c.org)
	return []fgtNegative{
		{name: "a call without a token", status: 401, rule: "T1", msg: fgtCompact, carry: "none"},
		{name: "a token sent with the DPoP scheme", status: 401, rule: "T1", msg: fgtCompact, carry: "DPoP"},
		{name: "a token sent in the query", status: 401, rule: "T1", msg: fgtCompact, carry: "query"},
		{name: "a Bearer token that is not a compact JWS", status: 401, rule: "T1", msg: fgtCompact, malformed: true},
		{name: "a token signed with RS256", status: 401, rule: "T1", msg: `algorithm "RS256" is not allowed`, alg: "RS256"},
		{name: "an unsigned token (alg none)", status: 401, rule: "T1", msg: `algorithm "none" is not allowed`, alg: "none"},
		{name: "a token with a forged signature", status: 401, rule: "T2", msg: "the signature does not verify", forge: true},
		{name: "a token of a foreign issuer", status: 401, rule: "T3", msg: fmt.Sprintf("iss %q is not the issuer", fgtBadIss),
			claims: func(c map[string]any) { c["iss"] = fgtBadIss }},
		{name: "a token for a foreign audience", status: 401, rule: "T4", msg: fmt.Sprintf("aud %q does not contain %q", []string{fgtBadAud}, r.audience),
			claims: func(c map[string]any) { c["aud"] = []string{fgtBadAud} }},
		{name: "an expired token", status: 401, rule: "T5", msg: "the token expired at " + expired.UTC().Format(time.RFC3339),
			claims: func(c map[string]any) { c["exp"], c["iat"] = expired.Unix(), now.Add(-15*time.Minute).Unix() }},
		{name: "a token bound to another certificate", status: 401, rule: "T6", msg: "cnf x5t#S256 is not the thumbprint of the client certificate",
			claims: func(c map[string]any) {
				c["cnf"] = map[string]any{"x5t#S256": base64.RawURLEncoding.EncodeToString(other[:])}
			}},
		{name: "a token of an unknown client", status: 403, rule: "T7", msg: fmt.Sprintf("client %q is no partner application", ghost),
			claims: func(c map[string]any) { c["client_id"], c["azp"] = ghost, ghost }},
		{name: "a token without the scope accounts", status: 403, rule: "T8", msg: fmt.Sprintf("scope %q is missing", fgtScope),
			claims: func(c map[string]any) { c["scope"] = "openid" }},
		{name: "a consent claim on a client-credentials operation", status: 403, rule: "T10", msg: "a client-credentials operation was called with a consent claim",
			claims: func(c map[string]any) { c[fgtIntent] = fgtUnknownConsent }},
		{name: "a token naming an unknown consent", status: 403, rule: "T9", msg: fmt.Sprintf("consent %q does not exist", fgtUnknownConsent),
			claims: func(c map[string]any) { c[fgtIntent] = fgtUnknownConsent }, get: true},
		{name: "a token signed with an unknown key", status: 401, rule: "T2", msg: fmt.Sprintf("key %q is unknown", fgtUnknownKid), kid: fgtUnknownKid},
	}
}

func (r *fgtRun) refused(ctx context.Context, n fgtNegative, ev Evidence) error {
	c := r.claims(time.Now())
	if n.claims != nil {
		n.claims(c)
	}
	jws, err := fgtJWS(nonEmpty(n.alg, "PS256"), nonEmpty(n.kid, r.kid), r.signer, c)
	if err != nil {
		return err
	}
	if n.forge {
		jws = fgtForge(jws)
	}
	if n.malformed {
		jws = jws[:strings.LastIndexByte(jws, '.')]
	}
	method, u, body := http.MethodPost, r.audience+fgtBase+fgtConsents, []byte(fgtConsentBody)
	if n.get {
		method, u, body = http.MethodGet, r.audience+fgtBase+"/accounts", nil
	}
	auth := ""
	switch nonEmpty(n.carry, "Bearer") {
	case "Bearer", "DPoP":
		auth = nonEmpty(n.carry, "Bearer") + " " + jws
	case "query":
		u += "?" + url.Values{"access_token": {jws}}.Encode()
	}
	res, err := r.fingate(ctx, method, u, auth, body)
	if err != nil {
		return err
	}
	if err := fgtRefusal(res, n.status, n.rule, n.msg); err != nil {
		return err
	}
	ev["refusal"] = "rule " + n.rule + ": " + n.msg
	return nil
}

// fgtJWS signs claims as a compact JWS; alg none leaves the signature empty.
func fgtJWS(alg, kid string, key *rsa.PrivateKey, claims map[string]any) (string, error) {
	h, err := json.Marshal(map[string]any{"alg": alg, "kid": kid, "typ": "JWT"})
	if err != nil {
		return "", fmt.Errorf("encoding the header: %v", err)
	}
	p, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("encoding the claims: %v", err)
	}
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sum := sha256.Sum256([]byte(in))
	var sig []byte
	switch alg {
	case "PS256":
		sig, err = rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	case "none":
	default:
		return "", fmt.Errorf("the check cannot sign with %s", alg)
	}
	if err != nil {
		return "", fmt.Errorf("signing with %s: %v", alg, err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// fgtForge flips the last byte of the signature.
func fgtForge(jws string) string {
	i := strings.LastIndex(jws, ".")
	sig, err := base64.RawURLEncoding.DecodeString(jws[i+1:])
	if err != nil || len(sig) == 0 {
		return jws
	}
	sig[len(sig)-1] ^= 0xff
	return jws[:i+1] + base64.RawURLEncoding.EncodeToString(sig)
}

// fgtUserBody is the test customer NAME with its password, the body kcadm.sh reads on
// its standard input, so that the password is never on an argument list.
func fgtUserBody(name, pass string) []byte {
	b, _ := json.Marshal(map[string]any{
		"username": name, "email": name + "@acceptance.invalid", "emailVerified": true, "enabled": true,
		"firstName": "Gate", "lastName": "Check",
		"credentials": []map[string]any{{"type": "password", "value": pass, "temporary": false}},
	})
	return b
}

// fgtKeyBody is the passive PS256 key NAME from key, base64 PKCS#8 DER: it verifies
// tokens of the realm and signs none (config.active false). kcadm.sh reads it on its
// standard input, so that the key is never on an argument list; Keycloak makes the
// realm the parent of a component that names none.
func fgtKeyBody(name, key string) []byte {
	b, _ := json.Marshal(map[string]any{
		"name": name, "providerId": "rsa", "providerType": "org.keycloak.keys.KeyProvider",
		"config": map[string][]string{"priority": {"0"}, "enabled": {"true"}, "active": {"false"}, "algorithm": {"PS256"}, "privateKey": {key}},
	})
	return b
}

// fgtKCInput is the standard input of `sh -s` for kcadm.sh: the assignments, then
// fgtKCScript.
func fgtKCInput(realm, mode, name string, body []byte) string {
	return strings.Join([]string{
		"k=" + shellQuote(fgtKCAdm),
		"REALM=" + shellQuote(realm),
		"MODE=" + shellQuote(mode),
		"NAME=" + shellQuote(name),
		"BODY=" + shellQuote(string(body)),
		fgtKCScript,
	}, "\n")
}

// kcadm runs kcadm.sh in the Keycloak pod against the realm of the Organization; body,
// for the -up modes, goes to kcadm.sh on its standard input.
func (r *fgtRun) kcadm(ctx context.Context, mode, name string, body []byte) error {
	out, err := r.c.kubectl(r.region, ctx, strings.NewReader(fgtKCInput(r.realm, mode, name, body)), "-n", prdKCNamespace, "exec", "-i", prdKCPod, "-c", "keycloak", "--", "sh", "-s")
	if err != nil {
		return fmt.Errorf("kcadm.sh %s in %s/%s failed; its output is not shown because it may hold a credential", mode, prdKCNamespace, prdKCPod)
	}
	if parseProbe(out).one("done") != "yes" {
		return fmt.Errorf("kcadm.sh %s in %s/%s did not finish", mode, prdKCNamespace, prdKCPod)
	}
	return nil
}

type fgtResponse struct {
	status int
	header http.Header
	body   []byte
	iid    string
}

// fingate calls fingate with a fresh interaction id.
func (r *fgtRun) fingate(ctx context.Context, method, u, auth string, body []byte) (fgtResponse, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return fgtResponse{}, errors.New("a request to fingate could not be built")
	}
	iid := fgtUUID()
	req.Header.Set(fgtIIDHeader, iid)
	req.Header.Set("Accept", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, b, err := r.send(req)
	if err != nil {
		return fgtResponse{}, err
	}
	return fgtResponse{status: res.StatusCode, header: res.Header, body: b, iid: iid}, nil
}

func (r *fgtRun) get(ctx context.Context, u string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, errors.New("a request to the realm could not be built")
	}
	req.Header.Set("Accept", "application/json")
	return r.send(req)
}

func (r *fgtRun) post(ctx context.Context, u string, form url.Values) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, errors.New("a request to the realm could not be built")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return r.send(req)
}

// send never names the query of the URL, which may carry a token or a code.
func (r *fgtRun) send(req *http.Request) (*http.Response, []byte, error) {
	res, err := r.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, nil, fmt.Errorf("%s %s got no answer: %v", req.Method, fgtWhere(req.URL), err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the answer of %s %s: %v", req.Method, fgtWhere(req.URL), err)
	}
	return res, b, nil
}

func fgtWhere(u *url.URL) string { return u.Scheme + "://" + u.Host + u.Path }

// fgtRefusal holds an answer to a refusal of fingate: the status, one NARR error whose
// message names the rule, the echoed interaction id, and the challenge only on 401.
func fgtRefusal(res fgtResponse, status int, rule, msg string) error {
	want := "rule " + rule + ": " + msg
	if res.status != status {
		return fmt.Errorf("HTTP %d (want %d with %q): %s", res.status, status, want, fgtHint(res.body))
	}
	var e struct {
		Errors []struct{ ErrorCode, Message string }
	}
	if json.Unmarshal(res.body, &e) != nil {
		return fmt.Errorf("the HTTP %d answer is not a JSON error: %s", res.status, fgtHint(res.body))
	}
	if len(e.Errors) != 1 {
		return fmt.Errorf("the refusal lists %d errors, want exactly one", len(e.Errors))
	}
	if e.Errors[0].ErrorCode != "NARR" {
		return fmt.Errorf("the refusal has the ErrorCode %q, want NARR", e.Errors[0].ErrorCode)
	}
	if e.Errors[0].Message != want {
		return fmt.Errorf("the refusal says %q, want %q", e.Errors[0].Message, want)
	}
	if got := res.header.Get(fgtIIDHeader); got != res.iid {
		return fmt.Errorf("the refusal echoes %s %q, want %q", fgtIIDHeader, got, res.iid)
	}
	ch := res.header.Get("WWW-Authenticate")
	if status == http.StatusUnauthorized && ch != fgtChallenge {
		return fmt.Errorf("the HTTP 401 carries WWW-Authenticate %q, want %q", ch, fgtChallenge)
	}
	if status != http.StatusUnauthorized && ch != "" {
		return fmt.Errorf("the HTTP %d carries WWW-Authenticate %q, want none", status, ch)
	}
	return nil
}

// fgtHint describes a body in a few words: JSON shortened, a page by its title.
func fgtHint(b []byte) string {
	s := strings.TrimSpace(string(b))
	switch {
	case s == "":
		return "an empty body"
	case json.Valid(b):
		return trunc(s, 200)
	}
	if m := fgtTitleRe.FindStringSubmatch(s); m != nil {
		return fmt.Sprintf("a page titled %q", trunc(strings.TrimSpace(html.UnescapeString(m[1])), 80))
	}
	return fmt.Sprintf("a body of %d bytes", len(b))
}

// fgtKCError names only the error and its description of a Keycloak answer.
func fgtKCError(status int, b []byte) string {
	var e struct {
		Error string `json:"error"`
		Desc  string `json:"error_description"`
	}
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		return fmt.Sprintf("HTTP %d, not a JSON error", status)
	}
	return fmt.Sprintf("HTTP %d: error %q: %q", status, e.Error, trunc(e.Desc, 200))
}

func fgtRandom(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func fgtUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// fgtSignScript runs in an OpenBao server pod as `sh -s`, after the assignments path,
// jwt, role, csr, cn, uri and ttl. The service-account token reaches bao on its standard
// input. It names the client as the common name and the URI as the one alternative name,
// the way the registrar asks, and writes no file. It prints login=, result=, revoked=
// and the base64 answer.
const fgtSignScript = `token=$(printf '%s' "$jwt" | bao write -field=token auth/kubernetes/login role="$role" jwt=- 2>/dev/null) || token=""
if [ -z "$token" ]; then
	echo login=failed
	exit 0
fi
echo login=ok
export BAO_TOKEN="$token"
if out=$(bao write -format=json "$path" csr="$csr" common_name="$cn" uri_sans="$uri" exclude_cn_from_sans=true ttl="$ttl" 2>&1); then
	echo result=ok
	echo "sign=$(printf '%s' "$out" | base64 | tr -d '\n')"
else
	case "$out" in *"Code: 403"*) echo result=denied ;; *) echo result=error ;; esac
fi
if bao token revoke -self >/dev/null 2>&1; then echo revoked=yes; else echo revoked=no; fi
`

// fgtKCScript runs in the Keycloak pod as `sh -s`, after the assignments k, REALM, MODE,
// NAME and BODY. Each mode first removes every user (user-*) or component (key-*) named
// NAME; the -up modes then create it from BODY on the standard input of kcadm.sh. A
// lookup or a removal that fails stops the script with its status. It prints done=yes
// at the end. No secret is on an argument list: the admin password reaches the login in
// KC_CLI_PASSWORD, which kcadm.sh 26.3.3 reads when --password is not given.
const fgtKCScript = `set -eu
c=/tmp/gate-prd-fingate.kcadm.$$
trap 'rm -f "$c"' EXIT
p=$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")
KC_CLI_PASSWORD="$p" "$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" >/dev/null
kc() { "$k" "$@" --config "$c" -r "$REALM"; }
case "$MODE" in
user-up|user-down) what=users q=username ;;
key-up|key-down) what=components q=name ;;
*) exit 2 ;;
esac
ids=$(kc get "$what" -q "$q=$NAME" -q exact=true --fields id --format csv --noquotes)
for id in $ids; do kc delete "$what/$id"; done
case "$MODE" in *-up) printf '%s' "$BODY" | kc create "$what" -f - >/dev/null ;; esac
echo done=yes
`
