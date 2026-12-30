package api

// The variable recurring payment operations: a partner asks for a VRP consent with control
// parameters, the customer authorises it once, and the partner then makes payments under it
// without the customer, each inside the maximum individual amount and the periodic limits of
// the consent. Every answer is signed, as the payment initiation answers are.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/gen/paymentinitiation"
	"github.com/openova-io/openova/products/fingate/internal/gen/vrp"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// The operations of the idempotency records, which also prefix the identifiers they create.
const (
	vrpConsentOperation = "vrc"
	vrpUpdateOperation  = "vru"
	vrpPaymentOperation = "vrp"
)

// vrps serves the VRP document with the helpers of the payment initiation operations.
type vrps struct{ p *payments }

var _ vrp.ServerInterface = (*vrps)(nil)

// ready answers the call itself when the installation lacks a dependency of the operations.
func (v *vrps) ready(w http.ResponseWriter, r *http.Request) bool {
	if !v.p.ready(w, r) {
		return false
	}
	if v.p.s.cfg.Ledger == nil || v.p.s.cfg.Store == nil {
		v.p.write(w, r, http.StatusServiceUnavailable, errorBody("the payment operations are not configured on this installation"))
		return false
	}
	return true
}

// DomesticVrpConsentsPost creates a VRP consent awaiting the customer, once per idempotency key.
func (v *vrps) DomesticVrpConsentsPost(w http.ResponseWriter, r *http.Request, params vrp.DomesticVrpConsentsPostParams) {
	if !v.ready(w, r) {
		return
	}
	c, err := v.create(w, r, params.XIdempotencyKey, params.XJwsSignature)
	if err == nil {
		err = v.answerConsent(w, r, http.StatusCreated, c)
	}
	if err != nil {
		v.p.fail(w, r, err)
	}
}

func (v *vrps) create(w http.ResponseWriter, r *http.Request, key, signature string) (store.Consent, error) {
	p := v.p
	ctx := r.Context()
	if why := idempotencyKey(key); why != "" {
		return store.Consent{}, badRequest("%s", why)
	}
	body, err := p.signedBody(w, r, signature)
	if err != nil {
		return store.Consent{}, err
	}
	var req vrp.OBDomesticVRPConsentRequest
	if err := decode(body, &req); err != nil {
		return store.Consent{}, err
	}
	if why := checkTerms(req.Data.ControlParameters, p.s.cfg.Now()); why != "" {
		return store.Consent{}, badRequest("%s", why)
	}
	normal, err := json.Marshal(req)
	if err != nil {
		return store.Consent{}, err
	}
	cl := claimsOf(ctx)
	rec, fresh, err := p.s.cfg.Payments.Reserve(ctx, p.record(cl.ClientID, vrpConsentOperation, key, digest(normal)))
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
	c := store.Consent{ID: rec.Resource, Family: consent.VRP, ClientID: cl.ClientID, Request: normal}
	if to := req.Data.ControlParameters.ValidToDateTime; to != nil {
		c.ExpiresAt = *to
	}
	got, err := p.s.cfg.Store.Create(ctx, c)
	if errors.Is(err, store.ErrExists) {
		// A call with the same key wrote it in between.
		again, ok, gerr := p.s.cfg.Store.Get(ctx, rec.Resource)
		if gerr != nil || !ok {
			return store.Consent{}, errors.Join(err, gerr)
		}
		return again, nil
	}
	return got, err
}

// checkTerms names the first control parameter a VRP consent cannot hold, or returns "".
func checkTerms(cp vrp.OBDomesticVRPControlParameters, now time.Time) string {
	most := cp.MaximumIndividualAmount
	switch {
	case !amountRE.MatchString(most.Amount):
		return fmt.Sprintf("Data.ControlParameters.MaximumIndividualAmount.Amount %q is not an amount", most.Amount)
	case !currencyRE.MatchString(most.Currency):
		return fmt.Sprintf("Data.ControlParameters.MaximumIndividualAmount.Currency %q is not a currency", most.Currency)
	case len(cp.VRPType) == 0:
		return "Data.ControlParameters.VRPType names no type"
	case len(cp.PSUAuthenticationMethods) == 0:
		return "Data.ControlParameters.PSUAuthenticationMethods names no method"
	case cp.ValidToDateTime != nil && !cp.ValidToDateTime.After(now):
		return fmt.Sprintf("Data.ControlParameters.ValidToDateTime %s is not in the future", cp.ValidToDateTime.UTC().Format(timeLayout))
	case cp.ValidFromDateTime != nil && cp.ValidToDateTime != nil && !cp.ValidFromDateTime.Before(*cp.ValidToDateTime):
		return "Data.ControlParameters.ValidFromDateTime is not before its ValidToDateTime"
	}
	for i, l := range cp.PeriodicLimits {
		at := fmt.Sprintf("Data.ControlParameters.PeriodicLimits[%d]", i)
		switch {
		case !amountRE.MatchString(l.Amount):
			return fmt.Sprintf("%s.Amount %q is not an amount", at, l.Amount)
		case l.Currency != most.Currency:
			return fmt.Sprintf("%s.Currency %q is not the currency %q of the MaximumIndividualAmount", at, l.Currency, most.Currency)
		case !l.PeriodType.Valid() || !l.PeriodAlignment.Valid():
			return fmt.Sprintf("%s has the period %q aligned %q", at, l.PeriodType, l.PeriodAlignment)
		case l.PeriodType == vrp.Fortnight && l.PeriodAlignment == vrp.Calendar:
			return at + " counts fortnights, which the calendar does not align"
		}
	}
	return ""
}

// own reads a VRP consent of the client of the call and its terms. A consent of another
// client is answered as one that does not exist.
func (v *vrps) own(ctx context.Context, id string) (store.Consent, vrp.OBDomesticVRPConsentRequest, error) {
	var terms vrp.OBDomesticVRPConsentRequest
	c, ok, err := v.p.s.cfg.Store.Get(ctx, id)
	if err != nil {
		return store.Consent{}, terms, err
	}
	if !ok || c.Family != consent.VRP || c.ClientID != claimsOf(ctx).ClientID {
		return store.Consent{}, terms, badRequest("VRP consent %q does not exist", id)
	}
	if err := json.Unmarshal(c.Request, &terms); err != nil {
		return store.Consent{}, terms, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	return c, terms, nil
}

func (v *vrps) answerConsent(w http.ResponseWriter, r *http.Request, status int, c store.Consent) error {
	var out vrp.OBDomesticVRPConsentResponse
	if err := json.Unmarshal(c.Request, &out); err != nil {
		return fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	code, err := consent.Wire(*v.p.s.cfg.Profile, c.Family, c.State)
	if err != nil {
		return err
	}
	out.Data.ConsentId = c.ID
	out.Data.CreationDateTime = c.CreatedAt
	out.Data.Status = vrp.OBDomesticVRPConsentResponseDataStatus(code)
	out.Data.StatusUpdateDateTime = c.StateAt
	out.Links = vrp.Links{Self: v.p.s.link("vrp", "/domestic-vrp-consents/"+c.ID)}
	out.Meta = vrp.Meta{}
	v.p.write(w, r, status, out)
	return nil
}

// DomesticVrpConsentsGet answers a VRP consent of the client.
func (v *vrps) DomesticVrpConsentsGet(w http.ResponseWriter, r *http.Request, consentID vrp.ConsentId, _ vrp.DomesticVrpConsentsGetParams) {
	if !v.ready(w, r) {
		return
	}
	c, _, err := v.own(r.Context(), consentID)
	if err == nil {
		err = v.answerConsent(w, r, http.StatusOK, c)
	}
	if err != nil {
		v.p.fail(w, r, err)
	}
}

// DomesticVrpConsentsDelete revokes an authorised VRP consent of the client.
func (v *vrps) DomesticVrpConsentsDelete(w http.ResponseWriter, r *http.Request, consentID vrp.ConsentId, _ vrp.DomesticVrpConsentsDeleteParams) {
	if !v.ready(w, r) {
		return
	}
	ctx := r.Context()
	_, _, err := v.own(ctx, consentID)
	if err == nil {
		_, err = v.p.s.cfg.Store.Apply(ctx, consentID, consent.Revoke, consent.ThirdParty, "the partner deleted the consent")
		if errors.Is(err, consent.ErrTransition) {
			err = badRequest("VRP consent %q cannot be deleted in its state", consentID)
		}
	}
	if err != nil {
		v.p.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DomesticVrpConsentsPut confirms the terms of a VRP consent. New terms need the customer's
// authorisation, so they need a new consent: a body that changes the terms is refused.
func (v *vrps) DomesticVrpConsentsPut(w http.ResponseWriter, r *http.Request, consentID vrp.ConsentId, params vrp.DomesticVrpConsentsPutParams) {
	v.update(w, r, consentID, params.XIdempotencyKey, params.XJwsSignature, func(c store.Consent, terms vrp.OBDomesticVRPConsentRequest, body []byte) ([]byte, error) {
		var req vrp.OBDomesticVRPConsentRequest
		if err := decode(body, &req); err != nil {
			return nil, err
		}
		if !sameJSON(req, terms) {
			return nil, badRequest("the terms of VRP consent %q change only through a new consent", c.ID)
		}
		return json.Marshal(req)
	})
}

// DomesticVrpConsentsPatch takes JSON patch test operations against a VRP consent; an operation
// that would change the terms is refused, as a changing PUT is.
func (v *vrps) DomesticVrpConsentsPatch(w http.ResponseWriter, r *http.Request, consentID vrp.ConsentId, params vrp.DomesticVrpConsentsPatchParams) {
	v.update(w, r, consentID, params.XIdempotencyKey, params.XJwsSignature, func(c store.Consent, _ vrp.OBDomesticVRPConsentRequest, body []byte) ([]byte, error) {
		var ops vrp.DomesticVrpConsentsPatchApplicationJSONPatchPlusJSONBody
		if err := decode(body, &ops); err != nil {
			return nil, err
		}
		var doc any
		if err := json.Unmarshal(c.Request, &doc); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
		}
		for i, op := range ops {
			if op.Op != "test" {
				return nil, badRequest("operation %d (%s) changes the terms of VRP consent %q, which change only through a new consent", i, op.Op, c.ID)
			}
			if got, ok := pointer(doc, op.Path); !ok || !sameJSON(got, op.Value) {
				return nil, badRequest("operation %d: the value at %q is not the one of VRP consent %q", i, op.Path, c.ID)
			}
		}
		return json.Marshal(ops)
	})
}

// update runs a PUT or a PATCH of a VRP consent: the key, the signed body, the consent of the
// client, the operation's own check, then the idempotency record of the key.
func (v *vrps) update(w http.ResponseWriter, r *http.Request, id, key, signature string,
	holds func(store.Consent, vrp.OBDomesticVRPConsentRequest, []byte) ([]byte, error)) {
	if !v.ready(w, r) {
		return
	}
	p := v.p
	ctx := r.Context()
	err := func() error {
		if why := idempotencyKey(key); why != "" {
			return badRequest("%s", why)
		}
		body, err := p.signedBody(w, r, signature)
		if err != nil {
			return err
		}
		c, terms, err := v.own(ctx, id)
		if err != nil {
			return err
		}
		normal, err := holds(c, terms, body)
		if err != nil {
			return err
		}
		hash := digest(append([]byte(id+" "), normal...))
		rec, _, err := p.s.cfg.Payments.Reserve(ctx, p.record(claimsOf(ctx).ClientID, vrpUpdateOperation, key, hash))
		if err != nil {
			return err
		}
		if rec.Hash != hash {
			return badRequest("x-idempotency-key %q was used with another body", key)
		}
		return v.answerConsent(w, r, http.StatusOK, c)
	}()
	if err != nil {
		p.fail(w, r, err)
	}
}

// pointer reads the value a JSON pointer names in a decoded document.
func pointer(doc any, path string) (any, bool) {
	if path == "" {
		return doc, true
	}
	if !strings.HasPrefix(path, "/") {
		return nil, false
	}
	for _, part := range strings.Split(path[1:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch node := doc.(type) {
		case map[string]any:
			next, ok := node[part]
			if !ok {
				return nil, false
			}
			doc = next
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			doc = node[i]
		default:
			return nil, false
		}
	}
	return doc, true
}

// DomesticVrpConsentsFundsConfirmation asks the ledger whether the account of an authorised
// VRP consent holds an amount in the currency of the consent.
func (v *vrps) DomesticVrpConsentsFundsConfirmation(w http.ResponseWriter, r *http.Request, consentID vrp.ConsentId, params vrp.DomesticVrpConsentsFundsConfirmationParams) {
	if !v.ready(w, r) {
		return
	}
	out, err := v.funds(w, r, consentID, params.XJwsSignature)
	if err != nil {
		v.p.fail(w, r, err)
		return
	}
	v.p.write(w, r, http.StatusCreated, out)
}

// funds answers a funds confirmation. It refuses, in this order: a body without a valid
// signature of the partner; a body that is not the document; a ConsentId that is not the
// consent of the path; a consent that is not a VRP consent of the client; an amount that is not
// an amount and a currency; a consent that is not authorised; and a currency that is not the
// one of the consent.
func (v *vrps) funds(w http.ResponseWriter, r *http.Request, id, signature string) (vrp.OBVRPFundsConfirmationResponse, error) {
	var out vrp.OBVRPFundsConfirmationResponse
	ctx := r.Context()
	body, err := v.p.signedBody(w, r, signature)
	if err != nil {
		return out, err
	}
	var req vrp.OBVRPFundsConfirmationRequest
	if err := decode(body, &req); err != nil {
		return out, err
	}
	if req.Data.ConsentId != id {
		return out, badRequest("Data.ConsentId %q is not the consent %q of the path", req.Data.ConsentId, id)
	}
	c, terms, err := v.own(ctx, id)
	if err != nil {
		return out, err
	}
	amount := req.Data.InstructedAmount
	switch {
	case !amountRE.MatchString(amount.Amount) || !currencyRE.MatchString(amount.Currency):
		return out, badRequest("Data.InstructedAmount %q %q is not an amount and a currency", amount.Amount, amount.Currency)
	case c.State != consent.Authorised:
		return out, notAuthorised(c.ID)
	case amount.Currency != terms.Data.ControlParameters.MaximumIndividualAmount.Currency:
		return out, badRequest("Data.InstructedAmount.Currency %q is not the currency of VRP consent %q", amount.Currency, c.ID)
	case len(c.Accounts) != 1:
		return out, fmt.Errorf("api: VRP consent %s holds %d accounts", c.ID, len(c.Accounts))
	}
	res, err := v.p.s.cfg.Ledger.CheckFunds(ctx, c.CustomerID, c.Accounts[0], &ledgerv1.Money{Amount: amount.Amount, Currency: amount.Currency})
	if err != nil {
		return out, refusal(err, c.Accounts[0])
	}
	at, err := time.Parse(time.RFC3339, res.GetAt())
	if err != nil {
		return out, fmt.Errorf("api: the ledger answered the funds time %q: %w", res.GetAt(), err)
	}
	result := vrp.NotAvailable
	if res.GetAvailable() {
		result = vrp.Available
	}
	out.Data.ConsentId = c.ID
	out.Data.CreationDateTime = v.p.s.cfg.Now().UTC()
	out.Data.FundsAvailableResult.FundsAvailable = result
	out.Data.FundsAvailableResult.FundsAvailableDateTime = at.UTC()
	out.Data.FundsConfirmationId = "vfc-" + v.p.s.cfg.NewID()
	out.Data.InstructedAmount.Amount, out.Data.InstructedAmount.Currency = amount.Amount, amount.Currency
	out.Data.Reference = req.Data.Reference
	return out, nil
}

func notAuthorised(id string) error {
	return &answer{status: http.StatusForbidden, message: fmt.Sprintf("VRP consent %q is not authorised", id)}
}

// DomesticVrpPost makes a payment under an authorised VRP consent, once per idempotency key.
func (v *vrps) DomesticVrpPost(w http.ResponseWriter, r *http.Request, params vrp.DomesticVrpPostParams) {
	if !v.ready(w, r) {
		return
	}
	pay, err := v.pay(w, r, params.XIdempotencyKey, params.XJwsSignature)
	if err == nil {
		err = v.answerPayment(w, r, http.StatusCreated, pay)
	}
	if err != nil {
		v.p.fail(w, r, err)
	}
}

// pay makes the payment of the call. It refuses, in this order: a missing or malformed
// idempotency key; a body without a valid signature of the partner (a key set that cannot be
// read or parsed refuses the call); a body that is not the document; an instruction that is not
// a payment; a consent that is not a VRP consent of the client; a key used with another body;
// a consent that is not authorised or not yet valid, or whose initiation, risk, type, method,
// currency or creditor the payment does not match; the maximum individual amount; and last the
// periodic limits.
func (v *vrps) pay(w http.ResponseWriter, r *http.Request, key, signature string) (store.Payment, error) {
	p := v.p
	ctx := r.Context()
	if why := idempotencyKey(key); why != "" {
		return store.Payment{}, badRequest("%s", why)
	}
	body, err := p.signedBody(w, r, signature)
	if err != nil {
		return store.Payment{}, err
	}
	var req vrp.OBDomesticVRPRequest
	if err := decode(body, &req); err != nil {
		return store.Payment{}, err
	}
	// The profile calls a VRP with a client-credentials token: the consent is the one the body
	// names, and own refuses one of another client.
	cl := claimsOf(ctx)
	in := req.Data.Instruction
	if why := checkInstruction(in); why != "" {
		return store.Payment{}, badRequest("%s", why)
	}
	normal, err := json.Marshal(req)
	if err != nil {
		return store.Payment{}, err
	}
	hash := digest(normal)
	c, terms, err := v.own(ctx, req.Data.ConsentId)
	if err != nil {
		return store.Payment{}, err
	}
	// A repeated key answers the payment it made, whatever the consent became since.
	rec, found, err := p.s.cfg.Payments.Key(ctx, cl.ClientID, vrpPaymentOperation, key)
	if err != nil {
		return store.Payment{}, err
	}
	fresh := false
	if !found || !rec.ExpiresAt.After(p.s.cfg.Now()) {
		if rec, fresh, err = v.add(ctx, c, terms, req, normal, p.record(cl.ClientID, vrpPaymentOperation, key, hash)); err != nil {
			return store.Payment{}, err
		}
	}
	if rec.Hash != hash {
		return store.Payment{}, badRequest("x-idempotency-key %q was used with another body", key)
	}
	pay, ok, err := p.s.cfg.Payments.Payment(ctx, rec.Resource)
	if err != nil || !ok {
		return store.Payment{}, errors.Join(fmt.Errorf("api: the VRP %s of the key %q is not stored", rec.Resource, key), err)
	}
	// The call that stored the payment submits it. A repeated key resumes a payment whose
	// submission stopped before the ledger answered, once resumeAfter has passed: a repeat
	// within it runs alongside the submitting call and answers the payment as it stands.
	if pay.LedgerID == "" && pay.Status == store.PaymentPending && (fresh || !p.s.cfg.Now().Before(pay.StatusAt.Add(resumeAfter))) {
		return v.submit(ctx, pay, c)
	}
	return pay, nil
}

// resumeAfter is how long a stored VRP that the ledger has not answered waits before a call
// with its key submits it again. The ledger takes the payment identifier as its idempotency
// key, so a resumed submission never pays twice.
const resumeAfter = 30 * time.Second

// add stores a new payment under the consent when the consent admits it. The store checks the
// state of the consent and the limits against the payments it holds in the same step, so two
// calls at once cannot both pass a limit only one of them fits.
func (v *vrps) add(ctx context.Context, c store.Consent, terms vrp.OBDomesticVRPConsentRequest, req vrp.OBDomesticVRPRequest, normal []byte, rec store.Idempotency) (store.Idempotency, bool, error) {
	now := v.p.s.cfg.Now()
	if err := admissible(c, terms, req, now); err != nil {
		return rec, false, err
	}
	cp := terms.Data.ControlParameters
	anchor := c.CreatedAt
	if cp.ValidFromDateTime != nil {
		anchor = *cp.ValidFromDateTime
	}
	amount := req.Data.Instruction.InstructedAmount
	pay := store.Payment{ID: rec.Resource, ConsentID: c.ID, ClientID: c.ClientID, Status: store.PaymentPending,
		StatusAt: now, CreatedAt: now, Amount: amount.Amount, Currency: amount.Currency, Request: normal}
	got, fresh, err := v.p.s.cfg.Payments.AddRecurring(ctx, rec, pay, func(state consent.State, prior []store.Payment) error {
		if state != consent.Authorised {
			return notAuthorised(c.ID)
		}
		return withinLimits(cp, anchor, now, amount.Amount, prior)
	})
	return got, fresh, err
}

// admissible refuses a payment the consent does not admit, before the limits are counted.
func admissible(c store.Consent, terms vrp.OBDomesticVRPConsentRequest, req vrp.OBDomesticVRPRequest, now time.Time) error {
	cp := terms.Data.ControlParameters
	in := req.Data.Instruction
	switch {
	case c.State != consent.Authorised:
		return notAuthorised(c.ID)
	case cp.ValidFromDateTime != nil && now.Before(*cp.ValidFromDateTime):
		return &answer{status: http.StatusForbidden, message: fmt.Sprintf("VRP consent %q is valid from %s", c.ID, cp.ValidFromDateTime.UTC().Format(timeLayout))}
	case !sameJSON(req.Data.Initiation, terms.Data.Initiation):
		return badRequest("Data.Initiation is not the initiation of VRP consent %q", c.ID)
	case !sameJSON(req.Risk, terms.Risk):
		return badRequest("Risk is not the risk of VRP consent %q", c.ID)
	case !slices.Contains(cp.VRPType, req.Data.VRPType):
		return badRequest("Data.VRPType %q is not a type of VRP consent %q", req.Data.VRPType, c.ID)
	case !slices.Contains(cp.PSUAuthenticationMethods, req.Data.PSUAuthenticationMethod):
		return badRequest("Data.PSUAuthenticationMethod %q is not a method of VRP consent %q", req.Data.PSUAuthenticationMethod, c.ID)
	case in.InstructedAmount.Currency != cp.MaximumIndividualAmount.Currency:
		return badRequest("Data.Instruction.InstructedAmount.Currency %q is not the currency of VRP consent %q", in.InstructedAmount.Currency, c.ID)
	case terms.Data.Initiation.CreditorAccount != nil && !sameJSON(*terms.Data.Initiation.CreditorAccount, in.CreditorAccount):
		return badRequest("Data.Instruction.CreditorAccount is not the creditor of VRP consent %q", c.ID)
	}
	return nil
}

// withinLimits refuses a payment over the maximum individual amount or over a periodic limit,
// counted with the payments of the current period that were not rejected. The amounts are
// compared as exact decimals.
func withinLimits(cp vrp.OBDomesticVRPControlParameters, anchor, now time.Time, amount string, prior []store.Payment) error {
	want, err := decimal(amount)
	if err != nil {
		return err
	}
	most, err := decimal(cp.MaximumIndividualAmount.Amount)
	if err != nil {
		return err
	}
	if want.Cmp(most) > 0 {
		return badRequest("Data.Instruction.InstructedAmount.Amount %s is over the MaximumIndividualAmount %s", amount, cp.MaximumIndividualAmount.Amount)
	}
	for _, l := range cp.PeriodicLimits {
		start := periodStart(l.PeriodType, l.PeriodAlignment, anchor, now)
		sum := new(big.Rat).Set(want)
		for _, q := range prior {
			if q.Status == store.PaymentRejected || q.CreatedAt.Before(start) {
				continue
			}
			got, err := decimal(q.Amount)
			if err != nil {
				return err
			}
			sum.Add(sum, got)
		}
		limit, err := decimal(l.Amount)
		if err != nil {
			return err
		}
		if sum.Cmp(limit) > 0 {
			return badRequest("the payment takes the %s %s limit %s over: %s are paid in the period from %s",
				l.PeriodAlignment, l.PeriodType, l.Amount, sum.FloatString(5), start.Format(timeLayout))
		}
	}
	return nil
}

func decimal(s string) (*big.Rat, error) {
	v, ok := new(big.Rat).SetString(s)
	if !ok || !amountRE.MatchString(s) {
		return nil, fmt.Errorf("api: %q is not a decimal amount", s)
	}
	return v, nil
}

// periodStart is the start of the period of a limit that holds now, in UTC. A calendar period
// starts at midnight, on a Monday, or on the first day of a month, a half year or a year; a
// consent period starts at the anchor plus whole periods.
func periodStart(kind vrp.OBDomesticVRPControlParametersPeriodicLimitsPeriodType, align vrp.OBDomesticVRPControlParametersPeriodicLimitsPeriodAlignment, anchor, now time.Time) time.Time {
	now, anchor = now.UTC(), anchor.UTC()
	months := map[vrp.OBDomesticVRPControlParametersPeriodicLimitsPeriodType]int{vrp.Month: 1, vrp.HalfYear: 6, vrp.Year: 12}
	days := map[vrp.OBDomesticVRPControlParametersPeriodicLimitsPeriodType]int{vrp.Day: 1, vrp.Week: 7, vrp.Fortnight: 14}
	if align == vrp.Calendar {
		midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		m, ok := months[kind]
		switch {
		case kind == vrp.Day:
			return midnight
		case !ok:
			// A week; a consent cannot hold a calendar fortnight.
			return midnight.AddDate(0, 0, -((int(midnight.Weekday()) + 6) % 7))
		}
		return time.Date(now.Year(), time.Month((int(now.Month())-1)/m*m+1), 1, 0, 0, 0, 0, time.UTC)
	}
	if d, ok := days[kind]; ok {
		length := time.Duration(d) * 24 * time.Hour
		return anchor.Add(now.Sub(anchor) / length * length)
	}
	m := months[kind]
	n := ((now.Year()-anchor.Year())*12 + int(now.Month()) - int(anchor.Month())) / m * m
	start := anchor.AddDate(0, n, 0)
	for start.After(now) {
		n -= m
		start = anchor.AddDate(0, n, 0)
	}
	return start
}

// submit hands a VRP to the ledger and stores its answer, as the domestic payments do.
func (v *vrps) submit(ctx context.Context, pay store.Payment, c store.Consent) (store.Payment, error) {
	p := v.p
	var req vrp.OBDomesticVRPRequest
	if err := json.Unmarshal(pay.Request, &req); err != nil {
		return store.Payment{}, fmt.Errorf("api: stored VRP %s: %w", pay.ID, err)
	}
	if len(c.Accounts) != 1 {
		return store.Payment{}, fmt.Errorf("api: VRP consent %s holds %d accounts", c.ID, len(c.Accounts))
	}
	in := req.Data.Instruction
	remittance, err := fill[*paymentinitiation.OBRemittanceInformation2](in.RemittanceInformation)
	if err != nil {
		return store.Payment{}, err
	}
	res, err := p.s.cfg.Ledger.SubmitPayment(ctx, &ledgerv1.SubmitPaymentRequest{
		IdempotencyKey: pay.ID, CustomerId: c.CustomerID, DebtorAccountId: c.Accounts[0], Type: "domestic",
		Amount:       &ledgerv1.Money{Amount: in.InstructedAmount.Amount, Currency: in.InstructedAmount.Currency},
		CreditorName: in.CreditorAccount.Name, CreditorSchemeName: in.CreditorAccount.SchemeName,
		CreditorIdentification: in.CreditorAccount.Identification, EndToEndId: in.EndToEndIdentification,
		Reference: reference(remittance),
	})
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

func (v *vrps) answerPayment(w http.ResponseWriter, r *http.Request, status int, pay store.Payment) error {
	var out vrp.OBDomesticVRPResponse
	if err := json.Unmarshal(pay.Request, &out); err != nil {
		return fmt.Errorf("api: stored VRP %s: %w", pay.ID, err)
	}
	code, ok := paymentCodes[pay.Status]
	if !ok {
		return fmt.Errorf("api: VRP %s has the status %q", pay.ID, pay.Status)
	}
	out.Data.ConsentId = pay.ConsentID
	out.Data.DomesticVRPId = pay.ID
	out.Data.CreationDateTime = pay.CreatedAt
	out.Data.Status = vrp.OBDomesticVRPResponseDataStatus(code)
	out.Data.StatusUpdateDateTime = pay.StatusAt
	if pay.StatusReason != "" {
		reason := cut(pay.StatusReason, 500)
		out.Data.StatusReason = &[]vrp.OBStatusReason{{StatusReasonDescription: &reason}}
	}
	out.Links = vrp.Links{Self: v.p.s.link("vrp", "/domestic-vrps/"+pay.ID)}
	out.Meta = vrp.Meta{}
	v.p.write(w, r, status, out)
	return nil
}

// DomesticVrpGet answers a VRP of the client.
func (v *vrps) DomesticVrpGet(w http.ResponseWriter, r *http.Request, paymentID vrp.DomesticVRPId, _ vrp.DomesticVrpGetParams) {
	if !v.ready(w, r) {
		return
	}
	pay, _, err := v.p.readPayment(r.Context(), recurring, paymentID)
	if err == nil {
		err = v.answerPayment(w, r, http.StatusOK, pay)
	}
	if err != nil {
		v.p.fail(w, r, err)
	}
}

// DomesticVrpPaymentDetailsGet answers the status of a VRP of the client.
func (v *vrps) DomesticVrpPaymentDetailsGet(w http.ResponseWriter, r *http.Request, paymentID vrp.DomesticVRPId, _ vrp.DomesticVrpPaymentDetailsGetParams) {
	if !v.ready(w, r) {
		return
	}
	pay, _, err := v.p.readPayment(r.Context(), recurring, paymentID)
	if err != nil {
		v.p.fail(w, r, err)
		return
	}
	tx := pay.LedgerID
	if tx == "" {
		tx = pay.ID
	}
	out, err := fill[vrp.OBDomesticVRPDetails](map[string]any{"Data": map[string]any{"PaymentStatus": []any{map[string]any{
		"PaymentTransactionId": tx, "Status": paymentCodes[pay.Status], "StatusUpdateDateTime": pay.StatusAt.UTC().Format(timeLayout)}}}})
	if err != nil {
		v.p.fail(w, r, err)
		return
	}
	v.p.write(w, r, http.StatusOK, out)
}

// recurring is the kind of the domestic VRPs as readPayment reads them: a payment of another
// kind answers as one that does not exist.
var recurring = &paymentKind{paymentOp: vrpPaymentOperation, paymentNoun: "domestic VRP"}

// checkInstruction returns why the instruction of a VRP request is refused, or "".
func checkInstruction(in vrp.OBDomesticVRPInstruction) string {
	const at = "Data.Instruction"
	switch {
	case !between(in.InstructionIdentification, 1, 35):
		return at + ".InstructionIdentification must have 1 to 35 characters"
	case !between(in.EndToEndIdentification, 1, 35):
		return at + ".EndToEndIdentification must have 1 to 35 characters"
	}
	if why := checkMoney(at+".InstructedAmount", in.InstructedAmount.Amount, in.InstructedAmount.Currency); why != "" {
		return why
	}
	switch ca := in.CreditorAccount; {
	case ca.SchemeName == "":
		return at + ".CreditorAccount.SchemeName is empty"
	case ca.Identification == "":
		return at + ".CreditorAccount.Identification is empty"
	case !between(ca.Name, 1, 350):
		return at + ".CreditorAccount.Name must have 1 to 350 characters"
	}
	return ""
}

// link is the address of a resource of the document doc, as Links.Self writes it.
func (s *Server) link(doc, path string) string {
	host := ""
	if d := s.cfg.Definitions.Current(); d != nil {
		host = d.Host
	}
	return "https://" + host + s.bases[doc] + path
}

// sameJSON reports whether a and b encode to the same JSON.
func sameJSON(a, b any) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}
