package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// Every test of the relay runs twice: over an outbox in memory, so it runs
// on every pull request, and over the real store (PostgreSQL, the database
// of CHARGEBACK_TEST_DATABASE_URL; skipped without it), where each event is
// written in the transaction of a state change, a new customer.

// testOutbox is an outbox a test writes events into.
type testOutbox interface {
	Outbox
	// write commits one state change and its event, and returns the id.
	write(t *testing.T, subject, ceSubject, payload string) string
	get(t *testing.T, id string) store.OutboxEvent
	// reopen is the outbox a restarted process reads: the same rows.
	reopen(t *testing.T) testOutbox
}

type memOutbox struct {
	mu   *sync.Mutex
	rows *[]store.OutboxEvent
}

func newMemOutbox() memOutbox {
	return memOutbox{mu: &sync.Mutex{}, rows: &[]store.OutboxEvent{}}
}

func (m memOutbox) write(t *testing.T, subject, ceSubject, payload string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := store.NewEventID()
	*m.rows = append(*m.rows, store.OutboxEvent{ID: id, Subject: subject, CESubject: ceSubject, Payload: json.RawMessage(payload), CreatedAt: time.Now().UTC()})
	return id
}

func (m memOutbox) get(t *testing.T, id string) store.OutboxEvent {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range *m.rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("no outbox row %s", id)
	return store.OutboxEvent{}
}

func (m memOutbox) reopen(*testing.T) testOutbox { return m }

func (m memOutbox) DueEvents(_ context.Context, limit int) ([]store.OutboxEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.OutboxEvent
	for _, r := range *m.rows {
		if r.PublishedAt == nil && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m memOutbox) MarkPublished(_ context.Context, id string) error {
	return m.update(id, func(r *store.OutboxEvent) {
		if r.PublishedAt == nil {
			now := time.Now()
			r.PublishedAt = &now
		}
	})
}

func (m memOutbox) MarkEventFailed(_ context.Context, id, reason string) error {
	return m.update(id, func(r *store.OutboxEvent) { r.Attempts++; r.LastError = reason })
}

func (m memOutbox) update(id string, f func(*store.OutboxEvent)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range *m.rows {
		if (*m.rows)[i].ID == id {
			f(&(*m.rows)[i])
			return nil
		}
	}
	return store.ErrNotFound
}

type pgOutbox struct{ *store.Store }

// write is a request of the engine: one transaction that creates a
// customer and writes the event that reports it.
func (p pgOutbox) write(t *testing.T, subject, ceSubject, payload string) string {
	t.Helper()
	ctx := context.Background()
	tx, err := p.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	slug := "c" + store.NewEventID()[16:]
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (slug, name, admin_email) VALUES (lower($1), $1, 'owner@example.test')`, slug); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	id, err := store.EnqueueEvent(ctx, tx, subject, ceSubject, json.RawMessage(payload))
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("enqueue: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

func (p pgOutbox) get(t *testing.T, id string) store.OutboxEvent {
	t.Helper()
	e, err := p.EventByID(context.Background(), id)
	if err != nil {
		t.Fatalf("outbox row %s: %v", id, err)
	}
	return e
}

// reopen opens the database again, as a restarted engine does.
func (p pgOutbox) reopen(t *testing.T) testOutbox {
	t.Helper()
	db, err := store.Open(context.Background(), os.Getenv(testdb.EnvVar))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return pgOutbox{store.New(db)}
}

// eachOutbox runs f over the outbox in memory and over the real store.
func eachOutbox(t *testing.T, f func(t *testing.T, ob testOutbox)) {
	t.Run("memory", func(t *testing.T) { f(t, newMemOutbox()) })
	t.Run("postgres", func(t *testing.T) { f(t, pgOutbox{testdb.Open(t)}) })
}

func runRelay(t *testing.T, r *Relay) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func ids(msgs []streamMsg) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.MsgID
	}
	return out
}

// TestRelay_PublishesOnceWithItsID: a committed event is published once,
// with Nats-Msg-Id and the CloudEvents id equal to its row's id and the
// CloudEvents time equal to the row's time, and is marked published.
func TestRelay_PublishesOnceWithItsID(t *testing.T) {
	eachOutbox(t, func(t *testing.T, ob testOutbox) {
		srv := startServer(t)
		srv.addStream("CATALYST_TEST", "catalyst.>")
		runRelay(t, &Relay{Store: ob, Bus: connect(t, srv.url()), Poll: 20 * time.Millisecond})
		id := ob.write(t, testSubject, "acme", `{"organization":"acme"}`)
		waitFor(t, 10*time.Second, "the event is marked published", func() bool { return ob.get(t, id).PublishedAt != nil })
		time.Sleep(100 * time.Millisecond)
		msgs := srv.messages("CATALYST_TEST")
		if len(msgs) != 1 || msgs[0].MsgID != id {
			t.Fatalf("the stream holds %v; want the one event %s", ids(msgs), id)
		}
		ce, err := Decode(msgs[0].Data)
		if err != nil {
			t.Fatal(err)
		}
		row := ob.get(t, id)
		if ce.ID != id || ce.Subject != "acme" || !ce.Time.Equal(row.CreatedAt) || string(ce.Data) != `{"organization":"acme"}` {
			t.Errorf("envelope %+v does not carry the row %+v", ce, row)
		}
	})
}

// TestRelay_MarksOnlyAfterTheAcknowledgement: an event the bus does not
// acknowledge (its subject has no stream yet) stays in the outbox with the
// failed attempt counted, the event written after it does not overtake it,
// and both are published in order once the stream is there.
func TestRelay_MarksOnlyAfterTheAcknowledgement(t *testing.T) {
	eachOutbox(t, func(t *testing.T, ob testOutbox) {
		srv := startServer(t)
		srv.addStream("CATALYST_OTHER", "catalyst.other.>")
		r := &Relay{Store: ob, Bus: connect(t, srv.url()), Timeout: 2 * time.Second}
		first := ob.write(t, testSubject, "acme", `{"n":1}`)
		second := ob.write(t, "catalyst.other.thing.v1", "", `{"n":2}`)
		n, err := r.Pass(context.Background())
		if err == nil || n != 0 {
			t.Fatalf("a pass with no stream for the first event: %d published, error %v; want 0 and an error", n, err)
		}
		if e := ob.get(t, first); e.PublishedAt != nil || e.Attempts != 1 || e.LastError == "" {
			t.Errorf("first event after the refused publish: %+v; want waiting, 1 attempt and the error", e)
		}
		if e := ob.get(t, second); e.PublishedAt != nil {
			t.Error("the second event overtook the first, which waits")
		}
		if got := srv.messages("CATALYST_OTHER"); len(got) != 0 {
			t.Errorf("the second event reached the bus before the first: %v", ids(got))
		}
		srv.addStream("CATALYST_TEST", testSubject)
		if n, err := r.Pass(context.Background()); err != nil || n != 2 {
			t.Fatalf("a pass with the stream there: %d published, error %v; want 2", n, err)
		}
		for _, id := range []string{first, second} {
			if ob.get(t, id).PublishedAt == nil {
				t.Errorf("event %s is not marked published", id)
			}
		}
	})
}

// TestRelay_BusDownForTheWholeRun: with nothing listening at NATS_URL the
// bus connects without error, every write of the engine succeeds at once,
// the outbox grows, the relay counts its attempts, and nothing is marked
// published.
func TestRelay_BusDownForTheWholeRun(t *testing.T) {
	eachOutbox(t, func(t *testing.T, ob testOutbox) {
		start := time.Now()
		b := connect(t, closedURL(t))
		if d := time.Since(start); d > time.Second {
			t.Errorf("Connect waited %s for a bus that is down; it must return at once", d)
		}
		runRelay(t, &Relay{Store: ob, Bus: b, Poll: 20 * time.Millisecond, Timeout: time.Second})
		var written []string
		for i := 0; i < 5; i++ {
			begin := time.Now()
			written = append(written, ob.write(t, testSubject, "acme", fmt.Sprintf(`{"n":%d}`, i)))
			if d := time.Since(begin); d > time.Second {
				t.Errorf("write %d took %s with the bus down", i, d)
			}
			time.Sleep(100 * time.Millisecond)
		}
		waitFor(t, 10*time.Second, "the relay counts attempts on the oldest event", func() bool { return ob.get(t, written[0]).Attempts >= 2 })
		due, err := ob.DueEvents(context.Background(), 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(due) != len(written) {
			t.Errorf("the outbox holds %d waiting events; want %d", len(due), len(written))
		}
		for _, id := range written {
			if ob.get(t, id).PublishedAt != nil {
				t.Errorf("event %s is marked published with the bus down", id)
			}
		}
	})
}

// TestRelay_RestartLosesNothing: with the broker stopped two events wait;
// the engine restarts (a new store handle, a new connection, a new relay)
// and the broker returns: both are published, in the order they were
// written.
func TestRelay_RestartLosesNothing(t *testing.T) {
	eachOutbox(t, func(t *testing.T, ob testOutbox) {
		srv := startServer(t)
		srv.addStream("CATALYST_TEST", "catalyst.>")
		srv.stop()
		stop := runRelay(t, &Relay{Store: ob, Bus: connect(t, srv.url()), Poll: 20 * time.Millisecond, Timeout: time.Second})
		first := ob.write(t, testSubject, "acme", `{"n":1}`)
		second := ob.write(t, testSubject, "acme", `{"n":2}`)
		waitFor(t, 10*time.Second, "the relay tries the first event", func() bool { return ob.get(t, first).Attempts >= 1 })
		stop()
		srv.start()
		again := ob.reopen(t)
		runRelay(t, &Relay{Store: again, Bus: connect(t, srv.url()), Poll: 20 * time.Millisecond})
		waitFor(t, 10*time.Second, "both events are marked published", func() bool {
			return again.get(t, first).PublishedAt != nil && again.get(t, second).PublishedAt != nil
		})
		if got := ids(srv.messages("CATALYST_TEST")); fmt.Sprint(got) != fmt.Sprint([]string{first, second}) {
			t.Errorf("the stream holds %v; want %v, in the order written", got, []string{first, second})
		}
	})
}

// TestRelay_DuplicateIsHarmless: two relays over one outbox, and an event
// published again after its acknowledgement (a crash before the mark), leave
// each event once on the stream: the stream drops a repeat of a Nats-Msg-Id.
func TestRelay_DuplicateIsHarmless(t *testing.T) {
	eachOutbox(t, func(t *testing.T, ob testOutbox) {
		srv := startServer(t)
		srv.addStream("CATALYST_TEST", "catalyst.>")
		a, b := connect(t, srv.url()), connect(t, srv.url())
		var written []string
		for i := 0; i < 3; i++ {
			written = append(written, ob.write(t, testSubject, "acme", fmt.Sprintf(`{"n":%d}`, i)))
		}
		// Acknowledged once, never marked: the relay publishes it again.
		if err := a.Publish(context.Background(), testSubject, written[0], "acme", ob.get(t, written[0]).CreatedAt, json.RawMessage(`{"n":0}`)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, bus := range []*Bus{a, b} {
			wg.Add(1)
			go func(p *Bus) {
				defer wg.Done()
				if _, err := (&Relay{Store: ob, Bus: p}).Pass(context.Background()); err != nil {
					t.Errorf("pass: %v", err)
				}
			}(bus)
		}
		wg.Wait()
		got := ids(srv.messages("CATALYST_TEST"))
		sort.Strings(got)
		if fmt.Sprint(got) != fmt.Sprint(written) {
			t.Errorf("the stream holds %v; want each of %v once", got, written)
		}
		for _, id := range written {
			if ob.get(t, id).PublishedAt == nil {
				t.Errorf("event %s is not marked published", id)
			}
		}
	})
}

// TestRelay_RolledBackPublishesNothing: an event written in a transaction
// that rolls back never reaches the bus, and neither does its state change
// stay; the committed one beside it does.
func TestRelay_RolledBackPublishesNothing(t *testing.T) {
	ob := pgOutbox{testdb.Open(t)}
	srv := startServer(t)
	srv.addStream("CATALYST_TEST", "catalyst.>")
	runRelay(t, &Relay{Store: ob, Bus: connect(t, srv.url()), Poll: 20 * time.Millisecond})
	ctx := context.Background()
	tx, err := ob.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (slug, name, admin_email) VALUES ('rolled-back', 'rolled back', 'owner@example.test')`); err != nil {
		t.Fatal(err)
	}
	gone, err := store.EnqueueEvent(ctx, tx, testSubject, "rolled-back", json.RawMessage(`{"n":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	kept := ob.write(t, testSubject, "acme", `{"n":1}`)
	waitFor(t, 10*time.Second, "the committed event is published", func() bool { return ob.get(t, kept).PublishedAt != nil })
	time.Sleep(200 * time.Millisecond)
	if got := ids(srv.messages("CATALYST_TEST")); fmt.Sprint(got) != fmt.Sprint([]string{kept}) {
		t.Errorf("the stream holds %v; want only %s (the rolled-back %s never)", got, kept, gone)
	}
	var n int
	if err := ob.DB().QueryRowContext(ctx, `SELECT count(*) FROM customers WHERE slug = 'rolled-back'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the rolled-back customer: %d rows, %v", n, err)
	}
}
