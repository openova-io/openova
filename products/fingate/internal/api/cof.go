package api

// The confirmation of funds operations: a card issuer asks for a funds confirmation consent
// on an account, the customer authorises it, and the issuer then asks whether the account
// holds an amount. The ledger answers; this package only checks the consent and passes the
// question on. The document declares no signature and no idempotency key.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/gen/confirmationfunds"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// funds serves the confirmation of funds document.
type funds struct{ s *Server }

var _ confirmationfunds.ServerInterface = (*funds)(nil)

// ready answers the call itself when the installation lacks a dependency of the operations.
func (f *funds) ready(w http.ResponseWriter) bool {
	if f.s.cfg.Store == nil || f.s.cfg.Ledger == nil {
		f.s.writeError(w, http.StatusServiceUnavailable, "the confirmation of funds operations are not configured on this installation")
		return false
	}
	return true
}

// write answers v with the status.
func (f *funds) write(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		f.s.writeError(w, http.StatusInternalServerError, "the answer could not be written")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// fail answers err: an *answer with its status and anything else with 500.
func (f *funds) fail(w http.ResponseWriter, r *http.Request, err error) {
	f.s.internalError(w, r, err)
}

// self is the address of a resource of the document, as Links.Self writes it.
func (f *funds) self(path string) string {
	return f.s.link("confirmation-funds", path)
}

// CreateFundsConfirmationConsents creates a funds confirmation consent awaiting the customer.
func (f *funds) CreateFundsConfirmationConsents(w http.ResponseWriter, r *http.Request, _ confirmationfunds.CreateFundsConfirmationConsentsParams) {
	if !f.ready(w) {
		return
	}
	c, err := f.create(r)
	if err == nil {
		err = f.answerConsent(w, http.StatusCreated, c)
	}
	if err != nil {
		f.fail(w, r, err)
	}
}

func (f *funds) create(r *http.Request) (store.Consent, error) {
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		return store.Consent{}, err
	}
	var req confirmationfunds.OBFundsConfirmationConsent1
	if err := decode(body, &req); err != nil {
		return store.Consent{}, err
	}
	account := req.Data.DebtorAccount
	now := f.s.cfg.Now()
	switch {
	case account.SchemeName == "" || len(account.SchemeName) > 40:
		return store.Consent{}, badRequest("Data.DebtorAccount.SchemeName %q is not a scheme", account.SchemeName)
	case account.Identification == "" || len(account.Identification) > 256:
		return store.Consent{}, badRequest("Data.DebtorAccount.Identification %q is not an account", account.Identification)
	case req.Data.ExpirationDateTime != nil && !req.Data.ExpirationDateTime.After(now):
		return store.Consent{}, badRequest("Data.ExpirationDateTime %s is not in the future", req.Data.ExpirationDateTime.UTC().Format(timeLayout))
	}
	normal, err := json.Marshal(req)
	if err != nil {
		return store.Consent{}, err
	}
	c := store.Consent{ID: "fcc-" + f.s.cfg.NewID(), Family: consent.FundsConfirmation, ClientID: claimsOf(ctx).ClientID, Request: normal}
	if req.Data.ExpirationDateTime != nil {
		c.ExpiresAt = *req.Data.ExpirationDateTime
	}
	return f.s.cfg.Store.Create(ctx, c)
}

// readBody reads a request body of at most maxBody bytes.
func readBody(r *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	n, err := buf.ReadFrom(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		return nil, badRequest("the body could not be read after %d bytes: %v", n, err)
	}
	return buf.Bytes(), nil
}

// own reads a funds confirmation consent of the client of the call. A consent of another
// client is answered as one that does not exist.
func (f *funds) own(ctx context.Context, id string) (store.Consent, error) {
	c, ok, err := f.s.cfg.Store.Get(ctx, id)
	if err != nil {
		return store.Consent{}, err
	}
	if !ok || c.Family != consent.FundsConfirmation || c.ClientID != claimsOf(ctx).ClientID {
		return store.Consent{}, badRequest("funds confirmation consent %q does not exist", id)
	}
	return c, nil
}

func (f *funds) answerConsent(w http.ResponseWriter, status int, c store.Consent) error {
	var out confirmationfunds.OBFundsConfirmationConsentResponse1
	if err := json.Unmarshal(c.Request, &out); err != nil {
		return fmt.Errorf("api: stored consent %s: %w", c.ID, err)
	}
	code, err := consent.Wire(*f.s.cfg.Profile, c.Family, c.State)
	if err != nil {
		return err
	}
	out.Data.ConsentId = c.ID
	out.Data.CreationDateTime = c.CreatedAt
	out.Data.Status = confirmationfunds.OBFundsConfirmationConsentResponse1DataStatus(code)
	out.Data.StatusUpdateDateTime = c.StateAt
	out.Links = &confirmationfunds.Links{Self: f.self("/funds-confirmation-consents/" + c.ID)}
	out.Meta = &confirmationfunds.Meta{}
	f.write(w, status, out)
	return nil
}

// GetFundsConfirmationConsentsConsentId answers a funds confirmation consent of the client.
func (f *funds) GetFundsConfirmationConsentsConsentId(w http.ResponseWriter, r *http.Request, consentID confirmationfunds.ConsentId, _ confirmationfunds.GetFundsConfirmationConsentsConsentIdParams) {
	if !f.ready(w) {
		return
	}
	c, err := f.own(r.Context(), consentID)
	if err == nil {
		err = f.answerConsent(w, http.StatusOK, c)
	}
	if err != nil {
		f.fail(w, r, err)
	}
}

// DeleteFundsConfirmationConsentsConsentId revokes an authorised funds confirmation consent of
// the client.
func (f *funds) DeleteFundsConfirmationConsentsConsentId(w http.ResponseWriter, r *http.Request, consentID confirmationfunds.ConsentId, _ confirmationfunds.DeleteFundsConfirmationConsentsConsentIdParams) {
	if !f.ready(w) {
		return
	}
	ctx := r.Context()
	_, err := f.own(ctx, consentID)
	if err == nil {
		_, err = f.s.cfg.Store.Apply(ctx, consentID, consent.Revoke, consent.ThirdParty, "the partner deleted the consent")
		if errors.Is(err, consent.ErrTransition) {
			err = badRequest("funds confirmation consent %q cannot be deleted in its state", consentID)
		}
	}
	if err != nil {
		f.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateFundsConfirmations asks the ledger whether the account of the authorised consent of the
// token holds the amount.
func (f *funds) CreateFundsConfirmations(w http.ResponseWriter, r *http.Request, _ confirmationfunds.CreateFundsConfirmationsParams) {
	if !f.ready(w) {
		return
	}
	out, err := f.confirm(r)
	if err != nil {
		f.fail(w, r, err)
		return
	}
	f.write(w, http.StatusCreated, out)
}

// confirm answers a funds confirmation. It refuses, in this order: a body that is not the
// document; a ConsentId that is not the consent of the token; an amount that is not an amount
// and a currency; a reference that is not 1 to 35 characters; a consent that is not a funds
// confirmation consent of the client; and a consent that is not authorised.
func (f *funds) confirm(r *http.Request) (confirmationfunds.OBFundsConfirmationResponse1, error) {
	var out confirmationfunds.OBFundsConfirmationResponse1
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		return out, err
	}
	var req confirmationfunds.OBFundsConfirmation1
	if err := decode(body, &req); err != nil {
		return out, err
	}
	cl := claimsOf(ctx)
	amount := req.Data.InstructedAmount
	switch {
	case req.Data.ConsentId != cl.ConsentID:
		return out, badRequest("Data.ConsentId %q is not the consent %q of the token", req.Data.ConsentId, cl.ConsentID)
	case !amountRE.MatchString(amount.Amount) || !currencyRE.MatchString(amount.Currency):
		return out, badRequest("Data.InstructedAmount %q %q is not an amount and a currency", amount.Amount, amount.Currency)
	case req.Data.Reference == "" || len(req.Data.Reference) > 35:
		return out, badRequest("Data.Reference %q is not a reference of 1 to 35 characters", req.Data.Reference)
	}
	c, err := f.own(ctx, req.Data.ConsentId)
	if err != nil {
		return out, err
	}
	switch {
	case c.State != consent.Authorised:
		return out, &answer{status: http.StatusForbidden, message: fmt.Sprintf("funds confirmation consent %q is not authorised", c.ID)}
	case len(c.Accounts) != 1:
		return out, fmt.Errorf("api: funds confirmation consent %s holds %d accounts", c.ID, len(c.Accounts))
	}
	res, err := f.s.cfg.Ledger.CheckFunds(ctx, c.CustomerID, c.Accounts[0], &ledgerv1.Money{Amount: amount.Amount, Currency: amount.Currency})
	if err != nil {
		return out, refusal(err, c.Accounts[0])
	}
	if _, err := time.Parse(time.RFC3339, res.GetAt()); err != nil {
		return out, fmt.Errorf("api: the ledger answered the funds time %q: %w", res.GetAt(), err)
	}
	out.Data.ConsentId = c.ID
	out.Data.CreationDateTime = f.s.cfg.Now().UTC()
	out.Data.FundsAvailable = res.GetAvailable()
	out.Data.FundsConfirmationId = "fc-" + f.s.cfg.NewID()
	out.Data.InstructedAmount.Amount, out.Data.InstructedAmount.Currency = amount.Amount, amount.Currency
	out.Data.Reference = req.Data.Reference
	out.Links = &confirmationfunds.Links{Self: f.self("/funds-confirmations/" + out.Data.FundsConfirmationId)}
	out.Meta = &confirmationfunds.Meta{}
	return out, nil
}
