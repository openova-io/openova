package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/billing/store"
)

// The messages of billing's outbox are fixed here byte by byte, written out as
// text and not built from the relay's own types: a move of the relay, of its
// table or of its envelope that changes one byte on the bus fails here.

// TestOutboxRelay_GoldenBytes fixes the message of a row for each part of the
// envelope that can differ: a payload with characters the encoder escapes, a
// time outside UTC, and a row with a CloudEvents subject.
func TestOutboxRelay_GoldenBytes(t *testing.T) {
	muscat := time.FixedZone("+04", 4*60*60)
	for name, tc := range map[string]struct {
		row  store.OutboxEvent
		want string
	}{
		"wallet credited": {
			row: store.OutboxEvent{
				ID: "01JGFJJZ00ABCDEFGHJKMNPQRS", Subject: store.WalletCreditedSubject,
				Payload:   json.RawMessage(`{"cause": "voucher", "orderIds": ["order-2", "order-1"], "amountMicro": 5000000, "balanceAfterMicro": 7500000}`),
				CreatedAt: time.Date(2027, 1, 2, 3, 4, 5, 678901000, time.UTC),
			},
			want: `{"specversion":"1.0","id":"01JGFJJZ00ABCDEFGHJKMNPQRS","type":"io.openova.catalyst.wallet.credited.v1","source":"billing/sovereign.example","time":"2027-01-02T03:04:05.678901Z","datacontenttype":"application/json","data":{"cause":"voucher","orderIds":["order-2","order-1"],"amountMicro":5000000,"balanceAfterMicro":7500000}}`,
		},
		"escaped characters, a time outside UTC, a CloudEvents subject": {
			row: store.OutboxEvent{
				ID: "01JGFJJZ01ABCDEFGHJKMNPQRS", Subject: store.WalletCreditedSubject, CESubject: "customer-1",
				Payload:   json.RawMessage(`{"cause":"a<b>&c","orderIds":[]}`),
				CreatedAt: time.Date(2027, 1, 2, 3, 4, 5, 0, muscat),
				Attempts:  3,
			},
			want: `{"specversion":"1.0","id":"01JGFJJZ01ABCDEFGHJKMNPQRS","type":"io.openova.catalyst.wallet.credited.v1","source":"billing/sovereign.example","subject":"customer-1","time":"2027-01-01T23:04:05Z","datacontenttype":"application/json","data":{"cause":"a\u003cb\u003e\u0026c","orderIds":[]}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := &fakeOutbox{rows: []store.OutboxEvent{tc.row}, marked: map[string]bool{}, failures: map[string]string{}}
			bus := &fakeBus{}
			relay := &OutboxRelay{Store: out, Publisher: bus, Source: "billing/sovereign.example"}
			if n, err := relay.Sweep(context.Background()); err != nil || n != 1 {
				t.Fatalf("Sweep = %d, %v; want 1, nil", n, err)
			}
			assertMessage(t, bus.sent, tc.row.ID, tc.want)
		})
	}
}

// TestOutboxRelay_GoldenBytesFromTheDatabase fixes the message of a voucher's
// credit over the whole way: the transaction that redeems the voucher, the row
// in PostgreSQL, the relay over the real store.
func TestOutboxRelay_GoldenBytesFromTheDatabase(t *testing.T) {
	db := outboxBytesSchema(t)
	ctx := context.Background()
	st := store.New(db)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	customer := &store.Customer{UserID: "user-1", TenantID: "tenant-1", Email: "user@example.com"}
	if err := st.CreateCustomer(ctx, customer); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	if err := st.UpsertPromoCode(ctx, &store.PromoCode{Code: "GOLDEN", CreditOMR: 5, PlanTier: "m", Active: true, MaxRedemptions: 1}); err != nil {
		t.Fatalf("voucher: %v", err)
	}
	if _, err := st.RedeemPromoCode(ctx, customer.ID, "GOLDEN"); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	// The identifier and the time are the transaction's own: replace both by
	// fixed values, so that the message can be written out below.
	const id = "01JGFJJZ00ABCDEFGHJKMNPQRS"
	res, err := db.ExecContext(ctx, `UPDATE event_outbox SET id = $1, created_at = '2027-01-02 07:04:05.678901+04'`, id)
	if err != nil {
		t.Fatalf("fix the row: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("the redemption wrote %d outbox rows, want 1", n)
	}

	bus := &fakeBus{}
	relay := &OutboxRelay{Store: st, Publisher: bus, Source: "billing"}
	if n, err := relay.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1, nil", n, err)
	}
	assertMessage(t, bus.sent, id,
		`{"specversion":"1.0","id":"01JGFJJZ00ABCDEFGHJKMNPQRS","type":"io.openova.catalyst.wallet.credited.v1","source":"billing","time":"2027-01-02T03:04:05.678901Z","datacontenttype":"application/json","data":{"cause":"voucher","orderIds":[],"amountMicro":5000000,"balanceAfterMicro":5000000}}`)
}

func assertMessage(t *testing.T, sent []sentMsg, id, want string) {
	t.Helper()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent, want 1", len(sent))
	}
	if sent[0].subject != "catalyst.wallet.credited.v1" || sent[0].msgID != id {
		t.Errorf("sent on %q with message id %q, want catalyst.wallet.credited.v1 and %q", sent[0].subject, sent[0].msgID, id)
	}
	if got := string(sent[0].body); got != want {
		t.Errorf("the message changed\n got %s\nwant %s", got, want)
	}
}

// outboxBytesSchema opens BILLING_TEST_PG_URL on a schema of its own, which is
// dropped when the test ends.
func outboxBytesSchema(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("BILLING_TEST_PG_URL")
	if base == "" {
		t.Skip("BILLING_TEST_PG_URL not set")
	}
	ctrl, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	schema := fmt.Sprintf("outbox_bytes_%d", time.Now().UnixNano())
	if _, err := ctrl.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse the test URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open the schema: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		if _, err := ctrl.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Errorf("drop schema: %v", err)
		}
		_ = ctrl.Close()
	})
	return db
}
