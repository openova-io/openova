package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

const eventSubject = "catalyst.entitlement.decision.v1"

func dueIDs(t *testing.T, st *store.Store) []string {
	t.Helper()
	due, err := st.DueEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range due {
		out = append(out, e.ID)
	}
	return out
}

// TestEventOutbox_WrittenInTheTransactionOfTheChange: the event is part of
// the writer's transaction: invisible before the commit, there with its
// state change after it, and gone with it after a rollback.
func TestEventOutbox_WrittenInTheTransactionOfTheChange(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	customers := func() int {
		var n int
		if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM customers WHERE slug IN ('kept', 'dropped')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct {
		slug   string
		commit bool
	}{{"kept", true}, {"dropped", false}} {
		tx, err := st.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO customers (slug, name, admin_email) VALUES ($1, $1, 'owner@example.test')`, c.slug); err != nil {
			t.Fatal(err)
		}
		id, err := store.EnqueueEvent(ctx, tx, eventSubject, c.slug, json.RawMessage(`{"organization":"`+c.slug+`"}`))
		if err != nil {
			t.Fatalf("%s: enqueue: %v", c.slug, err)
		}
		if got := dueIDs(t, st); len(got) != 0 && c.commit {
			t.Errorf("%s: the event is visible before its transaction commits: %v", c.slug, got)
		}
		if c.commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		e, err := st.EventByID(ctx, id)
		switch {
		case c.commit && err != nil:
			t.Errorf("%s: the committed event: %v", c.slug, err)
		case c.commit && (e.Subject != eventSubject || e.CESubject != "kept" || string(e.Payload) != `{"organization": "kept"}` || e.PublishedAt != nil || e.Attempts != 0):
			t.Errorf("%s: the committed event reads %+v", c.slug, e)
		case !c.commit && !errors.Is(err, store.ErrNotFound):
			t.Errorf("%s: the rolled-back event: %+v, %v; want not found", c.slug, e, err)
		}
	}
	if n := customers(); n != 1 {
		t.Errorf("customers after one commit and one rollback: %d; want 1", n)
	}
	if got := dueIDs(t, st); len(got) != 1 {
		t.Errorf("waiting events: %v; want the committed one", got)
	}
}

// TestEventOutbox_OrderRefusalsAndMarks: events wait in the order they were
// written, a subject outside contract C3 and a payload that is not an
// object are refused, a failed attempt is counted on a waiting row only, and
// a row marked published leaves the waiting list and keeps its first time.
func TestEventOutbox_OrderRefusalsAndMarks(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	enqueue := func(subject, payload string) (string, error) {
		tx, err := st.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := store.EnqueueEvent(ctx, tx, subject, "", json.RawMessage(payload))
		if err != nil {
			_ = tx.Rollback()
			return "", err
		}
		return id, tx.Commit()
	}
	for _, bad := range []struct{ subject, payload string }{
		{"billing.decision", `{}`}, {"catalyst.Entitlement.decision.v1", `{}`}, {eventSubject, `[1]`}, {eventSubject, `null`}, {eventSubject, `{`},
	} {
		if _, err := enqueue(bad.subject, bad.payload); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("enqueue %q %s: %v; want ErrInvalid", bad.subject, bad.payload, err)
		}
	}
	if _, err := store.EnqueueEvent(ctx, nil, eventSubject, "", json.RawMessage(`{}`)); err == nil {
		t.Error("an event without the transaction of its change was written")
	}
	var written []string
	for _, p := range []string{`{"n":1}`, `{"n":2}`, `{"n":3}`} {
		id, err := enqueue(eventSubject, p)
		if err != nil {
			t.Fatal(err)
		}
		written = append(written, id)
	}
	if got := dueIDs(t, st); len(got) != 3 || got[0] != written[0] || got[1] != written[1] || got[2] != written[2] {
		t.Fatalf("waiting events %v; want %v, in the order written", got, written)
	}
	if err := st.MarkEventFailed(ctx, written[0], "nats: no responders available for request"); err != nil {
		t.Fatal(err)
	}
	if e, _ := st.EventByID(ctx, written[0]); e.Attempts != 1 || e.LastError != "nats: no responders available for request" || e.PublishedAt != nil {
		t.Errorf("after a failed attempt: %+v", e)
	}
	if err := st.MarkPublished(ctx, written[0]); err != nil {
		t.Fatal(err)
	}
	first, _ := st.EventByID(ctx, written[0])
	if first.PublishedAt == nil {
		t.Fatal("the marked event has no published time")
	}
	if err := st.MarkPublished(ctx, written[0]); err != nil {
		t.Errorf("a second mark: %v", err)
	}
	if again, _ := st.EventByID(ctx, written[0]); again.PublishedAt == nil || !again.PublishedAt.Equal(*first.PublishedAt) {
		t.Errorf("a second mark moved the published time: %v, then %v", first.PublishedAt, again.PublishedAt)
	}
	if err := st.MarkEventFailed(ctx, written[0], "late"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a failed attempt on a published event: %v; want ErrNotFound", err)
	}
	if got := dueIDs(t, st); len(got) != 2 || got[0] != written[1] {
		t.Errorf("waiting events after the mark: %v; want %v", got, written[1:])
	}
	if err := st.MarkPublished(ctx, "01JZZZZZZZZZZZZZZZZZZZZZZZ"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("mark of an unknown event: %v; want ErrNotFound", err)
	}
}
