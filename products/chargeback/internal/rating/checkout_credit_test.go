package rating

import (
	"math/big"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, err := parseRat(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// creditsOf runs CheckoutCredits for one period: credited is what the
// statements before it credited.
func creditsOf(t *testing.T, in CommitmentInput, later []store.SourcePayment, credited string, lines []store.RatedLine) []store.RatedLine {
	t.Helper()
	got, err := CheckoutCredits(CheckoutCreditInput{
		SourceID: "src", Currency: "OMR", Credited: rat(t, credited), AddonSKUs: map[string]bool{"addon.backup": true},
		Payments: checkoutPayments(in, !in.FirstPeriod, later),
	}, lines)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func bill(sku, amount string) store.RatedLine {
	sid := "src"
	return store.RatedLine{SourceID: &sid, SKU: sku, Amount: store.Decimal(amount)}
}

// M is paid in advance; on 5 November the Organization adds the backup add-on
// and the checkout collects 5.990, the plan and the add-on. The add-on is
// billed in arrears, 1.300000 for the hours it ran: the credit covers it too,
// and the last 0.200 waits for the next statement.
func TestCheckoutCreditCoversTheAddonsAndCarriesTheRest(t *testing.T) {
	in := commitIn(day(2026, 11, 1), span("m", day(2026, 11, 1), day(2026, 12, 1)))
	later := []store.SourcePayment{{Amount: "5.990", RecordedAt: day(2026, 11, 5)}}
	other := "other"
	lines := []store.RatedLine{
		bill("plan.m", "4.490000"), bill("addon.backup", "1.300000"),
		bill(store.SKUVCPU, "3.000000"), // usage above the package: never covered
		{SourceID: &other, SKU: "plan.m", Amount: "4.490000"}, {SKU: "plan.m", Amount: "4.490000"},
	}
	checkLines(t, creditsOf(t, in, later, "0", lines), []wantLine{
		{CheckoutCreditSKU, "1", "period", "-5.79000000", "-5.790000", "", "", "Paid at checkout — 5.990 OMR for the M package, 5.790 credited here, 0.200 carried to the next statement"},
	})
	in = commitIn(day(2026, 12, 1), span("m", day(2026, 12, 1), day(2027, 1, 1)))
	checkLines(t, creditsOf(t, in, later, "5.790", lines), []wantLine{
		{CheckoutCreditSKU, "1", "period", "-0.20000000", "-0.200000", "", "", "Paid at checkout — 0.200 OMR carried from an earlier period, credited"},
	})
	if got := creditsOf(t, in, later, "5.990", lines); len(got) != 0 {
		t.Fatalf("credited more than was paid: %+v", got)
	}
}

// Whatever the orders of a month collect, over the statements every amount is
// credited once and whole: nothing dropped, nothing twice.
func TestCheckoutCreditsAddUpToWhatWasPaid(t *testing.T) {
	first := store.Decimal("4.490")
	for name, c := range map[string]struct {
		first *store.Decimal
		later []store.SourcePayment
		paid  string
	}{
		"plan and add-on ordered on a paid month":  {&first, []store.SourcePayment{{Amount: "5.990", RecordedAt: day(2026, 10, 12)}}, "10.480000"},
		"two changes in one month":                 {nil, []store.SourcePayment{{Amount: "5.990", RecordedAt: day(2026, 10, 12)}, {Amount: "4.490", RecordedAt: day(2026, 10, 20)}}, "10.480000"},
		"changes in two months":                    {&first, []store.SourcePayment{{Amount: "9.000", RecordedAt: day(2026, 10, 12)}, {Amount: "1.000", RecordedAt: day(2026, 12, 2)}}, "14.490000"},
		"a second order in the month of the first": {&first, []store.SourcePayment{{Amount: "1.000", RecordedAt: day(2026, 10, 20)}, {Amount: "9.000", RecordedAt: day(2026, 10, 25)}}, "14.490000"},
	} {
		credited := new(big.Rat)
		for m := 0; m < 8; m++ {
			from := day(2026, 10+time.Month(m), 1)
			in := commitIn(from, span("m", from, from.AddDate(0, 1, 0)))
			in.FirstPeriod = m == 0
			in.Source.PrepaidAmount = c.first
			if m > 0 {
				in.Prepaid = &store.PrepaidPeriod{PlanSlug: "m", Amount: "4.490000"}
			}
			var known []store.SourcePayment
			for _, p := range c.later {
				if p.RecordedAt.Before(in.To) {
					known = append(known, p)
				}
			}
			lines, _, err := Commitment(in)
			if err != nil {
				t.Fatal(err)
			}
			sum := new(big.Rat)
			for _, l := range append(lines, creditsOf(t, in, known, credited.FloatString(6), lines)...) {
				a := rat(t, string(l.Amount))
				sum.Add(sum, a)
				if l.SKU == CheckoutCreditSKU {
					credited.Sub(credited, a)
				}
			}
			if sum.Sign() < 0 {
				t.Fatalf("%s: the statement of %s is %s", name, from.Format("2006-01"), sum.FloatString(6))
			}
		}
		if credited.FloatString(6) != c.paid {
			t.Fatalf("%s: paid %s, credited %s", name, c.paid, credited.FloatString(6))
		}
	}
}
