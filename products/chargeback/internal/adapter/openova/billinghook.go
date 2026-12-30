package openova

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// OrderLookup names the billing order an Organization came from: the
// spec.commerce.orderID the order service wrote on the Organization. An empty
// answer with no error means the Organization was not created by an order.
type OrderLookup interface {
	OrderID(ctx context.Context, slug string) (string, error)
}

// BillingHook settles an issued invoice from the wallet when commerce owns
// it (WALLET_PROVIDER=commerce). The billing service holds the wallet of
// each order; this gateway asks its debit port
// (core/services/billing/handlers/metering.go, POST /billing/metering/record)
// to take the invoice's open balance from the wallet of the order that
// created the Organization.
//
// Idempotent by construction: metadata.request_id is the id of the wallet
// attempt the engine committed BEFORE it asked (req.IntentID; the store's
// WalletAttemptFor), and the amount is that attempt's, so one request id is
// bound to one amount and a repeat of the attempt debits nothing twice —
// billing answers duplicate with the ledger row of the first debit, which
// the store checks against the attempt before it books.
//
// What this gateway never does: take a top-up (the order service sells
// credit), save a payment method, or accept a payment callback.
type BillingHook struct {
	URL string // base URL of the billing service (no trailing slash)
	// BearerFile is the projected service-account token the debit port
	// admits (audience billing-wallet). It is read on every call: the
	// kubelet rotates the file, and a cached copy would expire.
	BearerFile string
	Orders     OrderLookup
	Client     *http.Client
	Metrics    *metrics.Registry
}

// debitPath is the billing service's wallet debit port.
const debitPath = "/billing/metering/record"

func (b *BillingHook) client() *http.Client {
	if b.Client != nil {
		return b.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (b *BillingHook) metricsReg() *metrics.Registry {
	if b.Metrics != nil {
		return b.Metrics
	}
	return metrics.Default
}

func (b *BillingHook) count(result string) {
	b.metricsReg().Inc("chargeback_billing_hook_total", "Wallet debit requests by result", map[string]string{"result": result}, 1)
}

// debitRequest is the body the debit port decodes.
type debitRequest struct {
	OrderID        string        `json:"order_id"`
	AmountMicroOMR int64         `json:"amount_micro_omr"`
	Reason         string        `json:"reason"`
	Metadata       debitMetadata `json:"metadata"`
}

type debitMetadata struct {
	RequestID string `json:"request_id"`
}

// debitAnswer is every field the debit port answers with, on success and
// on refusal.
type debitAnswer struct {
	LedgerEntryID   string `json:"ledger_entry_id"`
	Duplicate       bool   `json:"duplicate"`
	Error           string `json:"error"`
	BalanceMicroOMR int64  `json:"balance_micro_omr"`
}

// WalletOrder implements settle.WalletOrders: everything the wallet decides
// locally, BEFORE the engine writes an attempt. notApplicable is the sentence
// when the wallet does not apply (no attempt is written); orderID the billing
// order every ask of the attempt then sends as written.
func (b *BillingHook) WalletOrder(ctx context.Context, req settle.Request) (orderID, notApplicable string, err error) {
	// applies comes first: a customer the wallet does not serve (an external
	// customer whose gateway name routes here) has no order, so the top-up
	// sentence below would be false for it.
	if !applies(req.Customer) {
		return "", "only a billed Organization collected through its wallet is debited", nil
	}
	if req.IsCheckout() {
		return "", "commerce owns the wallet; a top-up is taken by the order service", nil
	}
	st := req.Statement
	if st.ID == "" {
		return "", "the wallet settles an issued invoice; there is none", nil
	}
	// The wallet holds one currency (store.WalletCurrency): an invoice in
	// another is answered before any request reaches billing.
	if !store.WalletCurrencyMatches(st.Currency) {
		return "", store.WalletCurrencyRefusal(st.Currency), nil
	}
	balance, err := microOMR(st.Balance)
	if err != nil {
		return "", "", fmt.Errorf("statement %s balance %q: %w", st.ID, st.Balance, err)
	}
	if balance <= 0 {
		return "", "the invoice has no open balance", nil
	}
	// A part amount is not decided here: the store's attempt refuses it with
	// its own sentence (the open amount, nothing requested from billing).
	if b.Orders == nil {
		return "", "", errors.New("the wallet debit has no order lookup")
	}
	slug := orgSlugOf(req.Customer)
	orderID, err = b.Orders.OrderID(ctx, slug)
	if err != nil {
		return "", "", fmt.Errorf("order of Organization %s: %w", slug, err)
	}
	if orderID == "" {
		b.count("no_order")
		return "", fmt.Sprintf("Organization %s was not created by an order, so it has no wallet; the invoice stays open", slug), nil
	}
	return orderID, "", nil
}

// RequestSettlement implements settle.Gateway: the engine asks billing under
// a wallet attempt it wrote first. Every field of the debit is the attempt's
// as written (amount, currency, request id, order); an attempt is never
// answered locally: a request this cannot send is an error (no answer).
func (b *BillingHook) RequestSettlement(ctx context.Context, req settle.Request) (settle.Result, error) {
	if req.IsCheckout() || strings.TrimSpace(req.IntentID) == "" {
		// no attempt exists, so the local sentence answers nothing of one
		return settle.Result{Outcome: settle.NotApplicable, Gateway: settle.GatewayWallet, Detail: "the wallet is debited only for a wallet attempt the engine recorded first; nothing was requested from billing"}, nil
	}
	st := req.Statement
	orderID := strings.TrimSpace(req.OrderID)
	if orderID == "" {
		return settle.Result{}, fmt.Errorf("wallet attempt %s names no billing order; nothing was sent", req.IntentID)
	}
	if !store.WalletCurrencyMatches(req.Currency) {
		return settle.Result{}, fmt.Errorf("wallet attempt %s: %s; nothing was sent", req.IntentID, store.WalletCurrencyRefusal(req.Currency))
	}
	balance, err := microOMR(req.Amount)
	if err != nil || balance <= 0 {
		return settle.Result{}, fmt.Errorf("wallet attempt %s amount %q is no positive amount; nothing was sent", req.IntentID, req.Amount)
	}
	slug := orgSlugOf(req.Customer)
	bearer, err := b.bearer()
	if err != nil {
		return settle.Result{}, err
	}
	period := st.PeriodStart
	if len(period) >= 7 {
		period = period[:7]
	}
	body, err := json.Marshal(debitRequest{
		OrderID:        orderID,
		AmountMicroOMR: -balance,
		Reason:         "usage:chargeback:" + period,
		Metadata:       debitMetadata{RequestID: req.IntentID},
	})
	if err != nil {
		return settle.Result{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL+debitPath, bytes.NewReader(body))
	if err != nil {
		return settle.Result{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := b.client().Do(hreq)
	if err != nil {
		b.count("error")
		return settle.Result{}, fmt.Errorf("post wallet debit: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var ans debitAnswer
	_ = json.Unmarshal(raw, &ans)
	// Only the refusals billing documents as coming BEFORE it looks the
	// request id up are NOT-LOOKED and prove nothing about an earlier ask: 404
	// unknown-order and 400, a malformed request. insufficient-funds comes
	// after the lookup; any OTHER 4xx is no answer: the attempt stays
	// requested and is asked again.
	notLooked := func(detail string) (settle.Result, error) {
		return settle.Result{Outcome: settle.NotLooked, Gateway: settle.GatewayWallet, Detail: detail}, nil
	}
	switch {
	case resp.StatusCode == http.StatusNotFound && ans.Error == "unknown-order":
		b.count("unknown_order")
		return notLooked(fmt.Sprintf("billing knows no order %s for Organization %s; the invoice stays open", orderID, slug))
	case resp.StatusCode == http.StatusConflict && ans.Error == "insufficient-funds":
		b.count("insufficient")
		slog.Info("wallet debit refused: insufficient funds; the invoice stays open", "statement", st.ID, "order", orderID, "balance_micro_omr", ans.BalanceMicroOMR, "due_micro_omr", balance)
		return settle.Result{Outcome: settle.Declined, Gateway: settle.GatewayWallet, Detail: fmt.Sprintf("the wallet holds %s %s, less than the open balance of %s %s; nothing was debited and the invoice stays open",
			microString(ans.BalanceMicroOMR), store.WalletCurrency, microString(balance), store.WalletCurrency)}, nil
	case resp.StatusCode == http.StatusBadRequest:
		b.count("refused")
		return notLooked(fmt.Sprintf("billing refused the debit as malformed before looking the request up (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw))))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		b.count("error")
		return settle.Result{}, fmt.Errorf("billing answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	case ans.LedgerEntryID == "":
		b.count("error")
		return settle.Result{}, fmt.Errorf("billing answered %d without a ledger_entry_id: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	result := "ok"
	if ans.Duplicate {
		result = "duplicate"
	}
	b.count(result)
	slog.Info("wallet debit: invoice settled from the wallet", "statement", st.ID, "order", orderID, "organization", slug, "amount_micro_omr", -balance, "ledger_entry", ans.LedgerEntryID, "result", result)
	// Billing's answer carries no amount (debitAnswer): Amount stays empty and
	// the store relies on the request id being bound to the attempt's amount.
	return settle.Result{Outcome: settle.Settled, Gateway: settle.GatewayWallet, Reference: ans.LedgerEntryID, Duplicate: ans.Duplicate,
		Detail: "debited from the wallet of order " + orderID}, nil
}

// bearer reads the projected token; an unreadable or empty file is an
// error, never an unauthenticated call.
func (b *BillingHook) bearer() (string, error) {
	if strings.TrimSpace(b.BearerFile) == "" {
		return "", errors.New("the wallet debit has no bearer file")
	}
	raw, err := os.ReadFile(b.BearerFile)
	if err != nil {
		return "", fmt.Errorf("read the wallet debit bearer: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("the wallet debit bearer file %s is empty", b.BearerFile)
	}
	return tok, nil
}

// applies is the one customer the wallet can serve: a billed Organization
// paying through a gateway whose name routes here. The Organization guard
// is load-bearing: only an Organization has an order, so an external
// customer is never debited.
func applies(c store.Customer) bool {
	return c.Kind == "organization" &&
		c.Charging == store.ChargingBilled &&
		c.PaymentMethod == store.PaymentMethodGateway &&
		(c.GatewayName == settle.GatewayWallet || c.GatewayName == store.GatewayStripe)
}

// ConfirmSettlement implements settle.Gateway's second half. The wallet
// debit answers synchronously, so a confirmation handed here is never a
// wallet debit: it is a payment a sovereign-admin records by hand for a
// synced Organization. It is booked exactly as the manual gateway books it —
// gateway "manual" and the method it is recorded with (one of
// store.PaymentMethods) — because the label wallet says that billing took
// the money, and only the Settled answer of RequestSettlement can say so.
func (b *BillingHook) ConfirmSettlement(ctx context.Context, c settle.Confirmation) (settle.Payment, error) {
	return settle.Manual{}.ConfirmSettlement(ctx, c)
}

// Register puts the wallet debit on the registry under both gateway names a
// synced Organization can carry: "wallet", and "stripe", the name a synced
// Organization carries by default. The process and the tests wire the hook
// through this one method, so a test of the wiring tests what runs.
func (b *BillingHook) Register(r *settle.Registry) {
	r.Register(settle.GatewayWallet, b)
	r.Register(settle.GatewayStripe, b)
}

// VerifyCallback implements settle.Gateway: the wallet sends no payment
// callback, so every one is refused.
func (b *BillingHook) VerifyCallback(*http.Request) (settle.Confirmation, error) {
	return settle.Confirmation{}, settle.ErrCallbackNotSupported
}

// SetupMethod implements settle.Gateway: a wallet has no saved card.
func (b *BillingHook) SetupMethod(context.Context, settle.SetupRequest) (settle.SetupResult, error) {
	return settle.SetupResult{}, settle.ErrMethodSetupNotSupported
}

// ConfirmMethod implements settle.Gateway: a wallet has no saved card.
func (b *BillingHook) ConfirmMethod(context.Context, settle.MethodConfirmation) (settle.SavedMethod, error) {
	return settle.SavedMethod{}, settle.ErrMethodSetupNotSupported
}

// Settlements implements settle.Gateway: the wallet publishes no feed.
func (b *BillingHook) Settlements(context.Context, time.Time, time.Time) ([]settle.Settlement, error) {
	return nil, settle.ErrSettlementsNotSupported
}

// orgSlugOf is the identifier the order names an Organization by — its
// Organization slug, falling back to the customer slug.
func orgSlugOf(c store.Customer) string {
	if c.OrgSlug != nil && *c.OrgSlug != "" {
		return *c.OrgSlug
	}
	return c.Slug
}

// microString renders micro-OMR as an exact decimal OMR amount.
func microString(v int64) string {
	sign := ""
	if v < 0 {
		sign = "-"
		v = -v
	}
	return fmt.Sprintf("%s%d.%06d", sign, v/1_000_000, v%1_000_000)
}

// microOMR converts an exact decimal OMR amount into micro-OMR without
// passing through floating point (1 OMR = 1,000,000 micro-OMR). Statement
// amounts carry at most 6 decimals, so nothing is lost.
func microOMR(d store.Decimal) (int64, error) {
	s := strings.TrimSpace(string(d))
	if s == "" {
		return 0, nil
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac, _ := strings.Cut(s, ".")
	if intPart == "" {
		intPart = "0"
	}
	if len(frac) > 6 {
		frac = frac[:6]
	}
	for len(frac) < 6 {
		frac += "0"
	}
	n, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, errors.New("not a decimal amount")
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, errors.New("not a decimal amount")
	}
	v := n*1_000_000 + f
	if neg {
		v = -v
	}
	return v, nil
}
