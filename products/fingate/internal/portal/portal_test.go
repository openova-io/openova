package portal

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar/registrartest"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

const profileDir = "../../profiles/rw-4.0.0"

var at = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func catalogue(t *testing.T) *Catalogue {
	t.Helper()
	p, err := profile.LoadDir(profileDir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCatalogue(p, os.DirFS(profileDir))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func apiOf(t *testing.T, c *Catalogue, name string) API {
	t.Helper()
	for _, a := range c.APIs {
		if a.API == name {
			return a
		}
	}
	t.Fatalf("the catalogue holds no document %q", name)
	return API{}
}

func opOf(t *testing.T, a API, id string) Operation {
	t.Helper()
	for _, o := range a.Operations {
		if o.ID == id {
			return o
		}
	}
	t.Fatalf("document %q holds no operation %q", a.API, id)
	return Operation{}
}

func TestCatalogueShowsWhatTheDocumentsHold(t *testing.T) {
	c := catalogue(t)
	if c.Profile != "rw-4.0.0" {
		t.Fatalf("profile = %q, want rw-4.0.0", c.Profile)
	}
	var names []string
	for _, a := range c.APIs {
		names = append(names, a.API)
	}
	want := []string{"account-info", "payment-initiation", "vrp", "confirmation-funds", "events", "event-notifications"}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("documents = %v, want %v", names, want)
	}

	pisp := apiOf(t, c, "payment-initiation")
	if pisp.Server != "/open-banking/v4.0/pisp" || pisp.Family != "payments" || !pisp.Released {
		t.Fatalf("payment-initiation = server %q family %q released %v", pisp.Server, pisp.Family, pisp.Released)
	}
	op := opOf(t, pisp, "CreateDomesticPaymentConsents")
	if op.Method != "POST" || op.Path != "/domestic-payment-consents" || !op.Signed || !op.Offered {
		t.Fatalf("CreateDomesticPaymentConsents = %+v", op)
	}
	international := 0
	for _, o := range pisp.Operations {
		if strings.HasPrefix(o.Path, "/international-") || strings.HasPrefix(o.Path, "/file-payment") {
			international++
			if o.Offered {
				t.Errorf("%s %s lies under a notOffered prefix but is offered", o.Method, o.Path)
			}
		}
	}
	if international == 0 {
		t.Fatal("payment-initiation holds no international or file operation: the notOffered rule is not exercised")
	}
	for i := 1; i < len(pisp.Operations); i++ {
		x, y := pisp.Operations[i-1], pisp.Operations[i]
		if x.Path > y.Path || (x.Path == y.Path && x.Method > y.Method) {
			t.Fatalf("operations are not sorted by path and method: %s %s before %s %s", x.Method, x.Path, y.Method, y.Path)
		}
	}

	ai := apiOf(t, c, "account-info")
	if ai.Family != "accounts" || !ai.Released || ai.Server != "/open-banking/v4.0/aisp" {
		t.Fatalf("account-info = family %q released %v server %q", ai.Family, ai.Released, ai.Server)
	}
	if got := opOf(t, ai, "GetAccounts"); got.Method != "GET" || got.Path != "/accounts" || got.Signed || !got.Offered {
		t.Fatalf("GetAccounts = %+v", got)
	}

	en := apiOf(t, c, "event-notifications")
	if en.Family != "" || en.Released || len(en.Operations) == 0 {
		t.Fatalf("event-notifications = family %q released %v, %d operations", en.Family, en.Released, len(en.Operations))
	}
	for _, o := range en.Operations {
		if o.Offered {
			t.Errorf("event-notifications %s %s is offered, but the bank calls it", o.Method, o.Path)
		}
	}
}

func TestSampleIsBuiltFromTheDocument(t *testing.T) {
	c := catalogue(t)
	s, ok := c.Sample("payment-initiation", "CreateDomesticPaymentConsents")
	if !ok {
		t.Fatal("no sample of CreateDomesticPaymentConsents")
	}
	if s.Method != "POST" || s.Path != "/open-banking/v4.0/pisp/domestic-payment-consents" {
		t.Fatalf("sample = %s %s", s.Method, s.Path)
	}
	for name, value := range map[string]string{
		"Authorization":     "Bearer <access token>",
		"x-idempotency-key": "<a key unique to this request>",
		"x-jws-signature":   "<the detached JWS of the body>",
		"Content-Type":      "application/json",
	} {
		if s.Headers[name] != value {
			t.Errorf("header %s = %q, want %q", name, s.Headers[name], value)
		}
	}
	if _, ok := s.Headers["x-fapi-auth-date"]; ok {
		t.Error("the sample carries the optional header x-fapi-auth-date")
	}
	raw, err := json.Marshal(s.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Data struct {
			Initiation map[string]any
		}
		Risk map[string]any
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	for _, field := range []string{"InstructionIdentification", "EndToEndIdentification"} {
		if v, ok := body.Data.Initiation[field]; !ok || v != "" {
			t.Errorf("Data.Initiation.%s = %v (present %v), want an empty string", field, v, ok)
		}
	}
	if _, ok := body.Data.Initiation["CreditorAccount"].(map[string]any); !ok {
		t.Errorf("Data.Initiation.CreditorAccount = %v, want an object", body.Data.Initiation["CreditorAccount"])
	}
	if body.Risk == nil {
		t.Errorf("the body has no Risk object: %s", raw)
	}

	if get, ok := c.Sample("account-info", "GetAccounts"); !ok || get.Method != "GET" || get.Body != nil ||
		get.Path != "/open-banking/v4.0/aisp/accounts" || get.Headers["Authorization"] != "Bearer <access token>" {
		t.Fatalf("GetAccounts sample = %+v (found %v)", get, ok)
	}
	if _, ok := c.Sample("account-info", "CreateDomesticPaymentConsents"); ok {
		t.Fatal("a sample is found under the wrong document")
	}
}

const skeletonDoc = `openapi: 3.0.1
info: {title: Small, version: 1.0.0}
servers: [{url: /base/}]
paths:
  /items:
    parameters: []
    post:
      operationId: CreateItem
      parameters:
        - {name: page, in: query, required: true}
        - {name: limit, in: query}
        - {name: x-trace, in: header, required: true}
      requestBody:
        content:
          application/json:
            schema: {$ref: '#/components/schemas/Item'}
components:
  schemas:
    Item:
      allOf:
        - {type: object, required: [Kind], properties: {Kind: {type: string, enum: [Big, Small]}}}
        - type: object
          required: [Count, Tags, Ok, Choice, Free]
          properties:
            Count: {type: integer}
            Tags: {type: array, items: {type: string}}
            Ok: {type: boolean}
            Choice: {oneOf: [{type: number}, {type: string}]}
            Free: {anyOf: [{type: string}]}
            Loop: {$ref: '#/components/schemas/Item'}
`

func TestSkeletonFollowsTheSchema(t *testing.T) {
	p := &profile.Profile{ID: "small", Documents: []profile.Document{{API: "account-info", File: "a.yaml"}}}
	c, err := NewCatalogue(p, fstest.MapFS{"a.yaml": {Data: []byte(skeletonDoc)}})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := c.Sample("account-info", "CreateItem")
	if !ok {
		t.Fatal("no sample of CreateItem")
	}
	if s.Path != "/base/items?page=<page>" || s.Headers["x-trace"] != "<x-trace>" || len(s.Headers) != 2 {
		t.Fatalf("sample = %s, headers %v", s.Path, s.Headers)
	}
	raw, _ := json.Marshal(s.Body)
	if want := `{"Choice":0,"Count":0,"Free":"","Kind":"Big","Ok":false,"Tags":[""]}`; string(raw) != want {
		t.Fatalf("body = %s, want %s", raw, want)
	}
}

func TestCatalogueRefusesUnreadableDocuments(t *testing.T) {
	p := &profile.Profile{ID: "small", Documents: []profile.Document{{API: "account-info", File: "a.yaml"}}}
	for name, files := range map[string]fstest.MapFS{
		"missing":      {},
		"no server":    {"a.yaml": {Data: []byte("paths: {/x: {get: {operationId: x}}}\n")}},
		"two servers":  {"a.yaml": {Data: []byte("servers: [{url: /a}, {url: /b}]\n")}},
		"no operation": {"a.yaml": {Data: []byte("servers: [{url: /a}]\npaths: {/x: {get: {summary: s}}}\n")}},
		"not yaml":     {"a.yaml": {Data: []byte("servers: [\n")}},
	} {
		if _, err := NewCatalogue(p, files); err == nil || !strings.HasPrefix(err.Error(), "portal: ") {
			t.Errorf("%s: err = %v, want a portal error", name, err)
		}
	}
}

// csr is a certificate request signed by its own key, with the empty subject the registrar asks for.
func csr(t *testing.T) string {
	t.Helper()
	return registrartest.CSR(t, registrartest.P256(t), &x509.CertificateRequest{})
}

// privateKey is a PEM private key block, the one thing a developer must never paste.
func privateKey(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(registrartest.P256(t))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// certificate is a self-signed certificate that expires at notAfter, and its DER.
func certificate(t *testing.T, notAfter time.Time) (string, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "acme.payroll"},
		NotBefore: notAfter.Add(-90 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), der
}

func good(t *testing.T) Submission {
	t.Helper()
	return Submission{PartnerID: " acme ", LegalName: " Acme Payroll LLC ", Contacts: []string{"dev@acme.example"},
		Application: Application{ID: "payroll", ClientAuth: "tls_client_auth",
			RedirectURIs: []string{"https://acme.example/callback"}, Products: []string{"accounts"},
			CertificateRequest: "\n" + csr(t)}}
}

func TestCheckPassesAWellFormedSubmission(t *testing.T) {
	s := good(t)
	s.Application.Certificates = []definitions.Certificate{{SHA256: "forged", NotAfter: "2099-01-01"}}
	if broken := s.Check(at); len(broken) != 0 {
		t.Fatalf("broken = %q, want none", broken)
	}
	if s.PartnerID != "acme" || s.LegalName != "Acme Payroll LLC" || s.ClientID() != "acme.payroll" {
		t.Fatalf("not normalised: partner %q legal name %q client %q", s.PartnerID, s.LegalName, s.ClientID())
	}
	if s.Application.Certificates != nil || !strings.HasPrefix(s.Application.CertificateRequest, "-----BEGIN CERTIFICATE REQUEST-----") {
		t.Fatalf("certificate request = %q, certificates %v", s.Application.CertificateRequest, s.Application.Certificates)
	}

	pemText, der := certificate(t, at.Add(365*24*time.Hour))
	s = good(t)
	s.Application.CertificateRequest = ""
	s.Application.Certificate = pemText
	if broken := s.Check(at); len(broken) != 0 {
		t.Fatalf("with a certificate: broken = %q, want none", broken)
	}
	want := []definitions.Certificate{{SHA256: token.Thumbprint(der), NotAfter: "2027-12-01"}}
	if !slices.Equal(s.Application.Certificates, want) {
		t.Fatalf("certificates = %v, want %v", s.Application.Certificates, want)
	}

	s = good(t)
	s.Contacts, s.Application.RedirectURIs, s.Application.Products = nil, nil, nil
	s.Check(at)
	if s.Contacts == nil || s.Application.RedirectURIs == nil || s.Application.Products == nil {
		t.Fatal("Check leaves a list nil: the stored form would carry null")
	}
}

func TestCheckNamesEveryBrokenRule(t *testing.T) {
	expired, _ := certificate(t, at.Add(-24*time.Hour))
	other, _ := certificate(t, at.Add(24*time.Hour))
	tampered := []byte(csr(t))
	block, _ := pem.Decode(tampered)
	block.Bytes[len(block.Bytes)-1] ^= 0xff
	tamperedCSR := string(pem.EncodeToMemory(block))
	for name, c := range map[string]struct {
		edit func(*Submission)
		want []string
	}{
		"neither": {func(s *Submission) { s.Application.CertificateRequest = "" },
			[]string{"give a certificate request or a certificate"}},
		"both": {func(s *Submission) { s.Application.Certificate = other },
			[]string{"give a certificate request or a certificate, not both"}},
		"certificate as request": {func(s *Submission) { s.Application.CertificateRequest = other },
			[]string{"the certificate request is refused: the request is not one PEM certificate request"}},
		"request as certificate": {func(s *Submission) {
			s.Application.Certificate, s.Application.CertificateRequest = s.Application.CertificateRequest, ""
		}, []string{"the certificate is not a PEM CERTIFICATE block"}},
		"expired": {func(s *Submission) { s.Application.CertificateRequest, s.Application.Certificate = "", expired },
			[]string{"the certificate expired on 2026-11-30"}},
		"unreadable request": {func(s *Submission) {
			s.Application.CertificateRequest = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: []byte{1, 2}}))
		}, []string{"the certificate request is refused: the certificate request does not parse: "}},
		"unreadable certificate": {func(s *Submission) {
			s.Application.CertificateRequest = ""
			s.Application.Certificate = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2}}))
		}, []string{"the certificate cannot be read: "}},
		"forged request": {func(s *Submission) { s.Application.CertificateRequest = tamperedCSR },
			[]string{"the certificate request is refused: the certificate request's signature does not verify: "}},
		"request with its key": {func(s *Submission) { s.Application.CertificateRequest += privateKey(t) },
			[]string{"the certificate request is refused: the request holds a private key"}},
		"two requests": {func(s *Submission) { s.Application.CertificateRequest += csr(t) },
			[]string{"the certificate request is refused: the request holds more than one PEM block"}},
		"named request": {func(s *Submission) {
			s.Application.CertificateRequest = registrartest.CSR(t, registrartest.P256(t), &x509.CertificateRequest{Subject: pkix.Name{CommonName: "acme.payroll"}})
		}, []string{"the certificate request is refused: the request carries a name"}},
		"certificate with its key": {func(s *Submission) {
			s.Application.CertificateRequest, s.Application.Certificate = "", other+privateKey(t)
		}, []string{"the certificate holds a private key"}},
		"two certificates": {func(s *Submission) { s.Application.CertificateRequest, s.Application.Certificate = "", other+expired },
			[]string{"the certificate holds more than one PEM block"}},
		"portal rules": {func(s *Submission) {
			s.Contacts, s.Application.Products = nil, nil
			s.Application.ClientAuth = "private_key_jwt"
		}, []string{"give at least one contact e-mail address", "choose at least one product",
			"private_key_jwt is not offered yet: the bank registers a client only with mutual TLS (tls_client_auth)"}},
		"definitions rules": {func(s *Submission) {
			s.PartnerID, s.LegalName, s.Contacts = "Acme!", "", []string{"nobody"}
			s.Application.ID, s.Application.ClientAuth = "pay roll", "basic"
			s.Application.RedirectURIs = []string{"http://acme.example/cb"}
			s.Application.Webhook = "ftp://acme.example/hook"
			s.Application.Products = []string{"loans"}
		}, []string{
			`partner: id "Acme!" does not match `,
			"partner: legalName must have 1 to 200 characters",
			`partner: contact "nobody" is not an e-mail address`,
			`application: id "pay roll" does not match `,
			`application: clientAuth "basic" is not one of tls_client_auth, private_key_jwt`,
			`application: redirect address "http://acme.example/cb" does not start with https://`,
			`application: webhook "ftp://acme.example/hook" does not start with https://`,
			`application.products: "loans" is not a released family (accounts, payments, funds-confirmation, vrp, events)`,
		}},
		"no redirect address": {func(s *Submission) { s.Application.RedirectURIs = nil },
			[]string{"application: redirectUris is empty"}},
	} {
		s := good(t)
		c.edit(&s)
		broken := s.Check(at)
		if len(broken) != len(c.want) {
			t.Errorf("%s: broken = %q, want %d sentence(s) %q", name, broken, len(c.want), c.want)
			continue
		}
		for i, w := range c.want {
			if !strings.HasPrefix(broken[i], w) {
				t.Errorf("%s: sentence %d = %q, want it to start with %q", name, i, broken[i], w)
			}
			if strings.Contains(broken[i], "partners[") || strings.Contains(broken[i], "definitions:") {
				t.Errorf("%s: sentence %q names the synthetic document", name, broken[i])
			}
		}
	}
}

// bearer is a compact token whose payload holds the given realm roles. The fake verifier
// accepts it; only the payload is read by the portal.
func bearer(roles ...string) string {
	payload, _ := json.Marshal(map[string]any{"sub": "user-1", "realm_access": map[string]any{"roles": roles}})
	return "eyJhbGciOiJQUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
}

type verifier struct {
	claims token.Claims
	err    error
	seen   []string
}

func (v *verifier) Verify(_ context.Context, compact string) (token.Claims, error) {
	v.seen = append(v.seen, compact)
	return v.claims, v.err
}

type requests struct {
	by      []string
	created []Submission
	list    []Request
	err     error
}

func (r *requests) Create(_ context.Context, by string, s Submission) (Request, error) {
	if r.err != nil {
		return Request{}, r.err
	}
	r.by, r.created = append(r.by, by), append(r.created, s)
	return Request{ID: 41, PartnerID: s.PartnerID, LegalName: s.LegalName, State: "submitted", CreatedAt: at}, nil
}

func (r *requests) Mine(_ context.Context, by string) ([]Request, error) {
	r.by = append(r.by, by)
	return r.list, r.err
}

type portal struct {
	t        *testing.T
	verifier *verifier
	requests *requests
	handler  http.Handler
}

func newPortal(t *testing.T) *portal {
	t.Helper()
	p := &portal{t: t, verifier: &verifier{claims: token.Claims{Subject: "user-1"}}, requests: &requests{}}
	p.handler = Handler(Config{Catalogue: catalogue(t), Requests: p.requests, Verifier: p.verifier,
		Issuer: "https://sso.example/realms/open-banking", ClientID: "fingate-portal",
		TrialURL: "https://trial.example:8443/base", Now: func() time.Time { return at },
		UI: fstest.MapFS{"index.html": {Data: []byte("<h1>Open banking developer portal</h1>")}}})
	return p
}

// call sends one request and returns the status, the headers and the body.
func (p *portal) call(method, path, auth string, body io.Reader) (int, http.Header, []byte) {
	p.t.Helper()
	r := httptest.NewRequest(method, path, body)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, r)
	return w.Code, w.Header(), w.Body.Bytes()
}

func sentence(t *testing.T, body []byte) string {
	t.Helper()
	var v struct{ Error string }
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	return v.Error
}

func TestSignInIsRequired(t *testing.T) {
	p := newPortal(t)
	code, h, body := p.call("GET", "/portal/v1/catalogue", "", nil)
	if code != 401 || h.Get("WWW-Authenticate") != "Bearer" || sentence(t, body) != "sign in: the request carries no bearer token" {
		t.Fatalf("no token: %d %q %s", code, h.Get("WWW-Authenticate"), body)
	}
	if len(p.verifier.seen) != 0 {
		t.Fatal("the verifier was asked without a token")
	}

	p.verifier.err = errors.New("token: the signature does not verify")
	code, h, body = p.call("GET", "/portal/v1/requests", "Bearer "+bearer(Role), nil)
	if code != 401 || h.Get("WWW-Authenticate") != `Bearer error="invalid_token"` ||
		sentence(t, body) != "the token is not accepted: token: the signature does not verify" {
		t.Fatalf("rejected token: %d %q %s", code, h.Get("WWW-Authenticate"), body)
	}

	p.verifier.err, p.verifier.claims = nil, token.Claims{}
	if code, _, body := p.call("GET", "/portal/v1/requests", "Bearer "+bearer(Role), nil); code != 401 ||
		sentence(t, body) != "the token names no subject" {
		t.Fatalf("no subject: %d %s", code, body)
	}

	p.verifier.claims = token.Claims{Subject: "user-1"}
	for _, compact := range []string{bearer("offline_access", "partner-admin"), "a.b", "a.!!.c", "a." +
		base64.RawURLEncoding.EncodeToString([]byte("[1]")) + ".c"} {
		if code, _, body := p.call("GET", "/portal/v1/requests", "Bearer "+compact, nil); code != 403 ||
			sentence(t, body) != "the user does not hold the realm role partner-developer" {
			t.Errorf("token %q: %d %s", compact, code, body)
		}
	}
	if len(p.requests.by) != 0 {
		t.Fatalf("the store was read for a refused user: %v", p.requests.by)
	}
	if code, _, _ := p.call("GET", "/portal/v1/catalogue", "Bearer "+bearer("offline_access", Role), nil); code != 200 {
		t.Fatalf("a developer gets %d for the catalogue", code)
	}
}

func TestConfigIsPublic(t *testing.T) {
	p := newPortal(t)
	code, h, body := p.call("GET", "/portal/v1/config", "", nil)
	want := `{"clientId":"fingate-portal","issuer":"https://sso.example/realms/open-banking","trialUrl":"https://trial.example:8443/base"}`
	if code != 200 || strings.TrimSpace(string(body)) != want || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("config: %d %s %v", code, body, h)
	}
}

func TestCatalogueAndSampleRoutes(t *testing.T) {
	p := newPortal(t)
	auth := "Bearer " + bearer(Role)
	code, _, body := p.call("GET", "/portal/v1/catalogue", auth, nil)
	var c Catalogue
	if err := json.Unmarshal(body, &c); code != 200 || err != nil || c.Profile != "rw-4.0.0" || len(c.APIs) != 6 {
		t.Fatalf("catalogue: %d %v profile %q, %d documents", code, err, c.Profile, len(c.APIs))
	}
	code, _, body = p.call("GET", "/portal/v1/trial/payment-initiation/CreateDomesticPaymentConsents", auth, nil)
	var s Sample
	if err := json.Unmarshal(body, &s); code != 200 || err != nil || s.Path != "/open-banking/v4.0/pisp/domestic-payment-consents" {
		t.Fatalf("sample: %d %v %s", code, err, body)
	}
	code, _, body = p.call("GET", "/portal/v1/trial/account-info/Nothing", auth, nil)
	if code != 404 || sentence(t, body) != `the documents hold no operation "Nothing" in "account-info"` {
		t.Fatalf("unknown operation: %d %s", code, body)
	}
	code, _, body = p.call("GET", "/portal/v1/partners", auth, nil)
	if code != 404 || sentence(t, body) != "the portal has no such route" {
		t.Fatalf("unknown route: %d %s", code, body)
	}
}

func form(t *testing.T, s Submission) io.Reader {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func TestSubmitStoresOneRequest(t *testing.T) {
	p := newPortal(t)
	auth := "Bearer " + bearer(Role)
	code, _, body := p.call("POST", "/portal/v1/requests", auth, form(t, good(t)))
	var r Request
	if err := json.Unmarshal(body, &r); code != 201 || err != nil || r.ID != 41 || r.State != "submitted" {
		t.Fatalf("submit: %d %v %s", code, err, body)
	}
	if len(p.requests.created) != 1 || p.requests.by[0] != "user-1" || p.requests.created[0].PartnerID != "acme" ||
		p.requests.created[0].Application.ClientAuth != "tls_client_auth" {
		t.Fatalf("stored %d request(s) by %v: %+v", len(p.requests.created), p.requests.by, p.requests.created)
	}

	bad := good(t)
	bad.Contacts = nil
	bad.Application.Products = []string{"loans"}
	code, _, body = p.call("POST", "/portal/v1/requests", auth, form(t, bad))
	var refused struct {
		Error  string
		Errors []string
	}
	if err := json.Unmarshal(body, &refused); code != 422 || err != nil || refused.Error != "the request breaks 2 rule(s)" ||
		len(refused.Errors) != 2 || refused.Errors[0] != "give at least one contact e-mail address" {
		t.Fatalf("broken form: %d %v %s", code, err, body)
	}

	// A request pasted with its private key is refused and never stored, so no read returns the key.
	keyed := good(t)
	keyed.Application.CertificateRequest += privateKey(t)
	code, _, body = p.call("POST", "/portal/v1/requests", auth, form(t, keyed))
	if code != 422 || strings.Contains(string(body), "PRIVATE KEY") ||
		!strings.Contains(string(body), "the certificate request is refused: the request holds a private key") {
		t.Fatalf("request with its key: %d %s", code, body)
	}

	// Mutual TLS is the only way offered: a request for private_key_jwt is refused with a sentence
	// that says so, and a key-set address is no field of the form at all.
	jwt := good(t)
	jwt.Application.ClientAuth = "private_key_jwt"
	code, _, body = p.call("POST", "/portal/v1/requests", auth, form(t, jwt))
	if code != 422 || !strings.Contains(string(body), "private_key_jwt is not offered yet") {
		t.Fatalf("private_key_jwt: %d %s", code, body)
	}
	code, _, body = p.call("POST", "/portal/v1/requests", auth,
		strings.NewReader(`{"partnerId":"acme","application":{"clientAuth":"private_key_jwt","jwksUri":"https://acme.example/jwks"}}`))
	if code != 400 || sentence(t, body) != `the request is not a readable form: json: unknown field "jwksUri"` {
		t.Fatalf("key-set address: %d %s", code, body)
	}

	for name, c := range map[string]struct {
		body string
		code int
		want string
	}{
		"unknown field": {`{"partnerId":"acme","state":"approved"}`, 400, `the request is not a readable form: json: unknown field "state"`},
		"two forms":     {`{"partnerId":"acme"} {"partnerId":"acme"}`, 400, "the request holds more than one form"},
		"not json":      {`partnerId=acme`, 400, "the request is not a readable form: "},
		"too large":     {`{"legalName":"` + strings.Repeat("a", MaxBody) + `"}`, 413, "the request is larger than 65536 bytes"},
	} {
		code, _, body := p.call("POST", "/portal/v1/requests", auth, strings.NewReader(c.body))
		if code != c.code || !strings.HasPrefix(sentence(t, body), c.want) {
			t.Errorf("%s: %d %s, want %d %q", name, code, body, c.code, c.want)
		}
	}
	if len(p.requests.created) != 1 {
		t.Fatalf("a refused form was stored: %d requests", len(p.requests.created))
	}

	p.requests.err = errors.New("connection refused")
	code, _, body = p.call("POST", "/portal/v1/requests", auth, form(t, good(t)))
	if code != 503 || sentence(t, body) != "the request cannot be stored now; try again shortly" {
		t.Fatalf("store down: %d %s", code, body)
	}
}

func TestMyRequests(t *testing.T) {
	p := newPortal(t)
	auth := "Bearer " + bearer(Role)
	code, _, body := p.call("GET", "/portal/v1/requests", auth, nil)
	if code != 200 || strings.TrimSpace(string(body)) != `{"requests":[]}` || p.requests.by[0] != "user-1" {
		t.Fatalf("no requests: %d %s by %v", code, body, p.requests.by)
	}
	p.requests.list = []Request{{ID: 3, PartnerID: "acme", State: "approved", Application: json.RawMessage(`{}`),
		Registrar: &Registration{ClientID: "acme.payroll", Client: "ready"}}}
	code, _, body = p.call("GET", "/portal/v1/requests", auth, nil)
	if code != 200 || !strings.Contains(string(body), `"registrar":{"clientId":"acme.payroll","client":"ready"`) {
		t.Fatalf("approved request: %d %s", code, body)
	}
	p.requests.err = errors.New("connection refused")
	code, _, body = p.call("GET", "/portal/v1/requests", auth, nil)
	if code != 503 || sentence(t, body) != "the requests cannot be read now; try again shortly" {
		t.Fatalf("store down: %d %s", code, body)
	}
}

func TestScreens(t *testing.T) {
	p := newPortal(t)
	code, h, body := p.call("GET", "/", "", nil)
	if code != 200 || !strings.Contains(string(body), "Open banking developer portal") {
		t.Fatalf("screens: %d %s", code, body)
	}
	csp := "default-src 'self'; connect-src 'self' https://sso.example https://trial.example:8443; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	if h.Get("Content-Security-Policy") != csp || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", h)
	}
	code, h, body = p.call("POST", "/", "", nil)
	if code != 405 || h.Get("Allow") != "GET, HEAD" || sentence(t, body) != "the screens are read with GET" {
		t.Fatalf("post: %d %v %s", code, h, body)
	}

	none := Handler(Config{Catalogue: catalogue(t), Requests: &requests{}, Verifier: &verifier{}})
	w := httptest.NewRecorder()
	none.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 404 {
		t.Fatalf("without screens / = %d, want 404", w.Code)
	}
}
