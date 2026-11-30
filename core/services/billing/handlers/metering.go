package handlers

// POST /billing/metering/record — the debit port (ADR-0028 B4, BSS-124).
//
// The engine (bp-chargeback) settles an invoice by debiting the wallet of the
// order that created the Organization. The wallet is found by order_id; a
// debit the balance does not cover is refused whole (409, no partial debit);
// metadata.request_id makes a retry a no-op (200, duplicate true), and a
// request_id another customer's row holds is refused (409 request-id-conflict).
//
// Auth: only the engine. The bearer is its projected ServiceAccount token
// (audience billing-wallet), judged by one TokenReview (tokenreview.go) and
// admitted only when it names the account WALLET_CALLER. No session token is
// accepted on this route, so main.go serves it outside the session JWT check.
//
// The NATS metering consumer (metering_consumer.go) does not use this route;
// it books through Store.RecordUsage.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// DebitRequest is the body of POST /billing/metering/record. Unknown fields
// (customer_id, amount_omr, metadata.tenant_id) are ignored.
type DebitRequest struct {
	// OrderID is orders.id of the order that created the Organization (its
	// spec.commerce.orderID). The wallet debited is that order's customer.
	OrderID string `json:"order_id"`

	// AmountMicroOMR is the debit, less than zero, in millionths of the
	// offer's currency.
	AmountMicroOMR int64 `json:"amount_micro_omr"`

	// Reason is the ledger reason; the engine sends "usage:chargeback:<YYYY-MM>".
	Reason string `json:"reason"`

	Metadata struct {
		// RequestID is the idempotency key (credit_ledger.external_ref); the
		// engine sends the statement identifier.
		RequestID string `json:"request_id"`
	} `json:"metadata"`
}

// MeteringRecordResponse is the success body for POST
// /billing/metering/record.
type MeteringRecordResponse struct {
	// LedgerEntryID is the credit_ledger.id of the row that was
	// inserted (or the pre-existing row on a duplicate request_id).
	LedgerEntryID string `json:"ledger_entry_id"`

	// BalanceAfterOMR is the post-write balance in whole units, rounded
	// down (the view kept for callers that do not read micro-OMR).
	BalanceAfterOMR int64 `json:"balance_after_omr"`

	// BalanceAfterMicroOMR is the exact post-write balance in micro-OMR
	// (1 OMR = 1,000,000 micro-OMR). Use this for any math.
	BalanceAfterMicroOMR int64 `json:"balance_after_micro_omr"`

	// Duplicate is true when the request_id was already recorded; the
	// caller's amount was NOT applied a second time.
	Duplicate bool `json:"duplicate"`
}

// InsufficientFundsResponse is the 409 body: nothing was debited.
type InsufficientFundsResponse struct {
	Error           string `json:"error"`
	BalanceMicroOMR int64  `json:"balance_micro_omr"`
}

// RecordMetering is the HTTP handler for POST /billing/metering/record.
func (h *Handler) RecordMetering(w http.ResponseWriter, r *http.Request) {
	if status, msg := h.walletCallerRefusal(r); status != 0 {
		respond.Error(w, status, msg)
		return
	}

	var req DebitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Metadata.RequestID == "" {
		respond.Error(w, http.StatusBadRequest, "metadata.request_id is required for idempotency")
		return
	}
	if req.OrderID == "" {
		respond.Error(w, http.StatusBadRequest, "order_id is required")
		return
	}
	if req.Reason == "" {
		respond.Error(w, http.StatusBadRequest, "reason is required")
		return
	}
	if req.AmountMicroOMR >= 0 {
		respond.Error(w, http.StatusBadRequest,
			"amount must be negative (usage spend); top-ups go through /billing/checkout")
		return
	}

	ledgerID, balance, dup, err := h.Store.DebitWallet(r.Context(), req.OrderID, req.AmountMicroOMR, req.Reason, req.Metadata.RequestID)
	switch {
	case errors.Is(err, store.ErrUnknownOrder):
		respond.Error(w, http.StatusNotFound, "unknown-order")
		return
	case errors.Is(err, store.ErrInsufficientFunds):
		respond.JSON(w, http.StatusConflict, InsufficientFundsResponse{Error: "insufficient-funds", BalanceMicroOMR: balance})
		return
	case errors.Is(err, store.ErrRequestIDInUse):
		// Another customer's row holds the request_id: the caller's error.
		// Nothing was debited; the answer names neither that customer nor its row.
		respond.Error(w, http.StatusConflict, "request-id-conflict")
		return
	case err != nil:
		slog.Error("debit port: debit failed", "request_id", req.Metadata.RequestID, "order_id", req.OrderID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to debit the wallet")
		return
	}

	respond.OK(w, MeteringRecordResponse{
		LedgerEntryID:        ledgerID,
		BalanceAfterOMR:      store.FloorDiv(balance, store.MicroPerOMR),
		BalanceAfterMicroOMR: balance,
		Duplicate:            dup,
	})
}
