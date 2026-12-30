package suite

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// PRD-G12 — Payment journey. A partner application with the products accounts and
// payments signs a domestic payment consent with a key the realm publishes, the key set
// fingate reads from the application's jwksUri. fingate creates the consent, answers a
// replay of the same request with the same consent, refuses another body under the same
// idempotency key, a request signed for another trust anchor and a request without an
// idempotency key, and refuses a payment without a consent (rule T9). Every answer is
// signed with the transit key the chart names in OpenBao, and the check verifies each
// signature with the public key it reads from OpenBao as fingate's own service account.

const (
	fgpG12ID     = "PRD-G12"
	fgpOrg       = "gate-prd-g12"
	fgpScope     = "payments"
	fgpBase      = "/open-banking/v4.0/pisp"
	fgpConsents  = fgpBase + "/domestic-payment-consents"
	fgpPayments  = fgpBase + "/domestic-payments"
	fgpSigHeader = "x-jws-signature"
	fgpIdemHdr   = "x-idempotency-key"
	fgpKey       = "payments"              // the name of the signing key in values.signing.key
	fgpKid       = "gate-prd-g12-payments" // the kid fingate puts on its answers
	fgpTAN       = "acceptance.invalid"    // the trust anchor of the signatures
	fgpBaoRole   = "workload"              // the kubernetes auth role of OpenBao for workloads
	fgpSA        = "fingate-api"           // the service account of fingate's API
	fgpIAT       = "http://openbanking.org.uk/iat"
	fgpISS       = "http://openbanking.org.uk/iss"
	fgpTANClaim  = "http://openbanking.org.uk/tan"
)

// fgpProducts are every product the schema of bp-fingate names.
var fgpProducts = []any{"accounts", "payments", "funds-confirmation", "vrp"}

func fgpBody(amount string) []byte {
	return []byte(`{"Data":{"Initiation":{"InstructionIdentification":"instr-1","EndToEndIdentification":"e2e-1","InstructedAmount":{"Amount":"` + amount +
		`","Currency":"GBP"},"CreditorAccount":{"SchemeName":"UK.OBIE.SortCodeAccountNumber","Identification":"08080021325698","Name":"ACME Inc"},"RemittanceInformation":{"Unstructured":["FRESCO-101"]}}},"Risk":{}}`)
}

type fgpCheck struct {
	id, org string
	kubectl kubectlFunc
	fx      *fgtFixture
}

func (c fgpCheck) ID() string { return c.id }

func init() {
	RegisterCheck(fgpCheck{id: fgpG12ID, org: fgpOrg, kubectl: kube.Region.Run})
}

type fgpRun struct {
	*fgtRun
	jwks      string
	bank      *rsa.PublicKey
	consentID string
	idem      string
}

func (c fgpCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &fgtLive
	}
	p := &fgpRun{fgtRun: &fgtRun{c: fgtCheck{id: c.id, org: c.org, kubectl: c.kubectl, fx: fx}, fx: fx, cc: cc, region: cc.Regions[0]}}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, c.id, n, name, fn)
	}
	defer step("the test Organization "+c.org+" is removed", func(Evidence) error {
		return fx.remove(context.WithoutCancel(ctx), cc, c.org)
	})
	defer p.close()
	if !p.setUp(ctx, step) {
		return nil
	}
	p.journey(ctx, step)
	return nil
}

func (p *fgpRun) setUp(ctx context.Context, step fgtStep) bool {
	org := p.c.org
	return step("the test Organization "+org+" is ready", func(Evidence) error { return p.fx.ensure(ctx, p.cc, org) }) &&
		step("OpenBao signs a partner certificate for "+fgtClientID(org)+" through the role of the fingate registrar", func(ev Evidence) error { return p.certificate(ctx, ev) }) &&
		step("the sandbox ledger "+fgtSandboxBP+" is installed in "+org, func(ev Evidence) error { return p.sandbox(ctx, ev) }) &&
		step(fgtBP+" is installed in "+org+" with the payment products, the key set of the realm and the signing key "+fgpKey, func(ev Evidence) error { return p.install(ctx, ev) }) &&
		step("the Organization "+org+" names its realm and the passthrough host "+fgtLabel, func(ev Evidence) error { return p.names(ctx, ev) }) &&
		step(fgtBP+" answers at its host through the console Gateway", func(ev Evidence) error { return p.gateway(ctx, ev) })
}

// install installs fingate with every product, the partner application allowed
// accounts and payments with the key set of the realm as its jwksUri, and the signing
// key of the answers. The realm is named when the Organization is made.
func (p *fgpRun) install(ctx context.Context, ev Evidence) error {
	p.fqdn = strings.ToLower(sovereignFQDN(p.cc.Prior))
	if p.fqdn == "" {
		return errors.New("step D0.1 named no Sovereign FQDN, so the key set of the realm is unknown")
	}
	var o kube.Object
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		obj, err := p.orgObject(ctx)
		if err != nil || obj == nil {
			return false, "no Organization object of " + p.c.org, err
		}
		if strings.TrimSpace(obj.Str("status", "perOrgRealm", "realmName")) == "" {
			return false, "the Organization names no realm yet", nil
		}
		o = obj
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the Organization %s names no realm: %w", p.c.org, err)
	}
	parent := strings.ToLower(strings.TrimSpace(o.Str("spec", "tenantPublic", "parentDomain")))
	if parent == "" {
		return fmt.Errorf("the Organization object of %s names no spec.tenantPublic.parentDomain, so the host of fingate is unknown", p.c.org)
	}
	sub := strings.ToLower(nonEmpty(strings.TrimSpace(o.Str("spec", "tenantPublic", "subdomain")), p.c.org))
	p.host = fgtLabel + "." + sub + "." + parent
	p.audience = "https://" + p.host
	p.jwks = "https://auth." + p.fqdn + "/realms/" + strings.TrimSpace(o.Str("status", "perOrgRealm", "realmName")) + "/protocol/openid-connect/certs"
	v := p.values()
	d, _ := v["definitions"].(map[string]any)
	d["products"] = fgpProducts
	app := d["partners"].([]any)[0].(map[string]any)["applications"].([]any)[0].(map[string]any)
	app["products"] = []any{fgtScope, fgpScope}
	app["jwksUri"] = p.jwks
	v["signing"] = map[string]any{"key": fgpKey, "version": 1, "kid": fgpKid, "issuer": p.host, "trustAnchor": fgpTAN}
	if err := p.fx.install(ctx, p.cc, p.c.org, fgtBP, fgtApp, v); err != nil {
		return fmt.Errorf("installing %s: %w", fgtBP, err)
	}
	ev["host"], ev["jwksUri"] = p.host, p.jwks
	return nil
}

func (p *fgpRun) journey(ctx context.Context, step fgtStep) {
	if !step("Keycloak publishes the discovery document of the realm and the key set fingate reads", func(ev Evidence) error { return p.discover(ctx, ev) }) {
		return
	}
	defer step("the signing key "+fgtKeyName+" is removed from the realm", func(Evidence) error {
		return p.kcadm(context.WithoutCancel(ctx), "key-down", fgtKeyName, nil)
	})
	if !step("a passive PS256 key made for this run is published in the JWKS of the realm", func(ev Evidence) error { return p.keyUp(ctx, ev) }) ||
		!step("OpenBao holds the signing key "+fgpKey+" of "+fgpSA+" and returns its public key", func(ev Evidence) error { return p.bankKey(ctx, ev) }) ||
		!step("Keycloak issues "+fgtClientID(p.c.org)+" a client-credentials token with the scope "+fgpScope, func(ev Evidence) error { return p.paymentsToken(ctx, ev) }) ||
		!step("fingate creates a payment consent for a signed request and signs its answer", func(ev Evidence) error { return p.consent(ctx, ev) }) {
		return
	}
	step("fingate answers a replay of the request with the same consent", func(ev Evidence) error { return p.replay(ctx, ev) })
	for _, n := range p.refusals() {
		step(n.name+" is refused with HTTP 400 and a signed answer", func(ev Evidence) error { return p.refused(ctx, n, ev) })
	}
	step("fingate refuses a payment with a client-credentials token with HTTP 403, rule T9, and signs the refusal", func(ev Evidence) error { return p.payment(ctx, ev) })
}

func (p *fgpRun) discover(ctx context.Context, ev Evidence) error {
	if err := p.discovery(ctx, ev); err != nil {
		return err
	}
	if p.jwksEP != p.jwks {
		return fmt.Errorf("the realm publishes its key set at %s, but fingate was installed to read %s", p.jwksEP, p.jwks)
	}
	return nil
}

// bankKey reads the public key of fingate's signing key as fingate's service account,
// through the workload role, the way fingate signs.
func (p *fgpRun) bankKey(ctx context.Context, ev Evidence) error {
	path := "transit/keys/" + p.c.org + "." + fgpSA + "." + fgpKey
	raw, err := p.baoAs(ctx, fgpSA, fgpBaoRole, path)
	if err != nil {
		return err
	}
	var out struct {
		Data struct {
			Type string `json:"type"`
			Keys map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("OpenBao answered %s with no readable key", path)
	}
	b, _ := pem.Decode([]byte(out.Data.Keys["1"].PublicKey))
	if b == nil {
		return fmt.Errorf("OpenBao names no public key of version 1 at %s", path)
	}
	k, err := x509.ParsePKIXPublicKey(b.Bytes)
	pub, ok := k.(*rsa.PublicKey)
	if err != nil || !ok {
		return fmt.Errorf("the public key of version 1 at %s is not an RSA key", path)
	}
	p.bank = pub
	ev["key"], ev["type"] = path, out.Data.Type
	return nil
}

// baoAs runs fgpKeyScript in an OpenBao server pod, logged in with a token of the
// service account sa of the namespace of the Organization, and returns what it read.
func (p *fgpRun) baoAs(ctx context.Context, sa, role, path string) ([]byte, error) {
	out, err := p.c.kubectl(p.region, ctx, nil, "-n", secScopeBaoNS, "get", "pods", "-l", secScopeBaoPods,
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, fmt.Errorf("listing the OpenBao server pods: %w", err)
	}
	pods := strings.Fields(string(out))
	if len(pods) == 0 {
		return nil, fmt.Errorf("no running OpenBao server pod in namespace %s", secScopeBaoNS)
	}
	jwt, err := p.c.kubectl(p.region, ctx, nil, "-n", p.c.org, "create", "token", sa, "--duration=10m", "--audience="+fgtBaoAudience)
	if err != nil {
		return nil, fmt.Errorf("creating a token of %s/%s: %w", p.c.org, sa, err)
	}
	tok := strings.TrimSpace(string(jwt))
	if strings.Count(tok, ".") != 2 {
		return nil, fmt.Errorf("the API server returned no token for %s/%s", p.c.org, sa)
	}
	in := strings.Join([]string{"path=" + shellQuote(path), "jwt=" + shellQuote(tok), "role=" + shellQuote(role), fgpKeyScript}, "\n")
	res, err := p.c.kubectl(p.region, ctx, strings.NewReader(secBaoEnv+in), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
	if err != nil {
		return nil, fmt.Errorf("the reading script in %s/%s failed; its output is not shown because it may hold a token", secScopeBaoNS, pods[0])
	}
	pr := parseProbe(res)
	switch {
	case pr.one("login") != "ok":
		return nil, fmt.Errorf("the token of %s/%s could not log in to OpenBao with role %s", p.c.org, sa, role)
	case pr.one("result") == "denied":
		return nil, fmt.Errorf("OpenBao denied role %s the reading of %s (HTTP 403)", role, path)
	case pr.one("result") != "ok":
		return nil, fmt.Errorf("OpenBao did not answer %s; its error is not shown because it may hold a token", path)
	case pr.one("revoked") != "yes":
		return nil, errors.New("the OpenBao login of the reading was not revoked")
	}
	raw, err := base64.StdEncoding.DecodeString(pr.one("key"))
	if err != nil || len(raw) == 0 {
		return nil, errors.New("the reading script returned no readable answer of " + path)
	}
	return raw, nil
}

// fgpKeyScript runs in an OpenBao server pod as `sh -s`, after the assignments path,
// jwt and role. The token reaches bao on its standard input; no file is written. It
// prints login=, result=, revoked= and the base64 answer as key=.
const fgpKeyScript = `token=$(printf '%s' "$jwt" | bao write -field=token auth/kubernetes/login role="$role" jwt=- 2>/dev/null) || token=""
if [ -z "$token" ]; then
	echo login=failed
	exit 0
fi
echo login=ok
export BAO_TOKEN="$token"
if out=$(bao read -format=json "$path" 2>&1); then
	echo result=ok
	echo "key=$(printf '%s' "$out" | base64 | tr -d '\n')"
else
	case "$out" in *"Code: 403"*) echo result=denied ;; *) echo result=error ;; esac
fi
if bao token revoke -self >/dev/null 2>&1; then echo revoked=yes; else echo revoked=no; fi
`

func (p *fgpRun) paymentsToken(ctx context.Context, ev Evidence) error {
	client := fgtClientID(p.c.org)
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {client}, "scope": {fgpScope}}
	var t fgtTokens
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		var detail string
		t, detail = p.token(ctx, form)
		return detail == "", detail, nil
	}); err != nil {
		return fmt.Errorf("no client-credentials token with the scope %s from Keycloak for %s: %w", fgpScope, client, err)
	}
	c, err := p.checkAT(t.Access)
	if err != nil {
		return err
	}
	if scope, _ := c["scope"].(string); !slices.Contains(strings.Fields(scope), fgpScope) {
		return fmt.Errorf("the access token has the scope %q, want it to contain %s", scope, fgpScope)
	}
	p.clientAT = t.Access
	ev["client"] = client
	return nil
}

// call posts body to fingate with a detached JWS of the run's realm key, signed for
// the trust anchor tan, under the idempotency key idem.
func (p *fgpRun) call(ctx context.Context, path string, body []byte, idem, tan string) (fgtResponse, error) {
	sig, err := fgpSign(p.signer, p.kid, fgtClientID(p.c.org), tan, body, time.Now())
	if err != nil {
		return fgtResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.audience+path, bytes.NewReader(body))
	if err != nil {
		return fgtResponse{}, errors.New("a request to fingate could not be built")
	}
	iid := fgtUUID()
	req.Header.Set(fgtIIDHeader, iid)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.clientAT)
	req.Header.Set(fgpIdemHdr, idem)
	req.Header.Set(fgpSigHeader, sig)
	res, b, err := p.send(req)
	if err != nil {
		return fgtResponse{}, err
	}
	return fgtResponse{status: res.StatusCode, header: res.Header, body: b, iid: iid}, nil
}

// fgpSign makes the detached JWS of a request: PS256 over the header and the body,
// with the three claims of the header fingate requires as critical.
func fgpSign(key *rsa.PrivateKey, kid, iss, tan string, body []byte, now time.Time) (string, error) {
	h, err := json.Marshal(map[string]any{"alg": "PS256", "kid": kid, "typ": "JOSE", "cty": "application/json",
		fgpIAT: now.Unix(), fgpISS: iss, fgpTANClaim: tan, "crit": []string{fgpIAT, fgpISS, fgpTANClaim}})
	if err != nil {
		return "", fmt.Errorf("encoding the header: %v", err)
	}
	head := base64.RawURLEncoding.EncodeToString(h)
	sum := sha256.Sum256([]byte(head + "." + base64.RawURLEncoding.EncodeToString(body)))
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		return "", fmt.Errorf("signing the request: %v", err)
	}
	return head + ".." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// fgpVerify checks the detached JWS of an answer of fingate.
func fgpVerify(jws string, body []byte, pub *rsa.PublicKey, iss string, now time.Time) error {
	parts := strings.Split(jws, ".")
	if len(parts) != 3 || parts[1] != "" {
		return errors.New("the answer carries no detached JWS in " + fgpSigHeader)
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	var h struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
		IAT  *int64   `json:"http://openbanking.org.uk/iat"`
		ISS  string   `json:"http://openbanking.org.uk/iss"`
		TAN  string   `json:"http://openbanking.org.uk/tan"`
	}
	if err != nil || json.Unmarshal(hb, &h) != nil {
		return errors.New("the header of the signature of the answer is not readable")
	}
	crit := slices.Clone(h.Crit)
	slices.Sort(crit)
	switch {
	case h.Alg != "PS256":
		return fmt.Errorf("the answer is signed with alg %q, want PS256", h.Alg)
	case h.Kid != fgpKid:
		return fmt.Errorf("the answer is signed with kid %q, want %s", h.Kid, fgpKid)
	case h.ISS != iss:
		return fmt.Errorf("the signature of the answer names the issuer %q, want %s", h.ISS, iss)
	case h.TAN != fgpTAN:
		return fmt.Errorf("the signature of the answer names the trust anchor %q, want %s", h.TAN, fgpTAN)
	case !slices.Equal(crit, []string{fgpIAT, fgpISS, fgpTANClaim}):
		return fmt.Errorf("the signature of the answer names %v as critical, want the iat, iss and tan claims", h.Crit)
	case h.IAT == nil || time.Unix(*h.IAT, 0).After(now.Add(time.Minute)) || time.Unix(*h.IAT, 0).Before(now.Add(-24*time.Hour)):
		return errors.New("the signature of the answer has no issue time within a day before now")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return errors.New("the signature of the answer is not base64url")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + base64.RawURLEncoding.EncodeToString(body)))
	if rsa.VerifyPSS(pub, crypto.SHA256, sum[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) != nil {
		return fmt.Errorf("the signature of the answer does not verify with the public key of %s", fgpKey)
	}
	return nil
}

func (p *fgpRun) signed(res fgtResponse) error {
	if got := res.header.Get(fgtIIDHeader); got != res.iid {
		return fmt.Errorf("the answer echoes the interaction id %q, want %s", got, res.iid)
	}
	return fgpVerify(res.header.Get(fgpSigHeader), res.body, p.bank, p.host, time.Now())
}

type fgpConsent struct {
	Data struct {
		ConsentID  string `json:"ConsentId"`
		Status     string `json:"Status"`
		Initiation struct {
			InstructedAmount struct{ Amount, Currency string } `json:"InstructedAmount"`
		} `json:"Initiation"`
	} `json:"Data"`
	Links struct {
		Self string `json:"Self"`
	} `json:"Links"`
}

// created checks an answer that creates (or replays) the consent of fgpBody("10.00").
func (p *fgpRun) created(res fgtResponse) (string, error) {
	if res.status != http.StatusCreated {
		return "", fmt.Errorf("the consent answered HTTP %d, want 201: %s", res.status, fgtHint(res.body))
	}
	var c fgpConsent
	if err := json.Unmarshal(res.body, &c); err != nil {
		return "", errors.New("the consent answer is not JSON")
	}
	id := c.Data.ConsentID
	switch {
	case !strings.HasPrefix(id, "pdc-"):
		return "", fmt.Errorf("the consent is named %q, want the prefix pdc-", id)
	case c.Data.Status != "AWAU":
		return "", fmt.Errorf("the consent has the status %q, want AWAU", c.Data.Status)
	case c.Links.Self != p.audience+fgpConsents+"/"+id:
		return "", fmt.Errorf("the consent links Self %q, want %q", c.Links.Self, p.audience+fgpConsents+"/"+id)
	case c.Data.Initiation.InstructedAmount != struct{ Amount, Currency string }{"10.00", "GBP"}:
		return "", fmt.Errorf("the consent names the amount %+v, want 10.00 GBP", c.Data.Initiation.InstructedAmount)
	}
	return id, p.signed(res)
}

func (p *fgpRun) consent(ctx context.Context, ev Evidence) error {
	p.idem = fgpRandom()
	var res fgtResponse
	// fingate may still hold the key set it read before this run's key was published.
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		var err error
		res, err = p.call(ctx, fgpConsents, fgpBody("10.00"), p.idem, fgpTAN)
		if err != nil {
			return false, err.Error(), nil
		}
		if res.status == http.StatusBadRequest && strings.Contains(string(res.body), "the signature of the request is refused") {
			return false, "fingate does not yet know the key of the run: " + fgtHint(res.body), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("fingate never accepted the signature of the run's key: %w", err)
	}
	id, err := p.created(res)
	if err != nil {
		return err
	}
	p.consentID = id
	ev["consent"] = id
	return nil
}

func (p *fgpRun) replay(ctx context.Context, ev Evidence) error {
	res, err := p.call(ctx, fgpConsents, fgpBody("10.00"), p.idem, fgpTAN)
	if err != nil {
		return err
	}
	id, err := p.created(res)
	if err != nil {
		return err
	}
	if id != p.consentID {
		return fmt.Errorf("the replay created the consent %s, want the same consent %s", id, p.consentID)
	}
	ev["consent"] = id
	return nil
}

type fgpRefused struct {
	name, idem, tan, msg string
	body                 []byte
	prefix               bool
}

func (p *fgpRun) refusals() []fgpRefused {
	return []fgpRefused{
		{name: "a request that reuses the idempotency key with another body", idem: p.idem, tan: fgpTAN, body: fgpBody("11.00"),
			msg: fmt.Sprintf("x-idempotency-key %q was used with another body", p.idem)},
		{name: "a request signed for another trust anchor", idem: fgpRandom(), tan: "other.invalid", body: fgpBody("10.00"),
			msg: "the signature of the request is refused: jws: tan:", prefix: true},
		{name: "a request without an idempotency key", idem: "", tan: fgpTAN, body: fgpBody("10.00"), msg: "x-idempotency-key is empty"},
	}
}

func (p *fgpRun) refused(ctx context.Context, n fgpRefused, ev Evidence) error {
	res, err := p.call(ctx, fgpConsents, n.body, n.idem, n.tan)
	if err != nil {
		return err
	}
	if res.status != http.StatusBadRequest {
		return fmt.Errorf("fingate answered HTTP %d, want 400: %s", res.status, fgtHint(res.body))
	}
	var e struct {
		Errors []struct{ ErrorCode, Message string } `json:"Errors"`
	}
	if json.Unmarshal(res.body, &e) != nil || len(e.Errors) != 1 {
		return fmt.Errorf("the refusal names no single error: %s", fgtHint(res.body))
	}
	got := e.Errors[0]
	if got.ErrorCode != "NARR" || (n.prefix && !strings.HasPrefix(got.Message, n.msg)) || (!n.prefix && got.Message != n.msg) {
		return fmt.Errorf("the refusal is %s %q, want NARR %q", got.ErrorCode, got.Message, n.msg)
	}
	ev["refusal"] = got.Message
	return p.signed(res)
}

func (p *fgpRun) payment(ctx context.Context, ev Evidence) error {
	body := []byte(strings.Replace(string(fgpBody("10.00")), `{"Data":{`, `{"Data":{"ConsentId":"`+p.consentID+`",`, 1))
	res, err := p.call(ctx, fgpPayments, body, fgpRandom(), fgpTAN)
	if err != nil {
		return err
	}
	if err := fgtRefusal(res, http.StatusForbidden, "T9", "the consent claim is missing"); err != nil {
		return err
	}
	ev["refusal"] = "rule T9: the consent claim is missing"
	return p.signed(res)
}

func fgpRandom() string { return "gate-prd-g12-" + fgtRandom(12) }
