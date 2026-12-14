package openova

// BSS-125 — a credited wallet settles open invoices at once. Billing writes
// catalyst.wallet.credited.v1 in the same transaction as the credit (a
// voucher redeemed, a checkout paid from credit) and relays it to the bus.
// This consumer finds the Organizations the credited orders bought, and for
// each one's customer whose invoices are collected from the wallet it asks
// for a collection of every open invoice, oldest first, until the wallet
// declines one. Each collection is the one wallet attempt of the collection
// path (commercial.Intents): written down before billing is asked, booked
// exactly as written down, so a redelivered event books nothing twice — an
// invoice already paid is no longer open and nothing is asked for it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const (
	// WalletCreditedSubject is the subject billing publishes a wallet credit on.
	WalletCreditedSubject = "catalyst.wallet.credited.v1"
	// WalletCreditedDurable is the durable consumer of the subject.
	WalletCreditedDurable = "chargeback-wallet"
	// WalletCreditedActor is who the collection intents name as requester.
	WalletCreditedActor = "wallet-credited"
	// walletCreditedCauseVoucher is the one cause the subject carries today.
	walletCreditedCauseVoucher = "voucher"
	// walletCreditedOrderLimit is the most order ids one event names.
	walletCreditedOrderLimit = 50
)

// WalletCredited is the data of one catalyst.wallet.credited.v1 event.
type WalletCredited struct {
	OrderIDs          []string
	AmountMicro       int64
	BalanceAfterMicro int64
	Cause             string
}

// walletCreditedWire holds every field as a pointer so a field that is
// missing or null is told apart from a zero.
type walletCreditedWire struct {
	OrderIDs          *[]string `json:"orderIds"`
	AmountMicro       *int64    `json:"amountMicro"`
	BalanceAfterMicro *int64    `json:"balanceAfterMicro"`
	Cause             *string   `json:"cause"`
}

// DecodeWalletCredited reads the data of an event as the contract states it:
// all four fields present, at most 50 order ids none blank, an amount of at
// least one micro unit and the cause voucher. A field the contract adds later
// on v1 (C3: additive changes keep the version) is accepted and ignored.
func DecodeWalletCredited(data []byte) (WalletCredited, error) {
	var w walletCreditedWire
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&w); err != nil {
		return WalletCredited{}, fmt.Errorf("wallet credited: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return WalletCredited{}, errors.New("wallet credited: data follows the event")
	}
	switch {
	case w.OrderIDs == nil:
		return WalletCredited{}, errors.New("wallet credited: orderIds is missing")
	case w.AmountMicro == nil:
		return WalletCredited{}, errors.New("wallet credited: amountMicro is missing")
	case w.BalanceAfterMicro == nil:
		return WalletCredited{}, errors.New("wallet credited: balanceAfterMicro is missing")
	case w.Cause == nil:
		return WalletCredited{}, errors.New("wallet credited: cause is missing")
	}
	ev := WalletCredited{OrderIDs: *w.OrderIDs, AmountMicro: *w.AmountMicro, BalanceAfterMicro: *w.BalanceAfterMicro, Cause: *w.Cause}
	if len(ev.OrderIDs) > walletCreditedOrderLimit {
		return WalletCredited{}, fmt.Errorf("wallet credited: %d order ids, at most %d", len(ev.OrderIDs), walletCreditedOrderLimit)
	}
	for _, id := range ev.OrderIDs {
		if strings.TrimSpace(id) == "" {
			return WalletCredited{}, errors.New("wallet credited: a blank order id")
		}
	}
	if ev.AmountMicro < 1 {
		return WalletCredited{}, fmt.Errorf("wallet credited: amountMicro %d is below one", ev.AmountMicro)
	}
	if ev.Cause != walletCreditedCauseVoucher {
		return WalletCredited{}, fmt.Errorf("wallet credited: cause %q is not %q", ev.Cause, walletCreditedCauseVoucher)
	}
	return ev, nil
}

// WalletCreditOrganizations names the Organizations that bought the orders.
// An error means the answer is unknown, never that there are none.
type WalletCreditOrganizations interface {
	SlugsOfOrders(ctx context.Context, orderIDs []string) ([]string, error)
}

// WalletCreditBook is the part of the store the consumer reads.
type WalletCreditBook interface {
	GetCustomerBySlug(ctx context.Context, slug string) (store.Customer, error)
	ListStatements(ctx context.Context, scope store.Scope, customerID string) ([]store.Statement, error)
	WalletOwnedByCommerce() bool
}

// WalletCreditRoute says whether a customer's invoices are collected from the
// wallet in billing.
type WalletCreditRoute interface {
	CollectsFromWallet(c store.Customer, commerceOwnsWallet bool) bool
}

// WalletCreditCollector asks for one collection of an invoice.
type WalletCreditCollector interface {
	Request(ctx context.Context, in commercial.IntentRequest) (store.PaymentIntent, error)
}

// OrganizationsByOrder reads the Organizations from the cluster and matches
// each one's spec.commerce.orderID.
type OrganizationsByOrder struct {
	Dyn dynamic.Interface
}

// SlugsOfOrders returns the slugs of the Organizations whose order id is one
// of orderIDs, each once, sorted. A list that fails is an error: the
// Organizations are unknown, not absent.
func (o OrganizationsByOrder) SlugsOfOrders(ctx context.Context, orderIDs []string) ([]string, error) {
	if o.Dyn == nil {
		return nil, errors.New("organizations: no Kubernetes client")
	}
	want := make(map[string]bool, len(orderIDs))
	for _, id := range orderIDs {
		want[strings.TrimSpace(id)] = true
	}
	list, err := o.Dyn.Resource(OrganizationGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list organizations: %w", err)
	}
	seen := map[string]bool{}
	var slugs []string
	for i := range list.Items {
		u := &list.Items[i]
		order := readCommerce(u).OrderID
		if order == "" || !want[order] {
			continue
		}
		slug := objectSlug(u)
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	return slugs, nil
}

// WalletCredit settles the open invoices of the customers a wallet credit
// reaches.
type WalletCredit struct {
	Organizations WalletCreditOrganizations
	Book          WalletCreditBook
	Route         WalletCreditRoute
	Collector     WalletCreditCollector
	// Now is the clock that tells an open invoice; nil is the wall clock.
	Now func() time.Time
}

// WalletCreditedHandler is the handler of bus.Subscribe. Each message is
// acknowledged on its own: one whose work is done, or that can never be
// done (malformed), is acknowledged; one whose work met an error that a
// later delivery may not meet is left unacknowledged, and the bus delivers
// it again.
func WalletCreditedHandler(w *WalletCredit) func(ctx context.Context, batch []bus.Message) []int {
	return func(ctx context.Context, batch []bus.Message) []int {
		ack := make([]int, 0, len(batch))
		for i, m := range batch {
			if err := w.handle(ctx, m); err != nil {
				slog.Warn("wallet credited: not settled; the bus delivers it again", "event", m.ID, "error", err)
				continue
			}
			ack = append(ack, i)
		}
		return ack
	}
}

// handle settles what one event reaches. A nil error acknowledges it.
func (w *WalletCredit) handle(ctx context.Context, m bus.Message) error {
	ev, err := DecodeWalletCredited(m.Data)
	if err != nil {
		slog.Error("wallet credited: malformed event acknowledged and dropped", "event", m.ID, "source", m.Source, "error", err)
		return nil
	}
	if len(ev.OrderIDs) == 0 {
		return nil
	}
	slugs, err := w.Organizations.SlugsOfOrders(ctx, ev.OrderIDs)
	if err != nil {
		return err
	}
	if len(slugs) == 0 {
		slog.Info("wallet credited: no Organization carries the credited orders", "event", m.ID, "orders", len(ev.OrderIDs))
		return nil
	}
	// Every Organization is tried: one whose work meets an error does not
	// keep the next from being settled. The joined error leaves the event
	// unacknowledged; the redelivery finds the settled ones with nothing open.
	var errs []error
	for _, slug := range slugs {
		if err := w.settleCustomer(ctx, m.ID, slug); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// settleCustomer asks for a collection of each open invoice of the customer
// of slug, oldest first, and stops at the first the wallet declines. An
// intent billing has not answered yet (still requested) is an error: the bus
// delivers the event again and the next request continues the same attempt.
func (w *WalletCredit) settleCustomer(ctx context.Context, event, slug string) error {
	c, err := w.Book.GetCustomerBySlug(ctx, slug)
	if errors.Is(err, store.ErrNotFound) {
		slog.Info("wallet credited: the Organization has no customer yet", "event", event, "organization", slug)
		return nil
	}
	if err != nil {
		return fmt.Errorf("customer %s: %w", slug, err)
	}
	if !w.Route.CollectsFromWallet(c, w.Book.WalletOwnedByCommerce()) {
		return nil
	}
	statements, err := w.Book.ListStatements(ctx, store.OperatorScope, c.ID)
	if err != nil {
		return fmt.Errorf("statements of %s: %w", slug, err)
	}
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now()
	}
	// The store lists the newest period first; the oldest is paid first.
	for i := len(statements) - 1; i >= 0; i-- {
		st := statements[i]
		if !openStatus(st.EffectiveStatusAt(now)) {
			continue
		}
		intent, err := w.Collector.Request(ctx, commercial.IntentRequest{
			CustomerID: c.ID, Purpose: store.PurposeCollection, StatementID: st.ID, Actor: WalletCreditedActor,
		})
		switch {
		case errors.Is(err, commercial.ErrCollectionExternallyOwned):
			slog.Info("wallet credited: another system pursues the invoices", "event", event, "customer", c.ID)
			return nil
		case errors.Is(err, store.ErrWalletOwnedByCommerce):
			// The store refuses this customer's wallet path the same way on
			// every delivery: stop the customer, never retry it forever.
			slog.Info("wallet credited: the store refuses the collection", "event", event, "customer", c.ID, "reason", err)
			return nil
		case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrInvalid), errors.Is(err, store.ErrNotFound):
			slog.Info("wallet credited: invoice not collected", "event", event, "statement", st.ID, "reason", err)
			continue
		case err != nil:
			return fmt.Errorf("collect %s: %w", st.ID, err)
		}
		switch intent.Status {
		case store.IntentSettled:
			continue
		case store.IntentFailed:
			slog.Info("wallet credited: the wallet does not cover the next invoice", "event", event, "statement", st.ID, "intent", intent.ID)
			return nil
		default:
			return fmt.Errorf("collect %s: intent %s is %s; billing's answer is not booked yet", st.ID, intent.ID, intent.Status)
		}
	}
	return nil
}

// openStatus is an invoice that still has something to collect.
func openStatus(s string) bool {
	return s == store.StatusIssued || s == store.StatusSent || s == store.StatusOverdue
}
