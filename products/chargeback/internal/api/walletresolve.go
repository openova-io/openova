package api

import (
	"net/http"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// resolveWalletAttempt — POST /statements/{id}/wallet-attempt/resolve. The
// one way out of a wallet attempt in mismatch (billing may or may not have
// taken the amount, and the engine cannot tell): a sovereign-admin who has
// read billing's ledger decides.
//   - book: billing holds the debit under ledger_row; the attempt's amount is
//     booked under that row as ONE wallet payment, and the hold ends. A row
//     already booked as a wallet payment (or carried by another payment) is
//     refused and nothing is written.
//   - release: billing took nothing; the attempt becomes released, nothing is
//     booked, and the hold ends.
//
// Both need a reason. An attempt in any state but mismatch is refused (409).
// Billing offers no read by ledger row or request id, so nothing here is
// checked against billing: the sovereign-admin's word and reason are what
// the trail keeps.
//
// Its form is recordPayment's (POST /payments): the same role check,
// requireSovereign with BillingCollect, the same decode and writeErr. Its
// trail is the same audit log, written by the store INSIDE the transaction
// that changes the attempt (statement.settlement.released or
// statement.settlement.resolved: who, when, why and the attempt's request id,
// amount, currency, asks and mismatch sentence), so the record and the change
// cannot part.
func (h *Handler) resolveWalletAttempt(w http.ResponseWriter, r *http.Request) {
	s, ok := h.requireSovereign(w, r, access.BillingCollect)
	if !ok {
		return
	}
	var in struct {
		Outcome   string `json:"outcome"`
		LedgerRow string `json:"ledger_row"`
		Reason    string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	a, b, err := h.Store.ResolveWalletMismatch(r.Context(), r.PathValue("id"), store.WalletResolution{
		Outcome: in.Outcome, LedgerRow: in.LedgerRow, Reason: in.Reason, Actor: s.Email,
	})
	if err != nil {
		storeErr(w, err)
		return
	}
	out := map[string]any{"attempt": a}
	if b.Booked || b.Payment.ID != 0 {
		out["statement"], out["payment"] = b.Statement, b.Payment
		h.afterAccountChange(r, a.CustomerID, nil)
	}
	writeJSON(w, http.StatusOK, out)
}
