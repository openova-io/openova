package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/gen/paymentinitiation"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// standing is the kind of the domestic standing orders: payments the ledger makes again and
// again, as the Recurrence of its order describes them. The ledger keeps the order; this service
// passes the frequency and the amounts of the consent through as they are written, and its times
// in UTC cut to whole seconds.
var standing = &paymentKind{
	consentOp: "poc", paymentOp: "pop",
	consentPath: "/domestic-standing-order-consents", paymentPath: "/domestic-standing-orders",
	consentNoun: "standing order consent", paymentNoun: "domestic standing order",
	paymentKey: "payment-initiation POST /domestic-standing-orders",
	consentRequest: func(body []byte) ([]byte, error) {
		var req paymentinitiation.OBWriteDomesticStandingOrderConsent5
		if err := decode(body, &req); err != nil {
			return nil, err
		}
		if why := checkStanding(req); why != "" {
			return nil, badRequest("%s", why)
		}
		return json.Marshal(req)
	},
	paymentRequest: paymentRequest(func(req *paymentinitiation.OBWriteDomesticStandingOrder3) string { return req.Data.ConsentId }),
	order: func(request []byte) (*ledgerv1.SubmitPaymentRequest, error) {
		var req paymentinitiation.OBWriteDomesticStandingOrderConsent5
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		in := req.Data.Initiation
		mandate := in.MandateRelatedInformation
		frequency, err := mandate.Frequency.Type.AsFrequency1()
		if err != nil {
			return nil, err
		}
		first := &ledgerv1.Money{Amount: in.FirstPaymentAmount.Amount, Currency: in.FirstPaymentAmount.Currency}
		rec := &ledgerv1.Recurrence{Frequency: frequency, FirstAmount: first,
			FirstPaymentAt: instant(mandate.FirstPaymentDateTime), RecurringPaymentAt: instant(mandate.RecurringPaymentDateTime),
			FinalPaymentAt: instant(mandate.FinalPaymentDateTime)}
		if n := mandate.Frequency.CountPerPeriod; n != nil {
			rec.CountPerPeriod = *n
		}
		if at := mandate.Frequency.PointInTime; at != nil {
			rec.PointInTime = *at
		}
		if n := in.NumberOfPayments; n != nil {
			rec.NumberOfPayments = digits(*n)
		}
		if f := in.FinalPaymentAmount; f != nil {
			rec.FinalAmount = &ledgerv1.Money{Amount: f.Amount, Currency: f.Currency}
		}
		// The amount of the order is the recurring amount; an order without one pays the first
		// amount each time.
		amount := first
		if a := in.RecurringPaymentAmount; a != nil {
			amount = &ledgerv1.Money{Amount: a.Amount, Currency: a.Currency}
		}
		return &ledgerv1.SubmitPaymentRequest{Type: "domestic-standing-order", Amount: amount,
			CreditorName: in.CreditorAccount.Name, CreditorSchemeName: in.CreditorAccount.SchemeName,
			CreditorIdentification: in.CreditorAccount.Identification,
			Reference:              reference(in.RemittanceInformation), Recurrence: rec}, nil
	},
	consentAnswer: func(c store.Consent, code, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticStandingOrderConsentResponse6
		if err := json.Unmarshal(c.Request, &out); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", c.ID, err)
		}
		out.Data.ConsentId = c.ID
		out.Data.CreationDateTime = c.CreatedAt
		out.Data.Status = paymentinitiation.OBWriteDomesticStandingOrderConsentResponse6DataStatus(code)
		out.Data.StatusUpdateDateTime = c.StateAt
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
	paymentAnswer: func(pay store.Payment, initiation json.RawMessage, self string) (any, error) {
		var out paymentinitiation.OBWriteDomesticStandingOrderResponse6
		if err := json.Unmarshal(initiation, &out.Data.Initiation); err != nil {
			return nil, fmt.Errorf("api: stored consent %s: %w", pay.ConsentID, err)
		}
		code, ok := standingCodes[pay.Status]
		if !ok {
			return nil, fmt.Errorf("api: payment %s has the status %q", pay.ID, pay.Status)
		}
		out.Data.ConsentId = pay.ConsentID
		out.Data.DomesticStandingOrderId = pay.ID
		out.Data.CreationDateTime = pay.CreatedAt
		out.Data.Status = code
		out.Data.StatusUpdateDateTime = pay.StatusAt
		out.Data.StatusReason = statusReason(pay)
		out.Links = &paymentinitiation.Links{Self: self}
		out.Meta = &paymentinitiation.Meta{}
		return out, nil
	},
}

// standingCodes maps the status of a payment of the store to its code in the answer about a
// domestic standing order: the ledger holds an order it accepted until its payments are made.
var standingCodes = map[string]paymentinitiation.OBWriteDomesticStandingOrderResponse6DataStatus{
	store.PaymentPending:  paymentinitiation.OBWriteDomesticStandingOrderResponse6DataStatusPDNG,
	store.PaymentAccepted: paymentinitiation.OBWriteDomesticStandingOrderResponse6DataStatusACTC,
	store.PaymentSettled:  paymentinitiation.OBWriteDomesticStandingOrderResponse6DataStatusINCO,
	store.PaymentRejected: paymentinitiation.OBWriteDomesticStandingOrderResponse6DataStatusRJCT,
}

var (
	// frequency1RE is the pattern of the documents' Frequency1, the frequency written as text.
	frequency1RE  = regexp.MustCompile(`^(NotKnown)$|^(EvryDay)$|^(EvryWorkgDay)$|^(IntrvlDay:((0[2-9])|([1-2][0-9])|3[0-1]))$|^(IntrvlWkDay:0[1-9]:0[1-7])$|^(WkInMnthDay:0[1-5]:0[1-7])$|^(IntrvlMnthDay:(0[1-6]|12|24):(-0[1-5]|0[1-9]|[12][0-9]|3[01]))$|^(QtrDay:(ENGLISH|SCOTTISH|RECEIVED))$`)
	pointInTimeRE = regexp.MustCompile(`^[0-9]{2}$`)
	// numberRE is a NumberOfPayments the ledger's 32-bit count holds: at most nine digits, and
	// not zero, which the ledger reads as a number not given.
	numberRE = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
)

// checkStanding returns why a standing order consent request is refused, or "". Every amount is
// checked as the text the request holds, and the amounts of one order are in one currency.
func checkStanding(req paymentinitiation.OBWriteDomesticStandingOrderConsent5) string {
	in := req.Data.Initiation
	frequency := in.MandateRelatedInformation.Frequency
	f, err := frequency.Type.AsFrequency1()
	switch {
	case req.Data.Permission != paymentinitiation.OBWriteDomesticStandingOrderConsent5DataPermissionCreate:
		return fmt.Sprintf("Data.Permission %q is not Create", req.Data.Permission)
	case err != nil:
		return fmt.Sprintf("Data.Initiation.MandateRelatedInformation.Frequency.Type is not a frequency: %v", err)
	case !paymentinitiation.OBFrequency6Code(f).Valid() && !frequency1RE.MatchString(f):
		return fmt.Sprintf("Data.Initiation.MandateRelatedInformation.Frequency.Type %q is not a frequency", f)
	case frequency.CountPerPeriod != nil && *frequency.CountPerPeriod < 1:
		return fmt.Sprintf("Data.Initiation.MandateRelatedInformation.Frequency.CountPerPeriod %d is not a count", *frequency.CountPerPeriod)
	case frequency.PointInTime != nil && !pointInTimeRE.MatchString(*frequency.PointInTime):
		return fmt.Sprintf("Data.Initiation.MandateRelatedInformation.Frequency.PointInTime %q is not two digits", *frequency.PointInTime)
	case in.NumberOfPayments != nil && !numberRE.MatchString(*in.NumberOfPayments):
		return fmt.Sprintf("Data.Initiation.NumberOfPayments %q is not a number of payments", *in.NumberOfPayments)
	}
	currency := in.FirstPaymentAmount.Currency
	if why := checkMoney("Data.Initiation.FirstPaymentAmount", in.FirstPaymentAmount.Amount, currency); why != "" {
		return why
	}
	if a := in.RecurringPaymentAmount; a != nil {
		if why := sameMoney("Data.Initiation.RecurringPaymentAmount", a.Amount, a.Currency, currency); why != "" {
			return why
		}
	}
	if a := in.FinalPaymentAmount; a != nil {
		if why := sameMoney("Data.Initiation.FinalPaymentAmount", a.Amount, a.Currency, currency); why != "" {
			return why
		}
	}
	return checkCreditor(in.CreditorAccount.SchemeName, in.CreditorAccount.Identification, in.CreditorAccount.Name)
}

// sameMoney returns why an amount of an order is refused, or "": as checkMoney does, and when its
// currency is not the currency of the first payment.
func sameMoney(field, amount, currency, first string) string {
	if why := checkMoney(field, amount, currency); why != "" {
		return why
	}
	if currency != first {
		return fmt.Sprintf("%s.Currency %q is not %q, the currency of the first payment", field, currency, first)
	}
	return ""
}

// instant is a time of the documents as the ledger takes it, or "" for a time not given.
func instant(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

// digits reads a NumberOfPayments that numberRE matched.
func digits(s string) int32 {
	var n int32
	for _, d := range s {
		n = n*10 + d - '0'
	}
	return n
}

// CreateDomesticStandingOrderConsents creates a standing order consent once for each idempotency
// key.
func (p *payments) CreateDomesticStandingOrderConsents(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticStandingOrderConsentsParams) {
	p.postConsent(w, r, standing, params.XIdempotencyKey, params.XJwsSignature)
}

// GetDomesticStandingOrderConsentsConsentId answers a standing order consent of the client.
func (p *payments) GetDomesticStandingOrderConsentsConsentId(w http.ResponseWriter, r *http.Request, consentID string, _ paymentinitiation.GetDomesticStandingOrderConsentsConsentIdParams) {
	p.getConsent(w, r, standing, consentID)
}

// CreateDomesticStandingOrders hands the standing order of an authorised consent to the ledger
// once for each idempotency key, and consumes the consent.
func (p *payments) CreateDomesticStandingOrders(w http.ResponseWriter, r *http.Request, params paymentinitiation.CreateDomesticStandingOrdersParams) {
	p.postPayment(w, r, standing, params.XIdempotencyKey, params.XJwsSignature)
}

// GetDomesticStandingOrdersDomesticStandingOrderId answers a standing order of the client.
func (p *payments) GetDomesticStandingOrdersDomesticStandingOrderId(w http.ResponseWriter, r *http.Request, orderID string, _ paymentinitiation.GetDomesticStandingOrdersDomesticStandingOrderIdParams) {
	p.getPayment(w, r, standing, orderID)
}

// GetDomesticStandingOrdersDomesticStandingOrderIdPaymentDetails answers the status of a standing
// order of the client.
func (p *payments) GetDomesticStandingOrdersDomesticStandingOrderIdPaymentDetails(w http.ResponseWriter, r *http.Request, orderID string, _ paymentinitiation.GetDomesticStandingOrdersDomesticStandingOrderIdPaymentDetailsParams) {
	p.paymentDetails(w, r, standing, orderID)
}
