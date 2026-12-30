package suite

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// fgpBankKey is the signing key of fingate in the fake OpenBao, made once per test binary.
var fgpBankKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// fgpFake adds to the fake world of the fingate checks the payment paths of fingate and
// the transit key of OpenBao that fingate signs with. The hook runs with w.mu held.
type fgpFake struct {
	w     *fgfWorld
	tok   string
	reads int
	idems map[string][2]string // idempotency key -> hash of the body, consent id
}

func fgpWorld(t *testing.T, modes ...string) (*fgfWorld, *fgpFake) {
	t.Helper()
	w := newFgfWorld(t, fgpOrg, modes...)
	f := &fgpFake{w: w, idems: map[string][2]string{}}
	w.scope = fgpScope
	w.pis = f.serve
	return w, f
}

func (f *fgpFake) kubectl(region kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w := f.w
	switch strings.Join(args, " ") {
	case "-n " + fgpOrg + " create token " + fgpSA + " --duration=10m --audience=openbao":
		w.mu.Lock()
		defer w.mu.Unlock()
		f.tok = "eyJhbGciOiJSUzI1NiJ9." + fgfRand() + "." + fgfRand()
		w.secrets = append(w.secrets, f.tok)
		return []byte(f.tok + "\n"), nil
	case "-n openbao exec -i openbao-0 -c openbao -- sh -s":
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		if err := baoTLS(string(b)); err != nil {
			return nil, err
		}
		if bytes.Contains(b, []byte("transit/keys/")) {
			return f.bao(b)
		}
		stdin = bytes.NewReader(b)
	}
	return w.kubectl(region, ctx, stdin, args...)
}

// bao plays fgpKeyScript: a login with the token of fingate-api through the role workload,
// then a read of the transit key of fingate-api.
func (f *fgpFake) bao(b []byte) ([]byte, error) {
	w := f.w
	w.mu.Lock()
	defer w.mu.Unlock()
	v, err := fgfVars(fgfBaoVarRe, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	f.reads++
	revoked := "yes"
	if w.modes["bank-unrevoked"] {
		revoked = "no"
	}
	switch {
	case f.tok == "" || v["jwt"] != f.tok || v["role"] != fgpBaoRole || w.modes["bank-login"]:
		return []byte("login=failed\n"), nil
	case v["path"] != "transit/keys/"+fgpOrg+"."+fgpSA+"."+fgpKey || w.modes["bank-denied"]:
		return []byte("login=ok\nresult=denied\nrevoked=" + revoked + "\n"), nil
	case w.modes["bank-error"]:
		return []byte("login=ok\nresult=error\nrevoked=" + revoked + "\n"), nil
	case w.modes["bank-b64"]:
		return []byte("login=ok\nresult=ok\nkey=!!\nrevoked=" + revoked + "\n"), nil
	}
	var pub any = &fgpBankKey().PublicKey
	if w.modes["bank-ec"] {
		ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		pub = &ec.PublicKey
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	version := "1"
	if w.modes["bank-version"] {
		version = "2"
	}
	doc, err := json.Marshal(map[string]any{"data": map[string]any{"type": "rsa-2048", "keys": map[string]any{
		version: map[string]any{"public_key": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}}}})
	if err != nil {
		return nil, err
	}
	return []byte("login=ok\nresult=ok\nkey=" + base64.StdEncoding.EncodeToString(doc) + "\nrevoked=" + revoked + "\n"), nil
}

func fgpNARR(msg string) map[string]any {
	return map[string]any{"Code": "gate", "Message": "refused", "Errors": []any{map[string]any{"ErrorCode": "NARR", "Message": msg}}}
}

// app is the one partner application of the values fingate was installed with.
func (f *fgpFake) app() map[string]any {
	d, _ := f.w.values["definitions"].(map[string]any)
	ps, _ := d["partners"].([]any)
	if len(ps) == 0 {
		return nil
	}
	p, _ := ps[0].(map[string]any)
	as, _ := p["applications"].([]any)
	if len(as) == 0 {
		return nil
	}
	a, _ := as[0].(map[string]any)
	return a
}

// serve plays the payment paths of fingate: the token rules, the signature of the request
// against the key set the application names, the idempotency key, and a signed answer.
func (f *fgpFake) serve(rw http.ResponseWriter, r *http.Request, peer *x509.Certificate) bool {
	w := f.w
	if !strings.HasPrefix(r.URL.Path, fgpBase) {
		return false
	}
	if _, status, rule, msg := w.verify(r, peer); status != 0 {
		f.answer(rw, status, fgpNARR("rule "+rule+": "+msg))
		return true
	}
	if prods, _ := f.app()["products"].([]any); !slices.Contains(prods, any(fgpScope)) {
		f.answer(rw, http.StatusForbidden, fgpNARR("rule T8: the application is not allowed the product payments"))
		return true
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.answer(rw, http.StatusBadRequest, fgpNARR("the body is not readable"))
		return true
	}
	if msg := f.request(r.Header.Get(fgpSigHeader), body); msg != "" {
		f.answer(rw, http.StatusBadRequest, fgpNARR("the signature of the request is refused: jws: "+msg))
		return true
	}
	switch r.URL.Path {
	case fgpPayments:
		if w.modes["pis-t9-lax"] {
			f.answer(rw, http.StatusCreated, map[string]any{"Data": map[string]any{"DomesticPaymentId": "pdp-1"}})
			return true
		}
		f.answer(rw, http.StatusForbidden, fgpNARR("rule T9: the consent claim is missing"))
		return true
	case fgpConsents:
	default:
		http.NotFound(rw, r)
		return true
	}
	idem := r.Header.Get(fgpIdemHdr)
	if idem == "" && !w.modes["pis-idem-empty-lax"] {
		f.answer(rw, http.StatusBadRequest, fgpNARR("x-idempotency-key is empty"))
		return true
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	prev, seen := f.idems[idem]
	var id string
	switch {
	case seen && prev[0] != hash && !w.modes["pis-idem-lax"]:
		f.answer(rw, http.StatusBadRequest, fgpNARR(fmt.Sprintf("x-idempotency-key %q was used with another body", idem)))
		return true
	case seen && !w.modes["pis-replay-new"]:
		id = prev[1]
	default:
		id = "pdc-" + fgfRand()
		f.idems[idem] = [2]string{hash, id}
	}
	var in struct {
		Data struct {
			Initiation map[string]any `json:"Initiation"`
		} `json:"Data"`
	}
	_ = json.Unmarshal(body, &in)
	status, self, state := http.StatusCreated, w.aud+fgpConsents+"/"+id, "AWAU"
	switch {
	case w.modes["pis-201"]:
		status = http.StatusOK
	case w.modes["pis-self"]:
		self = w.aud + "/other/" + id
	case w.modes["pis-status"]:
		state = "AUTH"
	case w.modes["pis-id"]:
		id = strings.Replace(id, "pdc-", "pc-", 1)
		self = w.aud + fgpConsents + "/" + id
	case w.modes["pis-amount"]:
		in.Data.Initiation["InstructedAmount"] = map[string]any{"Amount": "10.01", "Currency": "GBP"}
	}
	f.answer(rw, status, map[string]any{
		"Data":  map[string]any{"ConsentId": id, "Status": state, "Initiation": in.Data.Initiation},
		"Links": map[string]any{"Self": self},
		"Meta":  map[string]any{},
	})
	return true
}

// request checks the detached JWS of a request with the key the realm publishes, as
// fingate reads it from the key set the application names.
func (f *fgpFake) request(jws string, body []byte) string {
	w := f.w
	parts := strings.Split(jws, ".")
	var h map[string]any
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if len(parts) != 3 || parts[1] != "" || err != nil || json.Unmarshal(hb, &h) != nil {
		return "the request carries no detached JWS"
	}
	kid, _ := h["kid"].(string)
	pub := w.fingateKey(kid)
	if uri, _ := f.app()["jwksUri"].(string); uri != w.issuer+"/protocol/openid-connect/certs" {
		pub = nil
	}
	if pub == nil {
		return fmt.Sprintf("kid: key %q is unknown", kid)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + base64.RawURLEncoding.EncodeToString(body)))
	if h["alg"] != "PS256" || rsa.VerifyPSS(pub, crypto.SHA256, sum[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthAuto}) != nil {
		return "the signature does not verify"
	}
	if h[fgpISS] != w.cn() {
		return fmt.Sprintf("iss: %v is not the application", h[fgpISS])
	}
	if h[fgpTANClaim] != fgpTAN && !w.modes["pis-tan-lax"] {
		return fmt.Sprintf("tan: %v is not the trust anchor", h[fgpTANClaim])
	}
	return ""
}

// answer writes v signed with the transit key the values name; without them fingate
// answers the payment paths with 503.
func (f *fgpFake) answer(rw http.ResponseWriter, status int, v any) {
	w := f.w
	b, err := json.Marshal(v)
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	// The refusal modes change the body before it is signed, so only the rule they break fails.
	if status == http.StatusBadRequest {
		switch {
		case w.modes["pis-refusal-code"]:
			b = bytes.Replace(b, []byte(`"NARR"`), []byte(`"UK.OBIE.Field.Invalid"`), 1)
		case w.modes["pis-refusal-two"]:
			b = bytes.Replace(b, []byte(`"Errors":[`), []byte(`"Errors":[{"ErrorCode":"NARR","Message":"other"},`), 1)
		case w.modes["pis-refusal-msg"]:
			b = bytes.Replace(b, []byte(`"Message":"x-idempotency-key`), []byte(`"Message":"gate other x-idempotency-key`), 1)
		}
	}
	sg, _ := w.values["signing"].(map[string]any)
	if sg["key"] != fgpKey || fmt.Sprint(sg["version"]) != "1" {
		rw.WriteHeader(http.StatusServiceUnavailable)
		_, _ = rw.Write([]byte(`{"Code":"gate","Message":"the signing key is not configured"}`))
		return
	}
	h := map[string]any{"alg": "PS256", "kid": sg["kid"], fgpIAT: time.Now().Unix(), fgpISS: sg["issuer"], fgpTANClaim: sg["trustAnchor"],
		"crit": []string{fgpTANClaim, fgpIAT, fgpISS}}
	key := fgpBankKey()
	switch {
	case w.modes["pis-wrongkey"]:
		key = w.keys.realm
	case w.modes["pis-alg"]:
		h["alg"] = "RS256"
	case w.modes["pis-kid"]:
		h["kid"] = "gate-prd-g12-other"
	case w.modes["pis-iss"]:
		h[fgpISS] = "fingate.other.org.test"
	case w.modes["pis-tan"]:
		h[fgpTANClaim] = "other.invalid"
	case w.modes["pis-crit"]:
		h["crit"] = []string{fgpIAT, fgpISS}
	case w.modes["pis-iat-old"]:
		h[fgpIAT] = time.Now().Add(-48 * time.Hour).Unix()
	case w.modes["pis-iat-new"]:
		h[fgpIAT] = time.Now().Add(time.Hour).Unix()
	case w.modes["pis-iat-none"]:
		delete(h, fgpIAT)
	case w.modes["pis-iid"]:
		rw.Header().Set("x-fapi-interaction-id", "fgf-other-interaction")
	}
	hj, err := json.Marshal(h)
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	head := base64.RawURLEncoding.EncodeToString(hj)
	payload := base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(head + "." + payload))
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	jws := head + ".." + base64.RawURLEncoding.EncodeToString(sig)
	if w.modes["pis-attached"] {
		jws = head + "." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	unsigned := w.modes["pis-unsigned"] || (w.modes["pis-refusal-unsigned"] && status == http.StatusBadRequest)
	if !unsigned {
		rw.Header().Set(fgpSigHeader, jws)
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_, _ = rw.Write(b)
}

// fgpRunCheck runs PRD-G12 against a fresh fake world and returns the world and the run.
func fgpRunCheck(t *testing.T, modes ...string) (*fgfWorld, *fgpFake, *runner, CheckResult) {
	t.Helper()
	return fgpRunWith(t, priceListD01(), modes...)
}

func fgpRunWith(t *testing.T, d01 *Step, modes ...string) (*fgfWorld, *fgpFake, *runner, CheckResult) {
	t.Helper()
	w, f := fgpWorld(t, modes...)
	chk := fgpCheck{id: fgpG12ID, org: fgpOrg, kubectl: f.kubectl, fx: w.fixture()}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{d01}}}
	cc := &CheckContext{Regions: fgfRegions()}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(fgpG12ID, StateExpectedFail)}}, []Check{chk}, cc, true)
	if len(r.run.Checks) != 1 {
		t.Fatalf("%v: the run recorded %d check results, want 1", modes, len(r.run.Checks))
	}
	fgfNoSecret(t, w, r, modes)
	return w, f, r, r.run.Checks[0]
}

func fgpFailed(r *runner) []string {
	out := []string{}
	for _, s := range r.run.Steps {
		if s.Status == Fail {
			out = append(out, s.Name)
		}
	}
	return out
}

const (
	fgpStepBank    = "OpenBao holds the signing key payments of fingate-api and returns its public key"
	fgpStepToken   = "Keycloak issues gate-check.wallet.gate-prd-g12 a client-credentials token with the scope payments"
	fgpStepConsent = "fingate creates a payment consent for a signed request and signs its answer"
	fgpStepReplay  = "fingate answers a replay of the request with the same consent"
	fgpStepOther   = "a request that reuses the idempotency key with another body is refused with HTTP 400 and a signed answer"
	fgpStepTAN     = "a request signed for another trust anchor is refused with HTTP 400 and a signed answer"
	fgpStepNoIdem  = "a request without an idempotency key is refused with HTTP 400 and a signed answer"
	fgpStepT9      = "fingate refuses a payment with a client-credentials token with HTTP 403, rule T9, and signs the refusal"
	fgpStepDisc    = "Keycloak publishes the discovery document of the realm and the key set fingate reads"
)

func TestPrdG12PaymentJourneyPasses(t *testing.T) {
	for _, modes := range [][]string{nil, {"control-late"}} {
		w, f, r, res := fgpRunCheck(t, modes...)
		if res.Status != Pass {
			t.Fatalf("%v: want PASS, got %s: %s (failed %q)", modes, res.Status, res.Reason, fgpFailed(r))
		}
		want := []string{
			"whoami",
			"the test Organization gate-prd-g12 is ready",
			"OpenBao signs a partner certificate for gate-check.wallet.gate-prd-g12 through the role of the fingate registrar",
			"the sandbox ledger bp-fingate-sandbox is installed in gate-prd-g12",
			"bp-fingate is installed in gate-prd-g12 with the payment products, the key set of the realm and the signing key payments",
			"the Organization gate-prd-g12 names its realm and the passthrough host fingate",
			"bp-fingate answers at its host through the console Gateway",
			"Keycloak publishes the discovery document of the realm and the key set fingate reads",
			"a passive PS256 key made for this run is published in the JWKS of the realm",
			fgpStepBank, fgpStepToken, fgpStepConsent, fgpStepReplay, fgpStepOther, fgpStepTAN, fgpStepNoIdem, fgpStepT9,
			"the signing key " + fgtKeyName + " is removed from the realm",
			"the test Organization gate-prd-g12 is removed",
		}
		if got := fgfNames(r); !slices.Equal(got, want) {
			t.Errorf("%v: steps\n%s\nwant\n%s", modes, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if len(w.unknown) != 0 {
			t.Errorf("%v: the check ran commands the fake does not know: %q", modes, w.unknown)
		}
		if w.removes != 1 || f.reads != 1 || len(f.idems) != 1 {
			t.Errorf("%v: removes %d, key reads %d, idempotency keys %d; want 1, 1 and 1", modes, w.removes, f.reads, len(f.idems))
		}
		d, _ := w.values["definitions"].(map[string]any)
		if !reflect.DeepEqual(d["products"], fgpProducts) {
			t.Errorf("%v: products %v, want %v", modes, d["products"], fgpProducts)
		}
		app := f.app()
		if !reflect.DeepEqual(app["products"], []any{"accounts", "payments"}) || app["jwksUri"] != w.issuer+"/protocol/openid-connect/certs" {
			t.Errorf("%v: the application has products %v and jwksUri %v", modes, app["products"], app["jwksUri"])
		}
		wantSigning := map[string]any{"key": "payments", "version": 1, "kid": "gate-prd-g12-payments", "issuer": w.host, "trustAnchor": "acceptance.invalid"}
		if !reflect.DeepEqual(w.values["signing"], wantSigning) {
			t.Errorf("%v: signing %v, want %v", modes, w.values["signing"], wantSigning)
		}
	}
}

// TestPrdG12FailsEachBrokenRule: each mode breaks one rule of fingate, of its answer or
// of OpenBao, and the check fails at the step that names it, still cleaning up.
func TestPrdG12FailsEachBrokenRule(t *testing.T) {
	type want struct{ step, err string }
	cases := map[string]want{
		"disc-jwks":            {fgpStepDisc, "publishes its key set at"},
		"bank-login":           {fgpStepBank, "could not log in"},
		"bank-denied":          {fgpStepBank, "denied role"},
		"bank-error":           {fgpStepBank, "did not answer"},
		"bank-unrevoked":       {fgpStepBank, "not revoked"},
		"bank-b64":             {fgpStepBank, "no readable answer"},
		"bank-ec":              {fgpStepBank, "not an RSA key"},
		"bank-version":         {fgpStepBank, "no public key of version 1"},
		"cc-scope":             {fgpStepToken, "the access token has the scope"},
		"pis-unsigned":         {fgpStepConsent, "no detached JWS"},
		"pis-wrongkey":         {fgpStepConsent, "does not verify"},
		"pis-alg":              {fgpStepConsent, "signed with alg"},
		"pis-kid":              {fgpStepConsent, "signed with kid"},
		"pis-iss":              {fgpStepConsent, "names the issuer"},
		"pis-tan":              {fgpStepConsent, "names the trust anchor"},
		"pis-crit":             {fgpStepConsent, "as critical"},
		"pis-iat-old":          {fgpStepConsent, "issue time"},
		"pis-iat-new":          {fgpStepConsent, "issue time"},
		"pis-iat-none":         {fgpStepConsent, "issue time"},
		"pis-iid":              {fgpStepConsent, "interaction id"},
		"pis-attached":         {fgpStepConsent, "no detached JWS"},
		"pis-201":              {fgpStepConsent, "want 201"},
		"pis-self":             {fgpStepConsent, "links Self"},
		"pis-status":           {fgpStepConsent, "want AWAU"},
		"pis-id":               {fgpStepConsent, "prefix pdc-"},
		"pis-amount":           {fgpStepConsent, "names the amount"},
		"control-unknown":      {fgpStepConsent, "never accepted"},
		"pis-replay-new":       {fgpStepReplay, "the replay created"},
		"pis-idem-lax":         {fgpStepOther, "want 400"},
		"pis-refusal-unsigned": {fgpStepOther, "no detached JWS"},
		"pis-refusal-code":     {fgpStepOther, "UK.OBIE.Field.Invalid"},
		"pis-refusal-two":      {fgpStepOther, "names no single error"},
		"pis-refusal-msg":      {fgpStepOther, "gate other"},
		"pis-tan-lax":          {fgpStepTAN, "want 400"},
		"pis-idem-empty-lax":   {fgpStepNoIdem, "want 400"},
		"pis-t9-lax":           {fgpStepT9, "want 403"},
	}
	for mode, c := range cases {
		w, _, r, res := fgpRunCheck(t, mode)
		failed := fgpFailed(r)
		if res.Status == Pass || len(failed) == 0 || failed[0] != c.step {
			t.Errorf("%s: status %s, failed steps %q, want the first to be %q", mode, res.Status, failed, c.step)
		}
		for _, s := range r.run.Steps {
			if s.Status == Fail && s.Name == c.step && !strings.Contains(s.Error, c.err) {
				t.Errorf("%s: the step failed with %q, want it to name %q", mode, s.Error, c.err)
			}
		}
		if w.removes != 1 {
			t.Errorf("%s: the Organization was removed %d times, want once", mode, w.removes)
		}
	}
}

func TestPrdG12FailsWithoutTheSovereignName(t *testing.T) {
	w, _, r, res := fgpRunWith(t, fgfNoFQDN())
	failed := fgpFailed(r)
	want := "bp-fingate is installed in gate-prd-g12 with the payment products, the key set of the realm and the signing key payments"
	if res.Status == Pass || len(failed) == 0 || failed[0] != want || len(w.installs) != 1 {
		t.Fatalf("status %s, failed %q, installs %q; want the install of bp-fingate to fail after the ledger", res.Status, failed, w.installs)
	}
}

func TestPrdG12IsRegistered(t *testing.T) {
	c, ok := registry[fgpG12ID].(fgpCheck)
	if !ok || c.org != fgpOrg || c.kubectl == nil || c.fx != nil {
		t.Fatalf("PRD-G12 is registered as %#v", registry[fgpG12ID])
	}
}

func TestPrdG12NeedsARegion(t *testing.T) {
	err := fgpCheck{id: fgpG12ID, org: fgpOrg}.Run(context.Background(), &CheckContext{}, nil)
	if err == nil || err.Error() != "the run has no region" {
		t.Fatalf("want the error the run has no region, got %v", err)
	}
}
