package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/gen/vrp"
	"github.com/openova-io/openova/products/fingate/internal/sandbox"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// releaseAll releases every product the server serves and offers each to both applications of
// the events definitions.
func releaseAll(t *testing.T, f *fixture) {
	t.Helper()
	was := definitions.Released
	t.Cleanup(func() { definitions.Released = was })
	definitions.Released = []string{"accounts", "payments", "events", "vrp", "funds-confirmation"}
	from := "products: [accounts, payments, events]"
	d := eventsDefs(t)
	if n := strings.Count(d, from); n != 3 {
		t.Fatalf("the events definitions hold %d product lists, want 3", n)
	}
	f.setDefs(t, strings.ReplaceAll(d, from, "products: [accounts, payments, events, vrp, funds-confirmation]"))
}

// newVRPOn is the server with every product released, its wallet and the other partner.
func newVRPOn(t *testing.T, led ledgerv1.LedgerServer) (*fixture, evParty, evParty) {
	t.Helper()
	f, k := newEventsOn(t, led)
	releaseAll(t, f)
	return f, walletParty(t, f), otherParty(t, f, k)
}

func vrpJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func vrpCreditor() map[string]any {
	return map[string]any{"SchemeName": "UK.OBIE.SortCodeAccountNumber", "Identification": "08080021325698", "Name": "ACME Inc"}
}

func vrpLimitOf(amount, currency, align, kind string) []any {
	return []any{map[string]any{"Amount": amount, "Currency": currency, "PeriodAlignment": align, "PeriodType": kind}}
}

// vrpTerms is a VRP consent request of at most 100.00 GBP a payment and 150.00 GBP a calendar
// week, valid from an hour before now for 30 days; edit changes it first.
func vrpTerms(t *testing.T, now time.Time, edit func(data, cp map[string]any)) string {
	t.Helper()
	cp := map[string]any{
		"MaximumIndividualAmount":  map[string]any{"Amount": "100.00", "Currency": "GBP"},
		"PSUAuthenticationMethods": []any{"UK.OBIE.SCA"},
		"VRPType":                  []any{"UK.OBIE.VRPType.Sweeping"},
		"ValidFromDateTime":        now.Add(-time.Hour).Format(time.RFC3339Nano),
		"ValidToDateTime":          now.Add(30 * 24 * time.Hour).Format(time.RFC3339Nano),
		"PeriodicLimits":           vrpLimitOf("150.00", "GBP", "Calendar", "Week"),
	}
	data := map[string]any{"ControlParameters": cp, "Initiation": map[string]any{"CreditorAccount": vrpCreditor()}}
	if edit != nil {
		edit(data, cp)
	}
	return vrpJSON(t, map[string]any{"Data": data, "Risk": map[string]any{}})
}

// vrpPayment is a payment of amount GBP under the consent id; edit changes it first.
func vrpPayment(t *testing.T, id, amount string, edit func(doc, data, in map[string]any)) string {
	t.Helper()
	in := map[string]any{
		"CreditorAccount":           vrpCreditor(),
		"EndToEndIdentification":    "e2e-1",
		"InstructedAmount":          map[string]any{"Amount": amount, "Currency": "GBP"},
		"InstructionIdentification": "ins-1",
	}
	data := map[string]any{"ConsentId": id, "Initiation": map[string]any{"CreditorAccount": vrpCreditor()}, "Instruction": in,
		"PSUAuthenticationMethod": "UK.OBIE.SCA", "VRPType": "UK.OBIE.VRPType.Sweeping"}
	doc := map[string]any{"Data": data, "Risk": map[string]any{}}
	if edit != nil {
		edit(doc, data, in)
	}
	return vrpJSON(t, doc)
}

func vrpFundsBody(t *testing.T, id, amount, currency string) string {
	t.Helper()
	return vrpJSON(t, map[string]any{"Data": map[string]any{"ConsentId": id, "Reference": "ref-1",
		"InstructedAmount": map[string]any{"Amount": amount, "Currency": currency}}})
}

// vrpRequest is a call of the party: its certificate, its token, the key and its signature over a body.
func vrpRequest(t *testing.T, f *fixture, p evParty, method, path, key, body string) *http.Request {
	t.Helper()
	req := f.request(t, method, pisp+path, p.tok, body)
	if p.uri != nil {
		req.TLS.PeerCertificates[0].URIs = []*url.URL{p.uri}
	}
	if key != "" {
		req.Header.Set("x-idempotency-key", key)
	}
	if body != "" {
		req.Header.Set(SignatureHeader, p.sign(body))
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/json-patch+json")
		}
	}
	return req
}

func vrpCall(t *testing.T, f *fixture, p evParty, method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.serve(vrpRequest(t, f, p, method, path, key, body))
}

func vrpField(t *testing.T, w *httptest.ResponseRecorder, name string) string {
	t.Helper()
	var doc struct{ Data map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	s, _ := doc.Data[name].(string)
	return s
}

func vrpWant(t *testing.T, what string, w *httptest.ResponseRecorder, code int, text string) {
	t.Helper()
	if w.Code != code || !strings.Contains(strings.ReplaceAll(w.Body.String(), `\"`, `"`), text) {
		t.Errorf("%s: %d %s, want %d with %q", what, w.Code, w.Body, code, text)
	}
}

// vrpCreate makes a VRP consent of the party and, when account is set, authorises it for it.
func vrpCreate(t *testing.T, f *fixture, p evParty, key, body, customer, account string) string {
	t.Helper()
	w := vrpCall(t, f, p, http.MethodPost, "/domestic-vrp-consents", key, body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create a VRP consent: %d %s", w.Code, w.Body)
	}
	bankSigned(t, f, w)
	id := vrpField(t, w, "ConsentId")
	if account != "" {
		if _, err := f.store.Authorise(context.Background(), id, customer, []string{account}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func vrpStatus(t *testing.T, f *fixture, p evParty, id string) string {
	t.Helper()
	w := vrpCall(t, f, p, http.MethodGet, "/domestic-vrp-consents/"+id, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("read VRP consent %s: %d %s", id, w.Code, w.Body)
	}
	return vrpField(t, w, "Status")
}

// vrpUnknown is an identifier of the length of id that names nothing.
func vrpUnknown(id string) string {
	last := "0"
	if strings.HasSuffix(id, "0") {
		last = "1"
	}
	return id[:len(id)-1] + last
}

// vrpAsUnknown holds that got answers byte for byte as want, the answer to the unknown id, but
// for the interaction id and the signature.
func vrpAsUnknown(t *testing.T, what string, got, want *httptest.ResponseRecorder, id, unknown string) {
	t.Helper()
	if want.Code < http.StatusBadRequest {
		t.Errorf("%s: an unknown id answers %d", what, want.Code)
	}
	if got.Code != want.Code {
		t.Errorf("%s: %d %s, an unknown id %d %s", what, got.Code, got.Body, want.Code, want.Body)
		return
	}
	skip := map[string]bool{http.CanonicalHeaderKey(InteractionHeader): true, http.CanonicalHeaderKey(SignatureHeader): true}
	for _, h := range []http.Header{got.Header(), want.Header()} {
		for k := range h {
			if skip[k] {
				continue
			}
			if a, b := strings.Join(got.Header()[k], ","), strings.Join(want.Header()[k], ","); a != b {
				t.Errorf("%s: header %s %q, an unknown id %q", what, k, a, b)
			}
		}
	}
	if (got.Header().Get(SignatureHeader) == "") != (want.Header().Get(SignatureHeader) == "") {
		t.Errorf("%s: the signature differs in presence from the one of an unknown id", what)
	}
	if a := strings.ReplaceAll(got.Body.String(), id, unknown); a != want.Body.String() {
		t.Errorf("%s: %s, an unknown id %s", what, a, want.Body)
	}
}

func TestVRPConsentLifecycle(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	terms := vrpTerms(t, *f.now, nil)
	id := vrpCreate(t, f, wallet, "key-create", terms, "", "")
	if s := vrpStatus(t, f, wallet, id); s != "AWAU" {
		t.Fatalf("a new consent is %q", s)
	}
	vrpWant(t, "delete an awaiting consent", vrpCall(t, f, wallet, http.MethodDelete, "/domestic-vrp-consents/"+id, "", ""), http.StatusBadRequest, "cannot be deleted")
	if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
		t.Fatal(err)
	}
	if s := vrpStatus(t, f, wallet, id); s != "AUTH" {
		t.Fatalf("an authorised consent is %q", s)
	}
	path := "/domestic-vrp-consents/" + id
	w := vrpCall(t, f, wallet, http.MethodPut, path, "key-put", terms)
	vrpWant(t, "put the same terms", w, http.StatusOK, id)
	bankSigned(t, f, w)
	changed := vrpTerms(t, *f.now, func(_, cp map[string]any) {
		cp["MaximumIndividualAmount"] = map[string]any{"Amount": "200.00", "Currency": "GBP"}
	})
	vrpWant(t, "put other terms", vrpCall(t, f, wallet, http.MethodPut, path, "key-put-2", changed), http.StatusBadRequest, "change only through a new consent")
	vrpWant(t, "put a key with another body", vrpCall(t, f, wallet, http.MethodPut, path, "key-put", terms[:len(terms)-1]+" }"), http.StatusOK, "")
	amount := "/Data/ControlParameters/MaximumIndividualAmount/Amount"
	patches := []struct {
		name, body string
		code       int
		want       string
	}{
		{"test the terms", `[{"op":"test","path":"` + amount + `","value":"100.00"}]`, http.StatusOK, id},
		{"replace the terms", `[{"op":"replace","path":"` + amount + `","value":"200.00"}]`, http.StatusBadRequest, "changes the terms"},
		{"test another value", `[{"op":"test","path":"` + amount + `","value":"99.00"}]`, http.StatusBadRequest, "is not the one of VRP consent"},
		{"test a missing member", `[{"op":"test","path":"/Data/Nothing","value":"x"}]`, http.StatusBadRequest, "is not the one of VRP consent"},
	}
	for i, p := range patches {
		vrpWant(t, p.name, vrpCall(t, f, wallet, http.MethodPatch, path, fmt.Sprintf("key-patch-%d", i), p.body), p.code, p.want)
	}
	if w := vrpCall(t, f, wallet, http.MethodDelete, path, "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if s := vrpStatus(t, f, wallet, id); s != "CANC" {
		t.Fatalf("a deleted consent is %q", s)
	}
	vrpWant(t, "delete again", vrpCall(t, f, wallet, http.MethodDelete, path, "", ""), http.StatusBadRequest, "cannot be deleted")
	vrpWant(t, "pay under a deleted consent", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-pay", vrpPayment(t, id, "1.00", nil)), http.StatusForbidden, "is not authorised")
}

func TestVRPPointer(t *testing.T) {
	doc := map[string]any{"a/b": 1.0, "m~n": 2.0, "l": []any{"x"}}
	rows := []struct {
		path string
		want any
		ok   bool
	}{
		{"", doc, true}, {"/a~1b", 1.0, true}, {"/m~0n", 2.0, true}, {"/l/0", "x", true},
		{"/l/1", nil, false}, {"/l/-1", nil, false}, {"/l/x", nil, false}, {"l", nil, false},
		{"/missing", nil, false}, {"/l/0/z", nil, false}, {"/a~1b/z", nil, false},
	}
	for _, r := range rows {
		got, ok := pointer(doc, r.path)
		if ok != r.ok || (ok && !sameJSON(got, r.want)) {
			t.Errorf("pointer %q: %v %v, want %v %v", r.path, got, ok, r.want, r.ok)
		}
	}
}

// Every operation answers a VRP consent or payment of another partner, and a consent of another
// kind, byte for byte as it answers an identifier that names nothing.
func TestVRPAnotherClientOrFamilyAnswersAsUnknown(t *testing.T) {
	f, wallet, other := newVRPOn(t, sandbox.New())
	ctx := context.Background()
	at := *f.now
	theirTerms := vrpTerms(t, at, nil)
	theirs := vrpCreate(t, f, other, "key-theirs", theirTerms, "cust-0002", "acc-0002-01")
	family := cofCreate(t, f, wallet, "cust-0001", debtor)
	mine := vrpCreate(t, f, wallet, "key-mine", vrpTerms(t, at, nil), "cust-0001", debtor)
	w := vrpCall(t, f, other, http.MethodPost, "/domestic-vrps", "key-their-pay", vrpPayment(t, theirs, "10.00", nil))
	vrpWant(t, "the other partner's payment", w, http.StatusCreated, theirs)
	theirPay := vrpField(t, w, "DomesticVRPId")
	// A stored payment of the wallet's consent whose identifier is not the one of a VRP.
	if _, _, err := f.store.AddRecurring(ctx,
		store.Idempotency{ClientID: clientID, Operation: "dp", Key: "key-dp", Hash: "h", Resource: "pay-1000", CreatedAt: at, ExpiresAt: at.Add(time.Hour)},
		store.Payment{ID: "pay-1000", ConsentID: mine, ClientID: clientID, Status: store.PaymentPending, StatusAt: at, CreatedAt: at,
			Recurring: true, Amount: "1.00", Currency: "GBP", Request: json.RawMessage(`{}`)},
		func(consent.State, []store.Payment) error { return nil }); err != nil {
		t.Fatal(err)
	}
	ops := []struct {
		name, method, path, key string
		body                    func(id string) string
	}{
		{"read", http.MethodGet, "/domestic-vrp-consents/%s", "", nil},
		{"delete", http.MethodDelete, "/domestic-vrp-consents/%s", "", nil},
		{"put", http.MethodPut, "/domestic-vrp-consents/%s", "key-put", func(string) string { return theirTerms }},
		{"patch", http.MethodPatch, "/domestic-vrp-consents/%s", "key-patch", func(string) string { return `[{"op":"test","path":"/Risk","value":{}}]` }},
		{"funds", http.MethodPost, "/domestic-vrp-consents/%s/funds-confirmation", "", func(id string) string { return vrpFundsBody(t, id, "1.00", "GBP") }},
		{"pay", http.MethodPost, "/domestic-vrps", "key-pay", func(id string) string { return vrpPayment(t, id, "1.00", nil) }},
	}
	for _, id := range []string{theirs, family} {
		unknown := vrpUnknown(id)
		for _, op := range ops {
			call := func(id string) *httptest.ResponseRecorder {
				path := op.path
				if strings.Contains(path, "%s") {
					path = fmt.Sprintf(path, id)
				}
				body := ""
				if op.body != nil {
					body = op.body(id)
				}
				return vrpCall(t, f, wallet, op.method, path, op.key, body)
			}
			vrpAsUnknown(t, op.name+" "+id, call(id), call(unknown), id, unknown)
		}
	}
	if s := vrpStatus(t, f, other, theirs); s != "AUTH" {
		t.Errorf("the other partner's consent became %q", s)
	}
	for _, id := range []string{theirPay, "pay-1000"} {
		unknown := vrpUnknown(id)
		for _, path := range []string{"/domestic-vrps/%s", "/domestic-vrps/%s/payment-details"} {
			vrpAsUnknown(t, path+" "+id, vrpCall(t, f, wallet, http.MethodGet, fmt.Sprintf(path, id), "", ""),
				vrpCall(t, f, wallet, http.MethodGet, fmt.Sprintf(path, unknown), "", ""), id, unknown)
		}
	}
	vrpWant(t, "the other partner reads its payment", vrpCall(t, f, other, http.MethodGet, "/domestic-vrps/"+theirPay, "", ""), http.StatusOK, theirPay)
	vrpWant(t, "its payment details", vrpCall(t, f, other, http.MethodGet, "/domestic-vrps/"+theirPay+"/payment-details", "", ""), http.StatusOK, "PaymentStatus")
}

func TestVRPIdempotencyKeys(t *testing.T) {
	led := newRecording()
	f, wallet, _ := newVRPOn(t, led)
	terms := vrpTerms(t, *f.now, nil)
	a := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", "key-consent", terms)
	b := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", "key-consent", terms)
	id := vrpField(t, a, "ConsentId")
	if a.Code != http.StatusCreated || b.Code != http.StatusCreated || id == "" || vrpField(t, b, "ConsentId") != id {
		t.Fatalf("a repeated consent key: %d %s, then %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	other := vrpTerms(t, *f.now, func(_, cp map[string]any) { cp["VRPType"] = []any{"UK.OBIE.VRPType.Commercial"} })
	vrpWant(t, "a consent key with another body", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", "key-consent", other), http.StatusBadRequest, "was used with another body")
	if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
		t.Fatal(err)
	}
	body := vrpPayment(t, id, "10.00", nil)
	for _, k := range []struct{ name, key string }{{"no key", ""}, {"a key of 41 characters", strings.Repeat("k", 41)}} {
		vrpWant(t, k.name, vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", k.key, body), http.StatusBadRequest, "")
		vrpWant(t, k.name+" on a consent", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", k.key, terms), http.StatusBadRequest, "")
	}
	first := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-pay", body)
	again := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-pay", body)
	pay := vrpField(t, first, "DomesticVRPId")
	if first.Code != http.StatusCreated || again.Code != http.StatusCreated || !strings.HasPrefix(pay, "vrp-") || vrpField(t, again, "DomesticVRPId") != pay {
		t.Fatalf("a repeated payment key: %d %s, then %d %s", first.Code, first.Body, again.Code, again.Body)
	}
	bankSigned(t, f, first)
	vrpWant(t, "a payment key with another body", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-pay", vrpPayment(t, id, "11.00", nil)), http.StatusBadRequest, "was used with another body")
	if n := led.count(); n != 1 {
		t.Errorf("the ledger took %d payments, want 1", n)
	}
}

// A stored payment whose submission stopped before the ledger answered: a repeat of its key
// within resumeAfter answers it as it stands, and from resumeAfter on submits it once more.
func TestVRPRepeatResumesAStoppedPaymentAfterItsWait(t *testing.T) {
	led := newRecording()
	f, wallet, _ := newVRPOn(t, led)
	at := *f.now
	id := vrpCreate(t, f, wallet, "key-resume-consent", vrpTerms(t, at, nil), "cust-0001", debtor)
	body := vrpPayment(t, id, "10.00", nil)
	var req vrp.OBDomesticVRPRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	normal, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.AddRecurring(context.Background(),
		store.Idempotency{ClientID: clientID, Operation: vrpPaymentOperation, Key: "key-resume", Hash: digest(normal), Resource: "vrp-resume", CreatedAt: at, ExpiresAt: at.Add(24 * time.Hour)},
		store.Payment{ID: "vrp-resume", ConsentID: id, ClientID: clientID, Status: store.PaymentPending, StatusAt: at, CreatedAt: at,
			Recurring: true, Amount: "10.00", Currency: "GBP", Request: normal},
		func(consent.State, []store.Payment) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		wait   time.Duration
		ledger int
	}{{0, 0}, {resumeAfter - time.Nanosecond, 0}, {resumeAfter, 1}} {
		*f.now = at.Add(step.wait)
		vrpWant(t, fmt.Sprintf("a repeat after %s", step.wait), vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-resume", body), http.StatusCreated, "vrp-resume")
		if n := led.count(); n != step.ledger {
			t.Errorf("after %s the ledger took %d payments, want %d", step.wait, n, step.ledger)
		}
	}
}

func TestVRPConsentTermsRefusedInOrder(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	now := *f.now
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	limits := func(amount, currency, align, kind string) func(_, cp map[string]any) {
		return func(_, cp map[string]any) { cp["PeriodicLimits"] = vrpLimitOf(amount, currency, align, kind) }
	}
	rows := []struct {
		name string
		edit func(data, cp map[string]any)
		want string
	}{
		{"amount before currency", func(_, cp map[string]any) {
			cp["MaximumIndividualAmount"] = map[string]any{"Amount": "1.0.0", "Currency": "gb"}
		}, "MaximumIndividualAmount.Amount"},
		{"currency before type", func(_, cp map[string]any) {
			cp["MaximumIndividualAmount"] = map[string]any{"Amount": "100.00", "Currency": "gb"}
			cp["VRPType"] = []any{}
		}, `Currency "gb" is not a currency`},
		{"type before method", func(_, cp map[string]any) {
			cp["VRPType"] = []any{}
			cp["PSUAuthenticationMethods"] = []any{}
		}, "names no type"},
		{"method before validity", func(_, cp map[string]any) {
			cp["PSUAuthenticationMethods"] = []any{}
			cp["ValidToDateTime"] = at(0)
		}, "names no method"},
		{"valid to now", func(_, cp map[string]any) {
			cp["ValidToDateTime"] = at(0)
			cp["ValidFromDateTime"] = at(time.Hour)
		}, "is not in the future"},
		{"valid from at valid to", func(_, cp map[string]any) {
			cp["ValidFromDateTime"] = at(time.Hour)
			cp["ValidToDateTime"] = at(time.Hour)
			cp["PeriodicLimits"] = vrpLimitOf("x", "GBP", "Calendar", "Week")
		}, "is not before its ValidToDateTime"},
		{"limit amount before currency", limits("x", "EUR", "Calendar", "Week"), "PeriodicLimits[0].Amount"},
		{"limit currency before period", limits("150.00", "EUR", "Sideways", "Week"), `"EUR" is not the currency "GBP"`},
		{"alignment", limits("150.00", "GBP", "Sideways", "Week"), "has the period"},
		{"period type", limits("150.00", "GBP", "Calendar", "Decade"), "has the period"},
		{"calendar fortnight", limits("150.00", "GBP", "Calendar", "Fortnight"), "counts fortnights"},
	}
	for i, r := range rows {
		vrpWant(t, r.name, vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", fmt.Sprintf("key-terms-%d", i), vrpTerms(t, now, r.edit)), http.StatusBadRequest, r.want)
	}
	pass := []struct {
		name string
		edit func(data, cp map[string]any)
	}{
		{"valid to a second after now", func(_, cp map[string]any) { cp["ValidToDateTime"] = at(time.Second) }},
		{"consent fortnight", limits("150.00", "GBP", "Consent", "Fortnight")},
		{"every period", func(_, cp map[string]any) {
			var l []any
			for _, kind := range []string{"Day", "Week", "Month", "Half-year", "Year"} {
				l = append(l, vrpLimitOf("150.00", "GBP", "Calendar", kind)...)
			}
			cp["PeriodicLimits"] = l
		}},
	}
	for i, r := range pass {
		vrpWant(t, r.name, vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", fmt.Sprintf("key-pass-%d", i), vrpTerms(t, now, r.edit)), http.StatusCreated, "")
	}
}

func TestVRPPaymentRefusedInOrder(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	now := *f.now
	ready := vrpCreate(t, f, wallet, "key-ready", vrpTerms(t, now, nil), "cust-0001", debtor)
	waiting := vrpCreate(t, f, wallet, "key-waiting", vrpTerms(t, now, nil), "", "")
	otherCreditor := func() map[string]any {
		c := vrpCreditor()
		c["Identification"] = "08080021325699"
		return c
	}
	type edit = func(doc, data, in map[string]any)
	initiation := func(_, data, _ map[string]any) {
		data["Initiation"] = map[string]any{"CreditorAccount": otherCreditor()}
	}
	risk := func(doc, _, _ map[string]any) { doc["Risk"] = map[string]any{"ContractPresentIndicator": true} }
	kind := func(_, data, _ map[string]any) { data["VRPType"] = "UK.OBIE.VRPType.Commercial" }
	method := func(_, data, _ map[string]any) { data["PSUAuthenticationMethod"] = "UK.OBIE.SCANotRequired" }
	currency := func(_, _, in map[string]any) {
		in["InstructedAmount"] = map[string]any{"Amount": "1.00", "Currency": "EUR"}
	}
	creditor := func(_, _, in map[string]any) { in["CreditorAccount"] = otherCreditor() }
	over := func(_, _, in map[string]any) {
		in["InstructedAmount"] = map[string]any{"Amount": "100.01", "Currency": "GBP"}
	}
	rows := []struct {
		name    string
		consent string
		edits   []edit
		code    int
		want    string
	}{
		{"authorisation before initiation", waiting, []edit{initiation}, http.StatusForbidden, "is not authorised"},
		{"initiation before risk", ready, []edit{initiation, risk}, http.StatusBadRequest, "Data.Initiation is not the initiation"},
		{"risk before type", ready, []edit{risk, kind}, http.StatusBadRequest, "Risk is not the risk"},
		{"type before method", ready, []edit{kind, method}, http.StatusBadRequest, "is not a type of VRP consent"},
		{"method before currency", ready, []edit{method, currency}, http.StatusBadRequest, "is not a method of VRP consent"},
		{"currency before creditor", ready, []edit{currency, creditor}, http.StatusBadRequest, `Currency "EUR" is not the currency`},
		{"creditor before amount", ready, []edit{creditor, over}, http.StatusBadRequest, "CreditorAccount is not the creditor"},
		{"amount", ready, []edit{over}, http.StatusBadRequest, "is over the MaximumIndividualAmount 100.00"},
	}
	for i, r := range rows {
		body := vrpPayment(t, r.consent, "1.00", func(doc, data, in map[string]any) {
			for _, e := range r.edits {
				e(doc, data, in)
			}
		})
		vrpWant(t, r.name, vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", fmt.Sprintf("key-order-%d", i), body), r.code, r.want)
	}
	from := func(at time.Time) func(_, cp map[string]any) {
		return func(_, cp map[string]any) { cp["ValidFromDateTime"] = at.Format(time.RFC3339Nano) }
	}
	later := vrpCreate(t, f, wallet, "key-later", vrpTerms(t, now, from(now.Add(time.Nanosecond))), "cust-0001", debtor)
	vrpWant(t, "valid a nanosecond after now", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-later-pay", vrpPayment(t, later, "1.00", nil)), http.StatusForbidden, "is valid from")
	start := vrpCreate(t, f, wallet, "key-start", vrpTerms(t, now, from(now)), "cust-0001", debtor)
	vrpWant(t, "valid from now", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-start-pay", vrpPayment(t, start, "1.00", nil)), http.StatusCreated, "")
}

// A payment over the limit is refused and does not count against it.
func TestVRPLimitsAtTheirBoundaries(t *testing.T) {
	led := newRecording()
	f, wallet, _ := newVRPOn(t, led)
	id := vrpCreate(t, f, wallet, "key-limits", vrpTerms(t, *f.now, nil), "cust-0001", debtor)
	steps := []struct {
		amount string
		code   int
		want   string
	}{
		{"100.01", http.StatusBadRequest, "is over the MaximumIndividualAmount 100.00"},
		{"100.00", http.StatusCreated, ""},
		{"60.00", http.StatusBadRequest, "takes the Calendar Week limit 150.00 over"},
		{"50.00", http.StatusCreated, ""},
		{"0.01", http.StatusBadRequest, "limit 150.00 over"},
	}
	for i, s := range steps {
		vrpWant(t, s.amount, vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", fmt.Sprintf("key-limit-%d", i), vrpPayment(t, id, s.amount, nil)), s.code, s.want)
	}
	if n := led.count(); n != 2 {
		t.Errorf("the ledger took %d payments, want 2", n)
	}
}

func TestVRPLimitsCountNeitherRejectedNorEarlierPayments(t *testing.T) {
	now := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC) // a Sunday; its calendar week starts on 26 October
	week := time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)
	var terms vrp.OBDomesticVRPConsentRequest
	if err := json.Unmarshal([]byte(vrpTerms(t, now, nil)), &terms); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name   string
		status string
		at     time.Time
		ok     bool
	}{
		{"a rejected payment of the week", store.PaymentRejected, now, true},
		{"a payment of the week before", store.PaymentPending, now.AddDate(0, 0, -7), true},
		{"a payment just before the week", store.PaymentPending, week.Add(-time.Nanosecond), true},
		{"a payment at the start of the week", store.PaymentPending, week, false},
		{"a pending payment of the week", store.PaymentPending, now, false},
	}
	for _, r := range rows {
		prior := []store.Payment{{Status: r.status, CreatedAt: r.at, Amount: "100.00", Currency: "GBP"}}
		if err := withinLimits(terms.Data.ControlParameters, now, now, "100.00", prior); (err == nil) != r.ok {
			t.Errorf("%s: %v, want admitted %v", r.name, err, r.ok)
		}
	}
	if err := withinLimits(terms.Data.ControlParameters, now, now, "50.00", []store.Payment{{Status: store.PaymentPending, CreatedAt: now, Amount: "100.00", Currency: "GBP"}}); err != nil {
		t.Errorf("a payment that fills the limit exactly: %v", err)
	}
}

func TestVRPPeriodStart(t *testing.T) {
	now := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC) // a Sunday
	anchor := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	day := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 0, 0, 0, time.UTC) }
	rows := []struct {
		name      string
		got, want time.Time
	}{
		{"calendar day", periodStart("Day", "Calendar", anchor, now), day(11, 1, 0)},
		{"calendar week", periodStart("Week", "Calendar", anchor, now), day(10, 26, 0)},
		{"calendar month", periodStart("Month", "Calendar", anchor, now), day(11, 1, 0)},
		{"calendar half year", periodStart("Half-year", "Calendar", anchor, now), day(7, 1, 0)},
		{"calendar year", periodStart("Year", "Calendar", anchor, now), day(1, 1, 0)},
		{"consent day", periodStart("Day", "Consent", anchor, now), day(10, 31, 12)},
		{"consent week", periodStart("Week", "Consent", anchor, now), day(10, 27, 12)},
		{"consent fortnight", periodStart("Fortnight", "Consent", anchor, now), day(10, 27, 12)},
		{"consent month", periodStart("Month", "Consent", anchor, now), day(10, 15, 12)},
		{"consent half year", periodStart("Half-year", "Consent", anchor, now), anchor},
		{"consent year", periodStart("Year", "Consent", anchor, now), anchor},
		{"calendar day in another zone", periodStart("Day", "Calendar", anchor, now.In(time.FixedZone("UTC+4", 4*3600))), day(11, 1, 0)},
	}
	for _, r := range rows {
		if !r.got.Equal(r.want) {
			t.Errorf("%s: %s, want %s", r.name, r.got, r.want)
		}
	}
}

// Payments that race for the last room of a limit: exactly one is made. The memory store holds
// its lock across the check; the PostgreSQL store's row lock is proven on the runner.
func TestVRPRaceForTheLastRoomPaysOnce(t *testing.T) {
	led := newRecording()
	f, wallet, _ := newVRPOn(t, led)
	id := vrpCreate(t, f, wallet, "key-race", vrpTerms(t, *f.now, nil), "cust-0001", debtor)
	vrpWant(t, "the first payment", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-race-first", vrpPayment(t, id, "100.00", nil)), http.StatusCreated, "")
	const n = 8
	reqs := make([]*http.Request, n)
	for i := range reqs {
		reqs[i] = vrpRequest(t, f, wallet, http.MethodPost, "/domestic-vrps", fmt.Sprintf("key-race-%d", i), vrpPayment(t, id, "50.00", nil))
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = f.serve(reqs[i]).Code
		}(i)
	}
	wg.Wait()
	made := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			made++
		case http.StatusBadRequest:
		default:
			t.Errorf("a racing payment answered %d", c)
		}
	}
	if made != 1 || led.count() != 2 {
		t.Errorf("%d racing payments were made and the ledger took %d, want 1 and 2", made, led.count())
	}
}

// revokeOnAdd revokes the consent just before the store adds the payment: the revocation lands
// after the handler read the consent and before the store takes its lock.
type revokeOnAdd struct {
	store.Payments
	revoke func()
}

func (r revokeOnAdd) AddRecurring(ctx context.Context, rec store.Idempotency, p store.Payment, allow func(consent.State, []store.Payment) error) (store.Idempotency, bool, error) {
	r.revoke()
	return r.Payments.AddRecurring(ctx, rec, p, allow)
}

// A consent revoked between the handler's read and the store's lock: the check under the lock
// refuses the payment and the ledger is never called.
func TestVRPRevokedWhileAddingIsRefused(t *testing.T) {
	led := newRecording()
	f, wallet, _ := newVRPOn(t, led)
	id := vrpCreate(t, f, wallet, "key-revoke", vrpTerms(t, *f.now, nil), "cust-0001", debtor)
	f.srv.cfg.Payments = revokeOnAdd{Payments: f.srv.cfg.Payments, revoke: func() {
		if _, err := f.store.Apply(context.Background(), id, consent.Revoke, consent.ThirdParty, "revoked while the payment is added"); err != nil {
			t.Fatal(err)
		}
	}}
	vrpWant(t, "a payment under a consent revoked meanwhile", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", "key-revoke-pay", vrpPayment(t, id, "1.00", nil)), http.StatusForbidden, "is not authorised")
	if led.count() != 0 {
		t.Errorf("the ledger took %d payments, want 0", led.count())
	}
}

// Each optional field omitted, one at a time, from consent, payment and funds confirmation.
func TestVRPOmittedOptionalFields(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	now := *f.now
	rows := []struct {
		name        string
		omit        func(data, cp map[string]any)
		pay         func(doc, data, in map[string]any)
		noReference bool
	}{
		{name: "nothing"},
		{name: "ValidFromDateTime", omit: func(_, cp map[string]any) { delete(cp, "ValidFromDateTime") }},
		{name: "ValidToDateTime", omit: func(_, cp map[string]any) { delete(cp, "ValidToDateTime") }},
		{name: "PSUInteractionTypes", omit: func(_, cp map[string]any) { delete(cp, "PSUInteractionTypes") }},
		{name: "SupplementaryData", omit: func(_, cp map[string]any) { delete(cp, "SupplementaryData") }},
		{name: "ReadRefundAccount", omit: func(data, _ map[string]any) { delete(data, "ReadRefundAccount") }},
		{name: "Initiation.CreditorAccount",
			omit: func(data, _ map[string]any) { data["Initiation"] = map[string]any{} },
			pay:  func(_, data, _ map[string]any) { data["Initiation"] = map[string]any{} }},
		{name: "PSUInteractionType", pay: func(_, data, _ map[string]any) { delete(data, "PSUInteractionType") }},
		{name: "Reference", noReference: true},
	}
	for i, r := range rows {
		terms := vrpTerms(t, now, func(data, cp map[string]any) {
			cp["PSUInteractionTypes"] = []any{"InSession"}
			cp["SupplementaryData"] = map[string]any{}
			data["ReadRefundAccount"] = "No"
			if r.omit != nil {
				r.omit(data, cp)
			}
		})
		id := vrpCreate(t, f, wallet, fmt.Sprintf("key-omit-%d", i), terms, "cust-0001", debtor)
		vrpWant(t, r.name+": read", vrpCall(t, f, wallet, http.MethodGet, "/domestic-vrp-consents/"+id, "", ""), http.StatusOK, id)
		body := vrpPayment(t, id, "10.00", func(doc, data, in map[string]any) {
			data["PSUInteractionType"] = "InSession"
			if r.pay != nil {
				r.pay(doc, data, in)
			}
		})
		w := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrps", fmt.Sprintf("key-omit-pay-%d", i), body)
		vrpWant(t, r.name+": pay", w, http.StatusCreated, "")
		pay := vrpField(t, w, "DomesticVRPId")
		vrpWant(t, r.name+": read the payment", vrpCall(t, f, wallet, http.MethodGet, "/domestic-vrps/"+pay, "", ""), http.StatusOK, pay)
		funds := map[string]any{"ConsentId": id, "InstructedAmount": map[string]any{"Amount": "1.00", "Currency": "GBP"}}
		if !r.noReference {
			funds["Reference"] = "ref-1"
		}
		vrpWant(t, r.name+": funds", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents/"+id+"/funds-confirmation", "", vrpJSON(t, map[string]any{"Data": funds})), http.StatusCreated, "")
	}
}

func TestVRPFundsConfirmation(t *testing.T) {
	f, wallet, _ := newVRPOn(t, sandbox.New())
	id := vrpCreate(t, f, wallet, "key-funds", vrpTerms(t, *f.now, nil), "cust-0001", debtor)
	waiting := vrpCreate(t, f, wallet, "key-funds-waiting", vrpTerms(t, *f.now, nil), "", "")
	rows := []struct {
		name, consent, path, amount, currency string
		code                                  int
		want                                  string
	}{
		{"available", id, id, "2000.00", "GBP", http.StatusCreated, "Available"},
		{"not available", id, id, "3000.00", "GBP", http.StatusCreated, "NotAvailable"},
		{"another consent before the amount", vrpUnknown(id), id, "x", "GBP", http.StatusBadRequest, "is not the consent"},
		{"amount before authorisation", waiting, waiting, "x", "GBP", http.StatusBadRequest, "is not an amount and a currency"},
		{"authorisation before currency", waiting, waiting, "1.00", "EUR", http.StatusForbidden, "is not authorised"},
		{"currency", id, id, "1.00", "EUR", http.StatusBadRequest, "is not the currency of VRP consent"},
	}
	for _, r := range rows {
		w := vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents/"+r.path+"/funds-confirmation", "", vrpFundsBody(t, r.consent, r.amount, r.currency))
		if strings.Contains(w.Body.String(), "2443") {
			t.Errorf("%s: the answer shows the balance: %s", r.name, w.Body)
		}
		if r.code != http.StatusCreated {
			vrpWant(t, r.name, w, r.code, r.want)
			continue
		}
		var doc struct {
			Data struct {
				FundsAvailableResult struct{ FundsAvailable string }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || w.Code != r.code || doc.Data.FundsAvailableResult.FundsAvailable != r.want {
			t.Errorf("%s: %d %s, want %s", r.name, w.Code, w.Body, r.want)
		}
		bankSigned(t, f, w)
	}
}

func TestVRPWithoutStoreOrLedgerIsNotConfigured(t *testing.T) {
	for _, drop := range []string{"store", "ledger"} {
		f, wallet, _ := newVRPOn(t, sandbox.New())
		switch drop {
		case "store":
			f.srv.cfg.Store = nil
		case "ledger":
			f.srv.cfg.Ledger = nil
		}
		terms := vrpTerms(t, *f.now, nil)
		vrpWant(t, drop+": no token", vrpCall(t, f, evParty{sign: wallet.sign}, http.MethodPost, "/domestic-vrp-consents", "key-1", terms), http.StatusUnauthorized, "")
		vrpWant(t, drop+": a token", vrpCall(t, f, wallet, http.MethodPost, "/domestic-vrp-consents", "key-1", terms), http.StatusServiceUnavailable, "")
	}
}
