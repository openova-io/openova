package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type fixture struct {
	*Postgres
	db    *sql.DB
	dsn   string
	clock *testClock
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("store_%d", time.Now().UnixNano())
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`CREATE SCHEMA ` + name); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + name + ` CASCADE`)
		_ = db.Close()
	})
	if err := migrations.Up(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	c := &testClock{at: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
	return &fixture{Postgres: NewPostgres(db, c), db: db, dsn: u.String(), clock: c}
}

func (f *fixture) newID(t *testing.T) string {
	t.Helper()
	id, err := NewID(f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// codeNotice is a credential notice of the caller, ten minutes valid.
func (f *fixture) codeNotice(t *testing.T, callerID string) New {
	t.Helper()
	expires := f.clock.Now().Add(10 * time.Minute)
	return New{
		ID:     f.newID(t),
		Caller: caller.Caller{ID: callerID, Kind: caller.Sovereign, DisplayName: "Example"},
		Request: notice.Request{
			Notice:    "sign-in-code",
			To:        notice.Recipient{Mail: "owner@example.org"},
			Language:  "en",
			ExpiresAt: &expires,
		},
		Credential:     true,
		Sealed:         &credential.Sealed{KeyID: "k1", Data: []byte{1, 2, 3}},
		RecipientHash:  []byte{9},
		IdempotencyKey: f.newID(t),
		RequestMAC:     credential.MAC{KeyID: "k1", Sum: []byte{7, 7}},
	}
}

func (f *fixture) accept(t *testing.T, n New) {
	t.Helper()
	if _, err := f.Accept(context.Background(), n); err != nil {
		t.Fatalf("accept: %v", err)
	}
}

func (f *fixture) claimOne(t *testing.T, k Kind) Work {
	t.Helper()
	work, err := f.Claim(context.Background(), k, 10, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(work) != 1 {
		t.Fatalf("claimed %d rows, want 1", len(work))
	}
	return work[0]
}

// endLeases lets every lease run out. Leases follow the clock of the database.
func (f *fixture) endLeases(t *testing.T) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE outbox SET leased_until = now() - interval '1 second' WHERE leased_until IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAcceptIsOneTransaction(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "caller-a")
	got, err := f.Accept(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.ID != n.ID || got.Status.State != notice.Queued || !got.Status.UpdatedAt.Equal(f.clock.Now()) {
		t.Errorf("status = %+v", got.Status)
	}
	for query, want := range map[string]int{
		`SELECT count(*) FROM notices`:                                                          1,
		`SELECT count(*) FROM idempotency_keys`:                                                 1,
		`SELECT count(*) FROM outbox WHERE kind='delivery'`:                                     1,
		`SELECT count(*) FROM outbox WHERE kind='event'`:                                        1,
		`SELECT count(*) FROM outbox WHERE done_at IS NULL`:                                     2,
		`SELECT count(*) FROM notices WHERE sealed_values IS NOT NULL AND plain_values IS NULL`: 1,
	} {
		if n := f.count(t, query); n != want {
			t.Errorf("%s = %d, want %d", query, n, want)
		}
	}

	// The last write of the transaction fails: nothing of it stays.
	if _, err := f.db.Exec(`ALTER TABLE outbox ADD CONSTRAINT no_more_events CHECK (kind <> 'event') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	second := f.codeNotice(t, "caller-a")
	if _, err := f.Accept(context.Background(), second); err == nil {
		t.Fatal("accept succeeded without its event")
	}
	if n := f.count(t, `SELECT (SELECT count(*) FROM notices WHERE id = $1) + (SELECT count(*) FROM idempotency_keys WHERE notice_id = $1)
		+ (SELECT count(*) FROM outbox WHERE notice_id = $1)`, second.ID); n != 0 {
		t.Errorf("%d rows of the failed notice stayed", n)
	}
}

func TestAcceptRefusesAnOpenCredential(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "caller-a")
	n.Sealed = nil
	n.Request.Values = map[string]json.RawMessage{"code": json.RawMessage(`"000000"`)}
	_, err := f.Accept(context.Background(), n)
	if err == nil {
		t.Fatal("a credential notice with plain values was accepted")
	}
	if strings.Contains(err.Error(), "000000") {
		t.Error("the error repeats a value")
	}
	n = f.codeNotice(t, "caller-a")
	late := f.clock.Now().Add(16 * time.Minute)
	n.Request.ExpiresAt = &late
	_, err = f.Accept(context.Background(), n)
	if err == nil || !strings.Contains(err.Error(), "credential_expires") {
		t.Errorf("err = %v, want the constraint credential_expires", err)
	}
	if err != nil && strings.Contains(err.Error(), "example.org") {
		t.Error("the error repeats the recipient")
	}
}

func TestSameKeyReturnsTheFirstNotice(t *testing.T) {
	f := newFixture(t)
	first := f.codeNotice(t, "caller-a")
	f.accept(t, first)
	again := f.codeNotice(t, "caller-a")
	again.IdempotencyKey = first.IdempotencyKey
	got, err := f.Accept(context.Background(), again)
	if !errors.Is(err, ErrKeyInUse) {
		t.Fatalf("err = %v, want ErrKeyInUse", err)
	}
	if got.Status.ID != first.ID || !bytes.Equal(got.RequestMAC.Sum, first.RequestMAC.Sum) || got.RequestMAC.KeyID != "k1" {
		t.Errorf("got %+v, want the first notice", got)
	}
	// Another caller's key is another key.
	other := f.codeNotice(t, "caller-b")
	other.IdempotencyKey = first.IdempotencyKey
	f.accept(t, other)
	// After its 24 hours the key is free.
	f.clock.add(keyLife + time.Second)
	later := f.codeNotice(t, "caller-a")
	later.IdempotencyKey = first.IdempotencyKey
	f.accept(t, later)
}

func TestConcurrentSameKeyMakesOneNotice(t *testing.T) {
	f := newFixture(t)
	base := f.codeNotice(t, "caller-a")
	const calls = 8
	ids := make([]string, calls)
	fresh := make([]bool, calls)
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		n := base
		n.ID = f.newID(t)
		wg.Add(1)
		go func(i int, n New) {
			defer wg.Done()
			got, err := f.Accept(context.Background(), n)
			if err != nil && !errors.Is(err, ErrKeyInUse) {
				t.Errorf("accept: %v", err)
			}
			ids[i], fresh[i] = got.Status.ID, err == nil
		}(i, n)
	}
	wg.Wait()
	made := 0
	for i := range ids {
		if ids[i] != ids[0] {
			t.Errorf("call %d got another notice", i)
		}
		if fresh[i] {
			made++
		}
	}
	if made != 1 || f.count(t, `SELECT count(*) FROM notices`) != 1 {
		t.Errorf("made = %d, notices = %d, want 1 and 1", made, f.count(t, `SELECT count(*) FROM notices`))
	}
}

func TestTwoDispatchersNeverShareARow(t *testing.T) {
	f := newFixture(t)
	const notices = 60
	for i := 0; i < notices; i++ {
		f.accept(t, f.codeNotice(t, "caller-a"))
	}
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	for d := 0; d < 4; d++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each dispatcher has its own store, as each replica has.
			own := NewPostgres(f.db, f.clock)
			for {
				work, err := own.Claim(context.Background(), Delivery, 7, time.Minute)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if len(work) == 0 {
					return
				}
				mu.Lock()
				for _, w := range work {
					seen[w.Lease.RowID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for id, n := range seen {
		if n != 1 {
			t.Errorf("row %d was claimed %d times", id, n)
		}
	}
	// A dispatcher that met only locked rows stops early; what is left is
	// still there for the next one.
	rest, err := f.Claim(context.Background(), Delivery, notices, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen)+len(rest) != notices {
		t.Errorf("claimed %d + %d rows, want %d", len(seen), len(rest), notices)
	}
}

func TestLostLeaseCannotSettle(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "caller-a")
	f.accept(t, n)
	ctx := context.Background()
	old := f.claimOne(t, Delivery)
	if old.Attempt != 1 || old.Notice == nil || old.Notice.Sealed == nil || old.Notice.Request.To.Mail != "owner@example.org" {
		t.Fatalf("work = %+v", old)
	}
	if work, err := f.Claim(ctx, Delivery, 10, time.Minute); err != nil || len(work) != 0 {
		t.Fatalf("a leased row was claimed again: %d, %v", len(work), err)
	}
	f.endLeases(t)
	current := f.claimOne(t, Delivery)
	if current.Attempt != 2 || current.Lease.Token == old.Lease.Token {
		t.Fatalf("second claim = %+v", current.Lease)
	}
	if err := f.Settle(ctx, old.Lease, Outcome{State: notice.Failed}); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("settle with the old lease: %v", err)
	}
	if err := f.Retry(ctx, old.Lease, f.clock.Now()); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("retry with the old lease: %v", err)
	}
	if err := f.Settle(ctx, current.Lease, Outcome{State: notice.Sent, Channel: "mail"}); err != nil {
		t.Errorf("settle with the current lease: %v", err)
	}
	if err := f.Settle(ctx, current.Lease, Outcome{State: notice.Failed}); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("second settle: %v", err)
	}
	s, err := f.Get(ctx, "caller-a", n.ID)
	if err != nil || s.State != notice.Sent || s.Channel != "mail" {
		t.Errorf("status = %+v, %v", s, err)
	}
}

// A replica whose clock runs ahead takes no row that another one works on.
func TestLeaseDoesNotFollowTheReplicaClock(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "caller-a")
	n.Request.ExpiresAt = nil
	n.Credential, n.Sealed = false, nil
	f.accept(t, n)
	f.claimOne(t, Delivery)
	ahead := NewPostgres(f.db, &testClock{at: f.clock.Now().Add(time.Hour)})
	if work, err := ahead.Claim(context.Background(), Delivery, 10, time.Minute); err != nil || len(work) != 0 {
		t.Errorf("claimed %d leased rows, %v", len(work), err)
	}
}

// What a suspended Sovereign has queued stays here, and goes out or expires.
func TestSuspendedCallerIsHeld(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	state := func(s string) {
		t.Helper()
		if _, err := f.db.Exec(`INSERT INTO callers (id, display_name, subject, state, created_at, updated_at)
			VALUES ('child', 'Example', 'system:serviceaccount:a:b', $1, now(), now())
			ON CONFLICT (id) DO UPDATE SET state = excluded.state`, s); err != nil {
			t.Fatal(err)
		}
	}
	held := func() {
		t.Helper()
		if work, err := f.Claim(ctx, Delivery, 10, time.Minute); err != nil || len(work) != 0 {
			t.Fatalf("claimed %d notices of a suspended caller, %v", len(work), err)
		}
	}
	state("suspended")
	f.accept(t, f.codeNotice(t, "child"))
	held()
	state("active")
	w := f.claimOne(t, Delivery)
	if err := f.Settle(ctx, w.Lease, Outcome{State: notice.Sent, Channel: "mail"}); err != nil {
		t.Fatal(err)
	}
	state("suspended")
	f.accept(t, f.codeNotice(t, "child"))
	held()
	f.clock.add(11 * time.Minute)
	if got, err := f.Expire(ctx); err != nil || got != 1 {
		t.Errorf("expire = %d, %v, want 1", got, err)
	}
}

func TestRetryWaitsForItsTime(t *testing.T) {
	f := newFixture(t)
	f.accept(t, f.codeNotice(t, "caller-a"))
	ctx := context.Background()
	w := f.claimOne(t, Delivery)
	if err := f.Retry(ctx, w.Lease, f.clock.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if work, err := f.Claim(ctx, Delivery, 1, time.Minute); err != nil || len(work) != 0 {
		t.Fatalf("claimed before its time: %d, %v", len(work), err)
	}
	f.clock.add(5 * time.Second)
	if w := f.claimOne(t, Delivery); w.Attempt != 2 {
		t.Errorf("attempt = %d, want 2", w.Attempt)
	}
}

func TestSealedValuesAreGone(t *testing.T) {
	ctx := context.Background()
	sealedLeft := func(f *fixture, id string) int {
		return f.count(t, `SELECT count(*) FROM notices WHERE id = $1 AND (sealed_values IS NOT NULL OR sealed_key_id IS NOT NULL)`, id)
	}
	for _, state := range []notice.State{notice.Sent, notice.Failed} {
		t.Run(string(state), func(t *testing.T) {
			f := newFixture(t)
			n := f.codeNotice(t, "caller-a")
			f.accept(t, n)
			if sealedLeft(f, n.ID) != 1 {
				t.Fatal("no sealed values to begin with")
			}
			if err := f.Settle(ctx, f.claimOne(t, Delivery).Lease, Outcome{State: state}); err != nil {
				t.Fatal(err)
			}
			if sealedLeft(f, n.ID) != 0 {
				t.Error("sealed values stayed")
			}
		})
	}
	t.Run("expired", func(t *testing.T) {
		f := newFixture(t)
		n := f.codeNotice(t, "caller-a")
		f.accept(t, n)
		if got, err := f.Expire(ctx); err != nil || got != 0 {
			t.Fatalf("expired too early: %d, %v", got, err)
		}
		f.clock.add(9*time.Minute + 50*time.Second)
		running := f.claimOne(t, Delivery) // its lease goes on across the expiry
		f.clock.add(20 * time.Second)
		if got, err := f.Expire(ctx); err != nil || got != 0 {
			t.Fatalf("expired under a running attempt: %d, %v", got, err)
		}
		f.endLeases(t)
		if got, err := f.Expire(ctx); err != nil || got != 1 {
			t.Fatalf("expire = %d, %v, want 1", got, err)
		}
		if sealedLeft(f, n.ID) != 0 {
			t.Error("sealed values stayed")
		}
		s, err := f.Get(ctx, "caller-a", n.ID)
		if err != nil || s.State != notice.Failed || s.Reason != notice.Expired {
			t.Errorf("status = %+v, %v", s, err)
		}
		if err := f.Settle(ctx, running.Lease, Outcome{State: notice.Sent}); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("a settle after the expiry: %v", err)
		}
	})
	t.Run("the database refuses the opposite", func(t *testing.T) {
		f := newFixture(t)
		n := f.codeNotice(t, "caller-a")
		f.accept(t, n)
		_, err := f.db.Exec(`UPDATE notices SET state = 'sent' WHERE id = $1`, n.ID)
		if err == nil || !strings.Contains(err.Error(), "credential_is_deleted") {
			t.Errorf("err = %v, want the constraint credential_is_deleted", err)
		}
	})
}

func TestForeignNoticeIsNotFound(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "caller-a")
	f.accept(t, n)
	for _, ask := range [][2]string{{"caller-b", n.ID}, {"caller-a", "00000000000000000000000000"}} {
		if _, err := f.Get(context.Background(), ask[0], ask[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("get as %s: %v, want ErrNotFound", ask[0], err)
		}
	}
}

func TestEventsKeepOrderPerNotice(t *testing.T) {
	f := newFixture(t)
	f.WithSource("notification/example/region-1")
	ctx := context.Background()
	n := f.codeNotice(t, "acme")
	n.Caller.Kind = caller.Organization
	f.accept(t, n)
	if err := f.Settle(ctx, f.claimOne(t, Delivery).Lease, Outcome{State: notice.Failed, Channel: "mail", Reason: notice.RecipientRefused}); err != nil {
		t.Fatal(err)
	}
	f.accept(t, f.codeNotice(t, "caller-b"))

	work, err := f.Claim(ctx, Event, 10, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(work) != 2 || work[0].NoticeID != n.ID || work[0].Subject != subjectAccepted || work[1].Subject != subjectAccepted {
		t.Fatalf("claimed %d events, want each notice's first", len(work))
	}
	// The first event fails: the second still waits, the other notice goes on.
	if err := f.Retry(ctx, work[0].Lease, f.clock.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.Published(ctx, work[1].Lease); err != nil {
		t.Fatal(err)
	}
	if again, err := f.Claim(ctx, Event, 10, 30*time.Second); err != nil || len(again) != 0 {
		t.Fatalf("an event overtook an earlier one: %d, %v", len(again), err)
	}
	f.clock.add(time.Second)
	first := f.claimOne(t, Event)
	if err := f.Published(ctx, first.Lease); err != nil {
		t.Fatal(err)
	}
	second := f.claimOne(t, Event)
	if first.EventID != work[0].EventID || second.Subject != subjectChanged {
		t.Errorf("order: %s then %s", first.Subject, second.Subject)
	}

	var e envelope
	if err := json.Unmarshal(second.Payload, &e); err != nil {
		t.Fatal(err)
	}
	if e.SpecVersion != "1.0" || e.ID != second.EventID || e.Type != "io.openova."+subjectChanged ||
		e.Source != "notification/example/region-1" || e.Subject != "acme" || e.DataContentType != "application/json" {
		t.Errorf("envelope = %+v", e)
	}
	want := map[string]string{"noticeId": n.ID, "callerId": "acme", "notice": "sign-in-code", "channel": "mail", "state": "failed", "reason": "recipient-refused"}
	if fmt.Sprint(e.Data) != fmt.Sprint(want) {
		t.Errorf("data = %v, want %v", e.Data, want)
	}
	if f.count(t, `SELECT count(*) FROM outbox WHERE payload::text LIKE '%example.org%'`) != 0 {
		t.Error("an event holds the recipient")
	}
}

func TestPurgeAppliesTheRetention(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	n := f.codeNotice(t, "caller-a")
	n.Credential, n.Sealed = false, nil
	n.Request.Values = map[string]json.RawMessage{"name": json.RawMessage(`"x"`)}
	f.accept(t, n)
	w := f.claimOne(t, Delivery)
	if string(w.Notice.Request.Values["name"]) != `"x"` {
		t.Errorf("values = %s", w.Notice.Request.Values)
	}
	if err := f.Settle(ctx, w.Lease, Outcome{State: notice.Sent}); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		after time.Duration
		query string
		want  int
	}{
		{keyLife - time.Second, `SELECT count(*) FROM idempotency_keys`, 1},
		{time.Second, `SELECT count(*) FROM idempotency_keys`, 0},
		{eraseAfter - keyLife - time.Second, `SELECT count(*) FROM notices WHERE recipient IS NOT NULL AND plain_values IS NOT NULL`, 1},
		{time.Second, `SELECT count(*) FROM notices WHERE recipient IS NULL AND plain_values IS NULL`, 1},
		{deleteAfter - eraseAfter - time.Second, `SELECT count(*) FROM notices`, 1},
		{time.Second, `SELECT (SELECT count(*) FROM notices) + (SELECT count(*) FROM outbox)`, 0},
	}
	for i, s := range steps {
		f.clock.add(s.after)
		if _, err := f.Purge(ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.count(t, s.query); got != s.want {
			t.Errorf("step %d: %d, want %d", i, got, s.want)
		}
	}
}

// Each replica listens by itself: a change written through one store wakes a
// waiter at the listener of the other.
func TestSignalsReachTheOtherReplica(t *testing.T) {
	f := newFixture(t)
	other, err := Listen(func() (string, error) { return f.dsn, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	n := f.codeNotice(t, "caller-a")
	f.accept(t, n)
	wait(t, "work due", other.WorkDue())
	changed, stop := other.Changed(n.ID)
	defer stop()
	untouched, stopOther := other.Changed("another")
	if err := f.Settle(context.Background(), f.claimOne(t, Delivery).Lease, Outcome{State: notice.Sent}); err != nil {
		t.Fatal(err)
	}
	wait(t, "notice changed", changed)
	select {
	case <-untouched:
		t.Error("another notice's waiter was woken")
	default:
	}
	stopOther()
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(other.waiting) != 0 {
		t.Errorf("%d waiters stayed", len(other.waiting))
	}
}

func wait(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("no signal: %s", what)
	}
}

func TestClosedDatabaseIsUnavailable(t *testing.T) {
	f := newFixture(t)
	db, err := sql.Open("postgres", "postgres://127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := NewPostgres(db, f.clock).Get(context.Background(), "a", "b"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestNewIDIsAULID(t *testing.T) {
	at := time.UnixMilli(1469918176385) // the ULID specification's example
	id, err := NewID(at)
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 26 || id[:10] != "01ARYZ6S41" {
		t.Errorf("id = %s, want the time 01ARYZ6S41 in front", id)
	}
	other, _ := NewID(at)
	if other == id {
		t.Error("two ids are equal")
	}
}

func TestFindKnowsAKeyForADay(t *testing.T) {
	f := newFixture(t)
	n := f.codeNotice(t, "child-a")
	f.accept(t, n)
	ctx := context.Background()
	got, err := f.Find(ctx, "child-a", n.IdempotencyKey)
	if err != nil || got.Status.ID != n.ID || got.RequestMAC.KeyID != n.RequestMAC.KeyID {
		t.Errorf("find = %+v, %v", got.Status, err)
	}
	if _, err := f.Find(ctx, "child-b", n.IdempotencyKey); !errors.Is(err, ErrNotFound) {
		t.Errorf("the key of another caller: %v, want ErrNotFound", err)
	}
	f.clock.add(keyLife)
	if _, err := f.Find(ctx, "child-a", n.IdempotencyKey); !errors.Is(err, ErrNotFound) {
		t.Errorf("a key after its day: %v, want ErrNotFound", err)
	}
}
