package openova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const walletEventJSON = `{"orderIds":["ord-acme"],"amountMicro":14000000,"balanceAfterMicro":10000,"cause":"voucher"}`

var walletNow = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

type fakeOrgs struct {
	slugs []string
	err   error
	asked [][]string
}

func (f *fakeOrgs) SlugsOfOrders(_ context.Context, ids []string) ([]string, error) {
	f.asked = append(f.asked, ids)
	return f.slugs, f.err
}

type fakeBook struct {
	customers   map[string]store.Customer
	customerErr error
	statements  map[string][]store.Statement
	listErr     error
	commerce    bool
}

func (b *fakeBook) GetCustomerBySlug(_ context.Context, slug string) (store.Customer, error) {
	if b.customerErr != nil {
		return store.Customer{}, b.customerErr
	}
	c, ok := b.customers[slug]
	if !ok {
		return store.Customer{}, store.ErrNotFound
	}
	return c, nil
}

func (b *fakeBook) ListStatements(_ context.Context, scope store.Scope, customerID string) ([]store.Statement, error) {
	if !scope.Operator || scope.CustomerID != "" || len(scope.CustomerIDs) != 0 {
		return nil, errors.New("not the operator scope")
	}
	return b.statements[customerID], b.listErr
}

func (b *fakeBook) WalletOwnedByCommerce() bool { return b.commerce }

type fakeRoute struct{ wallet bool }

func (r fakeRoute) CollectsFromWallet(_ store.Customer, commerceOwnsWallet bool) bool {
	return r.wallet && commerceOwnsWallet
}

type collectAnswer struct {
	status string
	err    error
}

type fakeCollector struct {
	answers map[string]collectAnswer
	asked   []commercial.IntentRequest
}

func (f *fakeCollector) Request(_ context.Context, in commercial.IntentRequest) (store.PaymentIntent, error) {
	f.asked = append(f.asked, in)
	a, ok := f.answers[in.StatementID]
	if !ok {
		return store.PaymentIntent{}, fmt.Errorf("unexpected request for %s", in.StatementID)
	}
	if a.err != nil {
		return store.PaymentIntent{}, a.err
	}
	return store.PaymentIntent{ID: "pi-" + in.StatementID, StatementID: in.StatementID, Status: a.status}, nil
}

func (f *fakeCollector) statements() []string {
	var out []string
	for _, in := range f.asked {
		out = append(out, in.StatementID)
	}
	return out
}

// acmeStatements is newest period first, as the store lists them: an issued
// March invoice, a paid February one, and a January one sent and past due.
func acmeStatements() []store.Statement {
	due := walletNow.Add(-72 * time.Hour)
	return []store.Statement{
		{ID: "st-mar", CustomerID: "cust-acme", Status: store.StatusIssued, Currency: "OMR", Total: "4.000"},
		{ID: "st-feb", CustomerID: "cust-acme", Status: store.StatusPaid, Currency: "OMR", Total: "3.000", Paid: "3.000"},
		{ID: "st-jan", CustomerID: "cust-acme", Status: store.StatusSent, Currency: "OMR", Total: "2.000", Paid: "0", DueAt: &due},
	}
}

type walletWorld struct {
	orgs *fakeOrgs
	book *fakeBook
	coll *fakeCollector
	w    *WalletCredit
}

func newWalletWorld(answers map[string]collectAnswer) *walletWorld {
	ww := &walletWorld{
		orgs: &fakeOrgs{slugs: []string{"acme"}},
		book: &fakeBook{
			customers:  map[string]store.Customer{"acme": {ID: "cust-acme", Slug: "acme"}},
			statements: map[string][]store.Statement{"cust-acme": acmeStatements()},
			commerce:   true,
		},
		coll: &fakeCollector{answers: answers},
	}
	ww.w = &WalletCredit{Organizations: ww.orgs, Book: ww.book, Route: fakeRoute{wallet: true}, Collector: ww.coll, Now: func() time.Time { return walletNow }}
	return ww
}

func walletMsg(id, data string) bus.Message {
	return bus.Message{ID: id, Source: "billing/t99.omani.works", Subject: WalletCreditedSubject, Data: json.RawMessage(data)}
}

func (ww *walletWorld) run(msgs ...bus.Message) []int {
	return WalletCreditedHandler(ww.w)(context.Background(), msgs)
}

func wantAcked(t *testing.T, got []int, want ...int) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("acked %v; want %v", got, want)
	}
}

func wantAsked(t *testing.T, c *fakeCollector, want ...string) {
	t.Helper()
	got := c.statements()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("collections asked for %v; want %v", got, want)
	}
}

// Every open invoice is collected, the oldest first; the paid one is never
// asked for; each request is a collection of the whole open amount by the
// consumer; the event is acknowledged.
func TestWalletCredited_SettlesOpenInvoicesOldestFirst(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {status: store.IntentSettled}, "st-mar": {status: store.IntentSettled}})
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-jan", "st-mar")
	for _, in := range ww.coll.asked {
		if in.CustomerID != "cust-acme" || in.Purpose != store.PurposeCollection || in.Actor != WalletCreditedActor || in.Amount != "" {
			t.Fatalf("request %+v; want a collection of the whole open amount for cust-acme by %s", in, WalletCreditedActor)
		}
	}
	if !reflect.DeepEqual(ww.orgs.asked, [][]string{{"ord-acme"}}) {
		t.Fatalf("organizations asked for %v; want the event's orders", ww.orgs.asked)
	}
}

// The wallet declines the next invoice: nothing further is asked for that
// customer, and the event is acknowledged (the decline is a recorded outcome).
func TestWalletCredited_DeclinedStopsTheCustomer(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {status: store.IntentFailed}, "st-mar": {status: store.IntentSettled}})
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-jan")
}

// Billing did not answer: the wallet collection returns the intent still
// requested with no error (the store records the failed ask and changes
// nothing). Only a decline stops the customer, so this one is not
// acknowledged, and the redelivery continues the same attempt and the rest.
// A taken intent whose booking is not done yet (pending) is the same.
func TestWalletCredited_UnansweredIntentRetries(t *testing.T) {
	for _, status := range []string{store.IntentRequested, store.IntentPending} {
		t.Run(status, func(t *testing.T) {
			ww := newWalletWorld(map[string]collectAnswer{"st-jan": {status: status}, "st-mar": {status: store.IntentSettled}})
			wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)))
			wantAsked(t, ww.coll, "st-jan")
			ww.coll.answers["st-jan"] = collectAnswer{status: store.IntentSettled}
			wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
			wantAsked(t, ww.coll, "st-jan", "st-jan", "st-mar")
		})
	}
}

// The store refuses the wallet path for this customer (it does not wrap a
// conflict and comes back on every delivery): the customer is stopped and the
// event acknowledged, never redelivered forever.
func TestWalletCredited_CommerceRefusalStopsTheCustomer(t *testing.T) {
	refusal := fmt.Errorf("%w: the legacy credit path is closed", store.ErrWalletOwnedByCommerce)
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {err: refusal}, "st-mar": {status: store.IntentSettled}})
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-jan")
}

// Two Organizations carry the credited orders. The first one's work meets an
// error or a refusal; the second is still settled. An error leaves the event
// unacknowledged, a refusal does not.
func TestWalletCredited_EveryOrganizationIsTried(t *testing.T) {
	for name, tc := range map[string]struct {
		first collectAnswer
		acked []int
	}{
		"transport error": {first: collectAnswer{err: errors.New("billing: connection refused")}},
		"store refusal":   {first: collectAnswer{err: store.ErrWalletOwnedByCommerce}, acked: []int{0}},
		"unanswered":      {first: collectAnswer{status: store.IntentRequested}},
	} {
		t.Run(name, func(t *testing.T) {
			ww := newWalletWorld(map[string]collectAnswer{"st-jan": tc.first, "st-mar": {status: store.IntentSettled}, "st-beta": {status: store.IntentSettled}})
			ww.orgs.slugs = []string{"acme", "beta"}
			ww.book.customers["beta"] = store.Customer{ID: "cust-beta", Slug: "beta"}
			ww.book.statements["cust-beta"] = []store.Statement{{ID: "st-beta", CustomerID: "cust-beta", Status: store.StatusIssued, Currency: "OMR", Total: "1.000"}}
			wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), tc.acked...)
			wantAsked(t, ww.coll, "st-jan", "st-beta")
		})
	}
}

// A sent invoice that is not yet due is still open and collected.
func TestWalletCredited_SentNotYetDueIsCollected(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-apr": {status: store.IntentSettled}})
	due := walletNow.Add(72 * time.Hour)
	ww.book.statements["cust-acme"] = []store.Statement{{ID: "st-apr", CustomerID: "cust-acme", Status: store.StatusSent, Currency: "OMR", Total: "2.000", Paid: "0", DueAt: &due}}
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-apr")
}

func TestWalletCredited_NoMatchingOrganizationAcks(t *testing.T) {
	ww := newWalletWorld(nil)
	ww.orgs.slugs = nil
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll)
}

// A list that fails says nothing about the Organizations: the event is not
// acknowledged and nothing is asked.
func TestWalletCredited_OrganizationListFailureIsUnknown(t *testing.T) {
	ww := newWalletWorld(nil)
	ww.orgs.slugs, ww.orgs.err = []string{"acme"}, errors.New("list organizations: apiserver unavailable")
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)))
	wantAsked(t, ww.coll)
}

func TestWalletCredited_CustomerLookup(t *testing.T) {
	t.Run("absent: acknowledged", func(t *testing.T) {
		ww := newWalletWorld(nil)
		ww.orgs.slugs = []string{"newco"}
		wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
		wantAsked(t, ww.coll)
	})
	t.Run("read fails: not acknowledged", func(t *testing.T) {
		ww := newWalletWorld(nil)
		ww.book.customerErr = errors.New("connection reset")
		wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)))
		wantAsked(t, ww.coll)
	})
	t.Run("statements read fails: not acknowledged", func(t *testing.T) {
		ww := newWalletWorld(nil)
		ww.book.listErr = errors.New("connection reset")
		wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)))
		wantAsked(t, ww.coll)
	})
}

func TestWalletCredited_WalletNotCommerceSkips(t *testing.T) {
	t.Run("the wallet is not owned by commerce", func(t *testing.T) {
		ww := newWalletWorld(nil)
		ww.book.commerce = false
		wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
		wantAsked(t, ww.coll)
	})
	t.Run("the route is not the wallet", func(t *testing.T) {
		ww := newWalletWorld(nil)
		ww.w.Route = fakeRoute{wallet: false}
		wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
		wantAsked(t, ww.coll)
	})
}

// The oldest invoice was paid between the list and the request (the
// collection path refuses it as a conflict): the next one is still asked.
func TestWalletCredited_StatementNoLongerOpenContinues(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("%w: a paid invoice has nothing to collect", store.ErrConflict),
		store.ErrNotFound,
		fmt.Errorf("%w: no amount", store.ErrInvalid),
	} {
		t.Run(err.Error(), func(t *testing.T) {
			ww := newWalletWorld(map[string]collectAnswer{"st-jan": {err: err}, "st-mar": {status: store.IntentSettled}})
			wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
			wantAsked(t, ww.coll, "st-jan", "st-mar")
		})
	}
}

// Another system pursues the invoices: the refusal wraps a conflict, yet it
// stops the customer instead of trying each next invoice.
func TestWalletCredited_ExternallyOwnedStops(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {err: commercial.ErrCollectionExternallyOwned}, "st-mar": {status: store.IntentSettled}})
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-jan")
}

// The request fails on billing's transport or the store: not acknowledged, so
// the bus delivers it again; the redelivery asks again and the collection
// path continues under the same wallet attempt.
func TestWalletCredited_TransportErrorRetries(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {err: errors.New("billing: connection refused")}, "st-mar": {status: store.IntentSettled}})
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)))
	wantAsked(t, ww.coll, "st-jan")
	ww.coll.answers["st-jan"] = collectAnswer{status: store.IntentSettled}
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll, "st-jan", "st-jan", "st-mar")
}

// Data that can never be read is acknowledged so it does not come back
// forever, and nothing is looked up for it.
func TestWalletCredited_MalformedIsAckedAsPoison(t *testing.T) {
	ww := newWalletWorld(nil)
	wantAcked(t, ww.run(walletMsg("e1", `{"orderIds":null,"amountMicro":1,"balanceAfterMicro":1,"cause":"voucher"}`), walletMsg("e2", `not json`)), 0, 1)
	if len(ww.orgs.asked) != 0 {
		t.Fatalf("organizations asked for %v; want none for malformed data", ww.orgs.asked)
	}
	wantAsked(t, ww.coll)
}

// The event comes again after every invoice was settled: nothing is open, so
// nothing is asked, and it is acknowledged.
func TestWalletCredited_RedeliveryAfterSettleRequestsNothing(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {status: store.IntentSettled}, "st-mar": {status: store.IntentSettled}})
	for i := range ww.book.statements["cust-acme"] {
		st := &ww.book.statements["cust-acme"][i]
		st.Status, st.Paid = store.StatusPaid, st.Total
	}
	wantAcked(t, ww.run(walletMsg("e1", walletEventJSON)), 0)
	wantAsked(t, ww.coll)
}

// walletAttempts stands in for the store side of a wallet collection: one
// open attempt per statement (WalletAttemptFor locks the statement and returns
// the open attempt; a partial unique index refuses a second, see
// TestIntegrationWalletAttemptOneOpen), whose id is the request id billing
// debits once, and a settled answer books one payment and leaves the
// statement paid, so the next listing no longer shows it open.
type walletAttempts struct {
	book     *fakeBook
	answers  map[string][]string
	attempts map[string]string
	opened   int
	booked   map[string]int
	asked    []string
}

func newWalletAttempts(book *fakeBook, answers map[string][]string) *walletAttempts {
	return &walletAttempts{book: book, answers: answers, attempts: map[string]string{}, booked: map[string]int{}}
}

func (w *walletAttempts) Request(_ context.Context, in commercial.IntentRequest) (store.PaymentIntent, error) {
	id, ok := w.attempts[in.StatementID]
	if !ok {
		w.opened++
		id = fmt.Sprintf("wa-%d", w.opened)
		w.attempts[in.StatementID] = id
	}
	w.asked = append(w.asked, in.StatementID+"/"+id)
	status := store.IntentSettled
	if q := w.answers[in.StatementID]; len(q) > 0 {
		status, w.answers[in.StatementID] = q[0], q[1:]
	}
	if status == store.IntentSettled {
		w.booked[in.StatementID]++
		delete(w.attempts, in.StatementID)
		for i, st := range w.book.statements[in.CustomerID] {
			if st.ID == in.StatementID {
				w.book.statements[in.CustomerID][i].Status, w.book.statements[in.CustomerID][i].Paid = store.StatusPaid, st.Total
			}
		}
	}
	return store.PaymentIntent{ID: id, StatementID: in.StatementID, Status: status}, nil
}

// The same event (the same message id, which is billing's outbox row id) is
// delivered twice: each open invoice is collected once, never twice. What
// makes it so is the statement's one open wallet attempt plus the invoice
// status: a settled collection leaves the invoice paid, the handler lists the
// statements afresh on every delivery and asks only for open ones, and an
// unanswered ask is continued under the same attempt id, which billing debits
// once by its request id.
func TestWalletCredited_DeliveredTwiceOneCollectionPerInvoice(t *testing.T) {
	cases := []struct {
		name      string
		answers   map[string][]string
		batches   [][]string
		wantAcked [][]int
		wantAsked []string
	}{
		{
			name:      "the second delivery comes after the first settled",
			batches:   [][]string{{"e1"}, {"e1"}},
			wantAcked: [][]int{{0}, {0}},
			wantAsked: []string{"st-jan/wa-1", "st-mar/wa-2"},
		},
		{
			name:      "both deliveries come in one batch",
			batches:   [][]string{{"e1", "e1"}},
			wantAcked: [][]int{{0, 1}},
			wantAsked: []string{"st-jan/wa-1", "st-mar/wa-2"},
		},
		{
			name:      "the first delivery is not answered and the second continues the same attempt",
			answers:   map[string][]string{"st-jan": {store.IntentRequested}},
			batches:   [][]string{{"e1"}, {"e1"}},
			wantAcked: [][]int{nil, {0}},
			wantAsked: []string{"st-jan/wa-1", "st-jan/wa-1", "st-mar/wa-2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ww := newWalletWorld(nil)
			attempts := newWalletAttempts(ww.book, tc.answers)
			ww.w.Collector = attempts
			for i, ids := range tc.batches {
				var msgs []bus.Message
				for _, id := range ids {
					msgs = append(msgs, walletMsg(id, walletEventJSON))
				}
				wantAcked(t, ww.run(msgs...), tc.wantAcked[i]...)
			}
			if !reflect.DeepEqual(attempts.asked, tc.wantAsked) {
				t.Fatalf("asked %v; want %v", attempts.asked, tc.wantAsked)
			}
			if want := map[string]int{"st-jan": 1, "st-mar": 1}; !reflect.DeepEqual(attempts.booked, want) {
				t.Fatalf("payments booked %v; want one per open invoice %v", attempts.booked, want)
			}
		})
	}
}

func TestWalletCredited_BatchAcksPerMessage(t *testing.T) {
	ww := newWalletWorld(map[string]collectAnswer{"st-jan": {status: store.IntentSettled}, "st-mar": {status: store.IntentSettled}})
	failing := &fakeOrgs{err: errors.New("apiserver unavailable")}
	ww.w.Organizations = orgsByCall{ww.orgs, failing}
	got := ww.run(walletMsg("e1", walletEventJSON), walletMsg("e2", strings.Replace(walletEventJSON, "ord-acme", "ord-other", 1)), walletMsg("e3", walletEventJSON))
	wantAcked(t, got, 0, 2)
}

// orgsByCall answers the second call from failing and every other from ok.
type orgsByCall struct{ ok, failing *fakeOrgs }

func (o orgsByCall) SlugsOfOrders(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 1 && ids[0] == "ord-other" {
		return o.failing.SlugsOfOrders(ctx, ids)
	}
	return o.ok.SlugsOfOrders(ctx, ids)
}

func TestDecodeWalletCredited(t *testing.T) {
	got, err := DecodeWalletCredited([]byte(" " + walletEventJSON + "\n"))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := WalletCredited{OrderIDs: []string{"ord-acme"}, AmountMicro: 14000000, BalanceAfterMicro: 10000, Cause: "voucher"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v; want %+v", got, want)
	}
	if got, err := DecodeWalletCredited([]byte(`{"orderIds":[],"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`)); err != nil || got.OrderIDs == nil || len(got.OrderIDs) != 0 {
		t.Fatalf("an empty order list: %+v, %v; want it accepted", got, err)
	}
	// C3 keeps an added field on v1: it is accepted and ignored.
	if got, err := DecodeWalletCredited([]byte(`{"orderIds":["ord-acme"],"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher","orgId":"x"}`)); err != nil || !reflect.DeepEqual(got.OrderIDs, []string{"ord-acme"}) {
		t.Fatalf("an unknown field: %+v, %v; want it accepted", got, err)
	}
	ids := make([]string, 51)
	for i := range ids {
		ids[i] = fmt.Sprintf("%q", fmt.Sprintf("ord-%d", i))
	}
	bad := map[string]string{
		"not json":           `not json`,
		"not an object":      `null`,
		"orderIds missing":   `{"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`,
		"orderIds null":      `{"orderIds":null,"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`,
		"amount missing":     `{"orderIds":[],"balanceAfterMicro":0,"cause":"voucher"}`,
		"balance missing":    `{"orderIds":[],"amountMicro":1,"cause":"voucher"}`,
		"cause missing":      `{"orderIds":[],"amountMicro":1,"balanceAfterMicro":0}`,
		"51 order ids":       `{"orderIds":[` + strings.Join(ids, ",") + `],"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`,
		"a blank order id":   `{"orderIds":["ord-1"," "],"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`,
		"amount zero":        `{"orderIds":[],"amountMicro":0,"balanceAfterMicro":0,"cause":"voucher"}`,
		"amount a fraction":  `{"orderIds":[],"amountMicro":1.5,"balanceAfterMicro":0,"cause":"voucher"}`,
		"another cause":      `{"orderIds":[],"amountMicro":1,"balanceAfterMicro":0,"cause":"refund"}`,
		"data after the end": walletEventJSON + `{}`,
	}
	for name, data := range bad {
		if got, err := DecodeWalletCredited([]byte(data)); err == nil {
			t.Errorf("%s: decoded %+v; want an error", name, got)
		}
	}
	fifty := `{"orderIds":[` + strings.Join(ids[:50], ",") + `],"amountMicro":1,"balanceAfterMicro":0,"cause":"voucher"}`
	if _, err := DecodeWalletCredited([]byte(fifty)); err != nil {
		t.Fatalf("50 order ids: %v; want accepted", err)
	}
}

// The Organizations of the credited orders, read live: matched on
// spec.commerce.orderID (trimmed), reported by slug, each once, sorted; a
// list that fails is an error, never an empty answer.
func TestOrganizationsByOrder_SlugsOfOrders(t *testing.T) {
	withOrder := func(id string) func(map[string]any) {
		return func(spec map[string]any) { spec["commerce"] = map[string]any{"orderID": id, "packageSKU": "plan.s"} }
	}
	renamed := orgUnstructured("beta", withOrder("ord-beta"))
	renamed.SetName("org-7f3a")
	dyn := func() *dynamicfake.FakeDynamicClient {
		return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{OrganizationGVR: "OrganizationList"},
			orgUnstructured("zeta", withOrder(" ord-zeta ")), renamed, orgUnstructured("acme", withOrder("ord-acme")),
			orgUnstructured("other", withOrder("ord-other")), orgUnstructured("bespoke", nil))
	}
	got, err := OrganizationsByOrder{Dyn: dyn()}.SlugsOfOrders(context.Background(), []string{"ord-zeta", "ord-beta", "ord-acme", "ord-missing"})
	if err != nil || !reflect.DeepEqual(got, []string{"acme", "beta", "zeta"}) {
		t.Fatalf("SlugsOfOrders = %v, %v; want [acme beta zeta]", got, err)
	}
	if got, err := (OrganizationsByOrder{Dyn: dyn()}).SlugsOfOrders(context.Background(), []string{"ord-missing"}); err != nil || len(got) != 0 {
		t.Fatalf("no Organization carries the order: %v, %v; want none", got, err)
	}
	failing := dyn()
	failing.PrependReactor("list", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if got, err := (OrganizationsByOrder{Dyn: failing}).SlugsOfOrders(context.Background(), []string{"ord-acme"}); err == nil || err.Error() != "list organizations: apiserver unavailable" || got != nil {
		t.Fatalf("list fails: %v, %v; want the error", got, err)
	}
	if _, err := (OrganizationsByOrder{}).SlugsOfOrders(context.Background(), []string{"ord-acme"}); err == nil {
		t.Fatal("no client: want an error")
	}
}
