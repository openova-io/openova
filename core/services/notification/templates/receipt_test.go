package templates

import (
	"strings"
	"testing"
)

// The receipt prints the currency's code and the amount with the decimals of
// the currency. An amount is never rounded to them.
func TestPaymentReceivedEmail_TheAmount(t *testing.T) {
	for _, c := range []struct {
		thousandths int64
		currency    string
		want        string
	}{
		{13990, "OMR", "OMR 13.990"},
		{5, "OMR", "OMR 0.005"},
		{0, "OMR", "OMR 0.000"},
		{13990, "USD", "USD 13.99"},
		{13995, "USD", "USD 13.995"},
		{9000, "EUR", "EUR 9.00"},
		{999990, "USD", "USD 999.99"},
		{5000000, "OMR", "OMR 5,000.000"},
		{1234567890, "USD", "USD 1,234,567.89"},
	} {
		body := PaymentReceivedEmail("Acme", c.thousandths, c.currency)
		if !strings.Contains(body, ">"+c.want+"</td>") || strings.Contains(body, "$") {
			t.Errorf("%d thousandths of %s: the receipt does not say %q:\n%s", c.thousandths, c.currency, c.want, body)
		}
	}
}
