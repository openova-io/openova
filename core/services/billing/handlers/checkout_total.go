package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// money is an amount with its currency: neither says anything alone, so two
// are compared only as one value. minor counts thousandths of the unit, as the
// *_baisa fields do.
type money struct {
	minor    int64
	currency string
}

// moneyOf reads a currency code in whatever case it was written.
func moneyOf(minor int64, currency string) money {
	return money{minor: minor, currency: strings.ToUpper(strings.TrimSpace(currency))}
}

// refuseAnotherTotal answers 409 when the price the customer agreed to is not
// the price of the order as billing works it out now, and reports whether it
// did. The offer can change between the quote on the page and the order. What
// the request expects is only compared, never charged: billing's own price is
// the one that counts. The answer carries the current quote under "quote", so
// the page can show it and ask again.
//
// Checkout calls it after its look at the key, so a repeat of a paid order gets
// that order's answer also when the price changed since, and before the customer
// row, the voucher and the debit, so nothing is written.
//
//   - code total-required: the request names no total, no currency or, in grow
//     mode, no offer version, as a page loaded before this rule does. What its
//     customer saw is not known, so it is not charged
//   - code total-changed: the total is another amount, or the same number in
//     another currency
//   - code offer-changed: a grow order at the same total from another version of
//     the offer. Its usage is billed later at the offer's rates, which are in no
//     total. A capped order pays its total and nothing else
func refuseAnotherTotal(w http.ResponseWriter, req checkoutRequest, quote *QuoteResponse) bool {
	grows := quote.OverageMode == store.OverageModeGrow
	var code, msg string
	switch {
	case req.ExpectedTotalBaisa == nil,
		strings.TrimSpace(req.ExpectedCurrency) == "",
		grows && req.ExpectedOfferVersion == nil:
		code, msg = "total-required", "this page is out of date and nothing was paid; reload it, check the total and order again"
	case moneyOf(*req.ExpectedTotalBaisa, req.ExpectedCurrency) != moneyOf(quote.AmountBaisa, quote.Currency):
		code, msg = "total-changed", "the total of this order changed; nothing was paid"
	case grows && *req.ExpectedOfferVersion != quote.OfferVersion:
		code, msg = "offer-changed", "the offer of this order changed; nothing was paid"
	default:
		return false
	}
	slog.Info("checkout: refused, not the price the customer was shown", "code", code,
		"total_baisa", quote.AmountBaisa, "currency", quote.Currency, "offer_version", quote.OfferVersion)
	respond.JSON(w, http.StatusConflict, map[string]any{"error": msg, "code": code, "quote": quote})
	return true
}

// refuseAnotherCurrency answers 409 with the code credit-currency when the
// order would be paid from credit that is kept in another currency than the
// quote, and reports whether it did. The ledger counts in one currency and the
// platform holds no exchange rate, so the number of the total is no amount of
// that credit. The answer names the credit's currency beside the quote.
//
// Checkout calls it after refuseAnotherTotal: a total that changed is answered
// first. It too comes after the look at the key and before the customer row, the
// voucher and the debit, so nothing is written and the key stays free.
//
// An order that costs nothing takes no credit and passes, except in grow mode:
// its usage is taken from the same credit later.
func refuseAnotherCurrency(w http.ResponseWriter, quote *QuoteResponse) bool {
	needsCredit := quote.AmountBaisa > 0 || quote.OverageMode == store.OverageModeGrow
	if !needsCredit || moneyOf(quote.AmountBaisa, quote.Currency) == moneyOf(quote.AmountBaisa, store.CreditCurrency) {
		return false
	}
	slog.Info("checkout: refused, the credit is kept in another currency than the offer",
		"total_baisa", quote.AmountBaisa, "currency", quote.Currency, "credit_currency", store.CreditCurrency)
	respond.JSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("this offer is priced in %s and credit is kept in %s, so credit cannot pay it; nothing was ordered or paid",
			quote.Currency, store.CreditCurrency),
		"code": "credit-currency", "credit_currency": store.CreditCurrency, "quote": quote,
	})
	return true
}
