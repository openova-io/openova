package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/gen/paymentinitiation"
	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/sandbox"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

const (
	bankIssuer  = "bank.example"
	trustAnchor = "openbanking.bank.example"
	bankKeyID   = "bank-1"
	pisp        = "/open-banking/v4.0/pisp"
	jwksURI     = "https://wallet.acmepay.example/jwks.json"
	debtor      = "acc-0001-01" // alice's GBP current account of the sandbox ledger, 2443.20
)

func initiation(amount string) string {
	return `{"InstructionIdentification":"instr-1","EndToEndIdentification":"e2e-1",` +
		`"InstructedAmount":{"Amount":"` + amount + `","Currency":"GBP"},` +
		`"CreditorAccount":{"SchemeName":"UK.OBIE.SortCodeAccountNumber","Identification":"08080021325698","Name":"ACME Inc"},` +
		`"RemittanceInformation":{"Unstructured":["FRESCO-101"]}}`
}

func consentBody(amount string) string {
	return `{"Data":{"Initiation":` + initiation(amount) + `},"Risk":{}}`
}

func paymentBody(consent, amount string) string {
	return `{"Data":{"ConsentId":"` + consent + `","Initiation":` + initiation(amount) + `},"Risk":{}}`
}

// newPIS serves led with the payments family released and offered to the wallet, whose key set is at jwksURI.
func newPIS(t *testing.T, led ledgerv1.LedgerServer) *fixture {
	t.Helper()
	old := definitions.Released
	definitions.Released = []string{"accounts", "payments"}
	t.Cleanup(func() { definitions.Released = old })
	f := newFixtureOn(t, led)
	f.setDefs(t, pisDefs(t, "        jwksUri: "+jwksURI+"\n"))
	return f
}

// pisDefs are the test definitions with payments offered to the wallet; extra is added to its application.
func pisDefs(t *testing.T, extra string) string {
	t.Helper()
	from := "        products: [accounts]\n  - id: other"
	d := defs("products: [accounts, payments]")
	if !strings.Contains(d, from) {
		t.Fatal("the wallet application of defs is not where pisDefs expects it")
	}
	return strings.Replace(d, from, extra+"        products: [accounts, payments]\n  - id: other", 1)
}

// partnerSignature is a detached signature over body made with key(t) under kid.
func partnerSignature(t *testing.T, now time.Time, body, iss, tan, kid string) string {
	t.Helper()
	sig, err := jws.SignDetached(context.Background(), testSigner{kid: kid}, []byte(body), iss, tan, now)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

const (
	otherJWKS = "https://other.example/jwks.json"
	decoyJWKS = "https://decoy.example/jwks.json"
)

var otherURI, _ = url.Parse(token.PartnerURI("bank", "other", "app"))

// asOther offers payments to other.app.bank too, with its own key set at otherJWKS, and returns its key.
// It also gives acme-pay an application named app, listed before wallet, whose key set is at decoyJWKS:
// the key set of a client is found only by matching both its partner and its application.
func asOther(t *testing.T, f *fixture) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	d, last := pisDefs(t, "        jwksUri: "+jwksURI+"\n"), "        products: [accounts]\n"
	if !strings.HasSuffix(d, last) {
		t.Fatal("the other application of defs is not where asOther expects it")
	}
	wallet := "    applications:\n      - id: wallet\n"
	if !strings.Contains(d, wallet) {
		t.Fatal("the wallet application of defs is not where asOther expects it")
	}
	d = strings.Replace(d, wallet, "    applications:\n      - id: app\n        clientAuth: tls_client_auth\n"+
		"        redirectUris: [\"https://app.acmepay.example/cb\"]\n"+
		"        certificates: [{sha256: \""+token.Thumbprint(clientCert)+"\", notAfter: \"2027-11-12\"}]\n"+
		"        jwksUri: "+decoyJWKS+"\n        products: [accounts, payments]\n      - id: wallet\n", 1)
	f.setDefs(t, strings.TrimSuffix(d, last)+"        jwksUri: "+otherJWKS+"\n        products: [accounts, payments]\n")
	f.srv.cfg.PartnerKeys = func(_ context.Context, uri string) ([]byte, error) {
		f.keysAt = append(f.keysAt, uri)
		if uri == otherJWKS {
			return jwksOf(&k.PublicKey), nil
		}
		return jwks(t), nil
	}
	return k
}

// signedBy is a detached signature over body made with k as iss.
func signedBy(t *testing.T, f *fixture, k *rsa.PrivateKey, iss, body string) string {
	t.Helper()
	sig, err := jws.SignDetached(context.Background(), testSigner{kid: keyID, k: k}, []byte(body), iss, trustAnchor, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func (f *fixture) pisRequest(t *testing.T, method, p, tok, key, body, sig string) *http.Request {
	t.Helper()
	req := f.request(t, method, pisp+p, tok, body)
	if f.uri != nil {
		req.TLS.PeerCertificates[0].URIs = []*url.URL{f.uri}
	}
	if key != "" {
		req.Header.Set("x-idempotency-key", key)
	}
	if sig != "" {
		req.Header.Set(SignatureHeader, sig)
	}
	return req
}

func (f *fixture) serve(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, req)
	return w
}

// pis sends one payment-initiation call: a body travels with the wallet's signature over it, and
// key "" sends no x-idempotency-key.
func (f *fixture) pis(t *testing.T, method, p, tok, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	sig := ""
	if body != "" {
		sig = partnerSignature(t, *f.now, body, clientID, trustAnchor, keyID)
	}
	return f.serve(f.pisRequest(t, method, p, tok, key, body, sig))
}

// bankSigned fails unless the answer carries the bank's detached signature over its body.
func bankSigned(t *testing.T, f *fixture, w *httptest.ResponseRecorder) {
	t.Helper()
	keys := map[string]*rsa.PublicKey{bankKeyID: &key(t).PublicKey}
	if err := jws.Verify(w.Header().Get(SignatureHeader), w.Body.Bytes(), keys, bankIssuer, trustAnchor, []string{jws.Algorithm}, *f.now); err != nil {
		t.Fatalf("status %d: the signature of the answer is refused: %v; body %q", w.Code, err, w.Body.String())
	}
}

type pisAnswer struct {
	Data struct {
		ConsentId, DomesticPaymentId, Status string
		StatusReason                         []struct{ StatusReasonDescription string }
		Initiation                           struct {
			InstructedAmount struct{ Amount, Currency string }
		}
		FundsAvailableResult struct{ FundsAvailable bool }
		PaymentStatus        []struct{ PaymentTransactionId, Status string }
	}
	Links struct{ Self string }
}

func answerOf(t *testing.T, w *httptest.ResponseRecorder) pisAnswer {
	t.Helper()
	var a pisAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("status %d: %v; body %q", w.Code, err, w.Body.String())
	}
	return a
}

func clientToken(t *testing.T, f *fixture) string {
	return mint(t, *f.now, map[string]any{"scope": "openid payments"})
}

func customerToken(t *testing.T, f *fixture, consent string) string {
	return mint(t, *f.now, map[string]any{"scope": "openid payments", "openbanking_intent_id": consent})
}

// consented creates a payment consent for amount under key and, when account is set, has alice authorise it.
func consented(t *testing.T, f *fixture, key, amount, account string) string {
	t.Helper()
	w := f.pis(t, "POST", "/domestic-payment-consents", clientToken(t, f), key, consentBody(amount))
	sameStatus(t, w, http.StatusCreated)
	id := answerOf(t, w).Data.ConsentId
	if account != "" {
		if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{account}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestPaymentConsentIsCreatedOnceAndSigned(t *testing.T) {
	f := newPIS(t, sandbox.New())
	tok := clientToken(t, f)
	w := f.pis(t, "POST", "/domestic-payment-consents", tok, "key-1", consentBody("10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	first := answerOf(t, w).Data
	if !strings.HasPrefix(first.ConsentId, "pdc-") || first.Status != "AWAU" || first.Initiation.InstructedAmount.Amount != "10.00" {
		t.Fatalf("the consent is %+v", first)
	}
	if len(f.keysAt) != 1 || f.keysAt[0] != jwksURI {
		t.Fatalf("the key sets fetched are %v, want [%s]", f.keysAt, jwksURI)
	}

	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-1", consentBody("10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	if id := answerOf(t, w).Data.ConsentId; id != first.ConsentId {
		t.Fatalf("the repeated request made consent %s, want %s", id, first.ConsentId)
	}
	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-1", consentBody("11.00"))
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)
	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-2", consentBody("10.00"))
	sameStatus(t, w, http.StatusCreated)
	if id := answerOf(t, w).Data.ConsentId; id == first.ConsentId || !strings.HasPrefix(id, "pdc-") {
		t.Fatalf("another key made consent %q, want a new one", id)
	}

	w = f.pis(t, "GET", "/domestic-payment-consents/"+first.ConsentId, tok, "", "")
	sameStatus(t, w, http.StatusOK)
	bankSigned(t, f, w)
	read := answerOf(t, w)
	if read.Data.ConsentId != first.ConsentId || read.Data.Status != "AWAU" || read.Data.Initiation.InstructedAmount.Currency != "GBP" ||
		read.Links.Self != "https://"+host+pisp+"/domestic-payment-consents/"+first.ConsentId {
		t.Fatalf("the read consent is %+v", read)
	}
	w = f.pis(t, "GET", "/domestic-payment-consents/pdc-unknown", tok, "", "")
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)

	// A key reserved by a call that stopped before it wrote its consent: the repeated call writes it.
	var req paymentinitiation.OBWriteDomesticConsent4
	if err := decode([]byte(consentBody("10.00")), &req); err != nil {
		t.Fatal(err)
	}
	normal, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, fresh, err := f.store.Reserve(ctx, store.Idempotency{ClientID: clientID, Operation: consentOperation, Key: "key-r",
		Hash: digest(normal), Resource: "pdc-reserved", CreatedAt: *f.now, ExpiresAt: f.now.Add(24 * time.Hour)}); err != nil || !fresh {
		t.Fatalf("the key was not reserved: %v", err)
	}
	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-r", consentBody("10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	if a := answerOf(t, w).Data; a.ConsentId != "pdc-reserved" || a.Status != "AWAU" {
		t.Fatalf("the call resumed under a reserved key answered %+v, want consent pdc-reserved", a)
	}
	// A call with the same key writes the consent in between: the consent written is answered.
	f.srv.cfg.Store = racingStore{f.store}
	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-race", consentBody("10.00"))
	f.srv.cfg.Store = f.store
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	rec, ok, err := f.store.Key(ctx, clientID, consentOperation, "key-race")
	if err != nil || !ok || answerOf(t, w).Data.ConsentId != rec.Resource {
		t.Fatalf("the raced call answered %+v, want consent %s (%v)", answerOf(t, w).Data, rec.Resource, err)
	}
}

// racingStore is a consent store where another call writes each consent just before Create does.
type racingStore struct{ store.Store }

func (s racingStore) Create(ctx context.Context, c store.Consent) (store.Consent, error) {
	if _, err := s.Store.Create(ctx, c); err != nil {
		return store.Consent{}, err
	}
	return store.Consent{}, store.ErrExists
}

func TestPaymentRequestSignatureIsVerified(t *testing.T) {
	f := newPIS(t, sandbox.New())
	tok := clientToken(t, f)
	id := consented(t, f, "key-c", "10.00", debtor)
	cust := customerToken(t, f, id)
	now := *f.now
	// A refused signature is a 400, but the replay of a consumed consent is refused (403) whatever its fault.
	for _, call := range []struct {
		p, tok, body string
		bad          int
	}{
		{"/domestic-payment-consents", tok, consentBody("10.00"), http.StatusBadRequest},
		{"/domestic-payments", cust, paymentBody(id, "10.00"), http.StatusBadRequest},
		{"/domestic-payments", cust, paymentBody(id, "10.00"), http.StatusForbidden},
	} {
		body := call.body
		for _, c := range []struct {
			name, sig string
			want      int
		}{
			{"none", "", call.bad},
			{"over another body", partnerSignature(t, now, strings.Replace(body, "10.00", "10.01", 1), clientID, trustAnchor, keyID), call.bad},
			{"by another issuer", partnerSignature(t, now, body, "other.app.bank", trustAnchor, keyID), call.bad},
			{"under another trust anchor", partnerSignature(t, now, body, clientID, "elsewhere.example", keyID), call.bad},
			{"with a key not in the set", partnerSignature(t, now, body, clientID, trustAnchor, "k9"), call.bad},
			{"made two minutes ahead", partnerSignature(t, now.Add(2*time.Minute), body, clientID, trustAnchor, keyID), call.bad},
			{"valid", partnerSignature(t, now, body, clientID, trustAnchor, keyID), http.StatusCreated},
		} {
			w := f.serve(f.pisRequest(t, "POST", call.p, call.tok, "key-s", body, c.sig))
			if w.Code != c.want {
				t.Fatalf("%s %s: status %d, want %d; body %q", call.p, c.name, w.Code, c.want, w.Body.String())
			}
			bankSigned(t, f, w)
			if c.want == http.StatusBadRequest && !strings.Contains(errorMessage(t, w), "signature") {
				t.Fatalf("%s %s: the message %q does not name the signature", call.p, c.name, errorMessage(t, w))
			}
		}
	}

	// Each application's requests are verified with its own key set.
	k, body := asOther(t, f), consentBody("10.00")
	sameStatus(t, f.serve(f.pisRequest(t, "POST", "/domestic-payment-consents", tok, "key-k", body, signedBy(t, f, k, clientID, body))), http.StatusBadRequest)
	if f.keysAt[len(f.keysAt)-1] != jwksURI {
		t.Fatalf("the key sets fetched are %v, want %s last", f.keysAt, jwksURI)
	}
	f.uri = otherURI
	theirs := mint(t, now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank"})
	w := f.serve(f.pisRequest(t, "POST", "/domestic-payment-consents", theirs, "key-k", body, signedBy(t, f, k, "other.app.bank", body)))
	f.uri = nil
	sameStatus(t, w, http.StatusCreated)
	if f.keysAt[len(f.keysAt)-1] != otherJWKS {
		t.Fatalf("the key sets fetched are %v, want %s last", f.keysAt, otherJWKS)
	}

	f.setDefs(t, pisDefs(t, ""))
	fetched := len(f.keysAt)
	w = f.pis(t, "POST", "/domestic-payment-consents", tok, "key-no-set", body)
	sameStatus(t, w, http.StatusBadRequest)
	if len(f.keysAt) != fetched {
		t.Fatalf("a key set was fetched for an application without one: %v", f.keysAt)
	}

	// A key set that cannot be read or parsed refuses the call with a signed 500: the signature is
	// never skipped, and neither a consent nor a payment is written.
	f.setDefs(t, pisDefs(t, "        jwksUri: "+jwksURI+"\n"))
	fresh := consented(t, f, "key-f", "10.00", debtor)
	ctx := context.Background()
	for _, keys := range []struct {
		name string
		get  func(context.Context, string) ([]byte, error)
	}{
		{"unreadable", func(context.Context, string) ([]byte, error) { return nil, errors.New("the key set server is down") }},
		{"not a key set", func(context.Context, string) ([]byte, error) { return []byte("not json"), nil }},
	} {
		f.srv.cfg.PartnerKeys = keys.get
		for _, call := range []struct{ p, tok, body, op string }{
			{"/domestic-payment-consents", tok, consentBody("10.00"), consentOperation},
			{"/domestic-payments", customerToken(t, f, fresh), paymentBody(fresh, "10.00"), paymentOperation},
		} {
			w := f.pis(t, "POST", call.p, call.tok, "key-x", call.body)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("%s with a key set %s: status %d, want 500; body %q", call.p, keys.name, w.Code, w.Body.String())
			}
			bankSigned(t, f, w)
			if _, ok, err := f.store.Key(ctx, clientID, call.op, "key-x"); err != nil || ok {
				t.Fatalf("%s with a key set %s: the call was recorded (%v)", call.p, keys.name, err)
			}
		}
	}
	if c, ok, err := f.store.Get(ctx, fresh); err != nil || !ok || c.State != consent.Authorised {
		t.Fatalf("the consent is %+v (%v), want it authorised and unpaid", c, err)
	}
}

func TestIdempotencyKeyIsChecked(t *testing.T) {
	led := sandbox.New()
	f := newPIS(t, led)
	for _, c := range []struct {
		key  string
		want int
	}{
		{"", http.StatusBadRequest},
		{strings.Repeat("k", 41), http.StatusBadRequest},
		{" lead", http.StatusBadRequest},
		{"trail ", http.StatusBadRequest},
		{"line break", http.StatusBadRequest},
		{strings.Repeat("k", 40), http.StatusCreated},
		{strings.Repeat("é", 40), http.StatusCreated},
		{"inner space", http.StatusCreated},
	} {
		w := f.pis(t, "POST", "/domestic-payment-consents", clientToken(t, f), c.key, consentBody("10.00"))
		if w.Code != c.want {
			t.Errorf("key %q: status %d, want %d; body %q", c.key, w.Code, c.want, w.Body.String())
		}
	}

	// The payment operation checks its key too, on a fresh authorised consent: nothing is stored
	// and the ledger is not asked.
	ctx := context.Background()
	id := consented(t, f, "key-c", "10.00", debtor)
	for _, key := range []string{"", " lead"} {
		w := f.pis(t, "POST", "/domestic-payments", customerToken(t, f, id), key, paymentBody(id, "10.00"))
		sameStatus(t, w, http.StatusBadRequest)
		bankSigned(t, f, w)
		if msg := errorMessage(t, w); !strings.Contains(msg, "x-idempotency-key") {
			t.Fatalf("payment key %q: the message %q does not name the key", key, msg)
		}
		if _, ok, err := f.store.Key(ctx, clientID, paymentOperation, key); err != nil || ok {
			t.Fatalf("payment key %q: the call was recorded (%v)", key, err)
		}
	}
	if c, ok, err := f.store.Get(ctx, id); err != nil || !ok || c.State != consent.Authorised {
		t.Fatalf("the consent is %+v (%v), want it authorised and unpaid", c, err)
	}
	if _, err := led.GetPayment(ctx, &ledgerv1.GetPaymentRequest{PaymentId: "pay-000001"}); err == nil {
		t.Fatal("the ledger holds a payment")
	}
}

func TestFundsConfirmationAsksTheLedger(t *testing.T) {
	f := newPIS(t, sandbox.New())
	for _, c := range []struct {
		amount string
		want   bool
	}{{"10.00", true}, {"9999.00", false}} {
		id := consented(t, f, "key-"+c.amount, c.amount, debtor)
		w := f.pis(t, "GET", "/domestic-payment-consents/"+id+"/funds-confirmation", customerToken(t, f, id), "", "")
		sameStatus(t, w, http.StatusOK)
		bankSigned(t, f, w)
		a := answerOf(t, w)
		if a.Data.FundsAvailableResult.FundsAvailable != c.want || a.Links.Self != "https://"+host+pisp+"/domestic-payment-consents/"+id+"/funds-confirmation" {
			t.Fatalf("%s: the answer is %+v, want funds available %v", c.amount, a, c.want)
		}
	}
	id := consented(t, f, "key-not-held", "10.00", "acc-0002-01")
	w := f.pis(t, "GET", "/domestic-payment-consents/"+id+"/funds-confirmation", customerToken(t, f, id), "", "")
	sameStatus(t, w, http.StatusBadRequest)
	if msg := errorMessage(t, w); !strings.Contains(msg, "acc-0002-01") {
		t.Fatalf("the message %q does not name the account", msg)
	}

	// Rule T9 refuses the funds of a consumed consent, and a token of consent a on the funds of
	// consent b of the same client: only a repeated payment is let through it.
	paid, a, b := consented(t, f, "key-paid", "10.00", debtor), consented(t, f, "key-a", "10.00", debtor), consented(t, f, "key-b", "10.00", debtor)
	sameStatus(t, f.pis(t, "POST", "/domestic-payments", customerToken(t, f, paid), "key-p", paymentBody(paid, "10.00")), http.StatusCreated)
	for name, call := range map[string][2]string{
		"the consumed consent":     {paid, customerToken(t, f, paid)},
		"consent b with a's token": {b, customerToken(t, f, a)},
	} {
		w := f.pis(t, "GET", "/domestic-payment-consents/"+call[0]+"/funds-confirmation", call[1], "", "")
		sameStatus(t, w, http.StatusForbidden)
		bankSigned(t, f, w)
		if msg := errorMessage(t, w); !strings.HasPrefix(msg, "rule T9") {
			t.Fatalf("the funds of %s: the message %q is not rule T9's", name, msg)
		}
	}
	// The operation holds the state itself.
	var refused *answer
	if _, _, err := authorised(store.Consent{ID: "c", State: consent.Consumed, Request: []byte(consentBody("10.00")), Accounts: []string{debtor}}); !errors.As(err, &refused) || refused.status != http.StatusForbidden {
		t.Fatalf("a consumed consent passes as authorised: %v", err)
	}
}

func TestPaymentIsMadeOnce(t *testing.T) {
	f := newPIS(t, sandbox.New())
	id := consented(t, f, "key-c", "10.00", debtor)
	cust := customerToken(t, f, id)
	w := f.pis(t, "POST", "/domestic-payments", cust, "key-p", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	pay := answerOf(t, w).Data
	if pay.ConsentId != id || pay.Status != "ACSC" || !strings.HasPrefix(pay.DomesticPaymentId, "pdp-") || pay.Initiation.InstructedAmount.Amount != "10.00" {
		t.Fatalf("the payment is %+v", pay)
	}

	w = f.pis(t, "POST", "/domestic-payments", cust, "key-p", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	if again := answerOf(t, w).Data; again.DomesticPaymentId != pay.DomesticPaymentId || again.Status != "ACSC" {
		t.Fatalf("the repeated request answered %+v, want payment %s", again, pay.DomesticPaymentId)
	}
	good, other := paymentBody(id, "10.00"), paymentBody(id, "10.01")
	sig := partnerSignature(t, *f.now, good, clientID, trustAnchor, keyID)
	for name, c := range map[string][4]string{
		"another key":               {cust, "key-q", good, sig},
		"another body under a key":  {cust, "key-p", other, partnerSignature(t, *f.now, other, clientID, trustAnchor, keyID)},
		"no key":                    {cust, "", good, sig},
		"a bad key":                 {cust, " lead", good, sig},
		"a token without the scope": {mint(t, *f.now, map[string]any{"scope": "openid", "openbanking_intent_id": id}), "key-p", good, sig},
	} {
		w := f.serve(f.pisRequest(t, "POST", "/domestic-payments", c[0], c[1], c[2], c[3]))
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s on the consumed consent: status %d, want 403; body %q", name, w.Code, w.Body.String())
		}
		bankSigned(t, f, w)
	}
	unbound := mint(t, *f.now, map[string]any{"scope": "openid payments", "openbanking_intent_id": id,
		"cnf": map[string]string{"x5t#S256": token.Thumbprint([]byte("x"))}})
	sameStatus(t, f.serve(f.pisRequest(t, "POST", "/domestic-payments", unbound, "key-p", good, sig)), http.StatusUnauthorized)

	tok := clientToken(t, f)
	w = f.pis(t, "GET", "/domestic-payments/"+pay.DomesticPaymentId, tok, "", "")
	sameStatus(t, w, http.StatusOK)
	bankSigned(t, f, w)
	read := answerOf(t, w)
	if read.Data.DomesticPaymentId != pay.DomesticPaymentId || read.Data.ConsentId != id || read.Data.Status != "ACSC" ||
		read.Links.Self != "https://"+host+pisp+"/domestic-payments/"+pay.DomesticPaymentId {
		t.Fatalf("the read payment is %+v", read)
	}
	w = f.pis(t, "GET", "/domestic-payments/"+pay.DomesticPaymentId+"/payment-details", tok, "", "")
	sameStatus(t, w, http.StatusOK)
	bankSigned(t, f, w)
	if d := answerOf(t, w).Data.PaymentStatus; len(d) != 1 || d[0].PaymentTransactionId != "pay-000001" || d[0].Status != "ACSC" {
		t.Fatalf("the payment details are %+v, want the one ledger payment pay-000001", d)
	}
	w = f.pis(t, "GET", "/domestic-payments/pdp-unknown", tok, "", "")
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)

	// The document gives the reads of a consent and of a payment no 404: an identifier that does not
	// exist is a signed 400. Another partner reading this partner's consent, payment or payment
	// details gets that very answer, so the answer does not tell that the resource exists.
	ctx := context.Background()
	k := asOther(t, f)
	f.uri = otherURI
	theirs := mint(t, *f.now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank"})
	for _, c := range []struct{ path, unknown, id string }{
		{"/domestic-payment-consents/%s", "pdc-unknown", id},
		{"/domestic-payments/%s", "pdp-unknown", pay.DomesticPaymentId},
		{"/domestic-payments/%s/payment-details", "pdp-unknown", pay.DomesticPaymentId},
	} {
		w = f.pis(t, "GET", strings.Replace(c.path, "%s", c.unknown, 1), theirs, "", "")
		sameStatus(t, w, http.StatusBadRequest)
		want := strings.ReplaceAll(w.Body.String(), c.unknown, c.id)
		w = f.pis(t, "GET", strings.Replace(c.path, "%s", c.id, 1), theirs, "", "")
		sameStatus(t, w, http.StatusBadRequest)
		bankSigned(t, f, w)
		if w.Body.String() != want {
			t.Fatalf("another partner reading %s got %q, want the answer of an unknown identifier %q", c.id, w.Body.String(), want)
		}
	}
	// Each client keeps its own idempotency keys: the other partner's key-c and key-p make its own
	// consent and payment.
	body := consentBody("10.00")
	w = f.serve(f.pisRequest(t, "POST", "/domestic-payment-consents", theirs, "key-c", body, signedBy(t, f, k, "other.app.bank", body)))
	sameStatus(t, w, http.StatusCreated)
	oid := answerOf(t, w).Data.ConsentId
	if oid == id || !strings.HasPrefix(oid, "pdc-") {
		t.Fatalf("the other partner's key-c made consent %q, want its own", oid)
	}
	if _, err := f.store.Authorise(ctx, oid, "cust-0001", []string{debtor}); err != nil {
		t.Fatal(err)
	}
	body = paymentBody(oid, "10.00")
	theirCust := mint(t, *f.now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank", "openbanking_intent_id": oid})
	w = f.serve(f.pisRequest(t, "POST", "/domestic-payments", theirCust, "key-p", body, signedBy(t, f, k, "other.app.bank", body)))
	f.uri = nil
	sameStatus(t, w, http.StatusCreated)
	if p := answerOf(t, w).Data; p.ConsentId != oid || p.DomesticPaymentId == pay.DomesticPaymentId {
		t.Fatalf("the other partner's key-p made payment %+v, want its own", p)
	}
	// A consent of another family is not a payment consent, to its own client either.
	if _, err := f.store.Create(ctx, store.Consent{ID: "aac-1", Family: consent.AccountAccess, ClientID: clientID, Request: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	w = f.pis(t, "GET", "/domestic-payment-consents/pdc-unknown", tok, "", "")
	want := strings.ReplaceAll(w.Body.String(), "pdc-unknown", "aac-1")
	w = f.pis(t, "GET", "/domestic-payment-consents/aac-1", tok, "", "")
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)
	if w.Body.String() != want {
		t.Fatalf("an account-access consent read as a payment consent got %q, want %q", w.Body.String(), want)
	}

	// The key of consent id's payment is not taken by another consent, and a replay ends with its key.
	b := consented(t, f, "key-b", "10.00", debtor)
	w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, b), "key-p", paymentBody(b, "10.00"))
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)
	sameStatus(t, f.pis(t, "POST", "/domestic-payments", customerToken(t, f, b), "key-b", paymentBody(b, "10.00")), http.StatusCreated)
	*f.now = f.now.Add(25 * time.Hour)
	w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, id), "key-p", good)
	sameStatus(t, w, http.StatusForbidden)
	bankSigned(t, f, w)
}

func TestPaymentMustMatchItsConsent(t *testing.T) {
	f := newPIS(t, sandbox.New())
	id := consented(t, f, "key-c", "10.00", debtor)
	other := consented(t, f, "key-o", "10.00", debtor)
	cust := customerToken(t, f, id)
	for name, body := range map[string]string{
		"another consent":  paymentBody(other, "10.00"),
		"another amount":   paymentBody(id, "10.01"),
		"another creditor": strings.Replace(paymentBody(id, "10.00"), "ACME Inc", "Mallory Ltd", 1),
		"an unknown field": strings.Replace(paymentBody(id, "10.00"), `"Risk":{}`, `"Risk":{},"Extra":1`, 1),
		"another risk":     strings.Replace(paymentBody(id, "10.00"), `"Risk":{}`, `"Risk":{"MerchantCustomerIdentification":"cust-9"}`, 1),
	} {
		w := f.pis(t, "POST", "/domestic-payments", cust, "key-"+name, body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400; body %q", name, w.Code, w.Body.String())
		}
		bankSigned(t, f, w)
	}

	// Rule T9 refuses a consent that is not authorised or not the client's before any parameter is bound.
	refused := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: status %d, want 403; body %q", name, w.Code, w.Body.String())
		}
		bankSigned(t, f, w)
	}
	awau := consented(t, f, "key-a", "10.00", "")
	refused("an AWAU consent", f.pis(t, "POST", "/domestic-payments", customerToken(t, f, awau), "key-a", paymentBody(awau, "10.00")))
	refused("an AWAU consent without a key", f.pis(t, "POST", "/domestic-payments", customerToken(t, f, awau), "", paymentBody(awau, "10.00")))
	k := asOther(t, f)
	f.uri = otherURI
	theirs := mint(t, *f.now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank", "openbanking_intent_id": id})
	refused("another client's consent", f.serve(f.pisRequest(t, "POST", "/domestic-payments", theirs, "key-t", paymentBody(id, "10.00"),
		signedBy(t, f, k, "other.app.bank", paymentBody(id, "10.00")))))
	f.uri = nil
	sameStatus(t, f.pis(t, "POST", "/domestic-payments", cust, "key-ok", paymentBody(id, "10.00")), http.StatusCreated)
}

// failingLedger is the sandbox ledger whose SubmitPayment answers err while it is set, loses the
// answer of the next lose payments it makes, and whose payments are in state when it is set.
type failingLedger struct {
	*sandbox.Ledger
	err   error
	lose  int
	state string
}

func (l *failingLedger) SubmitPayment(ctx context.Context, r *ledgerv1.SubmitPaymentRequest) (*ledgerv1.Payment, error) {
	if l.err != nil {
		return nil, l.err
	}
	p, err := l.Ledger.SubmitPayment(ctx, r)
	if err == nil && l.lose > 0 {
		l.lose--
		return nil, status.Error(codes.Unavailable, "the answer was lost")
	}
	return l.with(p, err)
}

func (l *failingLedger) GetPayment(ctx context.Context, r *ledgerv1.GetPaymentRequest) (*ledgerv1.Payment, error) {
	return l.with(l.Ledger.GetPayment(ctx, r))
}

func (l *failingLedger) with(p *ledgerv1.Payment, err error) (*ledgerv1.Payment, error) {
	if err == nil && l.state != "" {
		p.Status = l.state
	}
	return p, err
}

func TestLedgerRefusalRejectsAndAnOutageResumes(t *testing.T) {
	led := &failingLedger{Ledger: sandbox.New()}
	f := newPIS(t, led)

	led.err = status.Error(codes.FailedPrecondition, "insufficient funds")
	id := consented(t, f, "key-c1", "10.00", debtor)
	w := f.pis(t, "POST", "/domestic-payments", customerToken(t, f, id), "key-p1", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	if a := answerOf(t, w).Data; a.Status != "RJCT" || len(a.StatusReason) != 1 || !strings.Contains(a.StatusReason[0].StatusReasonDescription, "insufficient funds") {
		t.Fatalf("the refused payment is %+v, want RJCT for insufficient funds", a)
	}
	// Every answer by which the ledger says the payment will never be made rejects it.
	for _, code := range []codes.Code{codes.InvalidArgument, codes.PermissionDenied, codes.NotFound, codes.Unimplemented, codes.AlreadyExists} {
		led.err = status.Error(code, "the ledger refuses")
		id := consented(t, f, "key-c-"+code.String(), "10.00", debtor)
		w := f.pis(t, "POST", "/domestic-payments", customerToken(t, f, id), "key-p-"+code.String(), paymentBody(id, "10.00"))
		sameStatus(t, w, http.StatusCreated)
		if a := answerOf(t, w).Data; a.Status != "RJCT" {
			t.Fatalf("the payment the ledger refused with %s is %+v, want RJCT", code, a)
		}
	}

	led.err = status.Error(codes.Unavailable, "the ledger is down")
	id = consented(t, f, "key-c2", "10.00", debtor)
	cust := customerToken(t, f, id)
	w = f.pis(t, "POST", "/domestic-payments", cust, "key-p2", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusInternalServerError)
	bankSigned(t, f, w)
	rec, _, err := f.store.Key(context.Background(), clientID, paymentOperation, "key-p2")
	if err != nil {
		t.Fatal(err)
	}
	w = f.pis(t, "GET", "/domestic-payments/"+rec.Resource+"/payment-details", clientToken(t, f), "", "")
	if d := answerOf(t, w).Data.PaymentStatus; len(d) != 1 || d[0].PaymentTransactionId != rec.Resource || d[0].Status != "PDNG" {
		t.Fatalf("the details of the unsubmitted payment are %+v, want PDNG under its own id %s", d, rec.Resource)
	}
	w = f.pis(t, "POST", "/domestic-payments", cust, "key-p3", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusConflict)
	bankSigned(t, f, w)
	if m := errorMessage(t, w); !strings.Contains(m, rec.Resource) {
		t.Fatalf("the conflict says %q, want the id of the consent's payment %s", m, rec.Resource)
	}
	led.err = nil
	w = f.pis(t, "POST", "/domestic-payments", cust, "key-p2", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	pay := answerOf(t, w).Data
	if pay.Status != "ACSC" {
		t.Fatalf("the resumed payment is %+v, want ACSC", pay)
	}
	w = f.pis(t, "GET", "/domestic-payments/"+pay.DomesticPaymentId+"/payment-details", clientToken(t, f), "", "")
	sameStatus(t, w, http.StatusOK)
	if d := answerOf(t, w).Data.PaymentStatus; len(d) != 1 || d[0].PaymentTransactionId != "pay-000001" {
		t.Fatalf("the payment details are %+v, want the one ledger payment pay-000001", d)
	}

	// The ledger makes a payment and its answer is lost: the repeated call takes that same ledger
	// payment, whose state is read from the ledger until it is settled.
	led.lose = 1
	id = consented(t, f, "key-c3", "10.00", debtor)
	cust = customerToken(t, f, id)
	sameStatus(t, f.pis(t, "POST", "/domestic-payments", cust, "key-p4", paymentBody(id, "10.00")), http.StatusInternalServerError)
	led.state = "pending"
	w = f.pis(t, "POST", "/domestic-payments", cust, "key-p4", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	pay = answerOf(t, w).Data
	led.state = "accepted"
	w = f.pis(t, "GET", "/domestic-payments/"+pay.DomesticPaymentId, clientToken(t, f), "", "")
	if a := answerOf(t, w).Data; pay.Status != "PDNG" || a.Status != "ACSP" {
		t.Fatalf("the payment was %s and is read %s, want PDNG and then ACSP", pay.Status, a.Status)
	}
	led.state = ""
	w = f.pis(t, "GET", "/domestic-payments/"+pay.DomesticPaymentId+"/payment-details", clientToken(t, f), "", "")
	if d := answerOf(t, w).Data.PaymentStatus; len(d) != 1 || d[0].PaymentTransactionId != "pay-000002" || d[0].Status != "ACSC" {
		t.Fatalf("the payment details are %+v, want the settled ledger payment pay-000002", d)
	}
	if _, err := led.Ledger.GetPayment(context.Background(), &ledgerv1.GetPaymentRequest{PaymentId: "pay-000003"}); err == nil {
		t.Fatal("the ledger made a third payment")
	}
	b, err := led.ListBalances(context.Background(), &ledgerv1.AccountRequest{CustomerId: "cust-0001", AccountId: debtor})
	if err != nil || b.Balances[0].Amount.Amount != "2423.20" {
		t.Fatalf("the balances are %v (%v), want 2423.20 after two payments of 10.00", b, err)
	}

	// A writer that read the payment before the ledger settled it does not take it back to pending.
	f.srv.cfg.Payments = settledFirst{f.store}
	led.state = "pending"
	id = consented(t, f, "key-c4", "10.00", debtor)
	w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, id), "key-p5", paymentBody(id, "10.00"))
	sameStatus(t, w, http.StatusCreated)
	if a := answerOf(t, w).Data; a.Status != "ACSC" {
		t.Fatalf("the payment settled under a stale writer is %+v, want ACSC", a)
	}
}

// settledFirst is the payments store in which another writer settles each payment just before the
// write that was asked.
type settledFirst struct{ store.Payments }

func (s settledFirst) SetPayment(ctx context.Context, p store.Payment) (store.Payment, error) {
	won := p
	won.Status = store.PaymentSettled
	if _, err := s.Payments.SetPayment(ctx, won); err != nil {
		return store.Payment{}, err
	}
	return s.Payments.SetPayment(ctx, p)
}

func TestPaymentOperationsWaitForTheirDependencies(t *testing.T) {
	for name, unset := range map[string]func(*Config){
		"signer":       func(c *Config) { c.Signer = nil },
		"payments":     func(c *Config) { c.Payments = nil },
		"partner keys": func(c *Config) { c.PartnerKeys = nil },
		"signing iss":  func(c *Config) { c.SigningIssuer = "" },
		"trust anchor": func(c *Config) { c.TrustAnchor = "" },
	} {
		f := newPIS(t, sandbox.New())
		id := consented(t, f, "key-c", "10.00", debtor)
		paid := consented(t, f, "key-d", "10.00", debtor)
		w := f.pis(t, "POST", "/domestic-payments", customerToken(t, f, paid), "key-p", paymentBody(paid, "10.00"))
		sameStatus(t, w, http.StatusCreated)
		pid := answerOf(t, w).Data.DomesticPaymentId
		unset(&f.srv.cfg)
		// The 503 is signed whenever the bank can sign; a replay refused by rule T9 is refused
		// before the bank answers that it is not ready.
		signs := f.srv.cfg.Signer != nil && f.srv.cfg.SigningIssuer != "" && f.srv.cfg.TrustAnchor != ""
		signed := func(what string, w *httptest.ResponseRecorder) {
			t.Helper()
			if signs {
				bankSigned(t, f, w)
			} else if s := w.Header().Get(SignatureHeader); s != "" {
				t.Fatalf("%s without the %s is signed %q, but the bank cannot sign", what, name, s)
			}
		}
		w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, paid), "key-p", paymentBody(paid, "10.00"))
		sameStatus(t, w, http.StatusForbidden)
		signed("the replay", w)
		if m := errorMessage(t, w); !strings.HasPrefix(m, "rule T9") {
			t.Fatalf("the replay without the %s is refused %q, want the refusal of rule T9", name, m)
		}
		// Each operation checks its token first (401), and only then answers that it is not ready.
		for _, op := range [][4]string{
			{"POST", "/domestic-payment-consents", clientToken(t, f), consentBody("10.00")},
			{"GET", "/domestic-payment-consents/" + id, clientToken(t, f), ""},
			{"GET", "/domestic-payment-consents/" + id + "/funds-confirmation", customerToken(t, f, id), ""},
			{"POST", "/domestic-payments", customerToken(t, f, id), paymentBody(id, "10.00")},
			{"GET", "/domestic-payments/" + pid, clientToken(t, f), ""},
			{"GET", "/domestic-payments/" + pid + "/payment-details", clientToken(t, f), ""},
		} {
			key := map[bool]string{true: "key-1"}[op[0] == "POST"]
			sameStatus(t, f.pis(t, op[0], op[1], "", key, op[3]), http.StatusUnauthorized)
			w := f.pis(t, op[0], op[1], op[2], key, op[3])
			sameStatus(t, w, http.StatusServiceUnavailable)
			signed(op[0]+" "+op[1], w)
		}
	}

	// A replay refused by rule T9 is refused before the partner's key set is read.
	f := newPIS(t, sandbox.New())
	paid := consented(t, f, "key-d", "10.00", debtor)
	sameStatus(t, f.pis(t, "POST", "/domestic-payments", customerToken(t, f, paid), "key-p", paymentBody(paid, "10.00")), http.StatusCreated)
	f.srv.cfg.PartnerKeys = func(context.Context, string) ([]byte, error) { return nil, errors.New("the key set is unreadable") }
	w := f.pis(t, "POST", "/domestic-payments", customerToken(t, f, paid), "key-p", paymentBody(paid, "10.00"))
	sameStatus(t, w, http.StatusForbidden)
	bankSigned(t, f, w)
	if m := errorMessage(t, w); !strings.HasPrefix(m, "rule T9") {
		t.Fatalf("the replay with an unreadable key set is refused %q, want the refusal of rule T9", m)
	}

	// A token check that fails for another reason than the token is a signed 500 on a payment route.
	f = newPIS(t, sandbox.New())
	checker, err := token.New(token.Config{Profile: f.profile, Issuer: issuer, Audience: "https://" + host, Partners: f.holder,
		Keys: func(context.Context) ([]byte, error) { return jwks(t), nil }, Consents: Consents{Store: f.store}, Table: errTable{},
		Namespace: "bank", Now: func() time.Time { return *f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.cfg.Checker = checker
	w = f.pis(t, "POST", "/domestic-payment-consents", clientToken(t, f), "key-1", consentBody("10.00"))
	sameStatus(t, w, http.StatusInternalServerError)
	bankSigned(t, f, w)
}

// errTable is a registrar table that cannot be read.
type errTable struct{}

func (errTable) Active(context.Context, string, string) (bool, error) {
	return false, status.Error(codes.Unavailable, "the registrar is down")
}

func TestPaymentDocumentConformance(t *testing.T) {
	f := newPIS(t, sandbox.New())
	doc := loadDocument(t, "payment-initiation-openapi.yaml")
	tok := clientToken(t, f)
	noScope := mint(t, *f.now, map[string]any{"scope": "openid"})
	send := func(method, docPath string, params map[string]string, p, jws, key, body string, valid bool) *httptest.ResponseRecorder {
		t.Helper()
		sig := ""
		if body != "" {
			sig = partnerSignature(t, *f.now, body, clientID, trustAnchor, keyID)
		}
		return doc.exchange(f, method, docPath, params, f.pisRequest(t, method, p, jws, key, body, sig), valid)
	}
	// read checks a GET operation: 200 for good, 401, 403 and the 400 of bad.
	read := func(docPath string, params map[string]string, good, goodTok, bad, badTok string) {
		t.Helper()
		sameStatus(t, doc.exchange(f, "GET", docPath, params, f.pisRequest(t, "GET", good, goodTok, "", "", ""), true), http.StatusOK)
		for status, req := range map[int]*http.Request{
			http.StatusUnauthorized: f.pisRequest(t, "GET", good, "", "", "", ""),
			http.StatusForbidden:    f.pisRequest(t, "GET", good, noScope, "", "", ""),
			http.StatusBadRequest:   f.pisRequest(t, "GET", bad, badTok, "", "", ""),
		} {
			sameStatus(t, doc.exchange(f, "GET", docPath, params, req, false), status)
		}
	}

	w := send("POST", "/domestic-payment-consents", nil, "/domestic-payment-consents", tok, "key-1", consentBody("10.00"), true)
	sameStatus(t, w, http.StatusCreated)
	id := answerOf(t, w).Data.ConsentId
	for status, c := range map[int][3]string{
		http.StatusUnauthorized: {"", "key-2", consentBody("10.00")},
		http.StatusForbidden:    {noScope, "key-3", consentBody("10.00")},
		http.StatusBadRequest:   {tok, "key-4", consentBody("ten")},
	} {
		sameStatus(t, send("POST", "/domestic-payment-consents", nil, "/domestic-payment-consents", c[0], c[1], c[2], false), status)
	}

	consent := map[string]string{"ConsentId": id}
	read("/domestic-payment-consents/{ConsentId}", consent, "/domestic-payment-consents/"+id, tok, "/domestic-payment-consents/pdc-unknown", tok)

	if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
		t.Fatal(err)
	}
	notHeld := consented(t, f, "key-5", "10.00", "acc-0002-01")
	cust := customerToken(t, f, id)
	read("/domestic-payment-consents/{ConsentId}/funds-confirmation", consent, "/domestic-payment-consents/"+id+"/funds-confirmation", cust,
		"/domestic-payment-consents/"+notHeld+"/funds-confirmation", customerToken(t, f, notHeld))

	custNoScope := mint(t, *f.now, map[string]any{"scope": "openid", "openbanking_intent_id": id})
	for status, c := range map[int][3]string{
		http.StatusUnauthorized: {"", "key-6", paymentBody(id, "10.00")},
		http.StatusForbidden:    {custNoScope, "key-7", paymentBody(id, "10.00")},
		http.StatusBadRequest:   {cust, "key-8", paymentBody(notHeld, "10.00")},
	} {
		sameStatus(t, send("POST", "/domestic-payments", nil, "/domestic-payments", c[0], c[1], c[2], false), status)
	}
	w = send("POST", "/domestic-payments", nil, "/domestic-payments", cust, "key-9", paymentBody(id, "10.00"), true)
	sameStatus(t, w, http.StatusCreated)
	pid := answerOf(t, w).Data.DomesticPaymentId

	payment := map[string]string{"DomesticPaymentId": pid}
	read("/domestic-payments/{DomesticPaymentId}", payment, "/domestic-payments/"+pid, tok, "/domestic-payments/pdp-unknown", tok)
	read("/domestic-payments/{DomesticPaymentId}/payment-details", payment, "/domestic-payments/"+pid+"/payment-details", tok,
		"/domestic-payments/pdp-unknown/payment-details", tok)
}
