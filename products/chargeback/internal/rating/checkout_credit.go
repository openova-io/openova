package rating

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// THE CHECKOUTS' CREDITS (DESIGN.md §22.11). A checkout collects the plan and
// its add-ons for one month before anything ran; the statements bill the same
// plan and the same add-ons. So every amount a checkout collected comes back
// as a credit, WHOLE:
//
//   - it covers the package lines and the add-on lines of the Source, never
//     the usage above the package or any other usage;
//   - what one statement has no lines for is carried to the next one, until
//     the payment is used up. Nothing is dropped;
//   - payments are used up in the order they were made. What the statements
//     before this one credited is read off those statements, so rating a
//     period again gives the same credits.

// CheckoutCreditInput is what the credits of one Source in one period are
// computed from. The caller loads it; CheckoutCredits is pure.
type CheckoutCreditInput struct {
	SourceID string
	// Payments are all amounts checkouts collected for the Source up to the
	// end of the period, oldest first.
	Payments []CheckoutPayment
	// Credited is the sum the statements of earlier periods credited.
	Credited *big.Rat
	// AddonSKUs names the add-on lines of the Source.
	AddonSKUs map[string]bool
	// Currency is the book's, named on the credit.
	Currency string
}

// CheckoutPayment is what one checkout collected.
type CheckoutPayment struct {
	Amount store.Decimal
	// PlanSlug is the package it was collected for, as far as the period
	// shows it.
	PlanSlug string
	// Earlier is true when the payment was made before the period.
	Earlier bool
}

// checkoutPayments lists what the checkouts of one Source collected, oldest
// first. The first order's amount counts when this is the Source's first
// period, or when its first statement credited a checkout: a Source that was
// rated before the prepaid model is not credited for it later.
func checkoutPayments(in CommitmentInput, firstCredited bool, later []store.SourcePayment) []CheckoutPayment {
	first, last := "", ""
	if n := len(in.Timeline); n > 0 {
		first, last = in.Timeline[0].Slug, in.Timeline[n-1].Slug
	}
	var out []CheckoutPayment
	if in.Source.PrepaidAmount != nil && (in.FirstPeriod || firstCredited) {
		out = append(out, CheckoutPayment{Amount: *in.Source.PrepaidAmount, PlanSlug: first, Earlier: !in.FirstPeriod})
	}
	for _, p := range later {
		out = append(out, CheckoutPayment{Amount: p.Amount, PlanSlug: last, Earlier: p.RecordedAt.Before(in.From)})
	}
	return out
}

// CheckoutCredits returns the credit lines for the Source's rated lines.
func CheckoutCredits(in CheckoutCreditInput, lines []store.RatedLine) ([]store.RatedLine, error) {
	left := new(big.Rat)
	for _, l := range lines {
		covered := strings.HasPrefix(l.SKU, store.PlanSKUPrefix) || in.AddonSKUs[l.SKU]
		if l.SourceID == nil || *l.SourceID != in.SourceID || !covered {
			continue
		}
		a, err := parseRat(string(l.Amount))
		if err != nil {
			return nil, fmt.Errorf("line %s: %w", l.SKU, err)
		}
		left.Add(left, a)
	}
	used := new(big.Rat)
	if in.Credited != nil {
		used.Set(in.Credited)
	}
	sid := in.SourceID
	var out []store.RatedLine
	for _, p := range in.Payments {
		paid, err := parseRat(string(p.Amount))
		if err != nil {
			return nil, fmt.Errorf("prepaid amount: %w", err)
		}
		before := minRat(paid, used)
		used.Sub(used, before)
		open := new(big.Rat).Sub(paid, before)
		credit := minRat(open, left)
		if credit.Sign() <= 0 {
			continue
		}
		left.Sub(left, credit)
		neg := new(big.Rat).Neg(credit)
		out = append(out, store.RatedLine{
			SourceID: &sid, SKU: CheckoutCreditSKU, Quantity: "1", Unit: IncludedUnit,
			UnitPrice: store.Decimal(roundRat(neg, 8)), Amount: store.Decimal(roundRat(neg, 6)),
			Description: creditText(p, open, credit, before.Sign() > 0, in.Currency),
		})
	}
	return out, nil
}

// creditText says what was paid, and, when a payment spreads over several
// statements, what came from an earlier one and what goes to the next.
func creditText(p CheckoutPayment, open, credit *big.Rat, begun bool, currency string) string {
	what := fmt.Sprintf("Paid at checkout — %s %s", roundRat(open, 3), currency)
	switch {
	case p.Earlier || begun:
		what += " carried from an earlier period"
	case p.PlanSlug != "":
		what += fmt.Sprintf(" for the %s package", store.PlanName(p.PlanSlug))
	}
	if rest := new(big.Rat).Sub(open, credit); rest.Sign() > 0 {
		return fmt.Sprintf("%s, %s credited here, %s carried to the next statement", what, roundRat(credit, 3), roundRat(rest, 3))
	}
	return what + ", credited"
}
