package store

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// outboxIDArg matches a 26-character Crockford identifier.
type outboxIDArg struct{}

func (outboxIDArg) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok || len(s) != 26 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune(crockford, c) {
			return false
		}
	}
	return true
}

// walletCreditedArg matches the encoded data of the event exactly, including
// an empty order list encoded as [] rather than null.
type walletCreditedArg struct{ want WalletCredited }

func (a walletCreditedArg) Match(v driver.Value) bool {
	b, ok := v.([]byte)
	if !ok {
		return false
	}
	var got WalletCredited
	if err := json.Unmarshal(b, &got); err != nil {
		return false
	}
	return reflect.DeepEqual(got, a.want)
}

// newestOrdersSQL is the whole completed-orders read, anchored at both ends:
// the newest 50 first. sqlmock folds white space before it matches, so a
// changed ORDER BY or LIMIT fails the match.
var newestOrdersSQL = `^` + regexp.QuoteMeta(`SELECT id FROM orders WHERE customer_id = $1 AND status = 'completed' ORDER BY created_at DESC LIMIT $2`) + `$`

// expectNewestOrders programs the completed-orders read with the literal
// bound of 50, the schema's maxItems.
func expectNewestOrders(mock sqlmock.Sqlmock, custID string) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(newestOrdersSQL).WithArgs(custID, 50)
}

// expectWalletCredited programs the completed-orders read and the outbox
// insert of insertWalletCreditedTx.
func expectWalletCredited(mock sqlmock.Sqlmock, custID string, orders []string, want WalletCredited) {
	rows := sqlmock.NewRows([]string{"id"})
	for _, o := range orders {
		rows.AddRow(o)
	}
	expectNewestOrders(mock, custID).WillReturnRows(rows)
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO event_outbox (id, subject, payload) VALUES ($1, $2, $3)`)).
		WithArgs(outboxIDArg{}, WalletCreditedSubject, walletCreditedArg{want: want}).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// expectOrderPlaced programs the two statements of insertOrderPlacedTx: the
// Organization's order lock and the outbox insert.
func expectOrderPlaced(mock sqlmock.Sqlmock, tenantID string, payload driver.Value) {
	expectOrderLock(mock, tenantID).WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlacedInsert(mock, tenantID, payload).WillReturnResult(sqlmock.NewResult(0, 1))
}

func expectOrderLock(mock sqlmock.Sqlmock, tenantID string) *sqlmock.ExpectedExec {
	return mock.ExpectExec(regexp.QuoteMeta(`SELECT pg_advisory_xact_lock(`)).WithArgs(tenantID)
}

func expectOrderPlacedInsert(mock sqlmock.Sqlmock, tenantID string, payload driver.Value) *sqlmock.ExpectedExec {
	return mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO event_outbox (id, subject, ce_subject, payload, created_at)`)).
		WithArgs(outboxIDArg{}, OrderPlacedSubject, tenantID, payload)
}

// jsonArg matches an encoded payload by its content.
type jsonArg string

func (a jsonArg) Match(v driver.Value) bool {
	b, ok := v.([]byte)
	if !ok {
		return false
	}
	var got, want any
	if json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(a), &want) != nil {
		return false
	}
	return reflect.DeepEqual(got, want)
}

func expectBalance(mock sqlmock.Sqlmock, custID string, micro int64) {
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COALESCE(CAST(SUM(amount_omr) AS BIGINT) * 1000000`)).
		WithArgs(custID, "OMR").WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(micro))
}

// expectRedeemBegins opens a RedeemPromoCode transaction: the customer's row is
// locked before the voucher's.
func expectRedeemBegins(mock sqlmock.Sqlmock, custID string) {
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`SELECT 1 FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs(custID).WillReturnResult(sqlmock.NewResult(0, 1))
}

func newMock(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db), mock
}

func metOrFail(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// The credit row and the event row commit in one transaction; the event
// carries the credit, the balance after it and the customer's completed
// orders newest first.
func TestRedeemPromoCode_WritesWalletCreditedInTheSameTransaction(t *testing.T) {
	s, mock := newMock(t)
	expectRedeemBegins(mock, "cust")
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	expectBalance(mock, "cust", 12000000)
	expectWalletCredited(mock, "cust", []string{"o2", "o1"}, WalletCredited{
		OrderIDs: []string{"o2", "o1"}, AmountMicro: 10000000, BalanceAfterMicro: 12000000, Cause: "voucher",
	})
	mock.ExpectCommit()

	credit, err := s.RedeemPromoCode(context.Background(), "cust", "TENOFF")
	if err != nil || credit != 10 {
		t.Fatalf("want credit 10, got %d, %v", credit, err)
	}
	metOrFail(t, mock)
}

// A failed write of the event undoes the redemption: no credit without its
// event.
func TestRedeemPromoCode_OutboxInsertFails_RollsBackRedemption(t *testing.T) {
	s, mock := newMock(t)
	expectRedeemBegins(mock, "cust")
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	expectBalance(mock, "cust", 10000000)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM orders WHERE customer_id = $1`)).
		WithArgs("cust", walletCreditedOrderLimit).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO event_outbox`)).WillReturnError(errors.New("disk full"))
	mock.ExpectRollback()

	credit, err := s.RedeemPromoCode(context.Background(), "cust", "TENOFF")
	if err == nil || credit != 0 {
		t.Fatalf("want an error and no credit, got %d, %v", credit, err)
	}
	metOrFail(t, mock)
}

// A voucher worth nothing credits nothing and writes no event.
func TestRedeemPromoCode_ZeroCreditWritesNoEvent(t *testing.T) {
	s, mock := newMock(t)
	expectRedeemBegins(mock, "cust")
	expectRedeemInTx(mock, "cust", "FREE", 0)
	mock.ExpectCommit()

	credit, err := s.RedeemPromoCode(context.Background(), "cust", "FREE")
	if err != nil || credit != 0 {
		t.Fatalf("want credit 0 and no error, got %d, %v", credit, err)
	}
	metOrFail(t, mock)
}

// A failed read of the orders is unknown, never an empty list: the
// transaction rolls back and no event is written.
func TestWalletCredited_OrdersReadFails_RollsBack(t *testing.T) {
	s, mock := newMock(t)
	expectRedeemBegins(mock, "cust")
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	expectBalance(mock, "cust", 10000000)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM orders WHERE customer_id = $1`)).
		WithArgs("cust", walletCreditedOrderLimit).WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	if _, err := s.RedeemPromoCode(context.Background(), "cust", "TENOFF"); err == nil {
		t.Fatal("want an error when the orders cannot be read")
	}
	metOrFail(t, mock)
}

// The checkout writes the event after the order and the debit: the new order
// is in orderIds and the balance is the balance after the debit; an empty
// earlier history still encodes the list as [].
func TestCreditOnlyCheckout_VoucherCovers_WritesWalletCreditedAfterTheOrder(t *testing.T) {
	s, mock := newMock(t)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, false)
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	expectBalance(mock, "cust", 15000000)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-v", time.Now()))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)`)).
		WithArgs("cust", int64(-13990000), "order-payment", "order-v", "OMR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectWalletCredited(mock, "cust", []string{"order-v"}, WalletCredited{
		OrderIDs: []string{"order-v"}, AmountMicro: 10000000, BalanceAfterMicro: 1010000, Cause: "voucher",
	})
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	after, err := s.CreditOnlyCheckout(context.Background(), order, nil)
	if err != nil || after != 1010000 {
		t.Fatalf("want balance-after 1010000, got %d, %v", after, err)
	}
	metOrFail(t, mock)

	// An empty order list is [] on the wire.
	if !(walletCreditedArg{want: WalletCredited{OrderIDs: []string{}, Cause: "voucher"}}).Match([]byte(`{"orderIds":[],"amountMicro":0,"balanceAfterMicro":0,"cause":"voucher"}`)) {
		t.Fatal("matcher must accept an empty list")
	}
	if (walletCreditedArg{want: WalletCredited{OrderIDs: []string{}, Cause: "voucher"}}).Match([]byte(`{"orderIds":null,"amountMicro":0,"balanceAfterMicro":0,"cause":"voucher"}`)) {
		t.Fatal("matcher must refuse null in place of an empty list")
	}
}

// The identifier is a ULID: Crockford base32, time first, so a later
// millisecond sorts after an earlier one.
func TestNewOutboxID_IsATimeOrderedULID(t *testing.T) {
	var zero, ones [16]byte
	for i := range ones {
		ones[i] = 0xFF
	}
	if got := encodeULID(zero); got != "00000000000000000000000000" {
		t.Fatalf("zero: %s", got)
	}
	if got := encodeULID(ones); got != "7ZZZZZZZZZZZZZZZZZZZZZZZZZ" {
		t.Fatalf("ones: %s", got)
	}
	var one [16]byte
	one[15] = 1
	if got := encodeULID(one); got != "00000000000000000000000001" {
		t.Fatalf("one: %s", got)
	}
	t0 := time.UnixMilli(1700000000000)
	a, err := newOutboxID(t0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newOutboxID(t0.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if !(outboxIDArg{}).Match(a) || a[:10] >= b[:10] {
		t.Fatalf("want ordered ULIDs, got %s then %s", a, b)
	}
	// 1700000000000 ms is 01HF7YAT00 in the time part.
	if a[:10] != "01HF7YAT00" {
		t.Fatalf("time part: %s", a[:10])
	}
}

// The relay's reads and writes of the outbox.
func TestOutboxStore_ListMarkRecord(t *testing.T) {
	s, mock := newMock(t)
	at := time.Unix(1700000000, 0).UTC()
	mock.ExpectQuery(regexp.QuoteMeta(`FROM event_outbox WHERE published_at IS NULL ORDER BY created_at, id LIMIT $1`)).
		WithArgs(25).
		WillReturnRows(sqlmock.NewRows([]string{"id", "subject", "ce_subject", "payload", "created_at", "attempts"}).
			AddRow("A", WalletCreditedSubject, "", []byte(`{"x":1}`), at, 2))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE event_outbox SET published_at = now(), last_error = '' WHERE id = $1 AND published_at IS NULL`)).
		WithArgs("A").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE event_outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`)).
		WithArgs("B", "nats down").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(`FROM event_outbox`)).WillReturnError(errors.New("gone"))

	ctx := context.Background()
	got, err := s.ListDueOutbox(ctx, 25)
	want := []OutboxEvent{{ID: "A", Subject: WalletCreditedSubject, Payload: json.RawMessage(`{"x":1}`), CreatedAt: at, Attempts: 2}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("list: got %+v, %v", got, err)
	}
	if err := s.MarkOutboxPublished(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOutboxFailure(ctx, "B", "nats down"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListDueOutbox(ctx, 25); err == nil {
		t.Fatal("want the list error")
	}
	metOrFail(t, mock)
}

// voucherCheckout is the order of the checkout tests below: 13.990 paid with
// the voucher TENOFF of 10.
func voucherCheckout() *Order {
	return &Order{CustomerID: "cust", TenantID: "tenant", PlanID: "xl", AmountBaisa: 13990,
		Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
}

func expectLockCustomer(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id FROM customers WHERE id = $1 FOR UPDATE`)).
		WithArgs("cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("cust"))
	expectTenantPaid(mock, false)
}

func expectOrderInsert(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO orders`))
}

func expectCheckoutDebit(mock sqlmock.Sqlmock) *sqlmock.ExpectedExec {
	return mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, currency)`)).
		WithArgs("cust", int64(-13990000), "order-payment", "order-v", "OMR")
}

func orderRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "created_at"}).AddRow("order-v", time.Now())
}

// The voucher's credit and its event commit together or not at all in
// CreditOnlyCheckout, the only production writer of the event. Each case
// fails one statement: the transaction rolls back, nothing commits, and
// sqlmock refuses any statement after the failed one, so an event is never
// written after a credit that failed, and a credit never commits after an
// event that failed.
func TestCreditOnlyCheckout_CreditAndEventCommitTogether(t *testing.T) {
	boom := errors.New("boom")
	upToTheDebit := func(m sqlmock.Sqlmock) {
		expectLockCustomer(m)
		expectRedeemInTx(m, "cust", "TENOFF", 10)
		expectBalance(m, "cust", 15000000)
		expectOrderInsert(m).WillReturnRows(orderRow())
		expectCheckoutDebit(m).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	cases := []struct {
		name    string
		program func(m sqlmock.Sqlmock)
	}{
		{"no credit without its event: the event write fails", func(m sqlmock.Sqlmock) {
			upToTheDebit(m)
			expectNewestOrders(m, "cust").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("order-v"))
			m.ExpectExec(regexp.QuoteMeta(`INSERT INTO event_outbox (id, subject, payload) VALUES ($1, $2, $3)`)).
				WillReturnError(boom)
		}},
		{"no credit without its event: the orders read fails", func(m sqlmock.Sqlmock) {
			upToTheDebit(m)
			expectNewestOrders(m, "cust").WillReturnError(boom)
		}},
		{"no paid order without its event: the event write fails", func(m sqlmock.Sqlmock) {
			upToTheDebit(m)
			expectWalletCredited(m, "cust", []string{"order-v"}, WalletCredited{
				OrderIDs: []string{"order-v"}, AmountMicro: 10000000, BalanceAfterMicro: 1010000, Cause: "voucher",
			})
			expectOrderLock(m, "tenant").WillReturnResult(sqlmock.NewResult(0, 1))
			expectOrderPlacedInsert(m, "tenant", sqlmock.AnyArg()).WillReturnError(boom)
		}},
		{"no paid order without its event: the order lock fails", func(m sqlmock.Sqlmock) {
			upToTheDebit(m)
			expectWalletCredited(m, "cust", []string{"order-v"}, WalletCredited{
				OrderIDs: []string{"order-v"}, AmountMicro: 10000000, BalanceAfterMicro: 1010000, Cause: "voucher",
			})
			expectOrderLock(m, "tenant").WillReturnError(boom)
		}},
		{"no event without its credit: the voucher credit fails", func(m sqlmock.Sqlmock) {
			expectLockCustomer(m)
			m.ExpectQuery(regexp.QuoteMeta(`SELECT credit_omr, currency, active, max_redemptions, times_redeemed, deleted_at FROM promo_codes WHERE code = $1 FOR UPDATE`)).
				WithArgs("TENOFF").
				WillReturnRows(sqlmock.NewRows([]string{"credit_omr", "currency", "active", "max_redemptions", "times_redeemed", "deleted_at"}).
					AddRow(10, "OMR", true, 1, 0, nil))
			m.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*) FROM promo_redemptions`)).
				WithArgs("cust", "TENOFF").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			m.ExpectExec(regexp.QuoteMeta(`INSERT INTO promo_redemptions`)).
				WithArgs("cust", "TENOFF").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectExec(regexp.QuoteMeta(`UPDATE promo_codes SET times_redeemed`)).
				WithArgs("TENOFF").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectExec(regexp.QuoteMeta(`INSERT INTO credit_ledger (customer_id, amount_omr, reason)`)).
				WithArgs("cust", 10, "promo:TENOFF").WillReturnError(boom)
		}},
		{"no event without its credit: the balance is short", func(m sqlmock.Sqlmock) {
			expectLockCustomer(m)
			expectRedeemInTx(m, "cust", "TENOFF", 10)
			expectBalance(m, "cust", 11000000)
		}},
		{"no event without its credit: the order fails", func(m sqlmock.Sqlmock) {
			expectLockCustomer(m)
			expectRedeemInTx(m, "cust", "TENOFF", 10)
			expectBalance(m, "cust", 15000000)
			expectOrderInsert(m).WillReturnError(boom)
		}},
		{"no event without its credit: the debit fails", func(m sqlmock.Sqlmock) {
			expectLockCustomer(m)
			expectRedeemInTx(m, "cust", "TENOFF", 10)
			expectBalance(m, "cust", 15000000)
			expectOrderInsert(m).WillReturnRows(orderRow())
			expectCheckoutDebit(m).WillReturnError(boom)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, mock := newMock(t)
			mock.ExpectBegin()
			c.program(mock)
			mock.ExpectRollback()
			after, err := s.CreditOnlyCheckout(context.Background(), voucherCheckout(), nil)
			if err == nil || after != 0 {
				t.Fatalf("want an error and no balance, got %d, %v", after, err)
			}
			// The error is the failed statement's own: a checkout that went
			// on past it would fail on a statement sqlmock refuses instead.
			var short *InsufficientCreditError
			if !errors.Is(err, boom) && !errors.As(err, &short) {
				t.Fatalf("CreditOnlyCheckout returned %v; want the error of the statement that failed, not of one run after it", err)
			}
			metOrFail(t, mock)
		})
	}
}

// A checkout without a voucher credits nothing and writes no wallet event, only
// the paid order's: sqlmock refuses the orders read and any other outbox insert.
func TestCreditOnlyCheckout_NoVoucherWritesNoWalletEvent(t *testing.T) {
	s, mock := newMock(t)
	mock.ExpectBegin()
	expectLockCustomer(mock)
	expectBalance(mock, "cust", 15000000)
	expectOrderInsert(mock).WillReturnRows(orderRow())
	expectCheckoutDebit(mock).WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	order := voucherCheckout()
	order.PromoCode = ""
	after, err := s.CreditOnlyCheckout(context.Background(), order, nil)
	if err != nil || after != 1010000 {
		t.Fatalf("want balance-after 1010000, got %d, %v", after, err)
	}
	metOrFail(t, mock)
}

// wholeOrderPlaced is the event of the order that
// TestCreditOnlyCheckout_OrderPlacedCarriesTheWholeOrder pays.
const wholeOrderPlaced = `{
	"id": "order-v", "order_id": "order-v", "customer_id": "cust", "tenant_id": "tenant", "plan_id": "xl",
	"apps": ["blog"], "addons": ["backup"], "topology": "single-region",
	"amount_omr": 14, "amount_baisa": 13990, "currency": "OMR", "status": "completed",
	"subdomain": "acme", "app_configs": {"blog": {"title": "Acme"}},
	"price_source": "offer:7", "offer_version": 7, "package_sku": "plan.xl", "addon_lines": [],
	"overage_mode": "cap", "grow_ceiling": null, "spend_limit_month": "25.000", "prepaid_amount": "4.490",
	"change": null
}`

// The stored example, which the consumers' tests read, has the fields that are
// sent, no more and no fewer.
func TestOrderPlacedExampleHasTheFieldsSent(t *testing.T) {
	fields := func(raw []byte) map[string]bool {
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for name := range data {
			names[name] = true
		}
		return names
	}
	var example events.Event
	if err := json.Unmarshal(outboxtest.Example(t, OrderPlacedSubject), &example); err != nil {
		t.Fatal(err)
	}
	if got, want := fields(example.Data), fields([]byte(wholeOrderPlaced)); !reflect.DeepEqual(got, want) {
		t.Errorf("the example has the fields\n%v, billing sends\n%v", got, want)
	}
}

// The paid order's event carries the order as it was stored, the price it was
// charged at and what the caller read from the tenant service.
func TestCreditOnlyCheckout_OrderPlacedCarriesTheWholeOrder(t *testing.T) {
	s, mock := newMock(t)
	mock.ExpectBegin()
	expectLockCustomer(mock)
	expectBalance(mock, "cust", 15000000)
	expectOrderInsert(mock).WillReturnRows(orderRow())
	expectCheckoutDebit(mock).WillReturnResult(sqlmock.NewResult(0, 1))
	expectOrderPlaced(mock, "tenant", jsonArg(wholeOrderPlaced))
	mock.ExpectCommit()

	order := voucherCheckout()
	order.PromoCode = ""
	order.Apps, order.Addons, order.Topology = json.RawMessage(`["blog"]`), json.RawMessage(`["backup"]`), "single-region"
	order.AmountOMR, order.PriceSource, order.OfferVersion, order.PackageSKU = 14, "offer:7", 7, "plan.xl"
	order.OverageMode, order.SpendLimitMonth, order.PrepaidBaisa = "cap", "25.000", 4490
	order.Setup = OrderSetup{Subdomain: "acme", AppConfigs: map[string]map[string]any{"blog": {"title": "Acme"}}}
	if _, err := s.CreditOnlyCheckout(context.Background(), order, nil); err != nil {
		t.Fatal(err)
	}
	metOrFail(t, mock)
}

// The event carries the newest 50 completed orders, newest first, in the
// order the read returns them: the read asks for the newest first and at
// most 50 (expectNewestOrders anchors the whole statement), and the event
// keeps that order. The order of a real table is proven by
// TestIntegrationWalletCredited_TheNewestFiftyOrdersNewestFirst.
func TestCreditOnlyCheckout_EventKeepsTheNewestFiftyInOrder(t *testing.T) {
	s, mock := newMock(t)
	mock.ExpectBegin()
	expectLockCustomer(mock)
	expectRedeemInTx(mock, "cust", "TENOFF", 10)
	expectBalance(mock, "cust", 15000000)
	expectOrderInsert(mock).WillReturnRows(orderRow())
	expectCheckoutDebit(mock).WillReturnResult(sqlmock.NewResult(0, 1))
	newest := []string{"order-v"}
	for i := 49; i >= 1; i-- {
		newest = append(newest, fmt.Sprintf("o%02d", i))
	}
	expectWalletCredited(mock, "cust", newest, WalletCredited{
		OrderIDs: newest, AmountMicro: 10000000, BalanceAfterMicro: 1010000, Cause: "voucher",
	})
	expectOrderPlaced(mock, "tenant", sqlmock.AnyArg())
	mock.ExpectCommit()

	if _, err := s.CreditOnlyCheckout(context.Background(), voucherCheckout(), nil); err != nil {
		t.Fatal(err)
	}
	metOrFail(t, mock)
	if len(newest) != 50 || newest[1] != "o49" || newest[49] != "o01" {
		t.Fatalf("fixture: %d ids, %v", len(newest), newest[:2])
	}
}
