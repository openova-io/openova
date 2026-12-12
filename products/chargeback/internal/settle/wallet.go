package settle

import (
	"context"
	"fmt"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// CollectFromWallet collects a statement from the Organization's wallet in
// billing, the one way the issue and a collection intent both take:
//
//  1. the attempt: store.WalletAttemptFor writes down and COMMITS what is
//     asked (the exact amount, the currency, the request id that is the
//     attempt's id) before billing is asked anything, or returns the open
//     attempt as it is; while it is open no writer changes what is owed;
//  2. the ask: store.AskWallet asks billing under the attempt's id and
//     amount only while the attempt is requested, and records billing's
//     answer on it before anything is booked; a taken attempt is never
//     asked again;
//  3. the booking: store.BookWalletAttempt books exactly the attempt's
//     amount under exactly the ledger row recorded on it.
//
// amount is the amount a collection intent asked for (empty: the whole open
// amount). The attempt it returns says where the collection stands.
func (r *Registry) CollectFromWallet(ctx context.Context, s *store.Store, st store.Statement, c store.Customer, amount store.Decimal, trigger, requestedBy, triggeredBy string) (store.WalletAttempt, store.WalletBooked, error) {
	open, isOpen, err := s.OpenWalletAttempt(ctx, st.ID)
	if err != nil {
		return open, store.WalletBooked{}, WalletNotAsked{Err: err}
	}
	order := open.OrderID
	if !isOpen {
		// Everything answered locally (the wallet does not serve this
		// customer, the Organization has no order) is decided HERE, before
		// an attempt exists, and writes none.
		var why string
		order, why, err = r.walletOrder(ctx, Request{Statement: st, Customer: c, Purpose: PurposeCollection, Amount: amount, Currency: st.Currency})
		if err != nil {
			return store.WalletAttempt{}, store.WalletBooked{}, WalletNotAsked{Err: err}
		}
		if order == "" {
			return store.WalletAttempt{}, store.WalletBooked{}, WalletNotAsked{Err: fmt.Errorf("%w: %s; nothing was asked of billing", store.ErrConflict, why)}
		}
	}
	a, _, err := s.WalletAttemptFor(ctx, st.ID, amount, requestedBy, order)
	if err != nil {
		return a, store.WalletBooked{}, WalletNotAsked{Err: err}
	}
	a, err = s.AskWallet(ctx, a.ID, "gateway:"+GatewayWallet, func(a store.WalletAttempt) (store.WalletAnswer, error) {
		// The ask sends the attempt AS WRITTEN: its amount, currency, request
		// id and order; nothing is recomputed from the statement.
		orderID := a.OrderID
		if orderID == "" {
			// An attempt written before the order was kept: its order is
			// looked up; none found is no answer, never a local refusal.
			o, why, oerr := r.walletOrder(ctx, Request{Statement: st, Customer: c, Purpose: PurposeCollection, Amount: a.Amount, Currency: a.Currency})
			if oerr != nil {
				return store.WalletAnswer{}, oerr
			}
			if o == "" {
				return store.WalletAnswer{}, fmt.Errorf("the wallet attempt %s names no order and none was found (%s)", a.ID, why)
			}
			orderID = o
		}
		res, err := r.RequestPayment(ctx, Request{Statement: st, Customer: c, Purpose: PurposeCollection, Amount: a.Amount, Currency: a.Currency, IntentID: a.ID, OrderID: orderID})
		if err != nil {
			return store.WalletAnswer{}, err
		}
		return WalletAnswerOf(res), nil
	})
	if err != nil || a.State != store.AttemptTaken {
		return a, store.WalletBooked{}, err
	}
	b, err := s.BookWalletAttempt(ctx, a.ID, trigger, triggeredBy, "gateway:"+GatewayWallet)
	if err != nil {
		return a, b, err
	}
	a.State, a.PaymentID = store.AttemptBooked, b.Payment.ID
	return a, b, nil
}

// WalletOrders is what a wallet gateway decides locally, before an attempt
// exists: the billing order to debit, or why the wallet does not apply
// (orderID empty, notApplicable the sentence). An error is no decision.
type WalletOrders interface {
	WalletOrder(ctx context.Context, req Request) (orderID, notApplicable string, err error)
}

// walletOrder asks the customer's wallet gateway for its order.
func (r *Registry) walletOrder(ctx context.Context, req Request) (string, string, error) {
	g, route := r.For(req.Customer)
	wo, ok := g.(WalletOrders)
	if !ok {
		return "", "", fmt.Errorf("%w: the gateway %s looks no wallet order up", ErrNoGateway, route)
	}
	req.Method, req.GatewayName = req.Customer.PaymentMethod, route
	return wo.WalletOrder(ctx, req)
}

// WalletNotAsked is a refusal before billing was asked anything: the
// attempt could not be written (a rule of the booking refuses, or another
// attempt holds the statement). Its sentence is the store's own.
type WalletNotAsked struct{ Err error }

func (e WalletNotAsked) Error() string { return e.Err.Error() }

// Unwrap keeps errors.Is on the store's sentinels working.
func (e WalletNotAsked) Unwrap() error { return e.Err }

// WalletAnswerOf is billing's answer to a wallet attempt as the store
// records it, three answers kept apart: settled; declined (billing looked
// the request up and refused: too little credit); not-looked (billing
// refused before its request lookup: no order, a request it would not take);
// and an error for any other outcome (no answer), which changes nothing.
func WalletAnswerOf(res Result) store.WalletAnswer {
	ans := store.WalletAnswer{Gateway: res.Gateway, LedgerRow: res.Reference, Duplicate: res.Duplicate, Amount: res.Amount, Detail: res.Detail}
	switch res.Outcome {
	case Settled:
		ans.Outcome = store.AnswerSettled
	case Declined:
		ans.Outcome = store.AnswerDeclined
	case NotLooked, NotApplicable:
		ans.Outcome = store.AnswerNotLooked
	default:
		ans.Outcome, ans.Detail = store.AnswerError, fmt.Sprintf("billing answered %s: %s", res.Outcome, res.Detail)
	}
	return ans
}
