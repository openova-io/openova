package outbox

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// lockIdle is how long the database keeps the relay's session, and with it the
// lock, without hearing from it. A pass speaks to the database after every
// message, and a message waits a few seconds for its acknowledgement; a relay
// whose machine died in a pass says nothing more, and without this bound its
// lock could stay for hours.
const lockIdle = 60 * time.Second

// lockKey is the advisory lock of the relay: one per outbox table.
const lockKey = `hashtextextended('event_outbox relay ' || current_schema(), 0)`

// querier is what the table needs of *sql.DB and *sql.Conn.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Table reads and marks the rows of event_outbox for the relay.
type Table struct {
	db   *sql.DB
	idle time.Duration
	rows
}

// NewTable returns the outbox table of db.
func NewTable(db *sql.DB) *Table {
	return &Table{db: db, idle: lockIdle, rows: rows{db}}
}

// ExclusiveOutbox runs pass while this process alone holds the relay's lock,
// and reports whether it ran: another relay that holds the lock makes it
// return false and no error.
//
// The lock belongs to one connection and pass gets a Store on that connection:
// when the connection, and with it the lock, is lost, the next statement of
// the pass fails, so at most the one message under way is sent twice.
func (t *Table) ExclusiveOutbox(ctx context.Context, pass func(ctx context.Context, s Store) error) (ran bool, err error) {
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("outbox: connection for the relay's lock: %w", err)
	}
	clean := false
	defer func() {
		if !clean {
			// The session may still hold the lock: close it instead of giving
			// it back to the pool. The database frees the lock with it.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()

	if err := conn.QueryRowContext(ctx,
		`SELECT pg_try_advisory_lock(`+lockKey+`)`).Scan(&ran); err != nil {
		return false, fmt.Errorf("outbox: take the relay's lock: %w", err)
	}
	if !ran {
		clean = true
		return false, nil
	}
	if _, err := conn.ExecContext(ctx,
		`SELECT set_config('idle_session_timeout', $1::text, false)`, t.idle.Milliseconds()); err != nil {
		return false, fmt.Errorf("outbox: bound the relay's session: %w", err)
	}

	err = pass(ctx, rows{conn})

	// Also after the end of ctx: the lock is given back at once.
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	released := false
	if _, uerr := conn.ExecContext(uctx, `RESET idle_session_timeout`); uerr != nil {
		return true, errors.Join(err, fmt.Errorf("outbox: free the relay's session: %w", uerr))
	}
	if uerr := conn.QueryRowContext(uctx, `SELECT pg_advisory_unlock(`+lockKey+`)`).Scan(&released); uerr != nil {
		return true, errors.Join(err, fmt.Errorf("outbox: free the relay's lock: %w", uerr))
	}
	clean = released
	return true, err
}

// rows are the relay's statements on a pool or on one connection.
type rows struct{ q querier }

// ListDueOutbox returns at most limit unpublished rows, oldest first.
func (r rows) ListDueOutbox(ctx context.Context, limit int) ([]Event, error) {
	res, err := r.q.QueryContext(ctx,
		`SELECT id, subject, ce_subject, payload, created_at, attempts
		 FROM event_outbox WHERE published_at IS NULL
		 ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: list the due rows: %w", err)
	}
	defer func() { _ = res.Close() }()
	var out []Event
	for res.Next() {
		var e Event
		var payload []byte
		if err := res.Scan(&e.ID, &e.Subject, &e.CESubject, &payload, &e.CreatedAt, &e.Attempts); err != nil {
			return nil, fmt.Errorf("outbox: scan a row: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		out = append(out, e)
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("outbox: list the due rows: %w", err)
	}
	return out, nil
}

// MarkOutboxPublished records that the bus acknowledged the row.
func (r rows) MarkOutboxPublished(ctx context.Context, id string) error {
	if _, err := r.q.ExecContext(ctx,
		`UPDATE event_outbox SET published_at = now(), last_error = ''
		 WHERE id = $1 AND published_at IS NULL`, id); err != nil {
		return fmt.Errorf("outbox: mark a row published: %w", err)
	}
	return nil
}

// RecordOutboxFailure counts a failed publication of the row and keeps the
// reason; the row stays due.
func (r rows) RecordOutboxFailure(ctx context.Context, id, reason string) error {
	if _, err := r.q.ExecContext(ctx,
		`UPDATE event_outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`,
		id, reason); err != nil {
		return fmt.Errorf("outbox: record a failure: %w", err)
	}
	return nil
}

// DeletePublishedOutbox deletes the rows published longer than age ago. A row
// that is not published is never deleted.
func (r rows) DeletePublishedOutbox(ctx context.Context, age time.Duration) (int64, error) {
	res, err := r.q.ExecContext(ctx,
		`DELETE FROM event_outbox
		 WHERE published_at IS NOT NULL AND published_at < now() - $1 * interval '1 second'`,
		int64(age/time.Second))
	if err != nil {
		return 0, fmt.Errorf("outbox: delete published rows: %w", err)
	}
	return res.RowsAffected()
}
