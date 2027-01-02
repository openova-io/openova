package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// anotherCopy opens the pool of one more copy of billing on the schema of db.
func anotherCopy(t *testing.T, db *sql.DB) *sql.DB {
	t.Helper()
	var schema string
	if err := db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	base := integrationPGURL(t)
	sep := "?"
	if contains(base, "?") {
		sep = "&"
	}
	other, err := sql.Open("postgres", fmt.Sprintf("%s%soptions=-c%%20search_path=%s", base, sep, schema))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	return other
}

// Several copies of a new version start at the same moment, many times, on a
// database that holds rows and lacks what the version adds: the rights, a
// table and a column. Each of them is ready without a second start, and the
// rights, the tables and the rows are as they must be.
func TestIntegrationMigrate_CopiesStartTogether(t *testing.T) {
	const copies, rounds = 6, 12
	for round := 1; round <= rounds; round++ {
		func() {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			installedOutbox(t, db)
			cust := mkCustomer(t, s, "start")
			grantCredit(t, db, cust.ID, 7)
			for _, q := range []string{
				`DROP TABLE checkout_keys CASCADE`,
				`ALTER TABLE orders DROP COLUMN org_change`,
				`INSERT INTO event_outbox (id, subject, payload) VALUES ('1', 'catalyst.wallet.credited.v1', '{}')`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			start := make(chan struct{})
			errs := make([]error, copies)
			var wg sync.WaitGroup
			for i := range copies {
				other := New(anotherCopy(t, db))
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[i] = other.Migrate(ctx)
				}()
			}
			close(start)
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatalf("round %d: a copy did not start: %v", round, err)
			}

			var rights, closed, whole bool
			var rows, locks int
			if err := db.QueryRow(`SELECT
				(SELECT bool_and(has_column_privilege('pg_monitor', 'event_outbox', c, 'SELECT')) FROM unnest(ARRAY['id','subject','created_at','published_at']) c),
				(SELECT bool_or(has_column_privilege('pg_monitor', 'event_outbox', c, 'SELECT')) FROM unnest(ARRAY['payload','last_error','ce_subject']) c),
				to_regclass('checkout_keys') IS NOT NULL AND EXISTS (SELECT 1 FROM information_schema.columns
					WHERE table_schema = current_schema() AND table_name = 'orders' AND column_name = 'org_change'),
				(SELECT count(*) FROM event_outbox) + (SELECT count(*) FROM credit_ledger) + (SELECT count(*) FROM customers),
				(SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1
					AND (classid::bigint << 32 | objid::bigint) = `+migrateLock+`)`,
			).Scan(&rights, &closed, &whole, &rows, &locks); err != nil {
				t.Fatal(err)
			}
			if !rights || closed || !whole || rows != 3 || locks != 0 {
				t.Fatalf("round %d: rights %v, payload open %v, tables whole %v, rows %d of 3, locks left %d",
					round, rights, closed, whole, rows, locks)
			}
		}()
	}
}

// A copy that finds another one at work waits for it. When its time is over it
// says what it waited for, and it leaves no lock behind.
func TestIntegrationMigrate_ACopyWaitsForTheOther(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	first, err := anotherCopy(t, db).Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.ExecContext(context.Background(), `SELECT pg_advisory_lock(`+migrateLock+`)`); err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.Migrate(short); err == nil {
		t.Fatal("a copy changed the database while another one was at it")
	}

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- s.Migrate(ctx)
	}()
	select {
	case err := <-done:
		t.Fatalf("the second copy did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	// The first copy dies: its session ends, and with it its lock.
	var ended bool
	if err := db.QueryRow(`SELECT bool_or(pg_terminate_backend(pid)) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1 AND granted AND (classid::bigint << 32 | objid::bigint) = ` + migrateLock).Scan(&ended); err != nil || !ended {
		t.Fatalf("end the first copy's session: %v, %v", ended, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the second copy after the first one died: %v", err)
	}
}
