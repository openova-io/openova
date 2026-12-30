package store_test

// The PostgreSQL store passes the same port tests as the in-memory store.
//
// The tests need a database: FINGATE_TEST_DATABASE_URL is its connection address, for a user
// that may create schemas. Without it each test is skipped; the job of the workflow fingate-ci
// that provides a database fails on a skipped test. Every store opened here lives in a schema of
// its own, which the test drops at its end.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/store/storetest"
)

// DatabaseEnv names the variable that holds the test database's connection address.
const DatabaseEnv = "FINGATE_TEST_DATABASE_URL"

// schemaURL creates an empty schema and returns the test database's address with that schema as
// its search path. The schema is dropped when the test ends.
func schemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv(DatabaseEnv)
	if base == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", DatabaseEnv)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to %s: %v", DatabaseEnv, err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "fingate_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s is not an address: %v", DatabaseEnv, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func openPostgres(t *testing.T, now func() time.Time) *store.Postgres {
	t.Helper()
	s, err := store.OpenPostgres(context.Background(), schemaURL(t), now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPostgresPassesThePortTests(t *testing.T) {
	if os.Getenv(DatabaseEnv) == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", DatabaseEnv)
	}
	storetest.Run(t, func(t *testing.T, now func() time.Time) store.Store { return openPostgres(t, now) })
}

func TestPostgresPassesThePaymentsPortTests(t *testing.T) {
	if os.Getenv(DatabaseEnv) == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", DatabaseEnv)
	}
	storetest.RunPayments(t, func(t *testing.T, now func() time.Time) storetest.PaymentStore { return openPostgres(t, now) })
}

func TestPostgresPassesTheOutboxPortTests(t *testing.T) {
	if os.Getenv(DatabaseEnv) == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", DatabaseEnv)
	}
	storetest.RunOutbox(t, func(t *testing.T, now func() time.Time) storetest.OutboxStore { return openPostgres(t, now) })
}

// The table of deliveries keeps a delivered or a cancelled delivery in its state whatever writes
// it, while the portal's replay may put a dead delivery back to pending. A replayed delivery of a
// partner without a callback address is not pushed, and a deletion of the subscription cancels a
// dead delivery too.
func TestPostgresDeliveryKeepsAFinalState(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := t0
	set := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = t0.Add(d) }
	u := schemaURL(t)
	ctx := context.Background()
	s, err := store.OpenPostgres(ctx, u, func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	conn, err := pgx.Connect(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	const client, callback = "acme-pay.wallet", "https://tpp.example/open-banking/v4.0"
	sub := store.Subscription{ID: "s1", ClientID: client, CallbackURL: callback, Version: "4.0"}
	if _, err := s.Subscribe(ctx, sub); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2", "c3"} {
		if _, err := s.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := s.Claim(ctx, time.Minute, 10)
	if err != nil || len(ds) != 3 {
		t.Fatalf("claimed %+v, %v, want three deliveries", ds, err)
	}
	state := func(id int64) string {
		t.Helper()
		var st string
		if err := conn.QueryRow(ctx, `SELECT state FROM delivery WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	replay := func(id int64) error {
		_, err := conn.Exec(ctx, `UPDATE delivery SET state = 'pending', next_at = $2, lease = NULL WHERE id = $1`, id, t0)
		return err
	}
	refused := func(id int64) {
		t.Helper()
		var pgErr *pgconn.PgError
		if err := replay(id); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("a %s delivery was put back to pending: %v", state(id), err)
		}
	}
	if err := s.Delivered(ctx, ds[0], 200); err != nil {
		t.Fatal(err)
	}
	refused(ds[0].ID)
	if err := s.Failed(ctx, ds[1], 500, 0); err != nil {
		t.Fatal(err)
	}
	sub.CallbackURL = ""
	if _, err := s.ChangeSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if got := state(ds[2].ID); got != "cancelled" {
		t.Fatalf("the pending delivery is %s after the callback address was removed", got)
	}
	refused(ds[2].ID)
	if got := state(ds[1].ID); got != "dead" {
		t.Fatalf("the failed delivery is %s, want dead", got)
	}
	if err := replay(ds[1].ID); err != nil {
		t.Fatalf("the replay of a dead delivery: %v", err)
	}
	set(time.Hour)
	if got, err := s.Claim(ctx, time.Minute, 10); err != nil || len(got) != 0 {
		t.Fatalf("claimed %+v, %v without a callback address", got, err)
	}
	sub.CallbackURL = callback
	if _, err := s.ChangeSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}
	again, err := s.Claim(ctx, time.Minute, 10)
	if err != nil || len(again) != 1 || again[0].ID != ds[1].ID || again[0].Attempt != 1 {
		t.Fatalf("claimed %+v, %v, want the replayed delivery %d", again, err, ds[1].ID)
	}
	if err := s.Failed(ctx, again[0], 500, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Unsubscribe(ctx, client, "s1"); err != nil {
		t.Fatal(err)
	}
	if got := state(ds[1].ID); got != "cancelled" {
		t.Fatalf("the dead delivery is %s after the subscription was deleted, want cancelled", got)
	}
	refused(ds[1].ID)
}

// The migrations create the two consent tables, the idempotency keys, the payments, the outbox
// with its deliveries and the event subscriptions, and the record of migrations, nothing else,
// and a second start applies nothing again.
func TestPostgresMigrationsCreateOnlyTheirTables(t *testing.T) {
	u := schemaURL(t)
	ctx := context.Background()
	for range 2 {
		s, err := store.OpenPostgres(ctx, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	conn, err := pgx.Connect(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	rows, _ := conn.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() ORDER BY table_name`)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"consent", "consent_history", "delivery", "event_subscription", "idempotency", "outbox", "payment",
		"schema_migrations"}; !slices.Equal(tables, want) {
		t.Fatalf("tables %v, want %v", tables, want)
	}
	rows, _ = conn.Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	applied, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	want, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(applied, want) || !slices.Equal(want, []int{1, 2, 3, 4, 5}) {
		t.Fatalf("applied %v, the package holds %v, want [1 2 3 4 5]", applied, want)
	}
}

// An acknowledgement by poll cancels the dead delivery of the event, so the portal's replay is
// refused, and a claim skips a pending delivery of an acknowledged event. Migration 0005 cancels
// the dead delivery of an event acknowledged before it.
func TestPostgresAckCancelsDeadDeliveries(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	u := schemaURL(t)
	ctx := context.Background()
	open := func() *store.Postgres {
		t.Helper()
		s, err := store.OpenPostgres(ctx, u, func() time.Time { return t0 })
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	conn, err := pgx.Connect(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const client = "acme-pay.wallet"
	if _, err := s.Subscribe(ctx, store.Subscription{ID: "s1", ClientID: client, CallbackURL: "https://tpp.example/open-banking/v4.0", Version: "4.0"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2", "c3", "c4", "c5"} {
		if _, err := s.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := s.Claim(ctx, time.Minute, 10)
	if err != nil || len(ds) != 5 {
		t.Fatalf("claimed %+v, %v, want five deliveries", ds, err)
	}
	for _, d := range ds {
		if err := s.Failed(ctx, d, 503, 0); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id int64) string {
		t.Helper()
		var st string
		if err := conn.QueryRow(ctx, `SELECT state FROM delivery WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	replay := func(id int64) error {
		_, err := conn.Exec(ctx, `UPDATE delivery SET state = 'pending', next_at = $2, lease = NULL WHERE id = $1`, id, t0)
		return err
	}
	// c1 acknowledged, c2 reported with an error: both reached the partner.
	if _, _, err := s.Poll(ctx, client, []string{ds[0].Event.JTI}, map[string]string{ds[1].Event.JTI: "jwtSig"}, 0); err != nil {
		t.Fatal(err)
	}
	for _, d := range ds[:2] {
		if got := state(d.ID); got != "cancelled" {
			t.Fatalf("the dead delivery of acknowledged %s is %s, want cancelled", d.Event.RID, got)
		}
		var pgErr *pgconn.PgError
		if err := replay(d.ID); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("the replay of acknowledged %s: %v, want a refusal", d.Event.RID, err)
		}
	}
	if got := state(ds[2].ID); got != "dead" {
		t.Fatalf("the dead delivery of unacknowledged c3 is %s", got)
	}
	// A pending delivery of an acknowledged event, as a replay before this change left it, is not
	// claimed.
	exec(`UPDATE outbox SET published_at = $1 WHERE jti = $2`, t0, ds[2].Event.JTI)
	if err := replay(ds[2].ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Claim(ctx, time.Minute, 10); err != nil || len(got) != 0 {
		t.Fatalf("claimed %+v, %v, want nothing of an acknowledged event", got, err)
	}
	// Migration 0005 runs again on a store that predates it: c4 acknowledged with its delivery dead,
	// c5 never acknowledged with its delivery dead.
	s.Close()
	exec(`ALTER TABLE outbox ADD COLUMN ack_error text`)
	exec(`DELETE FROM schema_migrations WHERE version = 5`)
	exec(`UPDATE outbox SET published_at = $1 WHERE jti = $2`, t0, ds[3].Event.JTI)
	s = open()
	defer s.Close()
	if got := state(ds[3].ID); got != "cancelled" {
		t.Fatalf("migration 0005 left the dead delivery of acknowledged c4 %s", got)
	}
	if got := state(ds[4].ID); got != "dead" {
		t.Fatalf("migration 0005 made the dead delivery of unacknowledged c5 %s, want it dead for a replay", got)
	}
	var columns int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'outbox' AND column_name = 'ack_error'`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("outbox keeps %d ack_error columns, %v", columns, err)
	}
}

// An acknowledgement by poll cancels a pending delivery of the event too, in both stores: the
// relay does not push an event the partner already holds. The pending delivery of another event
// stays pending.
func TestAckCancelsPendingDeliveries(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return t0 }
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		open func(t *testing.T) (storetest.OutboxStore, func(id int64) string)
	}{
		{"memory", func(*testing.T) (storetest.OutboxStore, func(int64) string) {
			m := store.NewMemory(clock)
			return m, func(id int64) string { return store.MemoryDeliveryState(m, id) }
		}},
		{"postgres", func(t *testing.T) (storetest.OutboxStore, func(int64) string) {
			u := schemaURL(t)
			s, err := store.OpenPostgres(ctx, u, clock)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			conn, err := pgx.Connect(ctx, u)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close(ctx) })
			return s, func(id int64) string {
				var st string
				if err := conn.QueryRow(ctx, `SELECT state FROM delivery WHERE id = $1`, id).Scan(&st); err != nil {
					t.Fatal(err)
				}
				return st
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, state := tc.open(t)
			const client = "acme-pay.wallet"
			if _, err := s.Subscribe(ctx, store.Subscription{ID: "s1", ClientID: client, CallbackURL: "https://tpp.example/open-banking/v4.0", Version: "4.0"}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"c1", "c2"} {
				if _, err := s.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte(`{}`)}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
					t.Fatal(err)
				}
			}
			// The relay holds both deliveries, still pending, when the partner polls and acknowledges c1.
			ds, err := s.Claim(ctx, time.Minute, 10)
			if err != nil || len(ds) != 2 {
				t.Fatalf("claimed %+v, %v, want two deliveries", ds, err)
			}
			if _, _, err := s.Poll(ctx, client, []string{ds[0].Event.JTI}, nil, 0); err != nil {
				t.Fatal(err)
			}
			if got := state(ds[0].ID); got != "cancelled" {
				t.Fatalf("the pending delivery of acknowledged c1 is %s, want cancelled", got)
			}
			if got := state(ds[1].ID); got != "pending" {
				t.Fatalf("the pending delivery of unacknowledged c2 is %s, want pending", got)
			}
		})
	}
}

// Two reads of an expired consent at the same time record the expiry once.
func TestPostgresExpiresOnceUnderConcurrentReads(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := t0
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s := openPostgres(t, clock)
	ctx := context.Background()
	if _, err := s.Create(ctx, store.Consent{ID: "c1", Family: consent.AccountAccess, ClientID: "acme-pay.wallet",
		Request: []byte(`{}`), ExpiresAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authorise(ctx, "c1", "cust-1", []string{"acc-1"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = t0.Add(2 * time.Hour)
	mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, ok, err := s.Get(ctx, "c1")
			if err == nil && (!ok || c.State != consent.Expired) {
				err = errors.New("a read did not see the consent expired")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	c, _, _ := s.Get(ctx, "c1")
	if len(c.History) != 3 || c.History[2].To != consent.Expired || c.History[2].Actor != consent.System {
		t.Fatalf("history %+v, want one expiry entry after creation and authorisation", c.History)
	}
}
