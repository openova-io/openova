package commercial

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/commercial/external"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// fakeUplink answers every usage statement with err, or a reference.
type fakeUplink struct {
	err  error
	sent []string
}

func (f *fakeUplink) DeliverDocument(_ context.Context, env external.Envelope) (string, error) {
	f.sent = append(f.sent, env.Type+" "+env.IdempotencyKey)
	if f.err != nil {
		return "", f.err
	}
	return "parent/" + env.IdempotencyKey, nil
}

// fakeBilling is a billing-system exporter that takes every invoice.
type fakeBilling struct{ sent int }

func (f *fakeBilling) Deliver(context.Context, InvoiceDocument) (string, error) {
	f.sent++
	return fmt.Sprintf("bill-%d", f.sent), nil
}

// outboxPair queues one usage statement and one invoice and returns their ids.
func outboxPair(t *testing.T, st *store.Store) (usage, invoice int64) {
	t.Helper()
	ctx := context.Background()
	day := time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)
	if _, err := st.QueueUplinkStatement(ctx, day, "h1", func(int) ([]byte, error) { return []byte(`{"day":"2026-09-20"}`), nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRowContext(ctx, `SELECT id FROM commercial_outbox WHERE doc_type = $1`, store.OutboxUsageStatement).Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRowContext(ctx, `INSERT INTO commercial_outbox (doc_type, idempotency_key, document) VALUES ('invoice', 'inv-1', '{}') RETURNING id`).Scan(&invoice); err != nil {
		t.Fatal(err)
	}
	return usage, invoice
}

func entry(t *testing.T, st *store.Store, id int64) store.OutboxEntry {
	t.Helper()
	e, err := st.GetOutboxEntry(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// One row per wiring and answer: where the usage statement and the invoice
// stand after one delivery pass.
func TestIntegrationDeliverUsageStatementLane(t *testing.T) {
	refused := fmt.Errorf("%w: the parent closed 2026-09", external.ErrPermanent)
	superseded := fmt.Errorf("%w: the parent holds revision 4 of 2026-09-20; the next revision is sent instead", external.ErrSuperseded)
	cases := []struct {
		name           string
		uplink         *fakeUplink
		billing        *fakeBilling
		delivered      int
		usageDone      bool
		usageRef       string
		usageAttempts  int
		usageError     string
		usageParked    bool
		invoiceDone    bool
		invoiceTouched bool
	}{
		{name: "uplink only, taken", uplink: &fakeUplink{}, delivered: 1, usageDone: true, usageRef: "parent/2026-09-20/1", usageAttempts: 1},
		{name: "uplink only, refused for good", uplink: &fakeUplink{err: refused}, usageAttempts: 1, usageError: refused.Error(), usageParked: true},
		{name: "uplink only, superseded", uplink: &fakeUplink{err: superseded}, usageDone: true, usageRef: store.OutboxSuperseded + superseded.Error(), usageAttempts: 1},
		{name: "uplink only, parent down", uplink: &fakeUplink{err: errors.New("the parent did not answer")}, usageAttempts: 1, usageError: "the parent did not answer"},
		{name: "billing only", billing: &fakeBilling{}, delivered: 1, usageAttempts: 1, usageError: "this instance has no uplink to deliver its usage statements",
			invoiceDone: true, invoiceTouched: true},
		{name: "both", uplink: &fakeUplink{}, billing: &fakeBilling{}, delivered: 2, usageDone: true, usageRef: "parent/2026-09-20/1", usageAttempts: 1,
			invoiceDone: true, invoiceTouched: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := testdb.Open(t)
			usage, invoice := outboxPair(t, st)
			// Half the first backoff ahead: every queued row is due, and a
			// row that failed once is not due again on the second pass.
			d := &Deliverer{Store: st, Now: func() time.Time { return time.Now().Add(30 * time.Second) }}
			if tc.uplink != nil {
				d.Uplink = tc.uplink
			}
			if tc.billing != nil {
				d.Exporter = tc.billing
			}
			n, err := d.DeliverDue(context.Background())
			if err != nil || n != tc.delivered {
				t.Fatalf("pass = %d %v; want %d delivered", n, err, tc.delivered)
			}
			u := entry(t, st, usage)
			if (u.DeliveredAt != nil) != tc.usageDone || u.ExternalRef != tc.usageRef || u.Attempts != tc.usageAttempts || u.LastError != tc.usageError {
				t.Fatalf("usage statement = done %v ref %q attempts %d error %q; want %v %q %d %q",
					u.DeliveredAt != nil, u.ExternalRef, u.Attempts, u.LastError, tc.usageDone, tc.usageRef, tc.usageAttempts, tc.usageError)
			}
			if tc.usageDone && tc.usageError == "" && u.LastError != "" {
				t.Fatalf("a delivered statement kept an error: %q", u.LastError)
			}
			if !tc.usageDone && !u.NextAttemptAt.After(time.Now()) {
				t.Fatalf("a statement to retry is due again at once: %v", u.NextAttemptAt)
			}
			if parked := u.NextAttemptAt.Equal(store.OutboxNeverDue); parked != tc.usageParked {
				t.Fatalf("usage statement never due again = %v (next attempt %v); want %v", parked, u.NextAttemptAt, tc.usageParked)
			}
			inv := entry(t, st, invoice)
			if (inv.DeliveredAt != nil) != tc.invoiceDone || (inv.Attempts > 0) != tc.invoiceTouched {
				t.Fatalf("invoice = done %v attempts %d; want done %v, touched %v", inv.DeliveredAt != nil, inv.Attempts, tc.invoiceDone, tc.invoiceTouched)
			}
			if tc.uplink != nil && (len(tc.uplink.sent) != 1 || tc.uplink.sent[0] != "usage-statement 2026-09-20/1") {
				t.Fatalf("the uplink was given %v; want the one usage statement", tc.uplink.sent)
			}
			if again, _ := d.DeliverDue(context.Background()); again != 0 || (tc.uplink != nil && (tc.usageDone || tc.usageParked) && len(tc.uplink.sent) != 1) {
				t.Fatalf("a second pass delivered %d, uplink given %v; a refused, superseded or delivered statement is not sent again", again, tc.uplink.sent)
			}
		})
	}
}

// The operator's Retry of a usage statement goes through the uplink even with
// no billing-system exporter; an invoice still needs one.
func TestIntegrationDeliverOneUsesTheUplink(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	usage, invoice := outboxPair(t, st)
	none := &Deliverer{Store: st}
	if _, err := none.DeliverOne(ctx, usage); err == nil {
		t.Fatal("retry with neither an uplink nor an exporter delivered")
	}
	up := &fakeUplink{}
	d := &Deliverer{Store: st, Uplink: up}
	if _, err := d.DeliverOne(ctx, invoice); err == nil {
		t.Fatal("an invoice was retried with no billing-system exporter")
	}
	e, err := d.DeliverOne(ctx, usage)
	if err != nil || e.DeliveredAt == nil || e.ExternalRef != "parent/2026-09-20/1" {
		t.Fatalf("retry of the statement = %+v %v; want it delivered through the uplink", e, err)
	}
	if inv := entry(t, st, invoice); inv.Attempts != 0 || inv.DeliveredAt != nil {
		t.Fatalf("the refused retry touched the invoice: %+v", inv)
	}
}
