package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/fingate/internal/sandbox"
)

// standingInitiation is a standing order of twelve payments: first amount, then 5.00 each day at
// ten, and 7.00 last. It gives the point in time without a count per period, as the documents say
// the two are not used together.
func standingInitiation(amount string) string {
	return `{"FirstPaymentAmount":{"Amount":"` + amount + `","Currency":"GBP"},` +
		`"RecurringPaymentAmount":{"Amount":"5.00","Currency":"GBP"},` +
		`"FinalPaymentAmount":{"Amount":"7.00","Currency":"GBP"},"NumberOfPayments":"12",` +
		`"MandateRelatedInformation":{"Frequency":{"Type":"EvryDay","PointInTime":"10"},` +
		`"FirstPaymentDateTime":"2027-01-01T10:00:00Z","RecurringPaymentDateTime":"2027-01-02T10:00:00Z",` +
		`"FinalPaymentDateTime":"2027-12-01T10:00:00Z"},` + recurringCreditor + `}`
}

// minimalStanding is a standing order with only what the documents require: no count per period,
// point in time, number of payments, recurring or final amount, mandate time or reference.
const minimalStanding = `{"FirstPaymentAmount":{"Amount":"10.00","Currency":"GBP"},"MandateRelatedInformation":{"Frequency":{"Type":"EvryDay"}},` +
	`"CreditorAccount":{"SchemeName":"UK.OBIE.SortCodeAccountNumber","Identification":"08080021325698","Name":"ACME Inc"}}`

func TestStandingOrderConsentIsChecked(t *testing.T) {
	f := newPIS(t, sandbox.New())
	good := recurringConsent(standingInitiation("10.00"))
	for name, c := range map[string][3]string{
		"permission":          {`"Permission":"Create"`, `"Permission":"Update"`, `Data.Permission "Update" is not Create`},
		"frequency type":      {`"Type":"EvryDay"`, `"Type":5`, `Frequency.Type is not a frequency: `},
		"unknown frequency":   {`"Type":"EvryDay"`, `"Type":"Sometimes"`, `Type "Sometimes" is not a frequency`},
		"count per period":    {`"PointInTime":"10"`, `"CountPerPeriod":0`, `CountPerPeriod 0 is not a count`},
		"point in time":       {`"PointInTime":"10"`, `"PointInTime":"1"`, `PointInTime "1" is not two digits`},
		"point in time long":  {`"PointInTime":"10"`, `"PointInTime":"100"`, `PointInTime "100" is not two digits`},
		"number":              {`"NumberOfPayments":"12"`, `"NumberOfPayments":"0"`, `NumberOfPayments "0" is not a number of payments`},
		"number too long":     {`"NumberOfPayments":"12"`, `"NumberOfPayments":"1234567890"`, `NumberOfPayments "1234567890" is not a number of payments`},
		"number leading zero": {`"NumberOfPayments":"12"`, `"NumberOfPayments":"012"`, `NumberOfPayments "012" is not a number of payments`},
		"number not digits":   {`"NumberOfPayments":"12"`, `"NumberOfPayments":"12x"`, `NumberOfPayments "12x" is not a number of payments`},
		"first amount":        {`"FirstPaymentAmount":{"Amount":"10.00"`, `"FirstPaymentAmount":{"Amount":"ten"`, `FirstPaymentAmount.Amount "ten" is not an amount`},
		"recurring amount":    {`"RecurringPaymentAmount":{"Amount":"5.00"`, `"RecurringPaymentAmount":{"Amount":"five"`, `RecurringPaymentAmount.Amount "five" is not an amount`},
		"recurring currency": {`"RecurringPaymentAmount":{"Amount":"5.00","Currency":"GBP"`, `"RecurringPaymentAmount":{"Amount":"5.00","Currency":"EUR"`,
			`RecurringPaymentAmount.Currency "EUR" is not "GBP", the currency of the first payment`},
		"final amount": {`"FinalPaymentAmount":{"Amount":"7.00"`, `"FinalPaymentAmount":{"Amount":"seven"`, `FinalPaymentAmount.Amount "seven" is not an amount`},
		"final currency": {`"FinalPaymentAmount":{"Amount":"7.00","Currency":"GBP"`, `"FinalPaymentAmount":{"Amount":"7.00","Currency":"EUR"`,
			`FinalPaymentAmount.Currency "EUR" is not "GBP", the currency of the first payment`},
		"creditor": {`"Name":"ACME Inc"`, `"Name":""`, `CreditorAccount.Name must have 1 to 350 characters`},
	} {
		refusedConsent(t, f, standing, name, good, c)
	}
	sameStatus(t, f.pis(t, "POST", standing.consentPath, clientToken(t, f), "key-good", good), http.StatusCreated)
	// Each field the documents leave optional may be left out, every one at once too.
	sameStatus(t, f.pis(t, "POST", standing.consentPath, clientToken(t, f), "key-minimal", recurringConsent(minimalStanding)), http.StatusCreated)
}

// refusedConsent sends good with c[0] replaced by c[1], and fails unless it is a signed 400 whose
// message holds c[2] and no consent is kept under its key.
func refusedConsent(t *testing.T, f *fixture, k *paymentKind, name, good string, c [3]string) {
	t.Helper()
	body := strings.Replace(good, c[0], c[1], 1)
	if body == good {
		t.Fatalf("%s: %q is not in the good body", name, c[0])
	}
	w := f.pis(t, "POST", k.consentPath, clientToken(t, f), "key-"+name, body)
	sameStatus(t, w, http.StatusBadRequest)
	bankSigned(t, f, w)
	if m := errorMessage(t, w); !strings.Contains(m, c[2]) {
		t.Fatalf("%s: the refusal says %q, want %q", name, m, c[2])
	}
	if _, found, err := f.store.Key(context.Background(), clientID, k.consentOp, "key-"+name); err != nil || found {
		t.Fatalf("%s: the refused consent left a key record (found %v, %v)", name, found, err)
	}
}
