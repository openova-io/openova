package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/gen/paymentinitiation"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// scheduled is the kind of the domestic scheduled payments: one payment the ledger makes at the
// requested execution time of the consent. The time is passed to the ledger in UTC and cut to whole
// seconds; the ledger, not this service, decides whether it is too early or too late.
var scheduled = &paymentKind{
	consentOp: "psc", paymentOp: "psp",
	consentPath: "/domestic-scheduled-payment-consents", paymentPath: "/domestic-scheduled-payments",
	consentNoun: "scheduled payment consent", paymentNoun: "domestic scheduled payment",
	paymentKey: "payment-initiation POST /domestic-scheduled-payments",
	consentRequest: func(body []byte) ([]byte, error) {
		var req paymentinitiation.OBWriteDomesticScheduledConsent4
		if err := decode(body, &req); err != nil {
			return nil, err
		}
		if why := checkScheduled(req); why != "" {
			return nil, badRequest("%s", why)
		}
		return json.Marshal(req)
	},
	paymentRequest: paymentRequest(func(req *paymentinitiation.OBWriteDomesticScheduled2) string { return req.Data.ConsentId }),
	order: func(request []byte) (*ledgerv1.SubmitPaymentRequest, error) {
		var req paymentinitiation.OBWriteDomesticScheduledConsent4
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		in := req.Data.Initiation
		endToEnd := ""
		if in.EndToEndIdentification != nil {
			endToEnd = *in.EndToEndIdentification
		}
		return &ledgerv1.SubmitPaymentRequest{Type: "domestic-scheduled",
			Amount:       &ledgerv1.Money{Amount: in.InstructedAmount.Amount, Currency: in.InstructedAmount.Currency},
			CreditorName: in.CreditorAccount.Name, CreditorSchemeName: in.CreditorAccount.SchemeName,
			CreditorIdentification: in.CreditorAccount.Identification, EndToEndId: endToEnd,
			Reference:            reference(in.RemittanceInformation),
			RequestedExecutionAt: in.RequestedExecutionDateTime.UTC().Format(timeLayout)}, nil
	},
	consentAnswer: func(c store.Consent, code, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticScheduledConsentResponse5
		if err := json.Unmarshal(c.Request, &out); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
		}
		out.Data.ConsentId = c.ID
		out.Data.CreationDateTime = c.CreatedAt
		out.Data.Status = paymentinitiation.OBWriteDomesticScheduledConsentResponse5DataStatus(code)
		out.Data.StatusUpdateDateTime = c.StateAt
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
	paymentAnswer: func(pay store.Payment, initiation json.RawMessage, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticScheduledResponse5
		if err := json.Unmarshal(initiation, &out.Data.Initiation); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", pay.ConsentID, err)
		}
		code, ok := scheduledCodes[pay.Status]
		if !ok {
			return nil, fmt.Errorf("api: payment %s has the status %q", pay.ID, pay.Status)
		}
		out.Data.ConsentId = pay.ConsentID
		out.Data.DomesticScheduledPaymentId = pay.ID
		out.Data.CreationDateTime = pay.CreatedAt
		out.Data.Status = code
		out.Data.StatusUpdateDateTime = pay.StatusAt
		out.Data.StatusReason = statusReason(pay)
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
}

// scheduledCodes maps the status of a payment of the store to its code in the answer about a
// domestic scheduled payment.
var scheduledCodes = map[string]paymentinitiation.OBWriteDomesticScheduledResponse5DataStatus{
	store.PaymentPending:  paymentinitiation.OBWriteDomesticScheduledResponse5DataStatusPDNG,
	store.PaymentAccepted: paymentinitiation.OBWriteDomesticScheduledResponse5DataStatusACSP,
	store.PaymentSettled:  paymentinitiation.OBWriteDomesticScheduledResponse5DataStatusACSC,
	store.PaymentRejected: paymentinitiation.OBWriteDomesticScheduledResponse5DataStatusRJCT,
}

// checkScheduled returns why a scheduled payment consent request is refused, or "". The
// EndToEndIdentification of a scheduled payment is optional; when it is given it is checked as
// the domestic one is.
func checkScheduled(req paymentinitiation.OBWriteDomesticScheduledConsent4) string {
	in := req.Data.Initiation
	switch {
	case req.Data.Permission != paymentinitiation.OBWriteDomesticScheduledConsent4DataPermissionCreate:
		return fmt.Sprintf("Data.Permission %q is not Create", req.Data.Permission)
	case in.RequestedExecutionDateTime.IsZero():
		return "Data.Initiation.RequestedExecutionDateTime is missing"
	}
	return checkInitiation(in.InstructionIdentification, in.EndToEndIdentification, in.InstructedAmount.Amount,
		in.InstructedAmount.Currency, in.CreditorAccount.SchemeName, in.CreditorAccount.Identification, in.CreditorAccount.Name)
}

// CreateDomesticScheduledPaymentConsents creates a scheduled payment consent once for each
// idempotency key.
func (p *payments) CreateDomesticScheduledPaymentConsents(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticScheduledPaymentConsentsParams) {
	p.postConsent(w, r, scheduled, params.XIdempotencyKey, params.XJwsSignature)
}

// GetDomesticScheduledPaymentConsentsConsentId answers a scheduled payment consent of the client.
func (p *payments) GetDomesticScheduledPaymentConsentsConsentId(w http.ResponseWriter, r *http.Request, consentID string, _ paymentinitiation.GetDomesticScheduledPaymentConsentsConsentIdParams) {
	p.getConsent(w, r, scheduled, consentID)
}

// CreateDomesticScheduledPayments hands the scheduled payment of an authorised consent to the
// ledger once for each idempotency key, and consumes the consent.
func (p *payments) CreateDomesticScheduledPayments(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticScheduledPaymentsParams) {
	p.postPayment(w, r, scheduled, params.XIdempotencyKey, params.XJwsSignature)
}

// GetDomesticScheduledPaymentsDomesticScheduledPaymentId answers a scheduled payment of the client.
func (p *payments) GetDomesticScheduledPaymentsDomesticScheduledPaymentId(w http.ResponseWriter, r *http.Request, paymentID string, _ paymentinitiation.GetDomesticScheduledPaymentsDomesticScheduledPaymentIdParams) {
	p.getPayment(w, r, scheduled, paymentID)
}

// GetDomesticScheduledPaymentsDomesticScheduledPaymentIdPaymentDetails answers the status of a
// scheduled payment of the client.
func (p *payments) GetDomesticScheduledPaymentsDomesticScheduledPaymentIdPaymentDetails(w http.ResponseWriter, r *http.Request, paymentID string, _ paymentinitiation.GetDomesticScheduledPaymentsDomesticScheduledPaymentIdPaymentDetailsParams) {
	p.paymentDetails(w, r, scheduled, paymentID)
}
