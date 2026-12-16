package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/gen/paymentinitiation"
	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/ledgerclient"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

// SignatureHeader carries the detached JWS of a message body, of a request by the partner and
// of an answer by the bank.
const SignatureHeader = "x-jws-signature"

// The operations of the idempotency keys, and the prefixes of the identifiers they create.
const (
	consentOperation = "pdc"
	paymentOperation = "pdp"
)

// maxBody is the largest request body a payment operation reads.
const maxBody = 1 << 20

// paymentKey is the key of the domestic payment operation. The payment operation of each kind is
// the one call of the kind that may repeat after its consent is consumed.
const paymentKey = "payment-initiation POST /domestic-payments"

// paymentKind is what tells the domestic payments, the domestic scheduled payments and the
// domestic standing orders apart; the operations of the three kinds share one code path.
//
// A call is refused in this order, and the first refusal is the answer: the token by rules T1 to
// T9 (401 or 403); an installation that is not ready (503); the x-idempotency-key (400); a body
// that cannot be read (400), a key set of the partner that cannot be read or parsed (500) and the
// partner's signature (400); a body that does not fit the document (400); the checks of a consent
// request (400). A payment then checks its Data.ConsentId against the token (400), that the
// consent is the client's and of the kind (400, as a consent that does not exist), that it is
// authorised (403), its initiation and its risk against the consent (400), a consent paid already
// (409) and a key used with another body (400). A repeated payment that rule T9 refused gets that
// refusal before any of these.
type paymentKind struct {
	// consentOp and paymentOp are the operations of the idempotency keys, and the prefixes of the
	// identifiers they create; an identifier with another prefix is not of the kind.
	consentOp, paymentOp string
	// consentPath and paymentPath are the paths of the resources in the document.
	consentPath, paymentPath string
	// consentNoun and paymentNoun name the resources in a refusal.
	consentNoun, paymentNoun string
	// paymentKey is the key of the payment operation of the kind.
	paymentKey string
	// consentRequest decodes and checks a consent request, and returns the request as stored.
	consentRequest func(body []byte) ([]byte, error)
	// paymentRequest decodes a payment request, and returns its Data.ConsentId and the request as
	// it is compared with its consent and digested for its idempotency key.
	paymentRequest func(body []byte) (string, []byte, error)
	// order is the ledger's order of the payment of a stored consent request, without the
	// idempotency key, the customer and the debtor account.
	order func(request []byte) (*ledgerv1.SubmitPaymentRequest, error)
	// consentAnswer is the document's answer about a consent, with its status code and address.
	consentAnswer func(c store.Consent, code, self string) (any, error)
	// paymentAnswer is the document's answer about a payment, with the initiation of its consent
	// and its address.
	paymentAnswer func(pay store.Payment, initiation json.RawMessage, self string) (any, error)
}

// domestic is the kind of the domestic payments.
var domestic = &paymentKind{
	consentOp: consentOperation, paymentOp: paymentOperation,
	consentPath: "/domestic-payment-consents", paymentPath: "/domestic-payments",
	consentNoun: "payment consent", paymentNoun: "domestic payment", paymentKey: paymentKey,
	consentRequest: func(body []byte) ([]byte, error) {
		var req paymentinitiation.OBWriteDomesticConsent4
		if err := decode(body, &req); err != nil {
			return nil, err
		}
		in := req.Data.Initiation
		if why := checkInitiation(in.InstructionIdentification, &in.EndToEndIdentification, in.InstructedAmount.Amount,
			in.InstructedAmount.Currency, in.CreditorAccount.SchemeName, in.CreditorAccount.Identification, in.CreditorAccount.Name); why != "" {
			return nil, badRequest("%s", why)
		}
		return json.Marshal(req)
	},
	paymentRequest: paymentRequest(func(req *paymentinitiation.OBWriteDomestic2) string { return req.Data.ConsentId }),
	order: func(request []byte) (*ledgerv1.SubmitPaymentRequest, error) {
		var req paymentinitiation.OBWriteDomesticConsent4
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		in := req.Data.Initiation
		return &ledgerv1.SubmitPaymentRequest{Type: "domestic",
			Amount:       &ledgerv1.Money{Amount: in.InstructedAmount.Amount, Currency: in.InstructedAmount.Currency},
			CreditorName: in.CreditorAccount.Name, CreditorSchemeName: in.CreditorAccount.SchemeName,
			CreditorIdentification: in.CreditorAccount.Identification, EndToEndId: in.EndToEndIdentification,
			Reference: reference(in.RemittanceInformation)}, nil
	},
	consentAnswer: func(c store.Consent, code, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticConsentResponse5
		if err := json.Unmarshal(c.Request, &out); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
		}
		out.Data.ConsentId = c.ID
		out.Data.CreationDateTime = c.CreatedAt
		out.Data.Status = paymentinitiation.OBWriteDomesticConsentResponse5DataStatus(code)
		out.Data.StatusUpdateDateTime = c.StateAt
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
	paymentAnswer: func(pay store.Payment, initiation json.RawMessage, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticResponse5
		if err := json.Unmarshal(initiation, &out.Data.Initiation); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", pay.ConsentID, err)
		}
		code, ok := paymentCodes[pay.Status]
		if !ok {
			return nil, fmt.Errorf("api: payment %s has the status %q", pay.ID, pay.Status)
		}
		out.Data.ConsentId = pay.ConsentID
		out.Data.DomesticPaymentId = pay.ID
		out.Data.CreationDateTime = pay.CreatedAt
		out.Data.Status = code
		out.Data.StatusUpdateDateTime = pay.StatusAt
		out.Data.StatusReason = statusReason(pay)
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
}

// kinds are the kinds of payment the operations implement.
var kinds = []*paymentKind{domestic, scheduled, standing}

// replays reports whether the operation of key is the payment operation of a kind, the one call
// of the kind that may repeat after its consent is consumed.
func replays(key string) bool {
	return paying(key) != nil
}

// paying returns the kind whose payment operation is of key, or nil.
func paying(key string) *paymentKind {
	for _, k := range kinds {
		if k.paymentKey == key {
			return k
		}
	}
	return nil
}

// anotherKind returns the refusal of rule T9 for a consent that does not exist when the token of a call of kind k
// carries a consent of another kind, by the prefix of its identifier, or nil. Such a consent answers byte for byte
// as an unknown one, before the installation, the body or the partner's key set is looked at.
func anotherKind(ctx context.Context, k *paymentKind) error {
	id := claimsOf(ctx).ConsentID
	for _, o := range kinds {
		if o != k && strings.HasPrefix(id, o.consentOp+"-") {
			return token.UnknownConsent(id)
		}
	}
	return nil
}

// paymentRequest is the paymentRequest of a kind whose payment request is T, and consentID reads
// its Data.ConsentId.
func paymentRequest[T any](consentID func(*T) string) func([]byte) (string, []byte, error) {
	return func(body []byte) (string, []byte, error) {
		var req T
		if err := decode(body, &req); err != nil {
			return "", nil, err
		}
		normal, err := json.Marshal(req)
		return consentID(&req), normal, err
	}
}

// statusReason is the reason of the status of a payment as the documents write it, or nil.
func statusReason(pay store.Payment) *[]paymentinitiation.OBStatusReason {
	if pay.StatusReason == "" {
		return nil
	}
	reason := cut(pay.StatusReason, 500)
	return &[]paymentinitiation.OBStatusReason{{StatusReasonDescription: &reason}}
}

var (
	amountRE   = regexp.MustCompile(`^\d{1,13}$|^\d{1,13}\.\d{1,5}$`)
	currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)
)

// paymentCodes maps the status of a payment of the store to its code in the documents.
var paymentCodes = map[string]paymentinitiation.OBWriteDomesticResponse5DataStatus{
	store.PaymentPending:  paymentinitiation.OBWriteDomesticResponse5DataStatusPDNG,
	store.PaymentAccepted: paymentinitiation.OBWriteDomesticResponse5DataStatusACSP,
	store.PaymentSettled:  paymentinitiation.OBWriteDomesticResponse5DataStatusACSC,
	store.PaymentRejected: paymentinitiation.OBWriteDomesticResponse5DataStatusRJCT,
}

// payments implements the six domestic operations of the payment-initiation document, and the
// ten of its domestic scheduled payments and domestic standing orders. Every other operation of
// the document is listed in unimplemented.txt and answers before it reaches the embedded
// interface.
type payments struct {
	paymentinitiation.ServerInterface
	s *Server
	// mu guards turns, the payments of this process that a call is submitting to the ledger; a
	// refusal is written by a payments made on the spot, so turns is made when it is first used.
	mu    sync.Mutex
	turns map[string]chan struct{}
}

// waitTurn waits until held is closed or ctx ends. A test replaces it to see that a call waits.
var waitTurn = func(ctx context.Context, held <-chan struct{}) error {
	select {
	case <-held:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// turn waits until no other call of this process submits the payment id, and returns the release
// of the turn. Two calls with one key in one process so reach the ledger once; across processes
// the ledger's idempotency key is what keeps the payment single.
func (p *payments) turn(ctx context.Context, id string) (func(), error) {
	for {
		p.mu.Lock()
		if p.turns == nil {
			p.turns = map[string]chan struct{}{}
		}
		held, busy := p.turns[id]
		if !busy {
			done := make(chan struct{})
			p.turns[id] = done
			p.mu.Unlock()
			return func() {
				p.mu.Lock()
				delete(p.turns, id)
				p.mu.Unlock()
				close(done)
			}, nil
		}
		p.mu.Unlock()
		if err := waitTurn(ctx, held); err != nil {
			return nil, err
		}
	}
}

// canSign reports whether the installation can sign an answer: a signer, the issuer and the trust
// anchor of the bank's signatures. It is the one place that decides whether an answer is signed.
func (p *payments) canSign() bool {
	c := p.s.cfg
	return c.Signer != nil && c.SigningIssuer != "" && c.TrustAnchor != ""
}

// ready answers 503 and returns false when the installation lacks what the operations need; the
// 503 is signed when the installation can sign. A repeated payment that rule T9 refused gets that
// refusal first.
func (p *payments) ready(w http.ResponseWriter, r *http.Request) bool {
	c := p.s.cfg
	if c.Payments != nil && c.PartnerKeys != nil && p.canSign() {
		return true
	}
	if refused, replay := r.Context().Value(replayKey).(error); replay {
		p.fail(w, r, refused)
		return false
	}
	p.write(w, r, http.StatusServiceUnavailable, errorBody("the payment operations are not configured on this installation"))
	return false
}

// write answers v with the status and, when the installation can sign, the bank's detached
// signature of the body. Nothing is signed with an empty issuer or trust anchor.
func (p *payments) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		p.s.writeError(w, http.StatusInternalServerError, "the answer could not be written")
		return
	}
	if p.canSign() {
		sig, err := jws.SignDetached(r.Context(), p.s.cfg.Signer, body, p.s.cfg.SigningIssuer, p.s.cfg.TrustAnchor, p.s.cfg.Now())
		if err != nil {
			p.s.writeError(w, http.StatusInternalServerError, "the answer could not be signed")
			return
		}
		w.Header().Set(SignatureHeader, sig)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// refuse answers a refused token as the server does; a 403 is written by write, which signs it
// as the document declares when the installation can sign, and a 401 is never signed.
func (p *payments) refuse(w http.ResponseWriter, r *http.Request, te *token.Error) {
	if te.Status != token.StatusForbidden {
		p.s.refuse(w, te)
		return
	}
	p.write(w, r, http.StatusForbidden, errorBody("rule "+te.Rule+": "+te.Reason))
}

// fail answers err: a refusal of the token as refuse does, an *answer with its status and
// anything else with 500; the last two signed.
func (p *payments) fail(w http.ResponseWriter, r *http.Request, err error) {
	var te *token.Error
	if errors.As(err, &te) {
		p.refuse(w, r, te)
		return
	}
	var a *answer
	if !errors.As(err, &a) {
		a = &answer{status: http.StatusInternalServerError, message: "the payment operation failed"}
	}
	p.write(w, r, a.status, errorBody(a.message))
}

// badParam is the error handler of the document's routes: a parameter that does not bind.
func (p *payments) badParam(w http.ResponseWriter, r *http.Request, err error) {
	// The token rules of the route come first, as on every call that reaches an operation.
	p.s.check(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A payment on a consent of another kind answers as one on an unknown consent.
		if k := paying(p.s.ops[r.Pattern].Key); k != nil {
			if refused := anotherKind(r.Context(), k); refused != nil {
				p.fail(w, r, refused)
				return
			}
		}
		if !p.ready(w, r) {
			return
		}
		// A repeated call is let through T9 only to find its payment: whatever else it gets wrong,
		// the refusal of its consent is the answer.
		if refused, replay := r.Context().Value(replayKey).(error); replay {
			p.fail(w, r, refused)
			return
		}
		p.write(w, r, http.StatusBadRequest, errorBody(err.Error()))
	})).ServeHTTP(w, r)
}

// self is the address of a resource of the document, as Links.Self writes it.
func (p *payments) self(path string) string {
	host := ""
	if d := p.s.cfg.Definitions.Current(); d != nil {
		host = d.Host
	}
	return "https://" + host + p.s.bases["payment-initiation"] + path
}

// CreateDomesticPaymentConsents creates a payment consent once for each idempotency key.
func (p *payments) CreateDomesticPaymentConsents(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticPaymentConsentsParams) {
	p.postConsent(w, r, domestic, params.XIdempotencyKey, params.XJwsSignature)
}

// postConsent creates a consent of the kind once for each idempotency key.
func (p *payments) postConsent(w http.ResponseWriter, r *http.Request, k *paymentKind, key, signature string) {
	if !p.ready(w, r) {
		return
	}
	c, err := p.createConsent(w, r, k, key, signature)
	if err == nil {
		err = p.answerConsent(w, r, http.StatusCreated, k, c)
	}
	if err != nil {
		p.fail(w, r, err)
	}
}

func (p *payments) createConsent(w http.ResponseWriter, r *http.Request, k *paymentKind, key, signature string) (store.Consent, error) {
	ctx := r.Context()
	if why := idempotencyKey(key); why != "" {
		return store.Consent{}, badRequest("%s", why)
	}
	body, err := p.signedBody(w, r, signature)
	if err != nil {
		return store.Consent{}, err
	}
	normal, err := k.consentRequest(body)
	if err != nil {
		return store.Consent{}, err
	}
	cl := claimsOf(ctx)
	rec, fresh, err := p.s.cfg.Payments.Reserve(ctx, p.record(cl.ClientID, k.consentOp, key, digest(normal)))
	if err != nil {
		return store.Consent{}, err
	}
	if rec.Hash != digest(normal) {
		return store.Consent{}, badRequest("x-idempotency-key %q was used with another body", key)
	}
	if !fresh {
		// A repeated call; the consent is missing when the first call stopped before it wrote it.
		if c, ok, err := p.s.cfg.Store.Get(ctx, rec.Resource); err != nil || ok {
			return c, err
		}
	}
	c, err := p.s.cfg.Store.Create(ctx, store.Consent{ID: rec.Resource, Family: consent.Payment, ClientID: cl.ClientID, Request: normal})
	if errors.Is(err, store.ErrExists) {
		// A call with the same key wrote it in between.
		got, ok, gerr := p.s.cfg.Store.Get(ctx, rec.Resource)
		if gerr != nil || !ok {
			return store.Consent{}, errors.Join(err, gerr)
		}
		return got, nil
	}
	return c, err
}

// record is the idempotency record of a call, with a new resource identifier.
func (p *payments) record(clientID, operation, key, hash string) store.Idempotency {
	now := p.s.cfg.Now()
	return store.Idempotency{ClientID: clientID, Operation: operation, Key: key, Hash: hash,
		Resource: operation + "-" + p.s.cfg.NewID(), CreatedAt: now,
		ExpiresAt: now.Add(time.Duration(p.s.cfg.Profile.IdempotencyHours) * time.Hour)}
}

// GetDomesticPaymentConsentsConsentId answers a payment consent of the client.
func (p *payments) GetDomesticPaymentConsentsConsentId(w http.ResponseWriter, r *http.Request, consentID string, _ paymentinitiation.GetDomesticPaymentConsentsConsentIdParams) {
	p.getConsent(w, r, domestic, consentID)
}

// getConsent answers a consent of the kind and of the client.
func (p *payments) getConsent(w http.ResponseWriter, r *http.Request, k *paymentKind, id string) {
	if !p.ready(w, r) {
		return
	}
	c, err := p.ownConsent(r.Context(), k, id)
	if err == nil {
		err = p.answerConsent(w, r, http.StatusOK, k, c)
	}
	if err != nil {
		p.fail(w, r, err)
	}
}

// ownConsent reads a consent of the kind and of the client of the call. A consent of another
// client or of another kind answers as one that does not exist.
func (p *payments) ownConsent(ctx context.Context, k *paymentKind, id string) (store.Consent, error) {
	c, ok, err := p.s.cfg.Store.Get(ctx, id)
	if err != nil {
		return store.Consent{}, err
	}
	if !ok || c.Family != consent.Payment || c.ClientID != claimsOf(ctx).ClientID || !strings.HasPrefix(c.ID, k.consentOp+"-") {
		return store.Consent{}, badRequest("%s %q does not exist", k.consentNoun, id)
	}
	return c, nil
}

func (p *payments) answerConsent(w http.ResponseWriter, r *http.Request, status int, k *paymentKind, c store.Consent) error {
	code, err := consent.Wire(*p.s.cfg.Profile, c.Family, c.State)
	if err != nil {
		return err
	}
	out, err := k.consentAnswer(c, string(code), p.self(k.consentPath+"/"+c.ID))
	if err != nil {
		return err
	}
	p.write(w, r, status, out)
	return nil
}

// GetDomesticPaymentConsentsConsentIdFundsConfirmation asks the ledger whether the account of
// an authorised consent holds the amount.
func (p *payments) GetDomesticPaymentConsentsConsentIdFundsConfirmation(w http.ResponseWriter, r *http.Request, consentID string, _ paymentinitiation.GetDomesticPaymentConsentsConsentIdFundsConfirmationParams) {
	if !p.ready(w, r) {
		return
	}
	out, err := p.funds(r.Context(), consentID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	p.write(w, r, http.StatusOK, out)
}

func (p *payments) funds(ctx context.Context, id string) (paymentinitiation.OBWriteFundsConfirmationResponse1, error) {
	var none paymentinitiation.OBWriteFundsConfirmationResponse1
	c, err := p.ownConsent(ctx, domestic, id)
	if err != nil {
		return none, err
	}
	req, account, err := authorised(c)
	if err != nil {
		return none, err
	}
	amount := req.Data.Initiation.InstructedAmount
	res, err := p.s.cfg.Ledger.CheckFunds(ctx, c.CustomerID, account, &ledgerv1.Money{Amount: amount.Amount, Currency: amount.Currency})
	if err != nil {
		return none, refusal(err, account)
	}
	at, err := time.Parse(time.RFC3339, res.GetAt())
	if err != nil {
		return none, fmt.Errorf("api: the ledger answered the funds time %q: %w", res.GetAt(), err)
	}
	return fill[paymentinitiation.OBWriteFundsConfirmationResponse1](map[string]any{
		"Data": map[string]any{"FundsAvailableResult": map[string]any{
			"FundsAvailable": res.GetAvailable(), "FundsAvailableDateTime": at.UTC().Format(timeLayout)}},
		"Links": map[string]any{"Self": p.self("/domestic-payment-consents/" + c.ID + "/funds-confirmation")},
		"Meta":  map[string]any{},
	})
}

// authorised returns the request of an authorised consent and its one account.
func authorised(c store.Consent) (paymentinitiation.OBWriteDomesticConsent4, string, error) {
	var req paymentinitiation.OBWriteDomesticConsent4
	if err := json.Unmarshal(c.Request, &req); err != nil {
		return req, "", fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	account, err := allowed(domestic, c)
	return req, account, err
}

// allowed returns the one account of an authorised consent of the kind.
func allowed(k *paymentKind, c store.Consent) (string, error) {
	if c.State != consent.Authorised {
		// Rule T9 refuses such a call before it gets here; the operation holds the rule itself.
		return "", &answer{status: http.StatusForbidden, message: fmt.Sprintf("%s %q is not authorised", k.consentNoun, c.ID)}
	}
	if len(c.Accounts) != 1 {
		return "", fmt.Errorf("api: %s %s holds %d accounts, not one", k.consentNoun, c.ID, len(c.Accounts))
	}
	return c.Accounts[0], nil
}

// refusal maps a definitive refusal of the ledger to a 400; any other error passes.
func refusal(err error, account string) error {
	switch {
	case errors.Is(err, ledgerclient.ErrNotFound), errors.Is(err, ledgerclient.ErrNotOwned):
		return badRequest("account %q is not held for the customer at the ledger", account)
	case errors.Is(err, ledgerclient.ErrBadRequest), errors.Is(err, ledgerclient.ErrNotOffered):
		return badRequest("the ledger refused the request: %v", err)
	}
	return err
}

// CreateDomesticPayments submits the payment of an authorised consent once for each
// idempotency key, and consumes the consent.
func (p *payments) CreateDomesticPayments(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticPaymentsParams) {
	p.postPayment(w, r, domestic, params.XIdempotencyKey, params.XJwsSignature)
}

// postPayment submits the payment of an authorised consent of the kind once for each
// idempotency key, and consumes the consent.
func (p *payments) postPayment(w http.ResponseWriter, r *http.Request, k *paymentKind, key, signature string) {
	if refused := anotherKind(r.Context(), k); refused != nil {
		p.fail(w, r, refused)
		return
	}
	if !p.ready(w, r) {
		return
	}
	pay, c, err := p.createPayment(w, r, k, key, signature)
	if err == nil {
		err = p.answerPayment(w, r, http.StatusCreated, k, pay, c)
	}
	if err != nil {
		p.fail(w, r, err)
	}
}

func (p *payments) createPayment(w http.ResponseWriter, r *http.Request, k *paymentKind, key, signature string) (store.Payment, store.Consent, error) {
	ctx := r.Context()
	cl := claimsOf(ctx)
	refused, replay := ctx.Value(replayKey).(error)
	if replay {
		// Only a call on a consent of the kind this client's payment consumed may repeat.
		c, ok, err := p.s.cfg.Store.Get(ctx, cl.ConsentID)
		if err != nil {
			return store.Payment{}, store.Consent{}, err
		}
		if !ok || c.Family != consent.Payment || c.ClientID != cl.ClientID || c.State != consent.Consumed || !strings.HasPrefix(c.ID, k.consentOp+"-") {
			return store.Payment{}, store.Consent{}, refused
		}
	}
	// bad answers a refused request: on a repeated call the refusal of its consent comes first,
	// before a refused body and before a key set that could not be read.
	bad := func(err error) (store.Payment, store.Consent, error) {
		if replay {
			return store.Payment{}, store.Consent{}, refused
		}
		return store.Payment{}, store.Consent{}, err
	}
	if why := idempotencyKey(key); why != "" {
		return bad(badRequest("%s", why))
	}
	body, err := p.signedBody(w, r, signature)
	if err != nil {
		return bad(err)
	}
	consentID, normal, err := k.paymentRequest(body)
	if err != nil {
		return bad(err)
	}
	if consentID != cl.ConsentID {
		return bad(badRequest("Data.ConsentId %q is not the consent %q of the token", consentID, cl.ConsentID))
	}
	hash := digest(normal)
	if replay {
		return p.repeated(ctx, k, cl, key, hash, refused)
	}
	c, err := p.ownConsent(ctx, k, cl.ConsentID)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	account, err := allowed(k, c)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	stored, err := parts(c.Request)
	if err != nil {
		return store.Payment{}, store.Consent{}, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	asked, err := parts(normal)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	switch {
	case !reflect.DeepEqual(stored.Data.Initiation, asked.Data.Initiation):
		return store.Payment{}, store.Consent{}, badRequest("Data.Initiation is not the initiation of consent %q", c.ID)
	case !reflect.DeepEqual(stored.Risk, asked.Risk):
		return store.Payment{}, store.Consent{}, badRequest("Risk is not the risk of consent %q", c.ID)
	}
	rec := p.record(cl.ClientID, k.paymentOp, key, hash)
	rec, _, err = p.s.cfg.Payments.AddPayment(ctx, rec, store.Payment{ID: rec.Resource, ConsentID: c.ID, ClientID: cl.ClientID,
		Status: store.PaymentPending, StatusAt: rec.CreatedAt, CreatedAt: rec.CreatedAt})
	var paid *store.PaidError
	switch {
	case errors.As(err, &paid):
		// The payment identifier lets a person reconcile a payment whose ledger answer was lost.
		return store.Payment{}, store.Consent{}, &answer{status: http.StatusConflict,
			message: fmt.Sprintf("consent %q has the payment %q already", c.ID, paid.PaymentID)}
	case err != nil:
		return store.Payment{}, store.Consent{}, err
	case rec.Hash != hash:
		return store.Payment{}, store.Consent{}, badRequest("x-idempotency-key %q was used with another body", key)
	}
	// A call with the same key in this process waits until the other has its ledger answer, and
	// then reads it instead of submitting the payment a second time.
	release, err := p.turn(ctx, rec.Resource)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	defer release()
	pay, ok, err := p.s.cfg.Payments.Payment(ctx, rec.Resource)
	if err != nil || !ok {
		return store.Payment{}, store.Consent{}, errors.Join(fmt.Errorf("api: payment %s of key %q is not stored", rec.Resource, key), err)
	}
	if pay.LedgerID == "" && pay.Status == store.PaymentPending {
		// A new payment, or one whose submission failed before the ledger answered: the ledger
		// takes the payment identifier as its idempotency key, so a second submission is safe.
		if pay, err = p.submit(ctx, k, pay, c, account); err != nil {
			return store.Payment{}, store.Consent{}, err
		}
	}
	if err := p.consume(ctx, c.ID); err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	return pay, c, nil
}

// submit hands the payment to the ledger and stores its answer. A definitive refusal rejects
// the payment; any other error leaves it pending for the same key to submit again.
func (p *payments) submit(ctx context.Context, k *paymentKind, pay store.Payment, c store.Consent, account string) (store.Payment, error) {
	order, err := k.order(c.Request)
	if err != nil {
		return store.Payment{}, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	order.IdempotencyKey, order.CustomerId, order.DebtorAccountId = pay.ID, c.CustomerID, account
	res, err := p.s.cfg.Ledger.SubmitPayment(ctx, order)
	switch {
	case err == nil:
		if pay, err = fromLedger(pay, res); err != nil {
			return store.Payment{}, err
		}
	case definitive(err):
		pay.Status, pay.StatusReason, pay.StatusAt = store.PaymentRejected, cut(err.Error(), 500), p.s.cfg.Now()
	default:
		return store.Payment{}, err
	}
	return p.setPayment(ctx, pay)
}

// setPayment stores the status of a payment. A payment another call settled or rejected in
// between keeps that status, which the store refuses to leave, and is answered as stored.
func (p *payments) setPayment(ctx context.Context, pay store.Payment) (store.Payment, error) {
	got, err := p.s.cfg.Payments.SetPayment(ctx, pay)
	if !errors.Is(err, store.ErrFinal) {
		return got, err
	}
	stored, ok, gerr := p.s.cfg.Payments.Payment(ctx, pay.ID)
	if gerr != nil || !ok {
		return store.Payment{}, errors.Join(err, gerr)
	}
	return stored, nil
}

// definitive reports whether an error of the ledger refuses the payment for good.
func definitive(err error) bool {
	for _, kind := range []error{ledgerclient.ErrRefused, ledgerclient.ErrBadRequest, ledgerclient.ErrNotOwned,
		ledgerclient.ErrNotFound, ledgerclient.ErrNotOffered, ledgerclient.ErrConflict} {
		if errors.Is(err, kind) {
			return true
		}
	}
	return false
}

// fromLedger copies the ledger's answer about a payment into the payment.
func fromLedger(pay store.Payment, res *ledgerv1.Payment) (store.Payment, error) {
	if _, ok := paymentCodes[res.GetStatus()]; !ok {
		return pay, fmt.Errorf("api: the ledger answered payment %q with the status %q", res.GetPaymentId(), res.GetStatus())
	}
	at, err := time.Parse(time.RFC3339, res.GetStatusAt())
	if err != nil {
		return pay, fmt.Errorf("api: the ledger answered payment %q with the status time %q: %w", res.GetPaymentId(), res.GetStatusAt(), err)
	}
	pay.LedgerID, pay.Status, pay.StatusReason, pay.StatusAt = res.GetPaymentId(), res.GetStatus(), res.GetStatusReason(), at
	return pay, nil
}

// consume moves the consent to consumed; a consent another call consumed is fine.
func (p *payments) consume(ctx context.Context, id string) error {
	_, err := p.s.cfg.Store.Apply(ctx, id, consent.Consume, consent.System, "")
	if !errors.Is(err, consent.ErrTransition) {
		return err
	}
	c, ok, gerr := p.s.cfg.Store.Get(ctx, id)
	if gerr != nil {
		return gerr
	}
	if ok && c.State == consent.Consumed {
		return nil
	}
	return err
}

// repeated answers a call that rule T9 refused because its consent is consumed: the payment the
// same client made with the same key and body on that consent, while the key lives. Anything
// else is refused as check would have refused it.
func (p *payments) repeated(ctx context.Context, k *paymentKind, cl token.Claims, key, hash string, refused error) (store.Payment, store.Consent, error) {
	c, ok, err := p.s.cfg.Store.Get(ctx, cl.ConsentID)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	if !ok {
		return store.Payment{}, store.Consent{}, refused
	}
	rec, found, err := p.s.cfg.Payments.Key(ctx, cl.ClientID, k.paymentOp, key)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	if !found || !rec.ExpiresAt.After(p.s.cfg.Now()) || rec.Hash != hash {
		return store.Payment{}, store.Consent{}, refused
	}
	pay, found, err := p.s.cfg.Payments.Payment(ctx, rec.Resource)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	if !found || pay.ConsentID != c.ID || pay.ClientID != cl.ClientID {
		return store.Payment{}, store.Consent{}, refused
	}
	return pay, c, nil
}

// GetDomesticPaymentsDomesticPaymentId answers a payment of the client.
func (p *payments) GetDomesticPaymentsDomesticPaymentId(w http.ResponseWriter, r *http.Request, paymentID string, _ paymentinitiation.GetDomesticPaymentsDomesticPaymentIdParams) {
	p.getPayment(w, r, domestic, paymentID)
}

// getPayment answers a payment of the kind and of the client.
func (p *payments) getPayment(w http.ResponseWriter, r *http.Request, k *paymentKind, id string) {
	if !p.ready(w, r) {
		return
	}
	pay, c, err := p.readPayment(r.Context(), k, id)
	if err == nil {
		err = p.answerPayment(w, r, http.StatusOK, k, pay, c)
	}
	if err != nil {
		p.fail(w, r, err)
	}
}

// GetDomesticPaymentsDomesticPaymentIdPaymentDetails answers the status of a payment of the client.
func (p *payments) GetDomesticPaymentsDomesticPaymentIdPaymentDetails(w http.ResponseWriter, r *http.Request, paymentID string, _ paymentinitiation.GetDomesticPaymentsDomesticPaymentIdPaymentDetailsParams) {
	p.paymentDetails(w, r, domestic, paymentID)
}

// paymentDetails answers the status of a payment of the kind and of the client.
func (p *payments) paymentDetails(w http.ResponseWriter, r *http.Request, k *paymentKind, id string) {
	if !p.ready(w, r) {
		return
	}
	pay, _, err := p.readPayment(r.Context(), k, id)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	tx := pay.LedgerID
	if tx == "" {
		tx = pay.ID
	}
	var out paymentinitiation.OBWritePaymentDetailsResponse1
	out.Data.PaymentStatus = &[]paymentinitiation.OBWritePaymentDetails1{{PaymentTransactionId: tx,
		Status: paymentinitiation.OBWritePaymentDetails1Status(paymentCodes[pay.Status]), StatusUpdateDateTime: pay.StatusAt}}
	out.Links = &paymentinitiation.Links{Self: p.self(k.paymentPath + "/" + pay.ID + "/payment-details")}
	out.Meta = &paymentinitiation.Meta{}
	p.write(w, r, http.StatusOK, out)
}

// readPayment reads a payment of the kind and of the client of the call, and its consent; a
// payment of another client or of another kind answers as one that does not exist. A payment the
// ledger has not settled or rejected yet takes the ledger's current status.
func (p *payments) readPayment(ctx context.Context, k *paymentKind, id string) (store.Payment, store.Consent, error) {
	pay, ok, err := p.s.cfg.Payments.Payment(ctx, id)
	if err != nil {
		return store.Payment{}, store.Consent{}, err
	}
	if !ok || pay.ClientID != claimsOf(ctx).ClientID || !strings.HasPrefix(pay.ID, k.paymentOp+"-") {
		return store.Payment{}, store.Consent{}, badRequest("%s %q does not exist", k.paymentNoun, id)
	}
	if pay.LedgerID != "" && pay.Status != store.PaymentSettled && pay.Status != store.PaymentRejected {
		res, err := p.s.cfg.Ledger.Payment(ctx, pay.LedgerID)
		if err != nil {
			return store.Payment{}, store.Consent{}, err
		}
		if pay, err = fromLedger(pay, res); err != nil {
			return store.Payment{}, store.Consent{}, err
		}
		if pay, err = p.setPayment(ctx, pay); err != nil {
			return store.Payment{}, store.Consent{}, err
		}
	}
	c, ok, err := p.s.cfg.Store.Get(ctx, pay.ConsentID)
	if err != nil || !ok {
		return store.Payment{}, store.Consent{}, errors.Join(fmt.Errorf("api: consent %s of payment %s is not stored", pay.ConsentID, pay.ID), err)
	}
	return pay, c, nil
}

func (p *payments) answerPayment(w http.ResponseWriter, r *http.Request, status int, k *paymentKind, pay store.Payment, c store.Consent) error {
	var req struct {
		Data struct{ Initiation json.RawMessage }
	}
	if err := json.Unmarshal(c.Request, &req); err != nil {
		return fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	out, err := k.paymentAnswer(pay, req.Data.Initiation, p.self(k.paymentPath+"/"+pay.ID))
	if err != nil {
		return err
	}
	p.write(w, r, status, out)
	return nil
}

// signedBody reads the body of the call and verifies the partner's detached signature of it with
// the key set the definitions name for the client.
func (p *payments) signedBody(w http.ResponseWriter, r *http.Request, signature string) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, badRequest("the body could not be read: %v", err)
	}
	cl := claimsOf(r.Context())
	uri := keySetURI(p.s.cfg.Definitions.Current(), cl.ClientID)
	if uri == "" {
		return nil, badRequest("client %q has no key set to verify its signature with", cl.ClientID)
	}
	doc, err := p.s.cfg.PartnerKeys(r.Context(), uri)
	if err != nil {
		return nil, fmt.Errorf("api: the key set of client %q: %w", cl.ClientID, err)
	}
	keys, err := token.ParseKeySet(doc)
	if err != nil {
		return nil, fmt.Errorf("api: the key set of client %q: %w", cl.ClientID, err)
	}
	if err := jws.Verify(signature, body, keys, cl.ClientID, p.s.cfg.TrustAnchor, p.s.cfg.Profile.Security.SigningAlgorithms, p.s.cfg.Now()); err != nil {
		return nil, badRequest("the signature of the request is refused: %v", err)
	}
	return body, nil
}

// keySetURI is the jwksUri of the application of a client, or "".
func keySetURI(d *definitions.Definitions, clientID string) string {
	parts := strings.Split(clientID, ".")
	if d == nil || len(parts) != 3 {
		return ""
	}
	for _, partner := range d.Partners {
		if partner.ID != parts[0] {
			continue
		}
		for _, a := range partner.Applications {
			if a.ID == parts[1] {
				return a.JWKSURI
			}
		}
	}
	return ""
}

// decode reads one object of the document from body; a member the document does not declare is
// refused.
func decode(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("the body does not fit the document: %v", err)
	}
	if dec.More() {
		return badRequest("the body holds more than one object")
	}
	return nil
}

// idempotencyKey returns why an x-idempotency-key is refused, or "". The documents allow 1 to 40
// characters, no line terminator, and no white space first or last.
func idempotencyKey(k string) string {
	first, _ := utf8.DecodeRuneInString(k)
	last, _ := utf8.DecodeLastRuneInString(k)
	switch {
	case k == "":
		return "x-idempotency-key is empty"
	case utf8.RuneCountInString(k) > 40:
		return "x-idempotency-key is longer than 40 characters"
	case strings.ContainsAny(k, "\n\r  "):
		return "x-idempotency-key holds a line terminator"
	case unicode.IsSpace(first) || unicode.IsSpace(last):
		return "x-idempotency-key starts or ends with white space"
	}
	return ""
}

// checkInitiation returns why the initiation of a consent request is refused, or "". An
// endToEnd of nil is an EndToEndIdentification the document lets the request leave out.
func checkInitiation(instruction string, endToEnd *string, amount, currency, scheme, identification, name string) string {
	switch {
	case !between(instruction, 1, 35):
		return "Data.Initiation.InstructionIdentification must have 1 to 35 characters"
	case endToEnd != nil && !between(*endToEnd, 1, 35):
		return "Data.Initiation.EndToEndIdentification must have 1 to 35 characters"
	}
	if why := checkMoney("Data.Initiation.InstructedAmount", amount, currency); why != "" {
		return why
	}
	return checkCreditor(scheme, identification, name)
}

// checkMoney returns why an amount and its currency are refused, or "". The amount is compared
// as the text the request holds, never as a number.
func checkMoney(field, amount, currency string) string {
	switch {
	case !amountRE.MatchString(amount):
		return fmt.Sprintf("%s.Amount %q is not an amount", field, amount)
	case !currencyRE.MatchString(currency):
		return fmt.Sprintf("%s.Currency %q is not a currency code", field, currency)
	}
	return ""
}

// checkCreditor returns why the creditor account of an initiation is refused, or "".
func checkCreditor(scheme, identification, name string) string {
	switch {
	case scheme == "":
		return "Data.Initiation.CreditorAccount.SchemeName is empty"
	case identification == "":
		return "Data.Initiation.CreditorAccount.Identification is empty"
	case !between(name, 1, 350):
		return "Data.Initiation.CreditorAccount.Name must have 1 to 350 characters"
	}
	return ""
}

func between(s string, lo, hi int) bool {
	n := utf8.RuneCountInString(s)
	return n >= lo && n <= hi
}

// reference is the first unstructured remittance line, the reference the ledger keeps.
func reference(ri *paymentinitiation.OBRemittanceInformation2) string {
	if ri == nil || ri.Unstructured == nil || len(*ri.Unstructured) == 0 {
		return ""
	}
	return (*ri.Unstructured)[0]
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// request holds the two parts of a consent request and of its payment request that must agree.
type request struct {
	Data struct{ Initiation any }
	Risk any
}

// parts reads the parts of a request that must agree, keeping every number as it is written.
func parts(b []byte) (request, error) {
	var req request
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	err := d.Decode(&req)
	return req, err
}

// replayable returns the claims of a call that rule T9 refused and that may repeat a payment:
// rules T1 to T8 passed, and the token carries a consent.
func (s *Server) replayable(r *http.Request, op *Operation, err error) (token.Claims, bool) {
	var te *token.Error
	if !replays(op.Key) || !errors.As(err, &te) || te.Rule != "T9" {
		return token.Claims{}, false
	}
	claims, verr := s.cfg.Checker.Verify(r.Context(), bearer(r))
	if verr != nil || claims.ConsentID == "" {
		return token.Claims{}, false
	}
	return claims, true
}
