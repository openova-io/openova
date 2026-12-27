package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

const (
	walletCredited = "catalyst.wallet.credited.v1"
	tenantCreated  = "catalyst.tenant.created"
	tenantDeleted  = "catalyst.tenant.deleted"
)

// database opens an own schema with the outbox in it. The second value opens
// a further pool on the same schema: another replica.
func database(t *testing.T) (*sql.DB, func() *sql.DB) {
	t.Helper()
	base := os.Getenv("OUTBOX_TEST_PG_URL")
	if base == "" {
		t.Skip("OUTBOX_TEST_PG_URL not set")
	}
	admin, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("outbox_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatalf("create the schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Errorf("drop the schema: %v", err)
		}
		_ = admin.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	open := func() *sql.DB {
		db, err := sql.Open("postgres", u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	createTable(t, db)
	return db, open
}

func createTable(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, s := range Statements() {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("statement failed: %v\n%s", err, s)
		}
	}
}

// inTx runs one insert in its own transaction.
func inTx(t *testing.T, db *sql.DB, insert func(tx *sql.Tx) (string, error)) string {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	id, err := insert(tx)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}

func credit(t *testing.T, db *sql.DB, n int) []string {
	t.Helper()
	var ids []string
	for i := range n {
		ids = append(ids, inTx(t, db, func(tx *sql.Tx) (string, error) {
			return InsertTx(context.Background(), tx, walletCredited, fmt.Appendf(nil, `{"n":%d}`, i))
		}))
	}
	return ids
}

// broker records what reached it. before runs ahead of the record, and an
// error from it is a publish the broker never saw.
type broker struct {
	mu     sync.Mutex
	ids    []string
	bodies [][]byte
	before func(ctx context.Context, id string) error
	after  func(ctx context.Context, id string)
}

func (b *broker) PublishRaw(ctx context.Context, _, id string, body []byte) error {
	if b.before != nil {
		if err := b.before(ctx, id); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.ids = append(b.ids, id)
	b.bodies = append(b.bodies, body)
	b.mu.Unlock()
	if b.after != nil {
		b.after(ctx, id)
	}
	return nil
}

func (b *broker) sent() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.ids)
}

func due(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM event_outbox WHERE published_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestTwoRelaysAtOncePublishNoRowTwice: while one relay is in the middle of a
// pass, a second one sends nothing. The control is the same race without the
// lock: there the second relay does send the row again.
func TestTwoRelaysAtOncePublishNoRowTwice(t *testing.T) {
	race := func(t *testing.T, store func(*sql.DB) Store) []string {
		db, open := database(t)
		credit(t, db, 3)
		b := &broker{}
		second := &Relay{Store: store(open()), Publisher: b}
		// Not a sync.Once: without the lock the second relay publishes, and
		// so comes back here, inside the first call.
		var started atomic.Bool
		b.after = func(ctx context.Context, _ string) {
			if !started.CompareAndSwap(false, true) {
				return
			}
			if _, err := second.Sweep(ctx); err != nil {
				t.Errorf("second relay: %v", err)
			}
		}
		if _, err := (&Relay{Store: store(db), Publisher: b}).Sweep(context.Background()); err != nil {
			t.Fatalf("first relay: %v", err)
		}
		return b.sent()
	}
	t.Run("with the lock", func(t *testing.T) {
		got := race(t, func(db *sql.DB) Store { return NewTable(db) })
		if len(got) != 3 || repeated(got) {
			t.Errorf("published %v, want three rows once each", got)
		}
	})
	t.Run("control, without the lock", func(t *testing.T) {
		got := race(t, func(db *sql.DB) Store { return rows{db} })
		if !repeated(got) {
			t.Errorf("published %v: the race this test is about did not happen", got)
		}
	})
}

// TestTwoRelaysShareTheWork: two running relays and a writer; every row goes
// out exactly once and in the order written.
func TestTwoRelaysShareTheWork(t *testing.T) {
	db, open := database(t)
	b := &broker{}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var running sync.WaitGroup
	for _, pool := range []*sql.DB{open(), open()} {
		running.Add(1)
		go func() {
			defer running.Done()
			(&Relay{Store: NewTable(pool), Publisher: b, Interval: time.Millisecond, Batch: 7}).Run(ctx)
		}()
	}
	want := credit(t, db, 200)
	for end := time.Now().Add(30 * time.Second); due(t, db) > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	running.Wait()
	if got := b.sent(); !slices.Equal(got, want) {
		t.Errorf("published %d rows (repeated: %v), want the %d rows once each in order", len(got), repeated(got), len(want))
	}
}

func repeated(ids []string) bool {
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return true
		}
		seen[id] = true
	}
	return false
}

// TestKilledRelayRepeatsTheRowWithTheSameID: the relay's process and with it
// its database session end after the broker took the row and before the row was
// marked. The next relay sends the row again, with the same id and the same
// bytes, and then the rows behind it.
func TestKilledRelayRepeatsTheRowWithTheSameID(t *testing.T) {
	db, open := database(t)
	ids := credit(t, db, 2)

	b := &broker{}
	b.after = func(context.Context, string) {
		var killed int
		if err := db.QueryRow(`SELECT count(*) FROM (
			SELECT pg_terminate_backend(l.pid) FROM pg_locks l
			 WHERE l.locktype = 'advisory' AND l.granted
			   AND ((l.classid::bigint << 32) | l.objid::bigint) = ` + lockKey + `) k`).Scan(&killed); err != nil || killed != 1 {
			t.Errorf("ended %d sessions of the relay (%v), want 1", killed, err)
		}
	}
	if n, err := (&Relay{Store: NewTable(open()), Publisher: b}).Sweep(context.Background()); err == nil || n != 0 {
		t.Fatalf("the killed relay reports %d rows, error %v", n, err)
	}
	if n := due(t, db); n != 2 {
		t.Fatalf("%d rows due after the kill, want both", n)
	}

	b.after = nil
	if _, err := (&Relay{Store: NewTable(open()), Publisher: b}).Sweep(context.Background()); err != nil {
		t.Fatalf("the next relay: %v", err)
	}
	if got, want := b.sent(), []string{ids[0], ids[0], ids[1]}; !slices.Equal(got, want) {
		t.Fatalf("published %v, want %v", got, want)
	}
	if string(b.bodies[0]) != string(b.bodies[1]) {
		t.Errorf("the repetition differs\nfirst  %s\nsecond %s", b.bodies[0], b.bodies[1])
	}
	if n := due(t, db); n != 0 {
		t.Errorf("%d rows still due", n)
	}
}

// TestLostSessionFreesTheLock: a relay that hangs keeps the lock only until
// the server ends its silent session.
func TestLostSessionFreesTheLock(t *testing.T) {
	db, open := database(t)
	credit(t, db, 1)
	hung := NewTable(open())
	hung.idle = 200 * time.Millisecond
	_, err := hung.ExclusiveOutbox(context.Background(), func(ctx context.Context, _ Store) error {
		b := &broker{}
		next := &Relay{Store: NewTable(db), Publisher: b}
		if n, err := next.Sweep(ctx); err != nil || n != 0 {
			t.Errorf("sent %d rows beside a relay that holds the lock (%v)", n, err)
		}
		for end := time.Now().Add(20 * time.Second); len(b.sent()) == 0 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if _, err := next.Sweep(ctx); err != nil {
				t.Errorf("next relay: %v", err)
			}
		}
		if len(b.sent()) != 1 {
			t.Error("the lock of the silent relay was never freed")
		}
		return nil
	})
	if err == nil {
		t.Error("the hung relay did not hear that its session is gone")
	}
}

// TestLockIsFreeAfterAPass: the pool gets its connection back without the
// lock and without the bound on its session, also after a failed pass.
func TestLockIsFreeAfterAPass(t *testing.T) {
	db, _ := database(t)
	db.SetMaxOpenConns(1)
	table := NewTable(db)
	for _, passErr := range []error{nil, errors.New("broker down")} {
		ran, err := table.ExclusiveOutbox(context.Background(), func(context.Context, Store) error { return passErr })
		if !ran || !errors.Is(err, passErr) {
			t.Fatalf("ran %v, error %v, want %v", ran, err, passErr)
		}
		var locks int
		var idle string
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()),
			current_setting('idle_session_timeout')`).Scan(&locks, &idle); err != nil {
			t.Fatal(err)
		}
		if locks != 0 || idle != "0" {
			t.Errorf("the connection came back with %d locks and idle_session_timeout %s", locks, idle)
		}
	}
}

// TestBrokerDownKeepsTheRows: nothing is marked, the failure is recorded, and
// the order is kept: the pass ends at the first row that fails.
func TestBrokerDownKeepsTheRows(t *testing.T) {
	db, _ := database(t)
	ids := credit(t, db, 3)
	b := &broker{before: func(context.Context, string) error {
		return errors.New("no responders")
	}}
	relay := &Relay{Store: NewTable(db), Publisher: b}
	if n, err := relay.Sweep(context.Background()); err == nil || n != 0 {
		t.Fatalf("sent %d, error %v", n, err)
	}
	var attempts int
	var reason string
	if err := db.QueryRow(`SELECT attempts, last_error FROM event_outbox WHERE id = $1`, ids[0]).Scan(&attempts, &reason); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || reason != "no responders" || due(t, db) != 3 {
		t.Errorf("attempts %d, reason %q, due %d", attempts, reason, due(t, db))
	}
	b.before = nil
	if _, err := relay.Sweep(context.Background()); err != nil || !slices.Equal(b.sent(), ids) {
		t.Errorf("after the broker returned: %v (%v), want %v", b.sent(), err, ids)
	}
}

// TestRowOfARolledBackTransactionIsNeverSent: the event exists only with the
// change it tells of.
func TestRowOfARolledBackTransactionIsNeverSent(t *testing.T) {
	db, _ := database(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := InsertForOrganizationTx(context.Background(), tx, tenantCreated, "org-1", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	b := &broker{}
	relay := &Relay{Store: NewTable(db), Publisher: b}
	if n, err := relay.Sweep(context.Background()); err != nil || n != 0 {
		t.Errorf("sent %d rows of an open transaction (%v)", n, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := relay.Sweep(context.Background()); err != nil || n != 0 {
		t.Errorf("sent %d rows of a transaction that was rolled back (%v)", n, err)
	}
}

// TestOrderOfOneOrganization: two transactions about one Organization that
// overlap go out in the order of their commits, also when the one that commits
// last began first. Another Organization does not wait for them.
func TestOrderOfOneOrganization(t *testing.T) {
	db, _ := database(t)
	ctx := context.Background()
	begin := func() *sql.Tx {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`SELECT now()`); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	late, early, other := begin(), begin(), begin()
	created, err := InsertForOrganizationTx(ctx, early, tenantCreated, "org-1", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := InsertForOrganizationTx(ctx, late, tenantDeleted, "org-1", []byte(`{}`))
		done <- result{id, err}
	}()
	if _, err := InsertForOrganizationTx(ctx, other, tenantCreated, "org-2", []byte(`{}`)); err != nil {
		t.Fatalf("another Organization: %v", err)
	}
	if err := other.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		t.Fatalf("the second transaction did not wait for the first: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if err := early.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if err := late.Commit(); err != nil {
		t.Fatal(err)
	}

	b := &broker{}
	if _, err := (&Relay{Store: NewTable(db), Publisher: b}).Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{created, r.id}; !slices.Equal(b.sent(), want) {
		t.Errorf("published %v, want created before deleted: %v", b.sent(), want)
	}
}

// TestOrderSurvivesAClockSetBack: a row is later than every earlier row of its
// Organization, whatever the clock says.
func TestOrderSurvivesAClockSetBack(t *testing.T) {
	db, _ := database(t)
	insert := func(subject string) string {
		return inTx(t, db, func(tx *sql.Tx) (string, error) {
			return InsertForOrganizationTx(context.Background(), tx, subject, "org-1", []byte(`{}`))
		})
	}
	first := insert(tenantCreated)
	if _, err := db.Exec(`UPDATE event_outbox SET created_at = now() + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	second := insert(tenantDeleted)
	b := &broker{}
	if _, err := (&Relay{Store: NewTable(db), Publisher: b}).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{first, second}; !slices.Equal(b.sent(), want) {
		t.Errorf("published %v, want %v", b.sent(), want)
	}
}

// TestRetentionOfPublishedRows: a row goes 7 days after it was published. A
// younger one stays, and so does one that was never published, however old.
func TestRetentionOfPublishedRows(t *testing.T) {
	db, _ := database(t)
	for id, published := range map[string]string{
		"old":   `now() - interval '7 days 1 minute'`,
		"young": `now() - interval '6 days 23 hours'`,
		"due":   `NULL`,
	} {
		if _, err := db.Exec(`INSERT INTO event_outbox (id, subject, payload, created_at, published_at)
			VALUES ($1, 'catalyst.wallet.credited.v1', '{}', now() - interval '30 days', `+published+`)`, id); err != nil {
			t.Fatal(err)
		}
	}
	b := &broker{before: func(context.Context, string) error { return errors.New("broker down") }}
	if _, err := (&Relay{Store: NewTable(db), Publisher: b}).Sweep(context.Background()); err == nil {
		t.Fatal("the broker is down and the pass reports no error")
	}
	var left string
	if err := db.QueryRow(`SELECT string_agg(id, ' ' ORDER BY id) FROM event_outbox`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "due young" {
		t.Errorf("rows left: %q, want the due one and the young one", left)
	}
}

// TestStatementsTwice: the table is created once and kept with its rows.
func TestStatementsTwice(t *testing.T) {
	db, _ := database(t)
	credit(t, db, 1)
	createTable(t, db)
	if n := due(t, db); n != 1 {
		t.Errorf("%d rows after the second run, want 1", n)
	}
}

// TestInsertRefuses: what the relay could never send fails in the caller's
// transaction.
func TestInsertRefuses(t *testing.T) {
	db, _ := database(t)
	big, err := json.Marshal(strings.Repeat("a", MaxPayload))
	if err != nil {
		t.Fatal(err)
	}
	for name, insert := range map[string]func(ctx context.Context, tx *sql.Tx) (string, error){
		"a subject the outbox does not know": func(ctx context.Context, tx *sql.Tx) (string, error) {
			return InsertForOrganizationTx(ctx, tx, "catalyst.tenant.updated", "org-1", []byte(`{}`))
		},
		"an Organization event by the plain insert": func(ctx context.Context, tx *sql.Tx) (string, error) {
			return InsertTx(ctx, tx, tenantCreated, []byte(`{}`))
		},
		"an Organization event without its Organization": func(ctx context.Context, tx *sql.Tx) (string, error) {
			return InsertForOrganizationTx(ctx, tx, tenantCreated, "", []byte(`{}`))
		},
		"a payload the broker would refuse": func(ctx context.Context, tx *sql.Tx) (string, error) {
			return InsertTx(ctx, tx, walletCredited, big)
		},
		"a payload that is not JSON": func(ctx context.Context, tx *sql.Tx) (string, error) {
			return InsertTx(ctx, tx, walletCredited, []byte(`{`))
		},
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if id, err := insert(context.Background(), tx); err == nil {
			t.Errorf("%s: written as %s", name, id)
		}
		_ = tx.Rollback()
	}
}
