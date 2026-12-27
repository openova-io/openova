package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// The event outbox as an installed billing service has it, and the statements
// the program before the shared outbox runs on it, word for word.
var previousOutbox = []string{
	`CREATE TABLE IF NOT EXISTS event_outbox (
		id TEXT PRIMARY KEY,
		subject TEXT NOT NULL,
		ce_subject TEXT NOT NULL DEFAULT '',
		payload JSONB NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		published_at TIMESTAMPTZ,
		attempts INT NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS event_outbox_due_idx
	   ON event_outbox (created_at) WHERE published_at IS NULL`,
}

const (
	previousInsert = `INSERT INTO event_outbox (id, subject, payload) VALUES ($1, $2, $3)`
	previousList   = `SELECT id, subject, ce_subject, payload, created_at, attempts
		 FROM event_outbox WHERE published_at IS NULL
		 ORDER BY created_at, id LIMIT $1`
	previousMark = `UPDATE event_outbox SET published_at = now(), last_error = ''
		 WHERE id = $1 AND published_at IS NULL`
	previousFailure = `UPDATE event_outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`
)

// installedOutbox puts the previous table in the place of the new one.
func installedOutbox(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, s := range append([]string{`DROP TABLE event_outbox`}, previousOutbox...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
}

// TestMigrateKeepsAnInstalledOutbox: the rows of an installed database survive
// the migration, also its second run, and both programs work on the result.
func TestMigrateKeepsAnInstalledOutbox(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	installedOutbox(t, db)
	ctx := context.Background()
	insert := func(id string) {
		if _, err := db.Exec(previousInsert, id, WalletCreditedSubject, []byte(`{}`)); err != nil {
			t.Fatalf("the previous program's insert: %v", err)
		}
	}
	insert("1")
	insert("2")
	if _, err := db.Exec(previousMark, "1"); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migration, run %d: %v", run, err)
		}
	}

	insert("3")
	if _, err := db.Exec(previousFailure, "3", "no responders"); err != nil {
		t.Fatalf("the previous program's failure: %v", err)
	}
	due, err := s.ListDueOutbox(ctx, 10)
	if err != nil || len(due) != 2 || due[0].ID != "2" || due[1].ID != "3" || due[1].Attempts != 1 {
		t.Fatalf("the new program reads %+v (%v), want the rows 2 and 3", due, err)
	}
	if err := s.MarkOutboxPublished(ctx, "2"); err != nil {
		t.Fatal(err)
	}
	var id, subject, organization string
	var payload []byte
	var created time.Time
	var attempts int
	if err := db.QueryRow(previousList, 10).Scan(&id, &subject, &organization, &payload, &created, &attempts); err != nil || id != "3" {
		t.Fatalf("the previous program reads %q (%v), want the row 3", id, err)
	}
	var kept int
	if err := db.QueryRow(`SELECT count(*) FROM event_outbox`).Scan(&kept); err != nil || kept != 3 {
		t.Errorf("%d rows kept (%v), want 3", kept, err)
	}
}

// TestMigrateBesideTheRunningProgram: the previous program writes and marks
// rows while the migration runs, twice; none of its statements fails and no
// row is lost.
func TestMigrateBesideTheRunningProgram(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	installedOutbox(t, db)

	stop := make(chan struct{})
	type result struct {
		rows int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		r := result{}
		for r.err == nil {
			select {
			case <-stop:
				done <- r
				return
			default:
			}
			id := fmt.Sprintf("%06d", r.rows)
			if _, r.err = db.Exec(previousInsert, id, WalletCreditedSubject, []byte(`{}`)); r.err == nil {
				r.rows++
				_, r.err = db.Exec(previousMark, id)
			}
		}
		done <- r
	}()
	for run := 1; run <= 2; run++ {
		if err := s.Migrate(context.Background()); err != nil {
			t.Errorf("migration, run %d: %v", run, err)
		}
	}
	close(stop)
	r := <-done
	if r.err != nil {
		t.Fatalf("the previous program failed beside the migration: %v", r.err)
	}
	var kept int
	if err := db.QueryRow(`SELECT count(*) FROM event_outbox WHERE published_at IS NOT NULL`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if r.rows == 0 || kept != r.rows {
		t.Errorf("%d rows kept of the %d written", kept, r.rows)
	}
}
