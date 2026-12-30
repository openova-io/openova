package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The tests of PRD-G05 and PRD-G06 run the checks against the fake of
// check_prd_fingate_fake_test.go: one TLS server that plays Keycloak and fingate,
// and a kubectl that plays the Organization, OpenBao and kcadm.sh. Every expected
// value below is restated as a literal; none is read from the check under test.

const (
	fgfG05Org = "gate-prd-g05"
	fgfG06Org = "gate-prd-g06"
)

// fgfRun runs one check against a fresh fake world and returns the world and the run.
func fgfRun(t *testing.T, id, org string, d01 *Step, regions []kube.Region, modes ...string) (*fgfWorld, *runner, CheckResult) {
	t.Helper()
	w := newFgfWorld(t, org, modes...)
	chk := fgtCheck{id: id, org: org, kubectl: w.kubectl, fx: w.fixture()}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{d01}}}
	cc := &CheckContext{Regions: regions}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(id, StateExpectedFail)}}, []Check{chk}, cc, true)
	if len(r.run.Checks) != 1 {
		t.Fatalf("%s %v: the run recorded %d check results, want 1", id, modes, len(r.run.Checks))
	}
	fgfNoSecret(t, w, r, modes)
	return w, r, r.run.Checks[0]
}

func fgfRegions() []kube.Region { return []kube.Region{{ID: "region-a"}, {ID: "region-b"}} }

// fgfNoFQDN is a step D0.1 that names no Sovereign FQDN.
func fgfNoFQDN() *Step {
	return &Step{Journey: "D0", ID: "D0.1", Name: "whoami", Status: Pass, Evidence: Evidence{}}
}

// fgfNoSecret fails when a token, password, key, code or request URI the fake
// handed out shows up in an error or in the evidence of any step.
func fgfNoSecret(t *testing.T, w *fgfWorld, r *runner, modes []string) {
	t.Helper()
	w.mu.Lock()
	secrets := slices.Clone(w.secrets)
	w.mu.Unlock()
	for _, s := range r.run.Steps {
		b, err := json.Marshal(s.Evidence)
		if err != nil {
			t.Fatalf("%v: the evidence of %s is not JSON: %v", modes, s.ID, err)
		}
		text := s.Error + "\n" + string(b)
		if strings.Contains(text, "access_token=") {
			t.Errorf("%v: step %s shows a URL that carries an access token", modes, s.ID)
		}
		for _, sec := range secrets {
			if len(sec) >= 8 && strings.Contains(text, sec) {
				t.Errorf("%v: step %s shows a secret the fake handed out", modes, s.ID)
			}
		}
	}
}

func fgfNames(r *runner) []string {
	out := []string{}
	for _, s := range r.run.Steps {
		out = append(out, s.Name)
	}
	return out
}

func fgfSetUpNames(org string) []string {
	return []string{
		"whoami",
		"the test Organization " + org + " is ready",
		"OpenBao signs a partner certificate for gate-check.wallet." + org + " through the role of the fingate registrar",
		"the sandbox ledger bp-fingate-sandbox is installed in " + org,
		"bp-fingate is installed in " + org + " with the partner certificate pinned",
		"the Organization " + org + " names its realm and the passthrough host fingate",
		"bp-fingate answers at its host through the console Gateway",
	}
}

func TestPrdG05SandboxJourneyPasses(t *testing.T) {
	for _, modes := range [][]string{nil, {"bal-short"}} {
		w, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), modes...)
		if res.Status != Pass {
			t.Fatalf("%v: want PASS, got %s: %s", modes, res.Status, res.Reason)
		}
		want := append(fgfSetUpNames(fgfG05Org),
			"the realm carries the FAPI profile (condition RealmProfileApplied True)",
			"Keycloak publishes the discovery document of the realm",
			"Keycloak issues gate-check.wallet."+fgfG05Org+" a client-credentials token bound to its certificate",
			"fingate creates an account-access consent awaiting authorisation",
			"the test customer alice exists in the realm with a password made for this run",
			"Keycloak accepts a pushed authorisation request naming the consent",
			"alice signs in and authorises acc-0001-01 on the consent page",
			"the code exchange returns tokens naming the consent, bound to the certificate",
			"the consent is Authorised",
			"the accounts call returns exactly acc-0001-01 with its sandbox details",
			"the balances of acc-0001-01 are exactly its sandbox balances",
			"every page of transactions of acc-0001-01 together holds exactly its sandbox transactions",
			"the test customer alice is removed from the realm",
			"the test Organization gate-prd-g05 is removed",
		)
		if got := fgfNames(r); !slices.Equal(got, want) {
			t.Errorf("%v: steps\n%s\nwant\n%s", modes, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if len(w.unknown) != 0 {
			t.Errorf("%v: the check ran commands the fake does not know: %q", modes, w.unknown)
		}
		if w.removes != 1 {
			t.Errorf("%v: the Organization was removed %d times, want once", modes, w.removes)
		}
		if !slices.Equal(w.kcModes, []string{"user-up", "user-down"}) {
			t.Errorf("%v: kcadm.sh ran %q, want the customer made and removed", modes, w.kcModes)
		}
		if w.userPass != "" {
			t.Errorf("%v: the test customer still has a password after the run", modes)
		}
		if !slices.Equal(w.installs, []string{"bp-fingate-sandbox/fingate-sandbox", "bp-fingate/fingate"}) {
			t.Errorf("%v: installs %q", modes, w.installs)
		}
		if !slices.Equal(w.saOps, []string{"create", "delete"}) || w.saExists || w.saAtInstall {
			t.Errorf("%v: service account operations %q (left: %v, present at the install of bp-fingate: %v), want the account made for the signing and removed before the install",
				modes, w.saOps, w.saExists, w.saAtInstall)
		}
		fgfCheckValues(t, w)
	}
}

// TestPrdG05KeepsAnExistingRegistrarAccount: when the service account of the registrar is
// already in the namespace, the check signs with it and leaves it in place.
func TestPrdG05KeepsAnExistingRegistrarAccount(t *testing.T) {
	w, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), "sa-exists")
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s %q:\n%s", res.Status, res.Reason, strings.Join(fgfNames(r), "\n"))
	}
	if len(w.saOps) != 0 || !w.saExists {
		t.Errorf("service account operations %q (present after the run: %v), want none and the account kept", w.saOps, w.saExists)
	}
}

// TestPrdG05ClientFromAzp: a token that names its client only in azp is read as that
// client, as fingate reads it, and the check passes.
func TestPrdG05ClientFromAzp(t *testing.T) {
	_, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), "cc-noclient")
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s %q:\n%s", res.Status, res.Reason, strings.Join(fgfNames(r), "\n"))
	}
}

// fgfCheckValues compares the definitions fingate was installed with to the literal ones.
func fgfCheckValues(t *testing.T, w *fgfWorld) {
	t.Helper()
	if w.leaf == nil || !w.valuesSeen {
		t.Fatal("fingate was installed without a signed certificate")
	}
	want := map[string]any{"definitions": map[string]any{
		"profile": "rw-4.0.0",
		"host":    "fingate.gate-prd-g05.org.test",
		"ledger": map[string]any{
			"target":     "dns:///fingate-sandbox.gate-prd-g05.svc.cluster.local:9090",
			"serverName": "fingate-sandbox.gate-prd-g05.svc",
		},
		"products": []any{"accounts"},
		"partners": []any{map[string]any{
			"id": "gate-check", "legalName": "Gate Check", "contacts": []any{"gate-check@acceptance.invalid"}, "state": "approved",
			"applications": []any{map[string]any{
				"id": "wallet", "clientAuth": "tls_client_auth", "redirectUris": []any{"https://wallet.gate.invalid/callback"},
				"certificates": []any{map[string]any{"sha256": fgfThumb(w.leaf), "notAfter": w.leaf.NotAfter.UTC().Format(time.DateOnly)}},
				"products":     []any{"accounts"},
			}},
		}},
	}}
	got, err := json.Marshal(w.values)
	if err != nil {
		t.Fatalf("the values of fingate are not JSON: %v", err)
	}
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("the values of fingate\n%s\nwant\n%s", got, exp)
	}
}

func TestPrdG06TokenNegativesPass(t *testing.T) {
	w, r, res := fgfRun(t, "PRD-G06", fgfG06Org, priceListD01(), fgfRegions())
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s: %s", res.Status, res.Reason)
	}
	negs := []struct {
		name   string
		status int
		rule   string
	}{
		{"a call without a token", 401, "rule T1: the token is not a compact JWS"},
		{"a token sent with the DPoP scheme", 401, "rule T1: the token is not a compact JWS"},
		{"a token sent in the query", 401, "rule T1: the token is not a compact JWS"},
		{"a Bearer token that is not a compact JWS", 401, "rule T1: the token is not a compact JWS"},
		{"a token signed with RS256", 401, `rule T1: algorithm "RS256" is not allowed`},
		{"an unsigned token (alg none)", 401, `rule T1: algorithm "none" is not allowed`},
		{"a token with a forged signature", 401, "rule T2: the signature does not verify"},
		{"a token of a foreign issuer", 401, `rule T3: iss "https://gate.invalid/realms/x" is not the issuer`},
		{"a token for a foreign audience", 401, `rule T4: aud ["https://gate.invalid"] does not contain "https://fingate.gate-prd-g06.org.test"`},
		{"an expired token", 401, "rule T5: the token expired at "},
		{"a token bound to another certificate", 401, "rule T6: cnf x5t#S256 is not the thumbprint of the client certificate"},
		{"a token of an unknown client", 403, `rule T7: client "gate-check.ghost.gate-prd-g06" is no partner application`},
		{"a token without the scope accounts", 403, `rule T8: scope "accounts" is missing`},
		{"a consent claim on a client-credentials operation", 403, "rule T10: a client-credentials operation was called with a consent claim"},
		{"a token naming an unknown consent", 403, `rule T9: consent "aac-gate-unknown" does not exist`},
		{"a token signed with an unknown key", 401, `rule T2: key "fgt-gate-unknown" is unknown`},
	}
	want := append(fgfSetUpNames(fgfG06Org),
		"Keycloak publishes the discovery document of the realm",
		"a passive PS256 key made for this run is published in the JWKS of the realm",
		"fingate creates a consent with a token signed by that key (positive control)",
	)
	for _, n := range negs {
		want = append(want, fmt.Sprintf("%s is refused with HTTP %d, rule %s", n.name, n.status, strings.Fields(n.rule)[1][:len(strings.Fields(n.rule)[1])-1]))
	}
	want = append(want, "the signing key gate-prd-fingate is removed from the realm", "the test Organization gate-prd-g06 is removed")
	if got := fgfNames(r); !slices.Equal(got, want) {
		t.Fatalf("steps\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i, n := range negs {
		s := r.run.Steps[10+i]
		got, _ := s.Evidence["refusal"].(string)
		if !strings.HasPrefix(got, n.rule) || (n.rule[len(n.rule)-1] != ' ' && got != n.rule) {
			t.Errorf("%s: refusal %q, want %q", n.name, got, n.rule)
		}
		if n.rule == "rule T5: the token expired at " {
			at, err := time.Parse(time.RFC3339, strings.TrimPrefix(got, n.rule))
			if ago := time.Since(at); err != nil || ago < 9*time.Minute || ago > 11*time.Minute {
				t.Errorf("%s: refusal %q does not name an expiry about ten minutes ago", n.name, got)
			}
		}
	}
	if len(w.unknown) != 0 {
		t.Errorf("the check ran commands the fake does not know: %q", w.unknown)
	}
	if !slices.Equal(w.kcModes, []string{"key-up", "key-down"}) {
		t.Errorf("kcadm.sh ran %q, want the key published and removed", w.kcModes)
	}
	if len(w.published) != 0 {
		t.Errorf("%d keys of the run are still published after it", len(w.published))
	}
	if w.removes != 1 {
		t.Errorf("the Organization was removed %d times, want once", w.removes)
	}
}

// TestPrdG06EachRuleIsHeld lets fingate accept, one at a time, the token each
// negative must be refused for; the check then fails on that negative alone.
func TestPrdG06EachRuleIsHeld(t *testing.T) {
	for _, c := range []struct {
		mode string
		want string
	}{
		{"lax-anon", `HTTP 201 (want 401 with "rule T1: the token is not a compact JWS")`},
		{"lax-scheme", `HTTP 201 (want 401 with "rule T1: the token is not a compact JWS")`},
		{"lax-query", `HTTP 201 (want 401 with "rule T1: the token is not a compact JWS")`},
		{"lax-compact", `HTTP 201 (want 401 with "rule T1: the token is not a compact JWS")`},
		{"lax-rs256", `HTTP 201 (want 401 with "rule T1: algorithm \"RS256\" is not allowed")`},
		{"lax-none", `HTTP 201 (want 401 with "rule T1: algorithm \"none\" is not allowed")`},
		{"lax-sig", `HTTP 201 (want 401 with "rule T2: the signature does not verify")`},
		{"lax-iss", `HTTP 201 (want 401 with "rule T3: iss \"https://gate.invalid/realms/x\" is not the issuer")`},
		{"lax-aud", `HTTP 201 (want 401 with "rule T4: aud [\"https://gate.invalid\"] does not contain \"https://fingate.gate-prd-g06.org.test\"")`},
		{"lax-exp", `HTTP 201 (want 401 with "rule T5: the token expired at `},
		{"lax-cnf", `HTTP 201 (want 401 with "rule T6: cnf x5t#S256 is not the thumbprint of the client certificate")`},
		{"lax-client", `HTTP 201 (want 403 with "rule T7: client \"gate-check.ghost.gate-prd-g06\" is no partner application")`},
		{"lax-scope", `HTTP 201 (want 403 with "rule T8: scope \"accounts\" is missing")`},
		{"lax-T10", `HTTP 201 (want 403 with "rule T10: a client-credentials operation was called with a consent claim")`},
		{"lax-T9", `HTTP 200 (want 403 with "rule T9: consent \"aac-gate-unknown\" does not exist")`},
		{"lax-kid", `HTTP 201 (want 401 with "rule T2: key \"fgt-gate-unknown\" is unknown")`},
	} {
		_, r, res := fgfRun(t, "PRD-G06", fgfG06Org, priceListD01(), fgfRegions(), c.mode)
		if res.Status != Fail || !strings.Contains(res.Reason, c.want) {
			t.Errorf("%s: want FAIL with %q, got %s %q", c.mode, c.want, res.Status, res.Reason)
		}
		if got := failedSteps(r); len(got) != 1 {
			t.Errorf("%s: %d steps failed, want only the negative of the rule: %q", c.mode, len(got), got)
		}
		if len(r.run.Steps) != 28 {
			t.Errorf("%s: %d steps, want 28", c.mode, len(r.run.Steps))
		}
	}
}

// TestPrdG06RefusalShape keeps the status of the refusal of rule T8 right and
// breaks its shape instead; the check fails on that negative alone.
func TestPrdG06RefusalShape(t *testing.T) {
	for _, c := range []struct {
		mode string
		want string
	}{
		{"ref-challenge", `the HTTP 403 carries WWW-Authenticate "Bearer error=\"invalid_token\"", want none`},
		{"ref-iid", `the refusal echoes x-fapi-interaction-id "fgf-other-interaction", want "`},
		{"ref-text", "the HTTP 403 answer is not a JSON error: a body of 9 bytes"},
		{"ref-code", `the refusal has the ErrorCode "UK.OBIE.Unexpected", want NARR`},
		{"ref-msg", `the refusal says "rule T8: the scope is missing", want "rule T8: scope \"accounts\" is missing"`},
		{"ref-two", "the refusal lists 2 errors, want exactly one"},
	} {
		_, r, res := fgfRun(t, "PRD-G06", fgfG06Org, priceListD01(), fgfRegions(), c.mode)
		if res.Status != Fail || !strings.Contains(res.Reason, c.want) {
			t.Errorf("%s: want FAIL with %q, got %s %q", c.mode, c.want, res.Status, res.Reason)
		}
		failed := []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.Name)
			}
		}
		if !slices.Equal(failed, []string{"a token without the scope accounts is refused with HTTP 403, rule T8"}) {
			t.Errorf("%s: failed steps %q, want only the negative of rule T8", c.mode, failed)
		}
	}
}

// TestFgtFailures breaks one thing at a time; the check fails with a sentence
// that names it, stops where it must and still cleans up after itself.
func TestFgtFailures(t *testing.T) {
	g05, g06 := "PRD-G05", "PRD-G06"
	for _, c := range []struct {
		id, mode string
		noFQDN   bool
		steps    int
		want     string
	}{
		{g05, "ensure", false, 3, "the Organization gate-prd-g05 did not become Ready"},
		{g06, "ensure", false, 3, "the Organization gate-prd-g06 did not become Ready"},
		{g05, "org-no-host", false, 7, "the label fingate in spec.tenantPublic.passthroughHosts"},
		{g05, "", true, 7, "step D0.1 named no Sovereign FQDN, so the issuer of the realm is unknown"},
		{g05, "bao-nopod", false, 4, "no running OpenBao server pod in namespace openbao"},
		{g05, "bao-login", false, 4, "the token of gate-prd-g05/fingate-registrar could not log in to OpenBao with role fingate-registrar"},
		{g05, "bao-denied", false, 4, "OpenBao denied role fingate-registrar the signing of gate-check.wallet.gate-prd-g05 at pki-partner/sign/fingate-partner (HTTP 403)"},
		{g05, "bao-unrevoked", false, 4, "the OpenBao login of the signing was not revoked"},
		{g05, "bao-exec", false, 4, "the signing script in openbao/openbao-0 failed; its output is not shown"},
		{g05, "sa-token-empty", false, 4, "the API server returned no token for gate-prd-g05/fingate-registrar"},
		{g05, "sa-get-error", false, 4, "reading the service account gate-prd-g05/fingate-registrar"},
		{g05, "sa-create-error", false, 4, "making the service account gate-prd-g05/fingate-registrar for the signing"},
		{g05, "sa-delete-error", false, 4, "removing the service account gate-prd-g05/fingate-registrar made for the signing"},
		{g05, "cert-server", false, 4, "the signed certificate also allows server authentication; a partner certificate is client-only"},
		{g05, "cert-ca", false, 4, "the signed certificate is not signed by data.issuing_ca"},
		{g05, "cert-dns", false, 4, "the signed certificate names more than its client and URI"},
		{g05, "cert-cn", false, 4, `the signed certificate names the common name "gate-check.other.gate-prd-g05", want gate-check.wallet.gate-prd-g05`},
		{g05, "cert-issuer", false, 4, `data.issuing_ca is "gate partner root CA", not a partner intermediate`},
		{g05, "sandbox-none", false, 5, "0 Services in gate-prd-g05 carry the label catalyst.openova.io/blueprint=bp-fingate-sandbox, want exactly one"},
		{g05, "install-sandbox", false, 5, "installing bp-fingate-sandbox: the HelmRelease bp-fingate-sandbox did not become Ready"},
		{g05, "gw-404", false, 8, "the console Gateway does not pass fingate.gate-prd-g05.org.test through to fingate"},
		{g05, "gw-nochallenge", false, 8, `the HTTP 401 carries WWW-Authenticate "", want "Bearer error=\"invalid_token\""`},
		{g05, "profile-false", false, 9, "RealmProfileApplied is False (Pending): the FAPI profile is not applied yet"},
		{g05, "disc-issuer", false, 10, `the discovery document names the issuer "https://auth.sov.test/realms/other", want "https://auth.sov.test/realms/org-gate-prd-g05"`},
		{g05, "cc-nocnf", false, 11, "the access token carries no cnf x5t#S256: Keycloak did not bind it to the client certificate"},
		{g05, "cc-refused", false, 11, `no client-credentials token from Keycloak for gate-check.wallet.gate-prd-g05 over mutual TLS`},
		{g05, "cc-refused", false, 11, `HTTP 400: error "unauthorized_client": "the client is disabled"`},
		{g05, "org-norealm", false, 7, "the Organization object of gate-prd-g05 lacks status.perOrgRealm.realmName"},
		{g05, "org-nodomain", false, 6, "the Organization object of gate-prd-g05 names no spec.tenantPublic.parentDomain, so the host of fingate is unknown"},
		{g05, "org-read-error", false, 6, "reading the Organization objects: the server is currently unable to handle the request"},
		{g05, "org-read-json", false, 6, "the Organization list is not JSON"},
		{g05, "bao-empty", false, 4, "the signing script returned no readable answer of pki-partner/sign/fingate-partner"},
		{g05, "cert-pem", false, 4, "data.issuing_ca of pki-partner/sign/fingate-partner holds no PEM certificate"},
		{g05, "cert-key", false, 4, "the signed certificate does not carry the public key of the request"},
		{g05, "cert-uri", false, 4, "the signed certificate names the URIs"},
		{g05, "cert-noclient", false, 4, "the signed certificate lacks the client-authentication key usage"},
		{g05, "svc-noport", false, 5, "the Service gate-prd-g05/fingate-sandbox names no port"},
		{g05, "profile-none", false, 9, "the Organization object of gate-prd-g05 has no condition RealmProfileApplied"},
		{g05, "org-gone", false, 9, "the realm org-gate-prd-g05 does not carry the FAPI profile"},
		{g05, "org-gone", false, 9, "no Organization object of gate-prd-g05"},
		{g05, "disc-http", false, 10, `the discovery document names the jwks_uri "http://auth.sov.test/realms/org-gate-prd-g05/protocol/openid-connect/certs", want an https URL`},
		{g05, "cc-client", false, 11, `the access token names client_id "other.wallet" and azp "other.wallet", want gate-check.wallet.gate-prd-g05`},
		{g05, "cc-azp", false, 11, `the access token names client_id "gate-check.wallet.gate-prd-g05" and azp "gate-check.other.gate-prd-g05", want gate-check.wallet.gate-prd-g05`},
		{g05, "cc-scope", false, 11, `the access token has the scope "openid", want it to contain accounts`},
		{g05, "cc-iss", false, 11, `the access token names the issuer "https://auth.sov.test/realms/other", want "https://auth.sov.test/realms/org-gate-prd-g05"`},
		{g05, "cc-aud", false, 11, `the access token names the audience ["https://other.test"], want it to contain "https://fingate.gate-prd-g05.org.test"`},
		{g05, "cc-x5t", false, 11, `the access token has cnf x5t#S256 "AAAA"`},
		{g05, "cc-type", false, 11, `the token_type is "DPoP", want Bearer`},
		{g05, "cc-jws", false, 11, "the access token: it is not a compact JWS"},
		{g05, "consent-status", false, 12, `the consent has Status "Authorised", want AwaitingAuthorisation`},
		{g05, "consent-code", false, 12, "HTTP 200 (want 201)"},
		{g05, "consent-iid", false, 12, `the answer echoes x-fapi-interaction-id "fgf-other-interaction"`},
		{g05, "consent-id", false, 12, `the consent has ConsentId "con-0001", want an aac- identifier`},
		{g05, "consent-self", false, 12, `the consent links Self "https://fingate.gate-prd-g05.org.test/other/aac-0001"`},
		{g05, "kc-userup", false, 14, "kcadm.sh user-up in keycloak/keycloak-0 failed; its output is not shown because it may hold a credential"},
		{g05, "par-refused", false, 15, "the pushed authorisation request was refused: "},
		{g05, "login-noform", false, 16, "the authorisation endpoint shows no login form"},
		{g05, "login-loop", false, 16, "redirected more than 5 times"},
		{g05, "login-action", false, 16, "the form kc-form-login does not post to the host of the realm"},
		{g05, "login-offhost", false, 16, "redirected to https://evil.gate.invalid, neither the realm nor the callback"},
		{g05, "consent-noform", false, 16, "after the login the realm shows no consent form"},
		{g05, "consent-offers", false, 16, "want it to offer acc-0001-01"},
		{g05, "cb-state", false, 16, "the callback carries a state other than the one sent"},
		{g05, "cb-error", false, 16, `the callback carries the error "access_denied"`},
		{g05, "idt-nonce", false, 17, "the ID token carries a nonce other than the one sent"},
		{g05, "code-refused", false, 17, `the code exchange was refused: HTTP 400: error "invalid_grant": "the code, the redirect or the verifier does not match"`},
		{g05, "idt-iss", false, 17, `the ID token names the issuer "https://auth.sov.test/realms/other", want "https://auth.sov.test/realms/org-gate-prd-g05"`},
		{g05, "idt-aud", false, 17, `the ID token names the audience ["other.wallet"], want it to contain gate-check.wallet.gate-prd-g05`},
		{g05, "idt-intent", false, 17, `the ID token names openbanking_intent_id "aac-9999", want the consent "aac-0001"`},
		{g05, "at-intent", false, 17, `the access token names openbanking_intent_id "aac-9999", want the consent "aac-0001"`},
		{g05, "consent-stays", false, 18, `the consent has Status "AwaitingAuthorisation", want Authorised`},
		{g05, "consent-other", false, 18, `the answer names the consent "aac-0002", want "aac-0001"`},
		{g05, "acct-two", false, 19, "the accounts call returns 2 accounts, want exactly acc-0001-01, the one authorised"},
		{g05, "acct-nick", false, 19, `has Nickname "Savings", want "Everyday"`},
		{g05, "acct-500", false, 19, "GET /open-banking/v4.0/aisp/accounts answered HTTP 500 (want 200): a body of 26 bytes"}, // "the ledger is unavailable\n"
		{g05, "acct-iid", false, 19, `GET /open-banking/v4.0/aisp/accounts echoes x-fapi-interaction-id "fgf-other-interaction"`},
		{g05, "acct-open", false, 19, `the account has OpeningDate "2019-04-02T09:00:00Z", want "2019-04-01T09:00:00Z"`},
		{g05, "acct-ids", false, 19, "the account lists 2 account identifications, want exactly one"},
		{g05, "acct-name", false, 19, `the account identification has Name "Bob Sample", want "Alice Sample"`},
		{g05, "bal-amount", false, 20, `"2443.21"`},
		{g05, "bal-dup", false, 20, "the balances list CLBD twice"},
		{g05, "bal-missing", false, 20, "the balances list 1 entries, want exactly CLBD and ITAV"},
		{g05, "tx-amount", false, 21, `"64.31"`},
		{g05, "tx-missing", false, 21, "the transactions lack tx-0001-01-3, booked on 2026-01-09"},
		{g05, "tx-foreign", false, 21, `the transactions list "tx-0002-01-1", which is not a sandbox transaction of acc-0001-01`},
		{g05, "tx-loop", false, 21, "points back at a page already read"},
		{g05, "tx-host", false, 21, "is not on fingate.gate-prd-g05.org.test"},
		{g05, "tx-endless", false, 21, "the transactions span more than 20 pages"},
		{g05, "svc-two", false, 5, "2 Services in gate-prd-g05 carry the label"},
		{g05, "cert-email", false, 4, "wallet@gate.invalid"},
		{g05, "cert-ip", false, 4, "192.0.2.7"},
		{g05, "cert-any", false, 4, "signed certificate"},
		{g05, "disc-nopar", false, 10, "names no pushed_authorization_request_endpoint"},
		{g05, "auth-cb", false, 16, "redirected to the callback without a login"},
		{g05, "login-cb", false, 16, "redirected to the callback without the consent page"},
		{g05, "decide-nocb", false, 16, "did not redirect to the callback"},
		{g05, "cb-iss", false, 16, `the callback names the issuer "https://auth.sov.test/realms/other"`},
		{g05, "cb-nocode", false, 16, "the callback carries no code"},
		{g05, "at-iss", false, 17, "https://auth.sov.test/realms/other"},
		{g05, "at-aud", false, 17, "https://other.test"},
		{g05, "at-x5t", false, 17, "x5t#S256"},
		{g05, "acct-status", false, 19, `"Disabled"`},
		{g05, "acct-cur", false, 19, `"EUR"`},
		{g05, "acct-cat", false, 19, `"Business"`},
		{g05, "acct-type", false, 19, `"CASH"`},
		{g05, "acct-id", false, 19, `"acc-0001-02"`},
		{g05, "acct-scheme", false, 19, `"UK.OBIE.IBAN"`},
		{g05, "acct-ident", false, 19, `"00000110000002"`},
		{g05, "ais-json", false, 19, "answered no JSON"},
		{g05, "bal-type", false, 20, `the balances list the type "OPBD", want only CLBD and ITAV`},
		{g05, "bal-acct", false, 20, `"acc-0001-02"`},
		{g05, "bal-cur", false, 20, `"EUR"`},
		{g05, "bal-ind", false, 20, `"Debit"`},
		{g05, "tx-dup", false, 21, "twice"},
		{g05, "tx-acct", false, 21, `"acc-0001-02"`},
		{g05, "tx-status", false, 21, `"Pending"`},
		{g05, "tx-date", false, 21, `"2026-01-03T08:00:00Z"`},
		{g05, "tx-cur", false, 21, `"EUR"`},
		{g05, "tx-ind", false, 21, `"Debit"`},
		{g05, "kc-userdown", false, 21, "kcadm.sh user-down in keycloak/keycloak-0 did not finish"},
		{g05, "remove", false, 21, "the Organization gate-prd-g05 was not deleted"},
		{g06, "disc-issuer", false, 9, `the discovery document names the issuer "https://auth.sov.test/realms/other", want "https://auth.sov.test/realms/org-gate-prd-g06"`},
		{g06, "jwks-missing", false, 11, "the key gate-prd-fingate is not published"},
		{g06, "control-unknown", false, 12, "fingate does not accept a token signed with the key"},
		{g06, "kc-keydown", false, 28, "kcadm.sh key-down in keycloak/keycloak-0 did not finish"},
		{g06, "remove", false, 28, "the Organization gate-prd-g06 was not deleted"},
	} {
		org := map[string]string{g05: fgfG05Org, g06: fgfG06Org}[c.id]
		d01 := priceListD01()
		if c.noFQDN {
			d01 = fgfNoFQDN()
		}
		var modes []string
		if c.mode != "" {
			modes = []string{c.mode}
		}
		w, r, res := fgfRun(t, c.id, org, d01, fgfRegions(), modes...)
		label := c.id + " " + c.mode
		if res.Status != Fail || !strings.Contains(res.Reason, c.want) {
			t.Errorf("%s: want FAIL with %q, got %s %q", label, c.want, res.Status, res.Reason)
		}
		if len(r.run.Steps) != c.steps {
			t.Errorf("%s: %d steps, want %d:\n%s", label, len(r.run.Steps), c.steps, strings.Join(fgfNames(r), "\n"))
		}
		if last := r.run.Steps[len(r.run.Steps)-1].Name; last != "the test Organization "+org+" is removed" {
			t.Errorf("%s: the last step is %q, want the removal of the Organization", label, last)
		}
		if w.removes != 1 {
			t.Errorf("%s: the Organization was removed %d times, want once", label, w.removes)
		}
		for up, down := range map[string]string{"user-up": "user-down", "key-up": "key-down"} {
			if slices.Contains(w.kcModes, up) && !slices.Contains(w.kcModes, down) {
				t.Errorf("%s: kcadm.sh ran %s but not %s", label, up, down)
			}
		}
	}
}

// TestPrdG06ControlWaitsForTheKey lets fingate learn the published key only on its
// third look, as a key cache does; the control call waits for it and the check passes.
func TestPrdG06ControlWaitsForTheKey(t *testing.T) {
	w, r, res := fgfRun(t, "PRD-G06", fgfG06Org, priceListD01(), fgfRegions(), "control-late")
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s %q:\n%s", res.Status, res.Reason, strings.Join(fgfNames(r), "\n"))
	}
	if w.misses != 2 {
		t.Errorf("fingate missed the key %d times, want 2 before it accepts the token", w.misses)
	}
}

// TestPrdG05SendsTheIntermediate: OpenBao signs with the partner intermediate and the
// gateway trusts only the root, so the check must send the intermediate with its certificate.
func TestPrdG05SendsTheIntermediate(t *testing.T) {
	w, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions())
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s %q:\n%s", res.Status, res.Reason, strings.Join(fgfNames(r), "\n"))
	}
	if w.leaf == nil || w.leaf.Issuer.CommonName != "gate region partner intermediate" {
		t.Errorf("the partner certificate was not signed by the intermediate, so the chain was not exercised")
	}
}

func TestFgtForge(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"a.b.", "a.b."},
		{"a.b.AAAA", "a.b.AAD_"},
		{"a.b.!!", "a.b.!!"},
		{"h.p.AQID", "h.p.AQL8"},
	} {
		if got := fgtForge(c.in); got != c.want {
			t.Errorf("fgtForge(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFgtKCError(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{400, `{"error":"invalid_grant","error_description":"x"}`, `HTTP 400: error "invalid_grant": "x"`},
		{401, `{"error":"invalid_client"}`, `HTTP 401: error "invalid_client": ""`},
		{502, `<html>`, "HTTP 502, not a JSON error"},
		{400, `{"error_description":"x"}`, "HTTP 400, not a JSON error"},
		{400, ``, "HTTP 400, not a JSON error"},
	} {
		if got := fgtKCError(c.status, []byte(c.body)); got != c.want {
			t.Errorf("fgtKCError(%d, %q) = %q, want %q", c.status, c.body, got, c.want)
		}
	}
}

// TestFgtNilFixtureIsTheLiveOne: a check made without a fixture, as init registers
// both, reaches the Sovereign through the live fixture. The test swaps the live
// Organization calls for fakes that answer with literal sentences and restores them.
func TestFgtNilFixtureIsTheLiveOne(t *testing.T) {
	saved := fgtLive
	t.Cleanup(func() { fgtLive = saved })
	removed := []string{}
	fgtLive.ensure = func(_ context.Context, _ *CheckContext, slug string) error {
		return fmt.Errorf("the live fixture was asked for the Organization %s", slug)
	}
	fgtLive.remove = func(_ context.Context, _ *CheckContext, slug string) error {
		removed = append(removed, slug)
		return nil
	}
	w := newFgfWorld(t, fgfG06Org)
	chk := fgtCheck{id: "PRD-G06", org: fgfG06Org, kubectl: w.kubectl}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{priceListD01()}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry("PRD-G06", StateExpectedFail)}}, []Check{chk}, &CheckContext{Regions: fgfRegions()}, true)
	if len(r.run.Checks) != 1 {
		t.Fatalf("the run recorded %d check results, want 1", len(r.run.Checks))
	}
	want := "the live fixture was asked for the Organization gate-prd-g06"
	if res := r.run.Checks[0]; res.Status != Fail || !strings.Contains(res.Reason, want) {
		t.Errorf("want FAIL with %q, got %s %q", want, res.Status, res.Reason)
	}
	if !slices.Equal(removed, []string{"gate-prd-g06"}) {
		t.Errorf("the live fixture removed %q, want the Organization gate-prd-g06 once", removed)
	}
}

// TestPrdG05RefusesFingateUnderThePublicRoot: the fake serves fingate's host with a
// certificate under the public root, the one the public trust holds; fingate's host
// is trusted only through the issuing CA and its chain, so the call is refused.
func TestPrdG05RefusesFingateUnderThePublicRoot(t *testing.T) {
	_, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), "fingate-public")
	want := "certificate signed by unknown authority"
	if res.Status != Fail || !strings.Contains(res.Reason, want) {
		t.Errorf("want FAIL with %q, got %s %q", want, res.Status, res.Reason)
	}
	if got := fgfNames(r); len(got) != 8 || got[6] != "bp-fingate answers at its host through the console Gateway" {
		t.Errorf("want the run to stop at the call through the Gateway, got steps\n%s", strings.Join(got, "\n"))
	}
}

// TestPrdG05RefusesTheAuthServerUnderThePartnerRoot: the fake serves the
// authorization server's host under the partner root; that host is trusted only
// through the public trust, so the first call to it is refused.
func TestPrdG05RefusesTheAuthServerUnderThePartnerRoot(t *testing.T) {
	_, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), "auth-partner")
	want := "certificate signed by unknown authority"
	if res.Status != Fail || !strings.Contains(res.Reason, want) {
		t.Errorf("want FAIL with %q, got %s %q", want, res.Status, res.Reason)
	}
	if got := fgfNames(r); len(got) != 10 || got[8] != "Keycloak publishes the discovery document of the realm" {
		t.Errorf("want the run to stop at the discovery document, got steps\n%s", strings.Join(got, "\n"))
	}
}

// TestPrdG05SubdomainNamesTheHost: an Organization whose subdomain differs from
// its slug puts fingate at fingate.<subdomain>.<parent>, in lower case.
func TestPrdG05SubdomainNamesTheHost(t *testing.T) {
	_, r, res := fgfRun(t, "PRD-G05", fgfG05Org, priceListD01(), fgfRegions(), "org-sub")
	if res.Status != Pass {
		t.Fatalf("want PASS, got %s: %s", res.Status, res.Reason)
	}
	if got, _ := r.run.Steps[4].Evidence["host"].(string); got != "fingate.sub-gate-prd-g05.org.test" {
		t.Errorf("the install names the host %q, want fingate.sub-gate-prd-g05.org.test", got)
	}
}

func TestFgtNoRegion(t *testing.T) {
	for _, id := range []string{"PRD-G05", "PRD-G06"} {
		w, r, res := fgfRun(t, id, fgfG05Org, priceListD01(), nil)
		if res.Status != Fail || !strings.Contains(res.Reason, "the run has no region") {
			t.Errorf("%s: want FAIL with the run has no region, got %s %q", id, res.Status, res.Reason)
		}
		if w.removes != 0 || len(w.installs) != 0 {
			t.Errorf("%s: a run without a region touched the Organization", id)
		}
		if len(r.run.Steps) != 2 {
			t.Errorf("%s: %d steps, want D0.1 and the error of the check", id, len(r.run.Steps))
		}
	}
}

func TestFgtRegistered(t *testing.T) {
	want := map[string]string{"PRD-G05": "gate-prd-g05", "PRD-G06": "gate-prd-g06"}
	for _, c := range RegisteredChecks() {
		f, ok := c.(fgtCheck)
		if !ok {
			continue
		}
		if want[c.ID()] != f.org || f.kubectl == nil || f.fx != nil {
			t.Errorf("%s is registered with the Organization %q, kubectl set %t, a fixture %t", c.ID(), f.org, f.kubectl != nil, f.fx != nil)
		}
		delete(want, c.ID())
	}
	if len(want) != 0 {
		t.Errorf("not registered: %v", want)
	}
}

// fgfStubBao plays bao under sh: it logs the arguments of each call, each in brackets,
// and the standard input of the login.
const fgfStubBao = `{ printf bao; for a in "$@"; do printf ' [%s]' "$a"; done; echo; } >> "$LOG"
case "$1 $2" in
"write -field=token") printf 'stdin=%s\n' "$(cat)" >> "$LOG"; echo s.stub ;;
"write -format=json") case "$STUB_SIGN" in ok) echo '{"data":{}}' ;; denied) echo 'Code: 403. permission denied' >&2; exit 2 ;; *) echo 'Code: 500' >&2; exit 2 ;; esac ;;
"token revoke") ;;
*) exit 3 ;;
esac
`

// fgfStubKC plays kcadm.sh, logging the same way; a lookup fails when STUB_GET is fail.
const fgfStubKC = `#!/bin/sh
{ printf kc; for a in "$@"; do printf ' [%s]' "$a"; done; echo; } >> "$LOG"
case "$1" in
config) printf 'env KC_CLI_PASSWORD=%s\n' "${KC_CLI_PASSWORD-unset}" >> "$LOG" ;;
delete) ;;
get) [ "$STUB_GET" = fail ] && exit 1; echo id-1; echo id-2 ;;
create) printf 'stdin=%s\n' "$(cat)" >> "$LOG" ;;
*) exit 3 ;;
esac
`

// fgfAdminPass is the Keycloak admin password fgfShell gives the scripts.
const fgfAdminPass = "stub-admin-pass-9876543210"

// fgfShell runs input, a script of the checks, under `sh -s` with the stubs: bao is a
// function that runs the bao stub, and the kcadm.sh path of input becomes the kcadm.sh
// stub. It returns the output, the log of the stubs and the error.
func fgfShell(t *testing.T, input string, env ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	kc, bao, log := filepath.Join(dir, "kcadm.sh"), filepath.Join(dir, "bao"), filepath.Join(dir, "log")
	pass := filepath.Join(dir, "admin-password") // the Pod holds the password as a file, never as a variable
	if err := os.WriteFile(pass, []byte(fgfAdminPass), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kc, []byte(fgfStubKC), 0o700); err != nil { //nolint:gosec // the stub runs as kcadm.sh
		t.Fatal(err)
	}
	if err := os.WriteFile(bao, []byte(fgfStubBao), 0o600); err != nil {
		t.Fatal(err)
	}
	input = strings.Replace(input, "k="+shellQuote(fgtKCAdm), "k="+shellQuote(kc), 1)
	cmd := exec.Command("sh", "-s")
	cmd.Stdin = strings.NewReader("bao() { sh \"$STUB_BAO\" \"$@\"; }\n" + input)
	cmd.Env = append(os.Environ(), append([]string{"LOG=" + log, "STUB_BAO=" + bao,
		"KC_BOOTSTRAP_ADMIN_USERNAME=admin", "KC_BOOTSTRAP_ADMIN_PASSWORD_FILE=" + pass}, env...)...)
	out, err := cmd.Output()
	b, _ := os.ReadFile(filepath.Clean(log))
	return string(out), string(b), err
}

func TestFgtSignScriptCallsBao(t *testing.T) {
	const jwt = "eyJ.stub-sa-token.sig"
	in := fgtSignInput(jwt, "CSR-PEM", "client-1", "urn:x:wallet")
	if strings.Contains(fgtSignScript, "/tmp/") {
		t.Error("the signing script writes a file in the OpenBao container")
	}
	for _, c := range []struct{ sign, want string }{{"ok", "result=ok"}, {"denied", "result=denied"}, {"error", "result=error"}} {
		out, log, err := fgfShell(t, in, "STUB_SIGN="+c.sign)
		if err != nil {
			t.Fatalf("%s: %v", c.sign, err)
		}
		for _, w := range []string{"login=ok", c.want, "revoked=yes"} {
			if !strings.Contains(out, w) {
				t.Errorf("%s: the output %q lacks %s", c.sign, out, w)
			}
		}
		for _, w := range []string{
			"bao [write] [-field=token] [auth/kubernetes/login] [role=fingate-registrar] [jwt=-]\nstdin=" + jwt + "\n",
			"bao [write] [-format=json] [pki-partner/sign/fingate-partner] [csr=CSR-PEM] [common_name=client-1] [uri_sans=urn:x:wallet] [exclude_cn_from_sans=true] [ttl=2h]\n",
			"bao [token] [revoke] [-self]\n",
		} {
			if !strings.Contains(log, w) {
				t.Errorf("%s: no call %q in\n%s", c.sign, w, log)
			}
		}
		if strings.Contains(strings.ReplaceAll(log, "stdin="+jwt, ""), jwt) {
			t.Errorf("%s: the service-account token is on an argument list:\n%s", c.sign, log)
		}
	}
}

func TestFgtKCScriptCallsKcadm(t *testing.T) {
	const pass, key = "stub-password-0123456789", "c3R1Yi1rZXk="
	for _, c := range []struct {
		mode, name, what, q string
		body                []byte
		stdin               []string
	}{
		{"user-up", "alice", "users", "username=alice", fgtUserBody("alice", pass), []string{`"credentials":[{"temporary":false,"type":"password","value":"` + pass + `"}]`, `"username":"alice"`}},
		{"user-down", "alice", "users", "username=alice", nil, nil},
		{"key-up", "gate-prd-fingate", "components", "name=gate-prd-fingate", fgtKeyBody("gate-prd-fingate", key), []string{`"active":["false"]`, `"algorithm":["PS256"]`, `"privateKey":["` + key + `"]`, `"providerId":"rsa"`}},
		{"key-down", "gate-prd-fingate", "components", "name=gate-prd-fingate", nil, nil},
	} {
		out, log, err := fgfShell(t, fgtKCInput("realm-x", c.mode, c.name, c.body))
		if err != nil || !strings.Contains(out, "done=yes") {
			t.Fatalf("%s: %v %q\n%s", c.mode, err, out, log)
		}
		// The login gets the admin password in KC_CLI_PASSWORD, the stub's next line.
		calls := []string{"kc [config] [credentials] ", "[--realm] [master] [--user] [admin]\nenv KC_CLI_PASSWORD=" + fgfAdminPass + "\n",
			"kc [get] [" + c.what + "] [-q] [" + c.q + "] [-q] [exact=true] ",
			"kc [delete] [" + c.what + "/id-1] ", "kc [delete] [" + c.what + "/id-2] ", "[-r] [realm-x]\n"}
		if c.body != nil {
			calls = append(calls, "kc [create] ["+c.what+"] [-f] [-] ")
		} else if strings.Contains(log, "[create]") {
			t.Errorf("%s: creates:\n%s", c.mode, log)
		}
		for _, w := range append(calls, c.stdin...) {
			if !strings.Contains(log, w) {
				t.Errorf("%s: no %q in\n%s", c.mode, w, log)
			}
		}
		for _, line := range strings.Split(log, "\n") {
			for _, secret := range []string{fgfAdminPass, pass, key} {
				if strings.HasPrefix(line, "kc ") && strings.Contains(line, secret) {
					t.Errorf("%s: the secret %s is on an argument list: %s", c.mode, secret, line)
				}
			}
		}
	}
}

func TestFgtKCScriptStopsOnAFailedLookup(t *testing.T) {
	for _, mode := range []string{"user-down", "key-down", "user-up"} {
		out, log, err := fgfShell(t, fgtKCInput("realm-x", mode, "alice", []byte("{}")), "STUB_GET=fail")
		if err == nil || strings.Contains(out, "done=yes") {
			t.Errorf("%s: a failed lookup ended with %v and %q", mode, err, out)
		}
		if strings.Contains(log, "[delete]") || strings.Contains(log, "[create]") {
			t.Errorf("%s: the script went on after a failed lookup:\n%s", mode, log)
		}
	}
}
