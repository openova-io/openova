package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

// planSpec is one plan of PRD-040: a client authentication and a profile of the suite.
type planSpec struct {
	Name    string
	Alias   string
	Auth    string // the suite's client_auth_type
	Profile string // the suite's fapi_profile
}

var planSpecs = []planSpec{
	{"p2-pkjwt", "fingate-pkjwt", "private_key_jwt", "plain_fapi"},
	{"p2-mtls", "fingate-mtls", "mtls", "plain_fapi"},
	{"p3-pkjwt", "fingate-pkjwt", "private_key_jwt", "openbanking_uk"},
	{"p3-mtls", "fingate-mtls", "mtls", "openbanking_uk"},
}

// plan is a plan file of setup: what run gives the suite to create the plan.
type plan struct {
	Name    string            `json:"name"`
	Variant map[string]string `json:"variant"`
	Config  map[string]any    `json:"config"`
}

// clientRow is a row register writes into the registrar's table.
type clientRow struct {
	ClientID      string   `json:"clientId"`
	PartnerID     string   `json:"partnerId"`
	ApplicationID string   `json:"applicationId"`
	RedirectURIs  []string `json:"redirectUris"`
	Thumbprint    string   `json:"thumbprint"`
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func b64(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.Bytes()) }

// jwk returns the public and the private JSON web key of a signing key.
func jwk(kid string, k *rsa.PrivateKey) (pub, priv map[string]string) {
	pub = map[string]string{"kty": "RSA", "use": "sig", "alg": "PS256", "kid": kid,
		"n": b64(k.N), "e": b64(big.NewInt(int64(k.E)))}
	priv = map[string]string{"d": b64(k.D), "p": b64(k.Primes[0]), "q": b64(k.Primes[1]),
		"dp": b64(k.Precomputed.Dp), "dq": b64(k.Precomputed.Dq), "qi": b64(k.Precomputed.Qinv)}
	for name, v := range pub {
		priv[name] = v
	}
	return pub, priv
}

func password() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func setupCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "the folder to write the run's files into")
	profile := fs.String("realm-profile", "", "the chart's realm profile (fapi-realm-profile.yaml)")
	if err := fs.Parse(args); err != nil || *out == "" || *profile == "" || fs.NArg() > 0 {
		return fmt.Errorf("%w: setup needs --out and --realm-profile", errUsage)
	}
	raw, err := os.ReadFile(filepath.Clean(*profile))
	if err != nil {
		return err
	}
	prof, err := parseProfile(raw)
	if err != nil {
		return err
	}
	pki := filepath.Join(*out, "pki")
	for _, d := range []string{pki, filepath.Join(*out, "plans")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	servers, err := newAuthority("fingate conformance servers", now)
	if err != nil {
		return err
	}
	partners, err := newAuthority("fingate conformance partners", now)
	if err != nil {
		return err
	}
	srv, err := servers.server([]string{"sso.fingate.test", resourceHost, ledgerHost, "localhost", "127.0.0.1"}, now)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(pki, "server-ca.pem"), certPEM(servers.der), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(pki, "partner-ca.pem"), certPEM(partners.der), 0o600); err != nil {
		return err
	}
	if err := writePair(pki, "server", srv); err != nil {
		return err
	}
	var apps []suiteApp
	for _, a := range []struct{ id, auth, alias string }{
		{"pkjwt-one", "private_key_jwt", "fingate-pkjwt"}, {"pkjwt-two", "private_key_jwt", "fingate-pkjwt"},
		{"mtls-one", "tls_client_auth", "fingate-mtls"}, {"mtls-two", "tls_client_auth", "fingate-mtls"},
	} {
		id := registrar.ClientID(namespace, partnerID, a.id)
		cert, err := partners.client(id, token.PartnerURI(namespace, partnerID, a.id), now)
		if err != nil {
			return err
		}
		if err := writePair(pki, a.id, cert); err != nil {
			return err
		}
		sig, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return err
		}
		kp, err := keyPEM(cert.key)
		if err != nil {
			return err
		}
		pub, priv := jwk(a.id, sig)
		apps = append(apps, suiteApp{App: a.id, ClientID: id, Auth: a.auth, Alias: a.alias, Thumbprint: token.Thumbprint(cert.der),
			PublicJWK: pub, PrivateJWK: priv, CertPEM: string(certPEM(cert.der)), KeyPEM: string(kp)})
	}
	var users []realmUser
	for _, name := range []string{"alice", "bob"} {
		pw, err := password()
		if err != nil {
			return err
		}
		users = append(users, realmUser{Name: name, Password: pw})
	}
	realm, err := buildRealm(prof, apps, users)
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(*out, "realm.json"), realm); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(*out, "oidf.json"), discoveryOverride()); err != nil {
		return err
	}
	defs, err := definitionsDoc(apps, now)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, "definitions.yaml"), defs, 0o600); err != nil {
		return err
	}
	var rows []clientRow
	for _, a := range apps {
		rows = append(rows, clientRow{ClientID: a.ClientID, PartnerID: partnerID, ApplicationID: a.App,
			RedirectURIs: []string{a.redirectURI()}, Thumbprint: a.Thumbprint})
	}
	if err := writeJSON(filepath.Join(*out, "clients.json"), rows); err != nil {
		return err
	}
	for _, s := range planSpecs {
		pair := apps[0:2]
		if s.Auth == "mtls" {
			pair = apps[2:4]
		}
		p := plan{Name: s.Name, Variant: map[string]string{"client_auth_type": s.Auth, "fapi_profile": s.Profile,
			"fapi_response_mode": "plain_response", "fapi_auth_request_method": "pushed"},
			Config: planConfig(s, pair[0], pair[1], string(certPEM(partners.der)), users[0], users[1])}
		if err := writeJSON(filepath.Join(*out, "plans", s.Name+".json"), p); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(stdout, "setup: %d clients, %d plans, realm %s, in %s\n", len(apps), len(planSpecs), realmName, *out)
	return nil
}

// definitionsDoc returns the fingate definitions of the run, checked by the parser fingate-api
// uses.
func definitionsDoc(apps []suiteApp, now time.Time) ([]byte, error) {
	var list []map[string]any
	for _, a := range apps {
		list = append(list, map[string]any{"id": a.App, "clientAuth": a.Auth, "redirectUris": []string{a.redirectURI()},
			"certificates": []map[string]string{{"sha256": a.Thumbprint, "notAfter": now.Add(validity).Format(time.DateOnly)}},
			"products":     []string{"accounts"}})
	}
	doc, err := yaml.Marshal(map[string]any{
		"profile":  "rw-4.0.0",
		"host":     resourceHost,
		"ledger":   map[string]string{"target": "dns:///" + ledgerHost + ":7444", "serverName": ledgerHost},
		"products": []string{"accounts"},
		"partners": []map[string]any{{"id": partnerID, "legalName": "OpenID conformance suite",
			"contacts": []string{"conformance@fingate.test"}, "state": "approved", "applications": list}},
	})
	if err != nil {
		return nil, err
	}
	if _, err := definitions.Parse(doc); err != nil {
		return nil, fmt.Errorf("the run's definitions: %w", err)
	}
	return doc, nil
}

const (
	authorizeURL = issuer + "/protocol/openid-connect/auth*"
	keycloakURL  = issuer + "/*"
	accountsURL  = resourceBase + "/open-banking/v4.0/aisp/accounts"
	aispBase     = resourceBase + "/open-banking/v4.0/aisp/"
)

func task(name string, optional bool, match string, commands ...[]any) map[string]any {
	t := map[string]any{"task": name, "match": match, "commands": commands}
	if optional {
		t["optional"] = true
	}
	return t
}

func login(u realmUser) map[string]any {
	return task("Initial login", true, authorizeURL,
		[]any{"text", "id", "username", u.Name, "optional"},
		[]any{"text", "id", "password", u.Password, "optional"},
		[]any{"click", "name", "login", "optional"})
}

// signIn is the customer's way through Keycloak: sign in, choose the first account, authorise
// (or, with reject, refuse), and land on the suite's callback.
func signIn(alias string, u realmUser, reject bool) map[string]any {
	consent := task("Authorize Client", true, keycloakURL,
		[]any{"click", "id", "account-0", "optional"}, []any{"click", "id", "fapi-consent-authorise"})
	if reject {
		consent = task("Reject Client", true, keycloakURL, []any{"click", "id", "fapi-consent-reject"})
	}
	return map[string]any{"match": authorizeURL, "tasks": []any{login(u), consent,
		task("Verify Complete", false, suiteBase+"/test/a/"+alias+"/callback*", []any{"wait", "id", "submission_complete", 10})}}
}

// errorPage waits for Keycloak's error page and records it.
func errorPage(xpath, pattern string) map[string]any {
	return map[string]any{"browser": []any{map[string]any{"match": authorizeURL, "tasks": []any{
		task("Verify error page", false, authorizeURL, []any{"wait", "xpath", xpath, 10, pattern, "update-image-placeholder"})}}}}
}

func planConfig(s planSpec, one, two suiteApp, partnerCA string, alice, bob realmUser) map[string]any {
	client := func(a suiteApp) map[string]any {
		return map[string]any{"client_id": a.ClientID, "scope": "openid accounts",
			"jwks": map[string]any{"keys": []map[string]string{a.PrivateJWK}}}
	}
	mtls := func(a suiteApp) map[string]string {
		return map[string]string{"cert": a.CertPEM, "key": a.KeyPEM, "ca": partnerCA}
	}
	resource := map[string]string{"resourceUrl": accountsURL}
	if s.Profile == "openbanking_uk" {
		resource = map[string]string{"resourceUrl": aispBase, "resourceUrlAccountRequests": aispBase, "resourceUrlAccountsResource": aispBase}
	}
	const prefix = "fapi1-advanced-final-"
	invalidRequest := errorPage("//p[text()='Invalid Request']", ".*Invalid Request.*")
	override := map[string]any{
		prefix + "user-rejects-authentication":                               map[string]any{"browser": []any{signIn(s.Alias, bob, true)}},
		prefix + "ensure-registered-redirect-uri":                            errorPage("//p[text()='Invalid parameter: redirect_uri']", ".*Invalid parameter: redirect_uri.*"),
		prefix + "ensure-matching-key-in-authorization-request":              errorPage("//*", ".*"),
		prefix + "ensure-authorization-request-without-request-object-fails": invalidRequest,
		prefix + "ensure-redirect-uri-in-authorization-request":              errorPage("//*", ".*Invalid parameter: redirect_uri.*"),
		prefix + "ensure-signed-request-object-with-RS256-fails":             invalidRequest,
		prefix + "ensure-request-object-with-invalid-signature-fails":        invalidRequest,
		prefix + "ensure-request-object-signature-algorithm-is-not-none":     invalidRequest,
		prefix + "par-attempt-to-use-expired-request_uri":                    invalidRequest,
		prefix + "par-attempt-to-use-request_uri-for-different-client":       invalidRequest,
	}
	// A second visit with a request_uri already used: sign in if asked, authorise if asked,
	// record Keycloak's error page if one comes, or the callback.
	second := map[string]any{"match": authorizeURL, "tasks": []any{login(alice),
		task("Authorize Client", true, keycloakURL, []any{"click", "id", "account-0", "optional"}, []any{"click", "id", "fapi-consent-authorise"}),
		task("Record an error page", true, keycloakURL,
			[]any{"wait", "xpath", "//*", 10, ".*(Invalid Request|invalid_request|request_uri).*", "update-image-placeholder-optional"}),
		task("Verify Complete", true, suiteBase+"/test/a/*")}}
	firstNoLogin := map[string]any{"match": authorizeURL, "match-limit": 1, "tasks": []any{
		task("First visit, no login", false, keycloakURL, []any{"wait", "id", "username", 10})}}
	loginOnce := signIn(s.Alias, alice, false)
	loginOnce["match-limit"] = 1
	override[prefix+"par-ensure-reused-request-uri-prior-to-auth-completion-succeeds"] = map[string]any{"browser": []any{firstNoLogin, second}}
	override[prefix+"par-attempt-reuse-request_uri"] = map[string]any{"browser": []any{loginOnce, second}}
	return map[string]any{
		"alias":       s.Alias,
		"description": "fingate " + s.Name + " (" + s.Auth + ", " + s.Profile + ")",
		"server":      map[string]string{"discoveryUrl": issuer + "/.well-known/openid-configuration"},
		"client":      client(one),
		"client2":     client(two),
		"mtls":        mtls(one),
		"mtls2":       mtls(two),
		"resource":    resource,
		"browser":     []any{signIn(s.Alias, alice, false)},
		"override":    override,
	}
}
