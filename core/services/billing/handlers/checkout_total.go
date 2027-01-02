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

// refuseUsageInAnotherCurrency answers 409 with the code credit-currency to a
// grow order whose offer is not in store.CreditCurrency, and reports whether it
// did: the usage beyond the package is invoiced later and taken from the credit
// by the engine, which settles invoices in that currency only.
//
// Checkout calls it after refuseAnotherTotal and, like that one, before
// anything is written. Whether credit in the right currency pays the order
// itself is judged in store.CreditOnlyCheckout.
func refuseUsageInAnotherCurrency(w http.ResponseWriter, quote *QuoteResponse) bool {
	if quote.OverageMode != store.OverageModeGrow || moneyOf(0, quote.Currency) == moneyOf(0, store.CreditCurrency) {
		return false
	}
	answerAnotherCurrency(w, quote, store.CreditCurrency, fmt.Sprintf(
		"Usage beyond the package is paid from credit in %s, and this offer is priced in %s. Nothing was ordered or paid. Order the package without growth.",
		store.CreditCurrency, quote.Currency))
	return true
}

// answerAnotherCurrency answers that credit in currency does not pay the quote.
// Nothing was written, and the key of the request stays free.
func answerAnotherCurrency(w http.ResponseWriter, quote *QuoteResponse, currency, msg string) {
	slog.Info("checkout: refused, the credit is in another currency than the offer",
		"total_baisa", quote.AmountBaisa, "currency", quote.Currency, "credit_currency", currency)
	respond.JSON(w, http.StatusConflict, map[string]any{
		"error": msg, "code": "credit-currency", "credit_currency": currency, "quote": quote,
	})
}

// wrongCurrencyMessage is the sentence for what the store refused.
func wrongCurrencyMessage(quote *QuoteResponse, e *store.CreditCurrencyError) string {
	held := "your credit is in " + e.Currency
	if e.Voucher {
		held = "this voucher gives credit in " + e.Currency
	}
	return fmt.Sprintf("This offer is priced in %s and %s. Credit pays only for an offer in its own currency. Nothing was ordered or paid.",
		quote.Currency, held)
}
