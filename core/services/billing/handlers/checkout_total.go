package handlers

import (
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/respond"
)

// refuseAnotherTotal answers 409 when the total the customer agreed to is not
// the total of the order as billing prices it now, and reports whether it did.
// The offer can change between the quote on the page and the order. The expected
// total is only compared, never charged: billing's own price is the one that
// counts. The answer carries the current quote under "quote", so the page can
// show it and ask again.
//
// Checkout calls it after its look at the key, so a repeat of a paid order gets
// that order's answer also when the price changed since, and before the customer
// row, the voucher and the debit, so nothing is written.
//
//   - code total-changed: the total is another one
//   - code total-required: the request names no total, as a page loaded before
//     this rule does. What its customer saw is not known, so it is not charged
func refuseAnotherTotal(w http.ResponseWriter, expected *int64, quote *QuoteResponse) bool {
	code, msg := "total-changed", "the total of this order changed; nothing was paid"
	switch {
	case expected == nil:
		code, msg = "total-required", "this page is out of date and nothing was paid; reload it, check the total and order again"
	case *expected == quote.AmountBaisa:
		return false
	}
	slog.Info("checkout: refused, not the total the customer was shown", "code", code, "total_baisa", quote.AmountBaisa)
	respond.JSON(w, http.StatusConflict, map[string]any{"error": msg, "code": code, "quote": quote})
	return true
}
