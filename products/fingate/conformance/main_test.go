package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

const chartProfile = "../../../platform/keycloak/chart/templates/fapi-realm-profile.yaml"

// databaseEnv names the variable that holds the test database's address, as in the registrar's tests.
const databaseEnv = "FINGATE_TEST_DATABASE_URL"

func TestMain(m *testing.M) {
	pollEvery = 5 * time.Millisecond
	os.Exit(m.Run())
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func readCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(raw)
	if b == nil {
		t.Fatalf("%s holds no PEM block", path)
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pool(t *testing.T, path string) *x509.CertPool {
	t.Helper()
	p := x509.NewCertPool()
	p.AddCert(readCert(t, path))
	return p
}

// testDatabase creates an empty schema in the test database and returns the database's address
// with that schema as its search path; the schema is dropped when the test ends.
func testDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv(databaseEnv)
	if base == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", databaseEnv)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to %s: %v", databaseEnv, err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "conformance_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s is not an address: %v", databaseEnv, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func TestTheChartsProfileBecomesTheRealmsBrowserFlow(t *testing.T) {
	raw, err := os.ReadFile(chartProfile)
	if err != nil {
		t.Fatal(err)
	}
	p, err := parseProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	flows, err := p.BrowserFlow.flows()
	if err != nil {
		t.Fatal(err)
	}
	// Each flow as "alias top=topLevel:" and each execution as "requirement priority [flow ]name;".
	var got []string
	for i, f := range flows {
		if f["providerId"] != "basic-flow" || f["builtIn"] != false || f["topLevel"] != (i == 0) {
			t.Errorf("flow %v: provider %v, built in %v, top level %v", f["alias"], f["providerId"], f["builtIn"], f["topLevel"])
		}
		line := fmt.Sprintf("%v top=%v:", f["alias"], f["topLevel"])
		for _, e := range f["authenticationExecutions"].([]map[string]any) {
			if e["userSetupAllowed"] != false {
				t.Errorf("flow %v: an execution lets the user set it up: %v", f["alias"], e)
			}
			name := fmt.Sprint(e["authenticator"])
			if e["authenticatorFlow"] == true {
				name = fmt.Sprintf("flow %v", e["flowAlias"])
			}
			line += fmt.Sprintf(" %v %v %s;", e["requirement"], e["priority"], name)
		}
		got = append(got, line)
	}
	// The chart's browser-flow.json: identify the customer by the cookie or the password form,
	// then the consent step, the last required execution of the browser flow.
	want := []string{
		"fapi browser top=true: REQUIRED 10 flow fapi identify; REQUIRED 20 fapi-consent;",
		"fapi identify top=false: ALTERNATIVE 10 auth-cookie; ALTERNATIVE 20 flow fapi forms;",
		"fapi forms top=false: REQUIRED 10 auth-username-password-form;",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the realm's flows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func profileText(policies, flow string) string {
	return "data:\n  client-profiles.json: |\n    {\"profiles\": []}\n  client-policies.json: |\n    " + policies +
		"\n  browser-flow.json: |\n    " + flow + "\n"
}

func TestABadProfileIsRefused(t *testing.T) {
	good := `{"alias": "b", "steps": [{"authenticator": "auth-cookie", "requirement": "ALTERNATIVE"}]}`
	if p, err := parseProfile([]byte(profileText(`{"policies": []}`, good))); err != nil {
		t.Fatalf("a good profile: %v", err)
	} else if _, err := p.BrowserFlow.flows(); err != nil {
		t.Fatalf("a good flow: %v", err)
	}
	for name, text := range map[string]string{
		"no document":           "data: {}\n",
		"policies not JSON":     profileText(`{"policies": [`, good),
		"an unknown field":      profileText(`{}`, `{"alias": "b", "stepz": []}`),
		"no steps":              profileText(`{}`, `{"alias": "b", "steps": []}`),
		"no alias":              profileText(`{}`, `{"steps": [{"authenticator": "auth-cookie", "requirement": "ALTERNATIVE"}]}`),
		"a bad requirement":     profileText(`{}`, `{"alias": "b", "steps": [{"authenticator": "x", "requirement": "MAYBE"}]}`),
		"a step of both kinds":  profileText(`{}`, `{"alias": "b", "steps": [{"authenticator": "x", "flow": "f", "requirement": "REQUIRED", "steps": [{"authenticator": "y", "requirement": "REQUIRED"}]}]}`),
		"a sub-flow, no steps":  profileText(`{}`, `{"alias": "b", "steps": [{"flow": "f", "requirement": "REQUIRED"}]}`),
		"a flow named twice":    profileText(`{}`, `{"alias": "b", "steps": [{"flow": "b", "requirement": "REQUIRED", "steps": [{"authenticator": "y", "requirement": "REQUIRED"}]}]}`),
		"a step naming nothing": profileText(`{}`, `{"alias": "b", "steps": [{"requirement": "REQUIRED"}]}`),
	} {
		p, err := parseProfile([]byte(text))
		if err == nil {
			_, err = p.BrowserFlow.flows()
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The readers of what setup writes, besides fingate-api and Keycloak themselves.
const (
	conformanceWorkflow = "../../../.github/workflows/fingate-conformance.yaml"
	consentTemplate     = "../../../platform/keycloak/extensions/fapi-consent/src/main/resources/theme-resources/templates/fapi-consent.ftl"
	consentMapper       = "../../../platform/keycloak/extensions/fapi-consent/src/main/java/io/openova/keycloak/fapi/FapiConsentClaimMapper.java"
)

func readText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// flagValues returns the distinct values a text gives the command-line flag name, written
// "name value" or "name=value", in order.
func flagValues(text, name string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`(?:^|\s)`+regexp.QuoteMeta(name)+`[ =]([^\s\\"]+)`).FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

func oneFlag(t *testing.T, text, name string) string {
	t.Helper()
	v := flagValues(text, name)
	if len(v) != 1 {
		t.Fatalf("%s: values %v, want one", name, v)
	}
	return v[0]
}

func lineWith(t *testing.T, text, s string) string {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, s) {
			return l
		}
	}
	t.Fatalf("no line holds %q", s)
	return ""
}

// normal returns v as encoding/json reads it back, so that a document built in a test compares
// with a document read from a file.
func normal(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func jsonOf(t *testing.T, text string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return v
}

func short(v any) string {
	b, _ := json.Marshal(v)
	if len(b) > 700 {
		return string(b[:700]) + "..."
	}
	return string(b)
}

// sameDocument reports each top-level field in which got and want, as JSON reads them, differ.
func sameDocument(t *testing.T, what string, got, want any) {
	t.Helper()
	g, w := normal(t, got), normal(t, want)
	if reflect.DeepEqual(g, w) {
		return
	}
	gm, _ := g.(map[string]any)
	wm, _ := w.(map[string]any)
	if gm == nil || wm == nil {
		t.Errorf("%s:\n%s\nwant:\n%s", what, short(g), short(w))
		return
	}
	keys := slices.Sorted(maps.Keys(gm))
	for k := range wm {
		if _, ok := gm[k]; !ok {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		if !reflect.DeepEqual(gm[k], wm[k]) {
			t.Errorf("%s, %s:\n%s\nwant:\n%s", what, k, short(gm[k]), short(wm[k]))
		}
	}
}

// commandIDs collects the element ids the commands of a plan's browser tasks name.
func commandIDs(v any, ids map[string]bool) {
	switch v := v.(type) {
	case []any:
		if len(v) >= 3 && v[1] == "id" {
			if id, ok := v[2].(string); ok {
				ids[id] = true
				return
			}
		}
		for _, e := range v {
			commandIDs(e, ids)
		}
	case map[string]any:
		for _, e := range v {
			commandIDs(e, ids)
		}
	}
}

// TestSetupWritesWhatTheRunNeeds holds every value setup writes against the component that reads
// it: the workflow's command lines, the suite's compose file and callback, fingate-api's
// definitions and registrar, Keycloak's realm and the consent page.
func TestSetupWritesWhatTheRunNeeds(t *testing.T) {
	ctx := context.Background()
	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"setup", "--out", out, "--realm-profile", chartProfile}, &stdout, &stderr); code != 0 {
		t.Fatalf("setup: exit %d: %s", code, stderr.String())
	}
	inPKI := func(name string) string { return filepath.Join(out, "pki", name) }
	var realm map[string]any
	readJSON(t, filepath.Join(out, "realm.json"), &realm)

	// The workflow starts Keycloak, fingate-api and the ledger; the suite runs from the compose file.
	wf := readText(t, conformanceWorkflow)
	compose := readText(t, "suite-compose.yaml")
	wfIssuer, wfSSO := oneFlag(t, wf, "--issuer"), oneFlag(t, wf, "--hostname")
	wfNamespace, wfSuite := oneFlag(t, wf, "--namespace"), oneFlag(t, compose, "--fintechlabs.base_url")
	sso, err := url.Parse(wfSSO)
	if err != nil {
		t.Fatal(err)
	}
	authz, err := url.Parse(oneFlag(t, wf, "--spi-authenticator-fapi-consent-authz-url"))
	if err != nil {
		t.Fatal(err)
	}
	_, apiPort, err := net.SplitHostPort(oneFlag(t, lineWith(t, wf, "--authz-listen"), "--listen"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`echo "127\.0\.0\.1 ([^"]+)" \| sudo tee -a /etc/hosts`).FindStringSubmatch(wf)
	if m == nil {
		t.Fatal("the workflow names no servers in /etc/hosts")
	}
	hosts := strings.Fields(m[1])
	var suiteHosts []string
	for _, h := range regexp.MustCompile(`"([A-Za-z0-9.-]+):host-gateway"`).FindAllStringSubmatch(compose, -1) {
		suiteHosts = append(suiteHosts, h[1])
	}
	realmOfIssuer, ok := strings.CutPrefix(wfIssuer, wfSSO+"/realms/")
	if !ok || oneFlag(t, wf, "--https-port") != sso.Port() || !slices.Contains(hosts, sso.Hostname()) || !slices.Contains(suiteHosts, sso.Hostname()) {
		t.Errorf("Keycloak: issuer %s, hostname %s, servers %v, the suite's %v", wfIssuer, wfSSO, hosts, suiteHosts)
	}
	if !strings.Contains(wf, `kubectl -n `+wfNamespace+` create configmap fingate-definitions --from-file=definitions.yaml="$RUN/definitions.yaml"`) {
		t.Errorf("the workflow does not give fingate-api of namespace %s the run's definitions.yaml", wfNamespace)
	}

	// definitions.yaml as fingate-api reads it.
	d, err := definitions.Parse([]byte(readText(t, filepath.Join(out, "definitions.yaml"))))
	if err != nil {
		t.Fatalf("definitions.yaml: %v", err)
	}
	profilesDir := oneFlag(t, wf, "--profiles-dir")
	if _, err := os.Stat(filepath.Join("../../..", profilesDir, d.Profile)); err != nil || d.Profile != "rw-4.0.0" {
		t.Errorf("profile %q of %s: %v", d.Profile, profilesDir, err)
	}
	if !slices.Contains(hosts, d.Host) || !slices.Contains(suiteHosts, d.Host) || authz.Hostname() != d.Host {
		t.Errorf("host %q: the servers are %v, the suite's %v, the consent step calls %s", d.Host, hosts, suiteHosts, authz)
	}
	target, ok := strings.CutPrefix(d.Ledger.Target, "dns:///")
	ledgerName, ledgerPort, err := net.SplitHostPort(target)
	if !ok || err != nil || d.Ledger.ServerName != ledgerName || !slices.Contains(hosts, ledgerName) ||
		!slices.Contains(flagValues(wf, "--listen"), "127.0.0.1:"+ledgerPort) || oneFlag(t, wf, "--target") != target {
		t.Errorf("ledger %+v: the workflow listens on %v, names %v", d.Ledger, flagValues(wf, "--listen"), hosts)
	}
	if !slices.Equal(d.Products, []string{"accounts"}) || len(d.Partners) != 1 {
		t.Fatalf("products %v, %d partners", d.Products, len(d.Partners))
	}
	partner := d.Partners[0]
	if partner.LegalName != "OpenID conformance suite" || !slices.Equal(partner.Contacts, []string{"conformance@fingate.test"}) ||
		partner.State != "approved" || len(partner.Applications) != 4 {
		t.Fatalf("partner %+v", partner)
	}

	// The server certificate names every server a client reaches over TLS.
	server := readCert(t, inPKI("server.pem"))
	for _, name := range []string{sso.Hostname(), d.Host, d.Ledger.ServerName} {
		if _, err := server.Verify(x509.VerifyOptions{DNSName: name, Roots: pool(t, inPKI("server-ca.pem"))}); err != nil {
			t.Errorf("the servers' certificate for %s: %v", name, err)
		}
	}
	if _, err := tls.LoadX509KeyPair(inPKI("server.pem"), inPKI("server.key")); err != nil {
		t.Errorf("the servers' key pair: %v", err)
	}

	// Each application: its certificate pin, its client authentication and its redirect, against
	// its own certificate, its Keycloak client and the row register writes.
	var rows []clientRow
	readJSON(t, filepath.Join(out, "clients.json"), &rows)
	row := map[string]clientRow{}
	for _, r := range rows {
		row[r.ApplicationID] = r
	}
	realmClients := map[string]any{}
	for _, c := range realm["clients"].([]any) {
		realmClients[fmt.Sprint(c.(map[string]any)["clientId"])] = c
	}
	if len(rows) != 4 || len(row) != 4 || len(realmClients) != 4 || len(realm["clients"].([]any)) != 4 {
		t.Fatalf("%d rows, %d realm clients", len(rows), len(realmClients))
	}
	partners := pool(t, inPKI("partner-ca.pem"))
	byKeycloak := map[string]string{"client-jwt": "private_key_jwt", "client-x509": "tls_client_auth"}
	for _, a := range partner.Applications {
		id := registrar.ClientID(wfNamespace, partner.ID, a.ID)
		c, _ := realmClients[id].(map[string]any)
		cert := readCert(t, inPKI(a.ID+".pem"))
		if len(a.Certificates) != 1 || a.Certificates[0].SHA256 != token.Thumbprint(cert.Raw) ||
			a.Certificates[0].NotAfter != cert.NotAfter.UTC().Format(time.DateOnly) {
			t.Errorf("application %s: certificates %+v, want its own %s until %s", a.ID, a.Certificates, token.Thumbprint(cert.Raw), cert.NotAfter)
			continue
		}
		if a.ClientAuth != byKeycloak[fmt.Sprint(c["clientAuthenticatorType"])] || fmt.Sprint(c["redirectUris"]) != fmt.Sprint(a.RedirectURIs) ||
			!slices.Equal(a.Products, []string{"accounts"}) || a.JWKSURI != "" || a.Webhook != "" {
			t.Errorf("application %+v, Keycloak client %s: %v %v", a, id, c["clientAuthenticatorType"], c["redirectUris"])
		}
		if r := row[a.ID]; r.ClientID != id || r.PartnerID != partner.ID || r.Thumbprint != a.Certificates[0].SHA256 || !slices.Equal(r.RedirectURIs, a.RedirectURIs) {
			t.Errorf("row %+v, want client %s of partner %s, the application's pin and redirect", r, id, partner.ID)
		}
		if _, err := cert.Verify(x509.VerifyOptions{Roots: partners, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Errorf("%s: %v", a.ID, err)
		}
		if len(cert.URIs) != 1 || cert.URIs[0].String() != token.PartnerURI(wfNamespace, partner.ID, a.ID) || cert.Subject.CommonName != id {
			t.Errorf("%s names %v %s", a.ID, cert.URIs, cert.Subject.CommonName)
		}
	}

	// The users the plans sign in as, with the passwords the realm holds.
	var people struct {
		Users []struct {
			Username    string
			Credentials []struct{ Value string }
		}
	}
	readJSON(t, filepath.Join(out, "realm.json"), &people)
	pw := map[string]string{}
	for _, u := range people.Users {
		if len(u.Credentials) == 1 {
			pw[u.Username] = u.Credentials[0].Value
		}
	}
	var users []map[string]any
	for _, name := range []string{"alice", "bob"} {
		if len(pw[name]) < 20 {
			t.Errorf("user %s: password of %d characters", name, len(pw[name]))
		}
		users = append(users, map[string]any{"username": name, "enabled": true, "email": name + "@fingate.test", "emailVerified": true,
			"firstName": name, "lastName": "Customer", "credentials": []map[string]any{{"type": "password", "value": pw[name], "temporary": false}}})
	}

	// The browser tasks the suite runs on Keycloak's pages and on its own.
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	authorize, anyPage := q(wfIssuer+"/protocol/openid-connect/auth*"), q(wfIssuer+"/*")
	login := func(user string) string {
		return `{"task": "Initial login", "optional": true, "match": ` + authorize + `, "commands": [["text", "id", "username", ` + q(user) +
			`, "optional"], ["text", "id", "password", ` + q(pw[user]) + `, "optional"], ["click", "name", "login", "optional"]]}`
	}
	authorise := `{"task": "Authorize Client", "optional": true, "match": ` + anyPage +
		`, "commands": [["click", "id", "account-0", "optional"], ["click", "id", "fapi-consent-authorise"]]}`
	reject := `{"task": "Reject Client", "optional": true, "match": ` + anyPage + `, "commands": [["click", "id", "fapi-consent-reject"]]}`
	errorPage := func(xpath, pattern string) string {
		return `{"browser": [{"match": ` + authorize + `, "tasks": [{"task": "Verify error page", "match": ` + authorize +
			`, "commands": [["wait", "xpath", ` + q(xpath) + `, 10, ` + q(pattern) + `, "update-image-placeholder"]]}]}]}`
	}
	invalid := errorPage("//p[text()='Invalid Request']", ".*Invalid Request.*")
	second := `{"match": ` + authorize + `, "tasks": [` + login("alice") + `, ` + authorise + `, {"task": "Record an error page", "optional": true, "match": ` +
		anyPage + `, "commands": [["wait", "xpath", "//*", 10, ".*(Invalid Request|invalid_request|request_uri).*", "update-image-placeholder-optional"]]}, ` +
		`{"task": "Verify Complete", "optional": true, "match": ` + q(wfSuite+"/test/a/*") + `, "commands": null}]}`
	firstNoLogin := `{"match": ` + authorize + `, "match-limit": 1, "tasks": [{"task": "First visit, no login", "match": ` + anyPage +
		`, "commands": [["wait", "id", "username", 10]]}]}`
	browser := func(alias, user, consent, limit string) string {
		return `{` + limit + `"match": ` + authorize + `, "tasks": [` + login(user) + `, ` + consent + `, {"task": "Verify Complete", "match": ` +
			q(wfSuite+"/test/a/"+alias+"/callback*") + `, "commands": [["wait", "id", "submission_complete", 10]]}]}`
	}
	override := func(alias string) string {
		return `{"fapi1-advanced-final-user-rejects-authentication": {"browser": [` + browser(alias, "bob", reject, "") + `]},
			"fapi1-advanced-final-ensure-registered-redirect-uri": ` + errorPage("//p[text()='Invalid parameter: redirect_uri']", ".*Invalid parameter: redirect_uri.*") + `,
			"fapi1-advanced-final-ensure-matching-key-in-authorization-request": ` + errorPage("//*", ".*") + `,
			"fapi1-advanced-final-ensure-authorization-request-without-request-object-fails": ` + invalid + `,
			"fapi1-advanced-final-ensure-redirect-uri-in-authorization-request": ` + errorPage("//*", ".*Invalid parameter: redirect_uri.*") + `,
			"fapi1-advanced-final-ensure-signed-request-object-with-RS256-fails": ` + invalid + `,
			"fapi1-advanced-final-ensure-request-object-with-invalid-signature-fails": ` + invalid + `,
			"fapi1-advanced-final-ensure-request-object-signature-algorithm-is-not-none": ` + invalid + `,
			"fapi1-advanced-final-par-attempt-to-use-expired-request_uri": ` + invalid + `,
			"fapi1-advanced-final-par-attempt-to-use-request_uri-for-different-client": ` + invalid + `,
			"fapi1-advanced-final-par-ensure-reused-request-uri-prior-to-auth-completion-succeeds": {"browser": [` + firstNoLogin + `, ` + second + `]},
			"fapi1-advanced-final-par-attempt-reuse-request_uri": {"browser": [` + browser(alias, "alice", authorise, `"match-limit": 1, `) + `, ` + second + `]}}`
	}
	resourceBase := "https://" + net.JoinHostPort(d.Host, apiPort) + "/open-banking/v4.0/aisp/"

	// The plans run names and the suite reads; their clients are the realm's, by value.
	e, err := loadExpectations("expectations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	plans := map[string]struct{ alias, auth, profile string }{
		"p2-pkjwt": {"fingate-pkjwt", "private_key_jwt", "plain_fapi"}, "p2-mtls": {"fingate-mtls", "mtls", "plain_fapi"},
		"p3-pkjwt": {"fingate-pkjwt", "private_key_jwt", "openbanking_uk"}, "p3-mtls": {"fingate-mtls", "mtls", "openbanking_uk"},
	}
	if names := slices.Sorted(maps.Keys(plans)); !slices.Equal(names, slices.Sorted(maps.Keys(e.Plans))) {
		t.Errorf("plans %v, the expectations' %v", names, slices.Sorted(maps.Keys(e.Plans)))
	}
	byVariant := map[string]string{"private_key_jwt": "private_key_jwt", "mtls": "tls_client_auth"}
	keycloakAuth := map[string]string{"private_key_jwt": "client-jwt", "mtls": "client-x509"}
	partnerCA := readText(t, inPKI("partner-ca.pem"))
	wantClients := map[string]any{}
	ids := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(plans)) {
		s := plans[name]
		var p plan
		readJSON(t, filepath.Join(out, "plans", name+".json"), &p)
		sameDocument(t, "plan "+name, map[string]any{"name": p.Name, "variant": p.Variant}, map[string]any{"name": name, "variant": map[string]string{
			"client_auth_type": s.auth, "fapi_profile": s.profile, "fapi_response_mode": "plain_response", "fapi_auth_request_method": "pushed"}})
		resource := map[string]string{"resourceUrl": resourceBase + "accounts"}
		if s.profile == "openbanking_uk" {
			resource = map[string]string{"resourceUrl": resourceBase, "resourceUrlAccountRequests": resourceBase, "resourceUrlAccountsResource": resourceBase}
		}
		want := map[string]any{"alias": s.alias, "description": "fingate " + name + " (" + s.auth + ", " + s.profile + ")",
			"server":   map[string]string{"discoveryUrl": wfIssuer + "/.well-known/openid-configuration"},
			"resource": resource, "browser": jsonOf(t, "["+browser(s.alias, "alice", authorise, "")+"]"), "override": jsonOf(t, override(s.alias))}
		var pair []definitions.Application
		for _, a := range partner.Applications {
			if a.ClientAuth == byVariant[s.auth] {
				pair = append(pair, a)
			}
		}
		if len(pair) != 2 {
			t.Fatalf("plan %s: %d applications of %s", name, len(pair), s.auth)
		}
		for i, a := range pair {
			suffix := []string{"", "2"}[i]
			id := registrar.ClientID(wfNamespace, partner.ID, a.ID)
			var sent struct {
				Keys []map[string]string `json:"keys"`
			}
			c, _ := p.Config["client"+suffix].(map[string]any)
			b, _ := json.Marshal(c["jwks"])
			if err := json.Unmarshal(b, &sent); err != nil || len(sent.Keys) != 1 {
				t.Errorf("plan %s: client%s's jwks %s", name, suffix, b)
				continue
			}
			public := maps.Clone(sent.Keys[0])
			for _, k := range []string{"d", "p", "q", "dp", "dq", "qi"} {
				if public[k] == "" {
					t.Errorf("plan %s: client%s's key has no %s", name, suffix, k)
				}
				delete(public, k)
			}
			want["client"+suffix] = map[string]any{"client_id": id, "scope": "openid accounts", "jwks": map[string]any{"keys": sent.Keys}}
			certText, keyText := readText(t, inPKI(a.ID+".pem")), readText(t, inPKI(a.ID+".key"))
			want["mtls"+suffix] = map[string]string{"cert": certText, "key": keyText, "ca": partnerCA}
			if _, err := tls.X509KeyPair([]byte(certText), []byte(keyText)); err != nil {
				t.Errorf("%s's key pair: %v", a.ID, err)
			}
			if callback := wfSuite + "/test/a/" + s.alias + "/callback"; !slices.Equal(a.RedirectURIs, []string{callback}) {
				t.Errorf("plan %s: %s redirects to %v, the suite to %s", name, a.ID, a.RedirectURIs, callback)
			}
			jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{public}})
			if err != nil {
				t.Fatal(err)
			}
			client := map[string]any{"clientId": id, "name": id, "enabled": true, "protocol": "openid-connect", "publicClient": false,
				"bearerOnly": false, "consentRequired": false, "standardFlowEnabled": true, "implicitFlowEnabled": true,
				"directAccessGrantsEnabled": false, "serviceAccountsEnabled": true, "fullScopeAllowed": false,
				"redirectUris": a.RedirectURIs, "webOrigins": []string{}, "clientAuthenticatorType": keycloakAuth[s.auth],
				"defaultClientScopes": []string{"basic", "acr", "accounts"}, "optionalClientScopes": []string{},
				"attributes": map[string]string{
					"tls.client.certificate.bound.access.tokens": "true", "pkce.code.challenge.method": "S256",
					"require.pushed.authorization.requests": "true", "oauth2.device.authorization.grant.enabled": "false",
					"oidc.ciba.grant.enabled": "false", "access.token.lifespan": "300",
					"access.token.signed.response.alg": "PS256", "id.token.signed.response.alg": "PS256",
					"request.object.signature.alg": "PS256", "token.endpoint.auth.signing.alg": "PS256",
					"x509.subjectdn": "CN=" + readCert(t, inPKI(a.ID+".pem")).Subject.CommonName, "x509.allow.regex.pattern.comparison": "false",
					"use.jwks.url": "false", "use.jwks.string": "true", "jwks.string": string(jwks), "openova.io/partner-client": "conformance",
				}}
			if prev, ok := wantClients[id]; ok && !reflect.DeepEqual(normal(t, prev), normal(t, client)) {
				t.Errorf("plan %s gives client %s another key than the plan before", name, id)
			}
			wantClients[id] = client
		}
		sameDocument(t, "plan "+name, p.Config, want)
		commandIDs(p.Config, ids)
	}
	sameDocument(t, "the realm's clients", realmClients, wantClients)

	// Every element the plans name by id is on the consent page, or is Keycloak's sign-in form's
	// or the suite's own.
	var pageIDs []*regexp.Regexp
	for _, m := range regexp.MustCompile(`\sid="([^"]+)"`).FindAllStringSubmatch(readText(t, consentTemplate), -1) {
		parts := regexp.MustCompile(`\$\{[^}]*\}`).Split(m[1], -1)
		for i, s := range parts {
			parts[i] = regexp.QuoteMeta(s)
		}
		pageIDs = append(pageIDs, regexp.MustCompile(`^`+strings.Join(parts, `[0-9]+`)+`$`))
	}
	elsewhere := map[string]bool{"username": true, "password": true, "submission_complete": true}
	for id := range ids {
		if !elsewhere[id] && !slices.ContainsFunc(pageIDs, func(re *regexp.Regexp) bool { return re.MatchString(id) }) {
			t.Errorf("the plans name element %q, which the consent page does not have", id)
		}
	}
	if !ids["account-0"] || !ids["fapi-consent-authorise"] || !ids["fapi-consent-reject"] {
		t.Errorf("the plans name %v", slices.Sorted(maps.Keys(ids)))
	}

	// The realm: the chart's FAPI policies and browser flow, the scopes, roles, users and keys.
	prof, err := parseProfile([]byte(readText(t, chartProfile)))
	if err != nil {
		t.Fatal(err)
	}
	var fapi struct {
		ClientPolicies struct {
			Policies []struct {
				Name       string
				Enabled    bool
				Conditions []struct {
					Condition     string
					Configuration struct{ Roles []string }
				}
				Profiles []string
			}
		}
		ClientProfiles struct {
			Profiles []struct {
				Name      string
				Executors []struct {
					Executor      string
					Configuration map[string]string
				}
			}
		}
	}
	readJSON(t, filepath.Join(out, "realm.json"), &fapi)
	if got, want := fmt.Sprintf("%+v %+v", fapi.ClientPolicies, fapi.ClientProfiles),
		"{Policies:[{Name:open-banking Enabled:true Conditions:[{Condition:client-roles Configuration:{Roles:[open-banking-third-party]}}] Profiles:[fapi-1-advanced open-banking]}]} "+
			"{Profiles:[{Name:open-banking Executors:[{Executor:pkce-enforcer Configuration:map[auto-configure:true]}]}]}"; got != want {
		t.Fatalf("the realm's policies and profiles:\n%s\nwant:\n%s", got, want)
	}
	roles := map[string]any{}
	for id := range wantClients {
		roles[id] = []map[string]any{{"name": fapi.ClientPolicies.Policies[0].Conditions[0].Configuration.Roles[0], "clientRole": true}}
	}
	flows, err := prof.BrowserFlow.flows()
	if err != nil {
		t.Fatal(err)
	}
	mapperID := regexp.MustCompile(`static final String ID = "([^"]+)";`).FindStringSubmatch(readText(t, consentMapper))
	if mapperID == nil {
		t.Fatal("the consent mapper names no ID")
	}
	scopes := strings.NewReplacer("AUDIENCE", q("https://"+d.Host), "CONSENT", q(mapperID[1])).Replace(`[
		{"name": "basic", "protocol": "openid-connect", "attributes": {"include.in.token.scope": "false", "display.on.consent.screen": "false"}, "protocolMappers": [
			{"name": "sub", "protocol": "openid-connect", "protocolMapper": "oidc-sub-mapper", "config": {"access.token.claim": "true", "introspection.token.claim": "true"}},
			{"name": "auth_time", "protocol": "openid-connect", "protocolMapper": "oidc-usersessionmodel-note-mapper", "config": {"user.session.note": "AUTH_TIME",
				"claim.name": "auth_time", "jsonType.label": "long", "access.token.claim": "true", "id.token.claim": "true", "introspection.token.claim": "true"}}]},
		{"name": "acr", "protocol": "openid-connect", "attributes": {"include.in.token.scope": "false", "display.on.consent.screen": "false"}, "protocolMappers": [
			{"name": "acr loa level", "protocol": "openid-connect", "protocolMapper": "oidc-acr-mapper",
				"config": {"access.token.claim": "true", "id.token.claim": "true", "introspection.token.claim": "true"}}]},
		{"name": "accounts", "protocol": "openid-connect", "attributes": {"include.in.token.scope": "true", "display.on.consent.screen": "false"}, "protocolMappers": [
			{"name": "fingate audience", "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper", "config": {"included.custom.audience": AUDIENCE,
				"access.token.claim": "true", "id.token.claim": "false", "introspection.token.claim": "true"}},
			{"name": "open-banking consent", "protocol": "openid-connect", "protocolMapper": CONSENT, "config": {"access.token.claim": "true", "id.token.claim": "true"}}]}]`)
	rest := maps.Clone(realm)
	delete(rest, "clients")
	sameDocument(t, "the realm", rest, map[string]any{
		"realm": realmOfIssuer, "enabled": true, "sslRequired": "external", "defaultSignatureAlgorithm": "PS256",
		"attributes":     map[string]string{"parRequestUriLifespan": "10"},
		"clientProfiles": prof.ClientProfiles, "clientPolicies": prof.ClientPolicies,
		"browserFlow": prof.BrowserFlow.Alias, "authenticationFlows": flows,
		"defaultDefaultClientScopes": []string{"basic", "acr"}, "defaultOptionalClientScopes": []string{},
		"clientScopes": jsonOf(t, scopes), "roles": map[string]any{"client": roles}, "users": users,
		"components": jsonOf(t, `{"org.keycloak.keys.KeyProvider": [
			{"name": "rsa-ps256", "providerId": "rsa-generated", "subComponents": {}, "config": {"priority": ["200"], "algorithm": ["PS256"], "keySize": ["2048"]}},
			{"name": "rsa-rs256", "providerId": "rsa-generated", "subComponents": {}, "config": {"priority": ["100"], "algorithm": ["RS256"], "keySize": ["2048"]}}]}`),
	})

	var oidf, wantOIDF any
	readJSON(t, filepath.Join(out, "oidf.json"), &oidf)
	if err := json.Unmarshal([]byte(`{"acr_values_supported": ["urn:openbanking:psd2:sca", "urn:openbanking:psd2:ca"],
		"claims_supported": ["aud", "sub", "iss", "auth_time", "acr", "openbanking_intent_id"]}`), &wantOIDF); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oidf, wantOIDF) {
		t.Errorf("the discovery override: %v, want %v", oidf, wantOIDF)
	}

	// Every file of the run is the runner's alone: the keys, and the passwords and private keys the
	// realm and the plans carry.
	files := map[string]bool{"pki/server.key": true, "pki/server.pem": true, "pki/server-ca.pem": true, "pki/partner-ca.pem": true,
		"realm.json": true, "oidf.json": true, "clients.json": true, "definitions.yaml": true}
	for _, a := range partner.Applications {
		files["pki/"+a.ID+".key"], files["pki/"+a.ID+".pem"] = true, true
	}
	for name := range plans {
		files["plans/"+name+".json"] = true
	}
	err = filepath.WalkDir(out, func(path string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(out, path)
		fi, err := de.Info()
		if err != nil {
			return err
		}
		if !files[filepath.ToSlash(rel)] || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, in the table %v", rel, fi.Mode().Perm(), files[filepath.ToSlash(rel)])
		}
		delete(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil || len(files) != 0 {
		t.Errorf("not written: %v, %v", slices.Sorted(maps.Keys(files)), err)
	}

	// register writes the rows fingate-api admits a client by: active, ready, with the thumbprint.
	t.Run("register", func(t *testing.T) {
		dbURL := testDatabase(t)
		file := filepath.Join(t.TempDir(), "database-url")
		if err := os.WriteFile(file, []byte(dbURL+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := run(ctx, []string{"register", "--out", out, "--database-url-file", file}, &stdout, &stderr); code != 0 ||
			!strings.Contains(stdout.String(), "register: 4 clients active and ready") {
			t.Fatalf("register: exit %d: %s%s", code, stdout.String(), stderr.String())
		}
		table, err := registrar.OpenTable(ctx, dbURL)
		if err != nil {
			t.Fatal(err)
		}
		defer table.Close()
		for i, r := range rows {
			if ok, err := table.Active(ctx, r.ClientID, r.Thumbprint); err != nil || !ok {
				t.Errorf("%s with its own certificate: active %v, %v", r.ClientID, ok, err)
			}
			other := rows[(i+1)%len(rows)].Thumbprint
			if ok, err := table.Active(ctx, r.ClientID, other); err != nil || ok {
				t.Errorf("%s with another client's certificate: active %v, %v", r.ClientID, ok, err)
			}
		}
		store, err := registrar.Open(ctx, dbURL, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		written, err := store.Clients(ctx)
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]registrar.ClientRow{}
		for _, w := range written {
			byID[w.ClientID] = w
		}
		if len(written) != len(rows) {
			t.Errorf("%d rows written, want %d", len(written), len(rows))
		}
		for _, r := range rows {
			w := byID[r.ClientID]
			if w.PartnerID != r.PartnerID || w.ApplicationID != r.ApplicationID || !slices.Equal(w.RedirectURIs, r.RedirectURIs) ||
				w.Thumbprint != r.Thumbprint || w.Desired != registrar.StateActive || w.State != "ready" || w.Message != "registered by the conformance run" {
				t.Errorf("row of %s: %+v, want %+v active and ready", r.ClientID, w, r)
			}
		}
	})
}

func TestTheExpectationsAreWhatPRD040Recorded(t *testing.T) {
	e, err := loadExpectations("expectations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// docs/ledger/plan/spikes/PRD-040.md, Keycloak 26.3.3: the tally at lines 55-62; every module
	// ran to completion but the failed one (line 64); the warnings at lines 66-68 (the second on
	// the UK profile only); the failed module at line 73, in the P3 plans only.
	p2 := []string{"EnsureIdTokenDoesNotContainNonRequestedClaims"}
	p3 := []string{"EnsureIdTokenDoesNotContainNonRequestedClaims", "CheckJwksUriIsHostedOnOpenBankingDirectory"}
	intent := []string{"fapi1-advanced-final-ensure-server-handles-non-matching-intent-id"}
	want := map[string]expectation{
		"p2-pkjwt": {65, 59, 5, 1, 0, []string{}, p2},
		"p2-mtls":  {49, 43, 5, 1, 0, []string{}, p2},
		"p3-pkjwt": {67, 59, 5, 2, 1, intent, p3},
		"p3-mtls":  {51, 43, 5, 2, 1, intent, p3},
	}
	if got, w := fmt.Sprintf("%+v", e.Plans), fmt.Sprintf("%+v", want); got != w {
		t.Errorf("expectations:\n%s\nwant:\n%s", got, w)
	}
	for _, s := range planSpecs {
		x, ok := e.Plans[s.Name]
		if !ok {
			t.Fatalf("no expectation for %s", s.Name)
		}
		if x.Passed+x.Review+x.Warning+x.Failed != x.Modules || len(x.ExpectedFailures) != x.Failed {
			t.Errorf("%s: %+v does not add up", s.Name, x)
		}
	}
	if len(e.Plans) != len(planSpecs) {
		t.Errorf("%d plans, want %d", len(e.Plans), len(planSpecs))
	}
	// A field run does not know, or no plan at all, is refused rather than read as nothing expected.
	for doc, says := range map[string]string{
		"plans:\n  p2-pkjwt: {modules: 1, passed: 1, skipped: 0}\n": "field skipped not found",
		"plans: {}\n": "no plan", "plan:\n  p2-pkjwt: {modules: 1}\n": "field plan not found",
	} {
		path := filepath.Join(t.TempDir(), "expectations.yaml")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadExpectations(path); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v, want %q", doc, err, says)
		}
	}
}

// fakeEnd is how a module of the fake suite ends; a module not listed passes. log "refused"
// answers the log with a 500, "truncated" with JSON cut short.
type fakeEnd struct {
	status, result string
	warnings       []string
	log            string
}

// fakeSuite serves the suite's API for one plan of modules; onPlan, if not nil, runs as each plan
// is created. It returns the server and a function giving the modules stopped so far.
func fakeSuite(t *testing.T, modules []string, ends map[string]fakeEnd, onPlan func()) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	started := map[string]bool{}
	var stopped []string
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	end := func(id string) fakeEnd {
		e, ok := ends[strings.TrimPrefix(id, "run-")]
		if !ok {
			e = fakeEnd{status: "FINISHED", result: "PASSED"}
		}
		return e
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/plan", func(w http.ResponseWriter, r *http.Request) {
		var variant, config map[string]any
		if r.URL.Query().Get("planName") != testPlan || json.Unmarshal([]byte(r.URL.Query().Get("variant")), &variant) != nil ||
			json.NewDecoder(r.Body).Decode(&config) != nil || config["alias"] == nil {
			http.Error(w, "bad plan", http.StatusBadRequest)
			return
		}
		mu.Lock()
		started = map[string]bool{}
		mu.Unlock()
		if onPlan != nil {
			onPlan()
		}
		var ms []planModule
		for _, m := range modules {
			ms = append(ms, planModule{TestModule: m, Variant: map[string]string{"fapi_profile": "plain_fapi"}})
		}
		reply(w, createdPlan{ID: "plan-1", Modules: ms})
	})
	mux.HandleFunc("POST /api/runner", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("plan") != "plan-1" || r.URL.Query().Get("variant") == "" {
			http.Error(w, "bad module", http.StatusBadRequest)
			return
		}
		reply(w, map[string]string{"id": "run-" + r.URL.Query().Get("test")})
	})
	mux.HandleFunc("POST /api/runner/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		started[r.PathValue("id")] = true
		mu.Unlock()
		reply(w, map[string]string{})
	})
	mux.HandleFunc("DELETE /api/runner/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stopped = append(stopped, r.PathValue("id"))
		mu.Unlock()
		reply(w, map[string]string{})
	})
	mux.HandleFunc("GET /api/info/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := started[r.PathValue("id")]
		mu.Unlock()
		if !s {
			reply(w, moduleInfo{Status: "CONFIGURED"})
			return
		}
		e := end(r.PathValue("id"))
		reply(w, moduleInfo{Status: e.status, Result: e.result})
	})
	mux.HandleFunc("GET /api/log/{id}", func(w http.ResponseWriter, r *http.Request) {
		e := end(r.PathValue("id"))
		switch e.log {
		case "refused":
			http.Error(w, "refused", http.StatusInternalServerError)
			return
		case "truncated":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"result": "WARNING"`))
			return
		}
		entries := []logEntry{{Result: "SUCCESS", Src: "CheckSomething", Msg: "fine"}}
		for _, src := range e.warnings {
			entries = append(entries, logEntry{Result: "WARNING", Src: src, Msg: "warned"})
		}
		reply(w, entries)
	})
	mux.HandleFunc("GET /api/plan/exporthtml/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("PK\x03\x04export"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(stopped)
	}
}

// runFixture writes a plan file for each plan and the expectations, and returns the arguments of
// run without --suite and --plans, and the evidence folder.
func runFixture(t *testing.T, exps map[string]expectation) ([]string, string) {
	t.Helper()
	dir := t.TempDir()
	out, evidence, expFile := filepath.Join(dir, "out"), filepath.Join(dir, "evidence"), filepath.Join(dir, "expectations.yaml")
	if err := os.MkdirAll(filepath.Join(out, "plans"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name := range exps {
		if err := writeJSON(filepath.Join(out, "plans", name+".json"), plan{Name: name,
			Variant: map[string]string{"fapi_profile": "plain_fapi"}, Config: map[string]any{"alias": "fingate-" + name}}); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := yaml.Marshal(expectations{Plans: exps})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(expFile, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"run", "--out", out, "--expectations", expFile, "--evidence", evidence, "--module-timeout", "300ms"}, evidence
}

func TestRunJudgesEachPlanAgainstPRD040(t *testing.T) {
	ctx := context.Background()
	modules := []string{"a", "b", "c", "d"}
	recorded := expectation{Modules: 4, Passed: 1, Review: 1, Warning: 1, Failed: 1,
		ExpectedFailures: []string{"c"}, AllowedWarnings: []string{"Allowed"}}
	// As PRD-040 recorded the P3 plans (PRD-040.md line 64): the module whose condition fails is
	// interrupted by the suite with the result FAILED; every other module runs to completion.
	asRecorded := map[string]fakeEnd{
		"b": {status: "FINISHED", result: "WARNING", warnings: []string{"Allowed", "Allowed"}},
		"c": {status: "INTERRUPTED", result: "FAILED"},
		"d": {status: "FINISHED", result: "REVIEW"},
	}
	with := func(m string, e fakeEnd) map[string]fakeEnd {
		ends := map[string]fakeEnd{}
		for k, v := range asRecorded {
			ends[k] = v
		}
		ends[m] = e
		return ends
	}
	for _, tc := range []struct {
		name    string
		modules []string
		ends    map[string]fakeEnd
		exp     func(expectation) expectation
		code    int
		says    string
	}{
		{"as recorded", nil, asRecorded, nil, 0, "plan p2-pkjwt: as expected"},
		{"the expected failure finishes", nil, with("c", fakeEnd{status: "FINISHED", result: "FAILED"}), nil, 0, "plan p2-pkjwt: as expected"},
		{"only the tally differs", nil, asRecorded, func(e expectation) expectation { e.Passed, e.Review = 2, 0; return e }, 0, "note: PASSED 1, PRD-040 recorded 2"},
		{"an expected failure passes", nil, with("c", fakeEnd{status: "FINISHED", result: "PASSED"}), nil, 0, "note: c did not fail as PRD-040 recorded"},
		{"a failure not expected", nil, with("a", fakeEnd{status: "FINISHED", result: "FAILED"}), nil, 1, "red: a failed, not expected"},
		{"a failure not expected, interrupted", nil, with("a", fakeEnd{status: "INTERRUPTED", result: "FAILED"}), nil, 1, "red: a ended INTERRUPTED"},
		{"the expected module interrupted without failing", nil, with("c", fakeEnd{status: "INTERRUPTED", result: "UNKNOWN"}), nil, 1, "red: c ended INTERRUPTED"},
		{"a warning not allowed", nil, with("b", fakeEnd{status: "FINISHED", result: "WARNING", warnings: []string{"Allowed", "Other"}}), nil, 1, "red: b warned by Other, not allowed"},
		{"a warning whose log is cut short", nil, with("b", fakeEnd{status: "FINISHED", result: "WARNING", log: "truncated"}), nil, 1,
			"red: b warned, but its log was not read: log: unexpected end of JSON input"},
		{"a warning whose log is refused", nil, with("b", fakeEnd{status: "FINISHED", result: "WARNING", log: "refused"}), nil, 1,
			"red: b warned, but its log was not read: log: GET api/log/run-b: 500 Internal Server Error: refused"},
		{"a warning the log does not name", nil, with("b", fakeEnd{status: "FINISHED", result: "WARNING"}), nil, 1, "red: b warned, but its log names no warning"},
		{"another number of modules", nil, asRecorded, func(e expectation) expectation { e.Modules = 5; return e }, 1, "red: 4 modules, PRD-040 ran 5"},
		{"a module interrupted", nil, with("a", fakeEnd{status: "INTERRUPTED", result: "UNKNOWN"}), nil, 1, "red: a ended INTERRUPTED"},
		{"a module that never ends", nil, with("a", fakeEnd{status: "RUNNING"}), nil, 1, "red: a ended TIMEOUT"},
		{"the expected failure still running at the timeout", nil, with("c", fakeEnd{status: "RUNNING", result: "FAILED"}), nil, 1, "red: c ended TIMEOUT"},
		{"a module named outside the folder", []string{"a", "../b"}, asRecorded, nil, 1, "the suite named a module"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := tc.modules
			if ms == nil {
				ms = modules
			}
			exp := recorded
			if tc.exp != nil {
				exp = tc.exp(exp)
			}
			args, evidence := runFixture(t, map[string]expectation{"p2-pkjwt": exp})
			srv, stopped := fakeSuite(t, ms, tc.ends, nil)
			var stdout, stderr bytes.Buffer
			code := run(ctx, append(args, "--suite", srv.URL, "--plans", "p2-pkjwt"), &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String(), tc.says) {
				t.Fatalf("exit %d, want %d, with %q in:\n%s%s", code, tc.code, tc.says, stdout.String(), stderr.String())
			}
			// A module still running at the timeout is stopped before the next starts.
			stops := map[string][]string{"a module that never ends": {"run-a"}, "the expected failure still running at the timeout": {"run-c"}}
			if want := stops[tc.name]; !slices.Equal(stopped(), want) {
				t.Errorf("stopped %v, want %v", stopped(), want)
			}
			var summary []verdict
			readJSON(t, filepath.Join(evidence, "summary.json"), &summary)
			if len(summary) != 1 || summary[0].Green != (tc.code == 0) {
				t.Errorf("summary %+v", summary)
			}
			if tc.code == 0 {
				var kept struct {
					Result moduleResult `json:"result"`
					Log    []logEntry   `json:"log"`
				}
				readJSON(t, filepath.Join(evidence, "p2-pkjwt", "b.json"), &kept)
				if kept.Result.Result != "WARNING" || len(kept.Log) == 0 {
					t.Errorf("evidence of b: %+v", kept)
				}
				if _, err := os.Stat(filepath.Join(evidence, "p2-pkjwt.zip")); err != nil {
					t.Errorf("no export: %v", err)
				}
			}
		})
	}

	// Any red plan makes the run red, whatever comes after it, and the summary holds the verdicts
	// so far as each plan starts.
	t.Run("several plans", func(t *testing.T) {
		more := recorded
		more.Modules = 5
		args, evidence := runFixture(t, map[string]expectation{"p2-mtls": more, "p2-pkjwt": recorded})
		var mu sync.Mutex
		var before []int
		srv, _ := fakeSuite(t, modules, asRecorded, func() {
			var kept []verdict
			if raw, err := os.ReadFile(filepath.Clean(filepath.Join(evidence, "summary.json"))); err == nil {
				_ = json.Unmarshal(raw, &kept)
			}
			mu.Lock()
			before = append(before, len(kept))
			mu.Unlock()
		})
		var stdout, stderr bytes.Buffer
		code := run(ctx, append(args, "--suite", srv.URL, "--plans", " p2-mtls , p2-pkjwt ,"), &stdout, &stderr)
		red, green := strings.Index(stdout.String(), "plan p2-mtls: NOT as expected"), strings.Index(stdout.String(), "plan p2-pkjwt: as expected")
		if code != 1 || red < 0 || green < red {
			t.Fatalf("exit %d, want 1, the red plan then the green one in:\n%s%s", code, stdout.String(), stderr.String())
		}
		var summary []verdict
		readJSON(t, filepath.Join(evidence, "summary.json"), &summary)
		var greens []string
		for _, v := range summary {
			greens = append(greens, fmt.Sprintf("%s=%v", v.Plan, v.Green))
		}
		if got := strings.Join(greens, " "); got != "p2-mtls=false p2-pkjwt=true" {
			t.Errorf("summary %s", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(before, []int{0, 1}) {
			t.Errorf("the summary held %v verdicts as each plan started, want [0 1]", before)
		}
		stdout.Reset()
		stderr.Reset()
		if code := run(ctx, append(args, "--suite", srv.URL, "--plans", " , "), &stdout, &stderr); code != 2 {
			t.Errorf("--plans naming no plan: exit %d: %s", code, stderr.String())
		}
		stderr.Reset()
		if code := run(ctx, append(args, "--suite", srv.URL, "--plans", "p2-pkjwt,p9-none"), &stdout, &stderr); code != 2 ||
			!strings.Contains(stderr.String(), `plan "p9-none" has no expectation`) {
			t.Errorf("--plans naming a plan without an expectation: exit %d: %s", code, stderr.String())
		}
	})
}

func TestWaitWaitsForEachAddress(t *testing.T) {
	var mu sync.Mutex
	calls := []int{0, 0}
	// server i answers 503 to its first failures calls, then answer.
	server := func(i, failures, answer int) *httptest.Server {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if calls[i]++; calls[i] <= failures {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(answer)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	first, second := server(0, 2, http.StatusNotFound), server(1, 1, http.StatusOK)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, append(certPEM(first.Certificate().Raw), certPEM(second.Certificate().Raw)...), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"wait", "--ca-file", ca, "--timeout", "5s", first.URL, second.URL}, &stdout, &stderr)
	mu.Lock()
	got := slices.Clone(calls)
	mu.Unlock()
	if code != 0 || !slices.Equal(got, []int{3, 2}) || !strings.Contains(stdout.String(), "wait: "+first.URL+" answers") ||
		!strings.Contains(stdout.String(), "wait: "+second.URL+" answers") {
		t.Fatalf("exit %d after %v calls: %s%s", code, got, stdout.String(), stderr.String())
	}
	stderr.Reset()
	if code := run(context.Background(), []string{"wait", "--timeout", "100ms", first.URL}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "did not answer") {
		t.Fatalf("an address whose certificate is not trusted: exit %d: %s", code, stderr.String())
	}
}

func TestTheCommandLine(t *testing.T) {
	for _, args := range [][]string{
		nil, {"launch"}, {"setup"}, {"setup", "--out", "x"}, {"register", "--out", "x"},
		{"wait"}, {"wait", "--timeout", "0s", "https://x"}, {"run", "--out", "x"}, {"setup", "--bogus"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: conformance") {
			t.Errorf("%v: exit %d: %s", args, code, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"setup", "--out", t.TempDir(), "--realm-profile", "no-such-file"}, &stdout, &stderr); code != 1 {
		t.Errorf("a missing profile: exit %d", code)
	}
}
