package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/sandbox"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// recurringCreditor is the creditor and the reference of the scheduled payments and standing orders of the tests.
const recurringCreditor = `"CreditorAccount":{"SchemeName":"UK.OBIE.SortCodeAccountNumber","Identification":"08080021325698","Name":"ACME Inc"},` +
	`"RemittanceInformation":{"Unstructured":["FRESCO-101"]}`

// scheduledInitiation is a payment of amount to be made on 1 January 2027.
func scheduledInitiation(amount string) string {
	return `{"InstructionIdentification":"instr-1","EndToEndIdentification":"e2e-1","RequestedExecutionDateTime":"2027-01-01T10:00:00Z",` +
		`"InstructedAmount":{"Amount":"` + amount + `","Currency":"GBP"},` + recurringCreditor + `}`
}

func recurringConsent(in string) string {
	return `{"Data":{"Permission":"Create","Initiation":` + in + `},"Risk":{}}`
}

func recurringPayment(consent, in string) string {
	return `{"Data":{"ConsentId":"` + consent + `","Initiation":` + in + `},"Risk":{}}`
}

// recurringCase is one kind of the story with its initiation, the name of its payment identifier
// and its status codes for pending, accepted, settled and rejected.
type recurringCase struct {
	kind     *paymentKind
	initiate func(amount string) string
	param    string
	codes    [4]string
	id       func(recurringAnswer) string
}

func recurringCases() []recurringCase {
	return []recurringCase{
		{kind: scheduled, initiate: scheduledInitiation, param: "DomesticScheduledPaymentId", codes: [4]string{"PDNG", "ACSP", "ACSC", "RJCT"},
			id: func(a recurringAnswer) string { return a.Data.DomesticScheduledPaymentId }},
		{kind: standing, initiate: standingInitiation, param: "DomesticStandingOrderId", codes: [4]string{"PDNG", "ACTC", "INCO", "RJCT"},
			id: func(a recurringAnswer) string { return a.Data.DomesticStandingOrderId }},
	}
}

type recurringAnswer struct {
	Data struct {
		ConsentId, DomesticScheduledPaymentId, DomesticStandingOrderId, Status string
		StatusReason                                                           []struct{ StatusReasonDescription string }
		PaymentStatus                                                          []struct{ PaymentTransactionId, Status string }
	}
	Links struct{ Self string }
}

func recurringOf(t *testing.T, w *httptest.ResponseRecorder) recurringAnswer {
	t.Helper()
	var a recurringAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("status %d: %v; body %q", w.Code, err, w.Body.String())
	}
	return a
}

// recurringConsented creates a consent of kind k for in under key and, when account is set, has alice authorise it.
func recurringConsented(t *testing.T, f *fixture, k *paymentKind, key, in, account string) string {
	t.Helper()
	w := f.pis(t, "POST", k.consentPath, clientToken(t, f), key, recurringConsent(in))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	a := recurringOf(t, w).Data
	if !strings.HasPrefix(a.ConsentId, k.consentOp+"-") || a.Status != "AWAU" {
		t.Fatalf("the %s is %+v", k.consentNoun, a)
	}
	if account != "" {
		if _, err := f.store.Authorise(context.Background(), a.ConsentId, "cust-0001", []string{account}); err != nil {
			t.Fatal(err)
		}
	}
	return a.ConsentId
}

// recordingLedger keeps every order it is given; while entered is set it tells each arrival there,
// and while release is set it holds each order until release is closed.
type recordingLedger struct {
	*failingLedger
	mu      sync.Mutex
	orders  []*ledgerv1.SubmitPaymentRequest
	entered chan struct{}
	release chan struct{}
}

func (l *recordingLedger) SubmitPayment(ctx context.Context, r *ledgerv1.SubmitPaymentRequest) (*ledgerv1.Payment, error) {
	l.mu.Lock()
	l.orders = append(l.orders, r)
	l.mu.Unlock()
	if l.entered != nil {
		l.entered <- struct{}{}
	}
	if l.release != nil {
		<-l.release
	}
	return l.failingLedger.SubmitPayment(ctx, r)
}

func (l *recordingLedger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.orders)
}

func newRecording() *recordingLedger {
	return &recordingLedger{failingLedger: &failingLedger{Ledger: sandbox.New()}}
}

// foreignPayment is the payments store whose payments name the consent id.
type foreignPayment struct {
	store.Payments
	id string
}

func (s foreignPayment) Payment(ctx context.Context, id string) (store.Payment, bool, error) {
	p, ok, err := s.Payments.Payment(ctx, id)
	p.ConsentID = s.id
	return p, ok, err
}

// renamedConsent is the consent store whose consents are read under the id.
type renamedConsent struct {
	store.Store
	id string
}

func (s renamedConsent) Get(ctx context.Context, id string) (store.Consent, bool, error) {
	c, ok, err := s.Store.Get(ctx, id)
	c.ID = s.id
	return c, ok, err
}

func TestScheduledConsentIsChecked(t *testing.T) {
	f := newPIS(t, sandbox.New())
	good := recurringConsent(scheduledInitiation("10.00"))
	for name, c := range map[string][3]string{
		"permission":       {`"Permission":"Create"`, `"Permission":"Update"`, `Data.Permission "Update" is not Create`},
		"execution time":   {`"RequestedExecutionDateTime":"2027-01-01T10:00:00Z",`, ``, `RequestedExecutionDateTime is missing`},
		"amount":           {`"Amount":"10.00"`, `"Amount":"ten"`, `InstructedAmount.Amount "ten" is not an amount`},
		"currency":         {`"Currency":"GBP"`, `"Currency":"gbp"`, `InstructedAmount.Currency "gbp" is not a currency code`},
		"scheme":           {`"SchemeName":"UK.OBIE.SortCodeAccountNumber"`, `"SchemeName":""`, `CreditorAccount.SchemeName is empty`},
		"identification":   {`"Identification":"08080021325698"`, `"Identification":""`, `CreditorAccount.Identification is empty`},
		"creditor":         {`"Name":"ACME Inc"`, `"Name":""`, `CreditorAccount.Name must have 1 to 350 characters`},
		"end to end empty": {`"EndToEndIdentification":"e2e-1"`, `"EndToEndIdentification":""`, `EndToEndIdentification must have 1 to 35 characters`},
		"end to end long": {`"EndToEndIdentification":"e2e-1"`, `"EndToEndIdentification":"` + strings.Repeat("e", 36) + `"`,
			`EndToEndIdentification must have 1 to 35 characters`},
		"instruction empty": {`"InstructionIdentification":"instr-1"`, `"InstructionIdentification":""`, `InstructionIdentification must have 1 to 35 characters`},
		"instruction long": {`"InstructionIdentification":"instr-1"`, `"InstructionIdentification":"` + strings.Repeat("i", 36) + `"`,
			`InstructionIdentification must have 1 to 35 characters`},
	} {
		refusedConsent(t, f, scheduled, name, good, c)
	}
	sameStatus(t, f.pis(t, "POST", scheduled.consentPath, clientToken(t, f), "key-good", good), http.StatusCreated)
	// Thirty-five characters is an identification; the end to end one may be left out.
	edge := strings.NewReplacer(`"instr-1"`, `"`+strings.Repeat("i", 35)+`"`, `"e2e-1"`, `"`+strings.Repeat("e", 35)+`"`).Replace(good)
	without := strings.Replace(good, `"EndToEndIdentification":"e2e-1",`, ``, 1)
	if edge == good || without == good {
		t.Fatal("the identifications are not where the test expects them")
	}
	sameStatus(t, f.pis(t, "POST", scheduled.consentPath, clientToken(t, f), "key-edge", edge), http.StatusCreated)
	sameStatus(t, f.pis(t, "POST", scheduled.consentPath, clientToken(t, f), "key-without", without), http.StatusCreated)
}

func TestRecurringIdempotencyKey(t *testing.T) {
	bad := map[string]string{"missing": "", "too long": strings.Repeat("k", 41), "a line separator": "a b", "a leading space": " a", "a trailing space": "a "}
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			led := newRecording()
			f := newPIS(t, led)
			in := c.initiate("10.00")
			tok := clientToken(t, f)
			// none fails when a refused call left a record under key.
			none := func(op, name, key string) {
				t.Helper()
				if _, found, err := f.store.Key(context.Background(), clientID, op, key); err != nil || found {
					t.Fatalf("the call with %s key left a key record (found %v, %v)", name, found, err)
				}
			}
			for name, key := range bad {
				w := f.pis(t, "POST", c.kind.consentPath, tok, key, recurringConsent(in))
				sameStatus(t, w, http.StatusBadRequest)
				bankSigned(t, f, w)
				if m := errorMessage(t, w); !strings.Contains(m, "x-idempotency-key") {
					t.Fatalf("the consent with %s key is refused %q", name, m)
				}
				none(c.kind.consentOp, name, key)
			}
			// A key header that is present but empty is refused like a missing one.
			body := recurringConsent(in)
			req := f.pisRequest(t, "POST", c.kind.consentPath, tok, "", body, partnerSignature(t, *f.now, body, clientID, trustAnchor, keyID))
			req.Header["X-Idempotency-Key"] = []string{""}
			empty := f.serve(req)
			sameStatus(t, empty, http.StatusBadRequest)
			bankSigned(t, f, empty)
			if m := errorMessage(t, empty); !strings.Contains(m, "x-idempotency-key") {
				t.Fatalf("the consent with an empty key is refused %q", m)
			}
			none(c.kind.consentOp, "an empty", "")
			// Forty characters is a key; the same key and body is the same consent, another body is refused.
			key40 := strings.Repeat("k", 40)
			id := recurringConsented(t, f, c.kind, key40, in, "")
			if again := recurringConsented(t, f, c.kind, key40, in, ""); again != id {
				t.Fatalf("the repeated consent is %s, want %s", again, id)
			}
			w := f.pis(t, "POST", c.kind.consentPath, tok, key40, recurringConsent(c.initiate("11.00")))
			sameStatus(t, w, http.StatusBadRequest)
			if m := errorMessage(t, w); !strings.Contains(m, "another body") {
				t.Fatalf("the key with another body is refused %q", m)
			}
			if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
				t.Fatal(err)
			}
			cust := customerToken(t, f, id)
			for name, key := range bad {
				w := f.pis(t, "POST", c.kind.paymentPath, cust, key, recurringPayment(id, in))
				sameStatus(t, w, http.StatusBadRequest)
				bankSigned(t, f, w)
				if led.count() != 0 {
					t.Fatalf("the payment with %s key reached the ledger", name)
				}
				none(c.kind.paymentOp, name, key)
			}
			w = f.pis(t, "POST", c.kind.paymentPath, cust, "key-p", recurringPayment(id, in))
			sameStatus(t, w, http.StatusCreated)
			pid := c.id(recurringOf(t, w))
			w = f.pis(t, "POST", c.kind.paymentPath, cust, "key-p", recurringPayment(id, in))
			sameStatus(t, w, http.StatusCreated)
			if again := c.id(recurringOf(t, w)); again != pid || led.count() != 1 || led.orders[0].GetIdempotencyKey() != pid {
				t.Fatalf("the repeated payment is %s after %d ledger orders, want %s once under its own id", again, led.count(), pid)
			}
			// The key of id's payment is not taken by another consent.
			b := recurringConsented(t, f, c.kind, "key-b", in, debtor)
			w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, b), "key-p", recurringPayment(b, in))
			sameStatus(t, w, http.StatusBadRequest)
			bankSigned(t, f, w)
			if led.count() != 1 {
				t.Fatalf("a key used with another body made %d ledger orders", led.count())
			}
		})
	}
}

func TestRecurringKeySetFailureRefuses(t *testing.T) {
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			f := newPIS(t, sandbox.New())
			ctx := context.Background()
			in := c.initiate("10.00")
			tok := clientToken(t, f)
			id := recurringConsented(t, f, c.kind, "key-c", in, debtor)
			body := recurringConsent(in)
			none := func(op, key string) {
				t.Helper()
				if _, found, err := f.store.Key(ctx, clientID, op, key); err != nil || found {
					t.Fatalf("the refused call left the key %s (found %v, %v)", key, found, err)
				}
			}
			// A key set that cannot be read or parsed refuses the call: it is never a missing key set,
			// and a read that failed refuses even when it returned a document.
			doc := jwks(t)
			for name, keys := range map[string]func(context.Context, string) ([]byte, error){
				"unreadable": func(context.Context, string) ([]byte, error) { return nil, errors.New("the key set is unreadable") },
				"garbage":    func(context.Context, string) ([]byte, error) { return []byte("not a key set"), nil },
				"broken off": func(context.Context, string) ([]byte, error) { return doc, errors.New("the read broke off") },
			} {
				f.srv.cfg.PartnerKeys = keys
				w := f.pis(t, "POST", c.kind.consentPath, tok, "key-1-"+name, body)
				sameStatus(t, w, http.StatusInternalServerError)
				bankSigned(t, f, w)
				none(c.kind.consentOp, "key-1-"+name)
				w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, id), "key-2-"+name, recurringPayment(id, in))
				sameStatus(t, w, http.StatusInternalServerError)
				bankSigned(t, f, w)
				none(c.kind.paymentOp, "key-2-"+name)
			}
			f.srv.cfg.PartnerKeys = func(context.Context, string) ([]byte, error) { return doc, nil }
			other, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			w := f.serve(f.pisRequest(t, "POST", c.kind.consentPath, tok, "key-3", body, signedBy(t, f, other, clientID, body)))
			sameStatus(t, w, http.StatusBadRequest)
			bankSigned(t, f, w)
			none(c.kind.consentOp, "key-3")
			f.setDefs(t, pisDefs(t, ""))
			w = f.pis(t, "POST", c.kind.consentPath, tok, "key-4", body)
			sameStatus(t, w, http.StatusBadRequest)
			bankSigned(t, f, w)
			if m := errorMessage(t, w); !strings.Contains(m, "has no key set") {
				t.Fatalf("a client without a key set is refused %q", m)
			}
			none(c.kind.consentOp, "key-4")
		})
	}
}

func TestRecurringPaymentLifecycle(t *testing.T) {
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			led := newRecording()
			f := newPIS(t, led)
			ctx := context.Background()
			in := c.initiate("10.00")
			pay := func(consent, key, body string) *httptest.ResponseRecorder {
				t.Helper()
				w := f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, consent), key, body)
				bankSigned(t, f, w)
				return w
			}
			// A consent the customer has not authorised makes no payment.
			awau := recurringConsented(t, f, c.kind, "key-a", in, "")
			sameStatus(t, pay(awau, "key-pa", recurringPayment(awau, in)), http.StatusForbidden)
			// A payment is the initiation and the risk of the consent of its token.
			id := recurringConsented(t, f, c.kind, "key-c", in, debtor)
			other := recurringConsented(t, f, c.kind, "key-o", in, debtor)
			for name, body := range map[string]string{
				"another consent": recurringPayment(other, in),
				"another amount":  recurringPayment(id, c.initiate("10.01")),
				"another risk":    strings.Replace(recurringPayment(id, in), `"Risk":{}`, `"Risk":{"MerchantCustomerIdentification":"cust-9"}`, 1),
			} {
				if w := pay(id, "key-"+name, body); w.Code != http.StatusBadRequest {
					t.Fatalf("%s: status %d, want 400; body %q", name, w.Code, w.Body.String())
				}
			}
			if n := led.count(); n != 0 {
				t.Fatalf("refused payments made %d ledger orders", n)
			}
			// The ledger refuses the payment: it is rejected.
			led.err = status.Error(codes.FailedPrecondition, "insufficient funds")
			w := pay(id, "key-r", recurringPayment(id, in))
			sameStatus(t, w, http.StatusCreated)
			if a := recurringOf(t, w).Data; a.Status != c.codes[3] || len(a.StatusReason) != 1 || !strings.Contains(a.StatusReason[0].StatusReasonDescription, "insufficient funds") {
				t.Fatalf("the refused payment is %+v, want %s for insufficient funds", a, c.codes[3])
			}
			// The ledger is down: the payment waits under its id, another key is told that id, the same key resumes it.
			led.err = status.Error(codes.Unavailable, "the ledger is down")
			sameStatus(t, pay(other, "key-u", recurringPayment(other, in)), http.StatusInternalServerError)
			rec, found, err := f.store.Key(ctx, clientID, c.kind.paymentOp, "key-u")
			if err != nil || !found {
				t.Fatalf("the payment of key-u is not kept (found %v, %v)", found, err)
			}
			w = pay(other, "key-v", recurringPayment(other, in))
			sameStatus(t, w, http.StatusConflict)
			if m := errorMessage(t, w); !strings.Contains(m, rec.Resource) {
				t.Fatalf("the conflict says %q, want the id of the consent's payment %s", m, rec.Resource)
			}
			led.err = nil
			w = pay(other, "key-u", recurringPayment(other, in))
			sameStatus(t, w, http.StatusCreated)
			a := recurringOf(t, w)
			pid := c.id(a)
			if pid != rec.Resource || a.Data.Status != c.codes[0] || a.Data.ConsentId != other {
				t.Fatalf("the resumed payment is %+v, want %s %s of %s", a.Data, rec.Resource, c.codes[0], other)
			}
			orders := led.count()
			// The consent is consumed: another key or another body is refused; the same call is the same payment.
			sameStatus(t, pay(other, "key-w", recurringPayment(other, in)), http.StatusForbidden)
			sameStatus(t, pay(other, "key-u", recurringPayment(other, c.initiate("10.01"))), http.StatusForbidden)
			f.srv.cfg.Payments = foreignPayment{f.store, "psc-another"}
			sameStatus(t, pay(other, "key-u", recurringPayment(other, in)), http.StatusForbidden)
			// Only a consent of the kind repeats its payment: one read as a domestic consent is refused, even with a payment naming it.
			f.srv.cfg.Store, f.srv.cfg.Payments = renamedConsent{f.store, "pdc-another"}, foreignPayment{f.store, "pdc-another"}
			sameStatus(t, pay(other, "key-u", recurringPayment(other, in)), http.StatusForbidden)
			f.srv.cfg.Store, f.srv.cfg.Payments = f.store, f.store
			w = pay(other, "key-u", recurringPayment(other, in))
			sameStatus(t, w, http.StatusCreated)
			if again := c.id(recurringOf(t, w)); again != pid || led.count() != orders {
				t.Fatalf("the repeated payment is %s after %d orders, want %s after %d", again, led.count(), pid, orders)
			}
			// The ledger's state is read until it is final, and a final state is kept.
			for i, state := range []string{"accepted", "settled", "pending"} {
				led.state = state
				w = f.pis(t, "GET", c.kind.paymentPath+"/"+pid, clientToken(t, f), "", "")
				sameStatus(t, w, http.StatusOK)
				bankSigned(t, f, w)
				if s, want := recurringOf(t, w).Data.Status, c.codes[min(i+1, 2)]; s != want {
					t.Fatalf("the payment the ledger has %s is read %s, want %s", state, s, want)
				}
			}
			led.state = ""
			w = f.pis(t, "GET", c.kind.paymentPath+"/"+pid+"/payment-details", clientToken(t, f), "", "")
			sameStatus(t, w, http.StatusOK)
			bankSigned(t, f, w)
			// The details are of the ledger's payment, which is settled, whatever the kind's own code for it.
			if d := recurringOf(t, w).Data.PaymentStatus; len(d) != 1 || d[0].PaymentTransactionId != "pay-000001" || d[0].Status != "ACSC" {
				t.Fatalf("the payment details are %+v, want the one ledger payment pay-000001, ACSC", d)
			}
			*f.now = f.now.Add(25 * time.Hour)
			sameStatus(t, pay(other, "key-u", recurringPayment(other, in)), http.StatusForbidden)
		})
	}
}

func TestRecurringOrdersCarryTheirSchedule(t *testing.T) {
	led := newRecording()
	f := newPIS(t, led)
	// The first two initiations give their times four hours ahead of UTC and half a second late; the
	// ledger takes them in UTC and in whole seconds.
	local := strings.NewReplacer("T10:00:00Z", "T14:00:00.5+04:00")
	scheduledLocal, standingLocal := local.Replace(scheduledInitiation("10.00")), local.Replace(standingInitiation("10.00"))
	// The third leaves out its end to end identification; the fourth its recurring amount, and it is
	// monthly up to the largest number of payments.
	noEndToEnd := strings.Replace(scheduledInitiation("10.00"), `"EndToEndIdentification":"e2e-1",`, ``, 1)
	monthly := strings.NewReplacer(`"RecurringPaymentAmount":{"Amount":"5.00","Currency":"GBP"},`, ``, `"Type":"EvryDay"`, `"Type":"MNTH"`,
		`"NumberOfPayments":"12"`, `"NumberOfPayments":"999999999"`).Replace(standingInitiation("10.00"))
	if strings.Contains(scheduledLocal+standingLocal, "T10:00:00Z") || strings.Contains(noEndToEnd, "EndToEnd") ||
		strings.Contains(monthly, "RecurringPaymentAmount") || !strings.Contains(monthly, `"MNTH"`) || !strings.Contains(monthly, `"999999999"`) {
		t.Fatal("the initiations are not as the test expects them")
	}
	// pay has a consent of kind k for in authorised and paid under key, and returns the one order the
	// ledger was given for it; the payment is pending, not rejected.
	pay := func(t *testing.T, k *paymentKind, key, in string) *ledgerv1.SubmitPaymentRequest {
		t.Helper()
		before := led.count()
		id := recurringConsented(t, f, k, "key-c-"+key, in, debtor)
		w := f.pis(t, "POST", k.paymentPath, customerToken(t, f, id), "key-p-"+key, recurringPayment(id, in))
		sameStatus(t, w, http.StatusCreated)
		if s := recurringOf(t, w).Data.Status; s != "PDNG" {
			t.Fatalf("the %s of key %s is %s, want PDNG", k.paymentNoun, key, s)
		}
		if n := led.count() - before; n != 1 {
			t.Fatalf("the %s of key %s made %d ledger orders, want one", k.paymentNoun, key, n)
		}
		return led.orders[before]
	}
	gbp := func(amount string) *ledgerv1.Money { return &ledgerv1.Money{Amount: amount, Currency: "GBP"} }
	// standingOrder fails unless o is a standing order of amount with the recurrence want, and has no
	// execution time or end to end identification, which are of a single payment.
	standingOrder := func(t *testing.T, o *ledgerv1.SubmitPaymentRequest, amount string, want *ledgerv1.Recurrence) {
		t.Helper()
		if o.GetType() != "domestic-standing-order" || !proto.Equal(o.GetAmount(), gbp(amount)) || o.GetRequestedExecutionAt() != "" ||
			o.GetEndToEndId() != "" || !proto.Equal(o.GetRecurrence(), want) {
			t.Fatalf("the standing order is %v, want %s GBP and the recurrence %v", o, amount, want)
		}
	}
	// full is the recurrence of standingInitiation, and with is full with one change made.
	full := func() *ledgerv1.Recurrence {
		return &ledgerv1.Recurrence{Frequency: "EvryDay", PointInTime: "10", FirstPaymentAt: "2027-01-01T10:00:00Z",
			RecurringPaymentAt: "2027-01-02T10:00:00Z", FinalPaymentAt: "2027-12-01T10:00:00Z", NumberOfPayments: 12,
			FirstAmount: gbp("10.00"), FinalAmount: gbp("7.00")}
	}
	with := func(change func(r *ledgerv1.Recurrence)) *ledgerv1.Recurrence {
		r := full()
		change(r)
		return r
	}
	orders := []*ledgerv1.SubmitPaymentRequest{pay(t, scheduled, "1", scheduledLocal), pay(t, standing, "2", standingLocal),
		pay(t, scheduled, "3", noEndToEnd), pay(t, standing, "4", monthly)}
	for i, o := range orders {
		if o.GetDebtorAccountId() != debtor || o.GetCreditorName() != "ACME Inc" || o.GetCreditorSchemeName() != "UK.OBIE.SortCodeAccountNumber" ||
			o.GetCreditorIdentification() != "08080021325698" || o.GetReference() != "FRESCO-101" {
			t.Fatalf("order %d carries the accounts and reference %v", i+1, o)
		}
	}
	s := orders[0]
	if s.GetType() != "domestic-scheduled" || s.GetRequestedExecutionAt() != "2027-01-01T10:00:00Z" || s.GetRecurrence() != nil ||
		s.GetAmount().GetAmount() != "10.00" || s.GetAmount().GetCurrency() != "GBP" || s.GetEndToEndId() != "e2e-1" {
		t.Fatalf("the scheduled order is %v", s)
	}
	if n := orders[2]; n.GetType() != "domestic-scheduled" || n.GetRequestedExecutionAt() != "2027-01-01T10:00:00Z" || n.GetEndToEndId() != "" {
		t.Fatalf("the scheduled order without an end to end identification is %v", n)
	}
	standingOrder(t, orders[1], "5.00", full())
	standingOrder(t, orders[3], "10.00", with(func(r *ledgerv1.Recurrence) { r.Frequency, r.NumberOfPayments = "MNTH", 999999999 }))
	// A standing order without one of the fields the documents leave optional, or without any of them,
	// tells the ledger that field is not given, as ledger.proto's Recurrence says: 0, "" or no amount.
	base := standingInitiation("10.00")
	if strings.Contains(base, "CountPerPeriod") {
		t.Fatal("the standing order of the tests gives a count per period")
	}
	cut := func(old, repl string) string {
		t.Helper()
		in := strings.Replace(base, old, repl, 1)
		if in == base {
			t.Fatalf("%q is not in the standing order of the tests", old)
		}
		return in
	}
	for _, c := range []struct {
		key, name, in, amount, reference string
		want                             *ledgerv1.Recurrence
	}{
		{"5", "without CountPerPeriod", base, "5.00", "FRESCO-101", full()},
		{"6", "without PointInTime", cut(`"PointInTime":"10"`, `"CountPerPeriod":2`), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.PointInTime, r.CountPerPeriod = "", 2 })},
		{"7", "without NumberOfPayments", cut(`"NumberOfPayments":"12",`, ``), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.NumberOfPayments = 0 })},
		{"8", "without FinalPaymentAmount", cut(`"FinalPaymentAmount":{"Amount":"7.00","Currency":"GBP"},`, ``), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.FinalAmount = nil })},
		{"9", "without FirstPaymentDateTime", cut(`"FirstPaymentDateTime":"2027-01-01T10:00:00Z",`, ``), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.FirstPaymentAt = "" })},
		{"10", "without RecurringPaymentDateTime", cut(`"RecurringPaymentDateTime":"2027-01-02T10:00:00Z",`, ``), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.RecurringPaymentAt = "" })},
		{"11", "without FinalPaymentDateTime", cut(`,"FinalPaymentDateTime":"2027-12-01T10:00:00Z"`, ``), "5.00", "FRESCO-101",
			with(func(r *ledgerv1.Recurrence) { r.FinalPaymentAt = "" })},
		{"12", "without any", minimalStanding, "10.00", "", &ledgerv1.Recurrence{Frequency: "EvryDay", FirstAmount: gbp("10.00")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := pay(t, standing, c.key, c.in)
			standingOrder(t, o, c.amount, c.want)
			if o.GetDebtorAccountId() != debtor || o.GetCreditorName() != "ACME Inc" || o.GetReference() != c.reference {
				t.Fatalf("the standing order carries the accounts and reference %v, want the reference %q", o, c.reference)
			}
		})
	}
}

func TestRecurringPaymentReachesTheLedgerOnce(t *testing.T) {
	// race has the first of two calls with one key at the ledger and the second waiting for its turn.
	// It returns the ledger, where both answers come, the sign the wait hook gives each time a call
	// waits, and what makes the second caller leave. No real time passes: the ledger and the wait
	// say when each step happened.
	race := func(t *testing.T, c recurringCase) (*recordingLedger, chan *httptest.ResponseRecorder, chan struct{}, context.CancelFunc) {
		t.Helper()
		led := newRecording()
		f := newPIS(t, led)
		in := c.initiate("10.00")
		id := recurringConsented(t, f, c.kind, "key-c", in, debtor)
		body := recurringPayment(id, in)
		sig := partnerSignature(t, *f.now, body, clientID, trustAnchor, keyID)
		cust := customerToken(t, f, id)
		gone, leave := context.WithCancel(context.Background())
		t.Cleanup(leave)
		first := f.pisRequest(t, "POST", c.kind.paymentPath, cust, "key-p", body, sig)
		second := f.pisRequest(t, "POST", c.kind.paymentPath, cust, "key-p", body, sig).WithContext(gone)
		waiting := make(chan struct{}, 1)
		orig := waitTurn
		waitTurn = func(ctx context.Context, held <-chan struct{}) error {
			select {
			case waiting <- struct{}{}:
			default:
			}
			return orig(ctx, held)
		}
		t.Cleanup(func() { waitTurn = orig })
		led.entered, led.release = make(chan struct{}, 2), make(chan struct{})
		answers := make(chan *httptest.ResponseRecorder, 2)
		go func() { answers <- f.serve(first) }()
		<-led.entered
		go func() { answers <- f.serve(second) }()
		select {
		case <-waiting:
		case <-led.entered:
			close(led.release)
			t.Fatal("the second call reached the ledger while the first one was there")
		case w := <-answers:
			close(led.release)
			t.Fatalf("the second call answered %d before the first had its ledger answer: %q", w.Code, w.Body.String())
		}
		return led, answers, waiting, leave
	}
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			led, answers, _, _ := race(t, c)
			close(led.release)
			a, b := <-answers, <-answers
			sameStatus(t, a, http.StatusCreated)
			sameStatus(t, b, http.StatusCreated)
			if x, y := c.id(recurringOf(t, a)), c.id(recurringOf(t, b)); x == "" || x != y || led.count() != 1 {
				t.Fatalf("the two calls made %s and %s with %d ledger orders, want one payment ordered once", x, y, led.count())
			}
		})
		// The second caller leaving ends its wait: it is answered at once and does not wait again.
		t.Run(c.kind.paymentOp+" whose second caller leaves", func(t *testing.T) {
			led, answers, waiting, leave := race(t, c)
			leave()
			select {
			case w := <-answers:
				sameStatus(t, w, http.StatusInternalServerError)
			case <-waiting:
				close(led.release)
				t.Fatal("the second call waited again for its turn after its caller left")
			}
			close(led.release)
			sameStatus(t, <-answers, http.StatusCreated)
			if n := led.count(); n != 1 {
				t.Fatalf("the calls made %d ledger orders, want the first call's one", n)
			}
		})
	}
}

func TestRecurringOperationsAreIsolated(t *testing.T) {
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			f := newPIS(t, sandbox.New())
			ctx := context.Background()
			in := c.initiate("10.00")
			id := recurringConsented(t, f, c.kind, "key-c", in, debtor)
			w := f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, id), "key-p", recurringPayment(id, in))
			sameStatus(t, w, http.StatusCreated)
			pid := c.id(recurringOf(t, w))
			fresh := recurringConsented(t, f, c.kind, "key-f", in, debtor)
			dc := consented(t, f, "key-dc", "10.00", debtor)
			w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, dc), "key-dp", paymentBody(dc, "10.00"))
			sameStatus(t, w, http.StatusCreated)
			dp := answerOf(t, w).Data.DomesticPaymentId
			unknownC, unknownP := c.kind.consentOp+"-unknown", c.kind.paymentOp+"-unknown"
			// alike fails unless each read answers what its path answers for an identifier that does not
			// exist. A read is the path with %s for the identifier, the unknown identifier and the one read.
			alike := func(who, tok string, reads [][3]string) {
				t.Helper()
				for _, r := range reads {
					w := f.pis(t, "GET", strings.Replace(r[0], "%s", r[1], 1), tok, "", "")
					sameStatus(t, w, http.StatusBadRequest)
					unknownAnswer := strings.ReplaceAll(w.Body.String(), r[1], r[2])
					w = f.pis(t, "GET", strings.Replace(r[0], "%s", r[2], 1), tok, "", "")
					sameStatus(t, w, http.StatusBadRequest)
					bankSigned(t, f, w)
					if w.Body.String() != unknownAnswer {
						t.Fatalf("%s reading %s got %q, want the answer of an unknown identifier %q", who, strings.Replace(r[0], "%s", r[2], 1), w.Body.String(), unknownAnswer)
					}
				}
			}
			// ofKind is the reads of a consent of this kind, of a payment of it and of the payment's details.
			ofKind := func(consent, payment string) [][3]string {
				return [][3]string{{c.kind.consentPath + "/%s", unknownC, consent}, {c.kind.paymentPath + "/%s", unknownP, payment},
					{c.kind.paymentPath + "/%s/payment-details", unknownP, payment}}
			}
			// A domestic payment consent and payment are not of this kind, to their own client either, and a
			// consent and payment of this kind are not domestic ones.
			alike("its own client", clientToken(t, f), ofKind(dc, dp))
			alike("its own client", clientToken(t, f), [][3]string{{"/domestic-payment-consents/%s", "pdc-unknown", fresh},
				{"/domestic-payments/%s", "pdp-unknown", pid}, {"/domestic-payments/%s/payment-details", "pdp-unknown", pid}})
			// Nor has a consent of this kind the funds of a domestic consent: with its own token it is told
			// what a domestic consent that does not exist is told.
			w = f.pis(t, "GET", "/domestic-payment-consents/pdc-unknown", clientToken(t, f), "", "")
			sameStatus(t, w, http.StatusBadRequest)
			notDomestic := strings.ReplaceAll(w.Body.String(), "pdc-unknown", fresh)
			w = f.pis(t, "GET", "/domestic-payment-consents/"+fresh+"/funds-confirmation", customerToken(t, f, fresh), "", "")
			sameStatus(t, w, http.StatusBadRequest)
			bankSigned(t, f, w)
			if w.Body.String() != notDomestic {
				t.Fatalf("the funds of the %s %s got %q, want the answer of an unknown domestic consent %q", c.kind.consentNoun, fresh, w.Body.String(), notDomestic)
			}
			// Another partner reads this partner's consent, payment and payment details as unknown ones.
			k := asOther(t, f)
			f.uri = otherURI
			theirs := mint(t, *f.now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank"})
			alike("another partner", theirs, ofKind(id, pid))
			post := func(p, tok, key, body string) *httptest.ResponseRecorder {
				t.Helper()
				return f.serve(f.pisRequest(t, "POST", p, tok, key, body, signedBy(t, f, k, "other.app.bank", body)))
			}
			intent := func(consent string) string {
				return mint(t, *f.now, map[string]any{"scope": "openid payments", "client_id": "other.app.bank", "openbanking_intent_id": consent})
			}
			// Each client keeps its own keys: the other partner's key-c and key-p make its own consent and payment.
			w = post(c.kind.consentPath, theirs, "key-c", recurringConsent(in))
			sameStatus(t, w, http.StatusCreated)
			oid := recurringOf(t, w).Data.ConsentId
			if oid == id || !strings.HasPrefix(oid, c.kind.consentOp+"-") {
				t.Fatalf("the other partner's key-c made consent %q, want its own", oid)
			}
			if _, err := f.store.Authorise(ctx, oid, "cust-0001", []string{debtor}); err != nil {
				t.Fatal(err)
			}
			w = post(c.kind.paymentPath, intent(oid), "key-p", recurringPayment(oid, in))
			sameStatus(t, w, http.StatusCreated)
			if a := recurringOf(t, w); a.Data.ConsentId != oid || c.id(a) == pid {
				t.Fatalf("the other partner's key-p made payment %+v, want its own", a.Data)
			}
			// The other partner naming this partner's authorised consent is told what an unknown consent is told.
			w = post(c.kind.paymentPath, intent(unknownC), "key-x", recurringPayment(unknownC, in))
			sameStatus(t, w, http.StatusForbidden)
			want := strings.ReplaceAll(w.Body.String(), unknownC, fresh)
			w = post(c.kind.paymentPath, intent(fresh), "key-x", recurringPayment(fresh, in))
			sameStatus(t, w, http.StatusForbidden)
			bankSigned(t, f, w)
			if w.Body.String() != want {
				t.Fatalf("another partner naming consent %s got %q, want the answer of an unknown consent %q", fresh, w.Body.String(), want)
			}
			// The other partner naming this partner's consumed consent is told what an unknown consent is told,
			// before its key set is read.
			w = post(c.kind.paymentPath, intent(unknownC), "key-p", recurringPayment(unknownC, in))
			sameStatus(t, w, http.StatusForbidden)
			want = strings.ReplaceAll(w.Body.String(), unknownC, id)
			reads := len(f.keysAt)
			w = post(c.kind.paymentPath, intent(id), "key-p", recurringPayment(id, in))
			sameStatus(t, w, http.StatusForbidden)
			bankSigned(t, f, w)
			if w.Body.String() != want || len(f.keysAt) != reads {
				t.Fatalf("another partner naming the consumed consent %s got %q after %d key set reads, want the answer of an unknown consent %q", id, w.Body.String(), len(f.keysAt)-reads, want)
			}
			f.uri = nil
			// A consent of another kind, authorised or consumed, is told on this kind's path what an unknown
			// consent is told, with a key or without one, before the key set is read.
			x := recurringCases()[0]
			if x.kind == c.kind {
				x = recurringCases()[1]
			}
			xIn := x.initiate("10.00")
			xAuth := recurringConsented(t, f, x.kind, "key-xa", xIn, debtor)
			xUsed := recurringConsented(t, f, x.kind, "key-xu", xIn, debtor)
			sameStatus(t, f.pis(t, "POST", x.kind.paymentPath, customerToken(t, f, xUsed), "key-xp", recurringPayment(xUsed, xIn)), http.StatusCreated)
			da := consented(t, f, "key-da", "10.00", debtor)
			for _, key := range []string{"key-o", ""} {
				w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, unknownC), key, recurringPayment(unknownC, in))
				sameStatus(t, w, http.StatusForbidden)
				unknown := w.Body.String()
				for who, other := range map[string]string{"authorised " + x.kind.consentNoun: xAuth, "consumed " + x.kind.consentNoun: xUsed,
					"authorised domestic consent": da, "consumed domestic consent": dc} {
					before := len(f.keysAt)
					w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, other), key, recurringPayment(other, in))
					sameStatus(t, w, http.StatusForbidden)
					bankSigned(t, f, w)
					if want := strings.ReplaceAll(unknown, unknownC, other); w.Body.String() != want || len(f.keysAt) != before {
						t.Fatalf("the %s %s as a %s with key %q got %q after %d key set reads, want the answer of an unknown consent %q",
							who, other, c.kind.paymentNoun, key, w.Body.String(), len(f.keysAt)-before, want)
					}
				}
			}
			// So is a consent of this kind, authorised or consumed, on the domestic payment's path.
			w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, "pdc-unknown"), "key-d", paymentBody("pdc-unknown", "10.00"))
			sameStatus(t, w, http.StatusForbidden)
			unknown := w.Body.String()
			for _, own := range []string{fresh, id} {
				before := len(f.keysAt)
				w = f.pis(t, "POST", "/domestic-payments", customerToken(t, f, own), "key-d", paymentBody(own, "10.00"))
				sameStatus(t, w, http.StatusForbidden)
				bankSigned(t, f, w)
				if want := strings.ReplaceAll(unknown, "pdc-unknown", own); w.Body.String() != want || len(f.keysAt) != before {
					t.Fatalf("the %s %s as a domestic payment got %q after %d key set reads, want the answer of an unknown consent %q",
						c.kind.consentNoun, own, w.Body.String(), len(f.keysAt)-before, want)
				}
			}
			// A consent awaiting authorisation is refused before the key set is read: only a consumed consent may repeat.
			waiting := recurringConsented(t, f, c.kind, "key-w", in, "")
			before := len(f.keysAt)
			w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, waiting), "key-w", recurringPayment(waiting, in))
			sameStatus(t, w, http.StatusForbidden)
			bankSigned(t, f, w)
			if m := errorMessage(t, w); !strings.HasPrefix(m, "rule T9") || len(f.keysAt) != before {
				t.Fatalf("the consent awaiting authorisation is refused %q after %d key set reads", m, len(f.keysAt)-before)
			}
		})
	}
}

func TestRecurringOperationsWaitForTheirDependencies(t *testing.T) {
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			for name, unset := range map[string]func(*Config){
				"signer":       func(c *Config) { c.Signer = nil },
				"payments":     func(c *Config) { c.Payments = nil },
				"partner keys": func(c *Config) { c.PartnerKeys = nil },
				"signing iss":  func(c *Config) { c.SigningIssuer = "" },
				"trust anchor": func(c *Config) { c.TrustAnchor = "" },
			} {
				t.Run(name, func(t *testing.T) {
					f := newPIS(t, sandbox.New())
					in := c.initiate("10.00")
					id := recurringConsented(t, f, c.kind, "key-c", in, debtor)
					paid := recurringConsented(t, f, c.kind, "key-d", in, debtor)
					w := f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, paid), "key-p", recurringPayment(paid, in))
					sameStatus(t, w, http.StatusCreated)
					pid := c.id(recurringOf(t, w))
					unset(&f.srv.cfg)
					signs := f.srv.cfg.Signer != nil && f.srv.cfg.SigningIssuer != "" && f.srv.cfg.TrustAnchor != ""
					signed := func(what string, w *httptest.ResponseRecorder) {
						t.Helper()
						if signs {
							bankSigned(t, f, w)
						} else if s := w.Header().Get(SignatureHeader); s != "" {
							t.Fatalf("%s without the %s is signed %q, but the bank cannot sign", what, name, s)
						}
					}
					w = f.pis(t, "POST", c.kind.paymentPath, customerToken(t, f, paid), "key-p", recurringPayment(paid, in))
					sameStatus(t, w, http.StatusForbidden)
					signed("the replay", w)
					if m := errorMessage(t, w); !strings.HasPrefix(m, "rule T9") {
						t.Fatalf("the replay without the %s is refused %q, want the refusal of rule T9", name, m)
					}
					for _, op := range [][4]string{
						{"POST", c.kind.consentPath, clientToken(t, f), recurringConsent(in)},
						{"GET", c.kind.consentPath + "/" + id, clientToken(t, f), ""},
						{"POST", c.kind.paymentPath, customerToken(t, f, id), recurringPayment(id, in)},
						{"GET", c.kind.paymentPath + "/" + pid, clientToken(t, f), ""},
						{"GET", c.kind.paymentPath + "/" + pid + "/payment-details", clientToken(t, f), ""},
					} {
						key := map[bool]string{true: "key-1"}[op[0] == "POST"]
						sameStatus(t, f.pis(t, op[0], op[1], "", key, op[3]), http.StatusUnauthorized)
						w := f.pis(t, op[0], op[1], op[2], key, op[3])
						sameStatus(t, w, http.StatusServiceUnavailable)
						signed(op[0]+" "+op[1], w)
					}
				})
			}
		})
	}
}

func TestRecurringDocumentConformance(t *testing.T) {
	for _, c := range recurringCases() {
		t.Run(c.kind.paymentOp, func(t *testing.T) {
			f := newPIS(t, sandbox.New())
			doc := loadDocument(t, "payment-initiation-openapi.yaml")
			tok := clientToken(t, f)
			noScope := mint(t, *f.now, map[string]any{"scope": "openid"})
			in := c.initiate("10.00")
			send := func(method, docPath, p, jws, key, body string, valid bool) *httptest.ResponseRecorder {
				t.Helper()
				sig := ""
				if body != "" {
					sig = partnerSignature(t, *f.now, body, clientID, trustAnchor, keyID)
				}
				return doc.exchange(f, method, docPath, nil, f.pisRequest(t, method, p, jws, key, body, sig), valid)
			}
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

			cp, pp := c.kind.consentPath, c.kind.paymentPath
			w := send("POST", cp, cp, tok, "key-1", recurringConsent(in), true)
			sameStatus(t, w, http.StatusCreated)
			id := recurringOf(t, w).Data.ConsentId
			for status, b := range map[int][3]string{
				http.StatusUnauthorized: {"", "key-2", recurringConsent(in)},
				http.StatusForbidden:    {noScope, "key-3", recurringConsent(in)},
				http.StatusBadRequest:   {tok, "key-4", recurringConsent(c.initiate("ten"))},
			} {
				sameStatus(t, send("POST", cp, cp, b[0], b[1], b[2], false), status)
			}
			read(cp+"/{ConsentId}", map[string]string{"ConsentId": id}, cp+"/"+id, tok, cp+"/"+c.kind.consentOp+"-unknown", tok)

			if _, err := f.store.Authorise(context.Background(), id, "cust-0001", []string{debtor}); err != nil {
				t.Fatal(err)
			}
			other := recurringConsented(t, f, c.kind, "key-5", in, debtor)
			cust := customerToken(t, f, id)
			custNoScope := mint(t, *f.now, map[string]any{"scope": "openid", "openbanking_intent_id": id})
			for status, b := range map[int][3]string{
				http.StatusUnauthorized: {"", "key-6", recurringPayment(id, in)},
				http.StatusForbidden:    {custNoScope, "key-7", recurringPayment(id, in)},
				http.StatusBadRequest:   {cust, "key-8", recurringPayment(other, in)},
			} {
				sameStatus(t, send("POST", pp, pp, b[0], b[1], b[2], false), status)
			}
			w = send("POST", pp, pp, cust, "key-9", recurringPayment(id, in), true)
			sameStatus(t, w, http.StatusCreated)
			pid := c.id(recurringOf(t, w))
			payment := map[string]string{c.param: pid}
			unknown := pp + "/" + c.kind.paymentOp + "-unknown"
			read(pp+"/{"+c.param+"}", payment, pp+"/"+pid, tok, unknown, tok)
			read(pp+"/{"+c.param+"}/payment-details", payment, pp+"/"+pid+"/payment-details", tok, unknown+"/payment-details", tok)
		})
	}
}
