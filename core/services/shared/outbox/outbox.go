// Package outbox is the transactional outbox of the services with a
// PostgreSQL database: the table, the insert inside the caller's transaction,
// and the relay that sends the rows on the bus.
//
// A change and its event commit in one transaction: the row is the promise
// that the event will be sent. The relay sends a row with the row's identifier
// as the event's id and as the Nats-Msg-Id, and marks it published only after
// the bus acknowledged it. Delivery is at-least-once: a relay that ends
// between the acknowledgement and the mark sends the row again, with the same
// identifier, so every consumer of an outbox event accepts the same event
// twice.
//
// A service with a document store uses the relay and the envelopes without the
// table: it keeps the event in the document it is about (NewForOrganization).
//
// The form of the message, and so whether its readers understand it, is
// decided per subject (envelope.go) by docs/contracts/C3-event-subjects.yaml.
//
// How long a row lives: the relay deletes a row 7 days (Retention) after it
// was published. It looks once an hour, so while a relay runs a row is gone at
// the latest 7 days and about one hour after its publication. A payload may
// hold a person's mail address; that is the longest it stays here. A row that
// is not yet published stays until it is.
package outbox

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// MaxPayload is the largest payload an insert takes. The encoder writes one
// character in at most six bytes, so the message stays below the bus's limit
// of 1 MiB: a row the bus can never accept would hold up every later one.
const MaxPayload = 128 << 10

// Event is one row of event_outbox.
type Event struct {
	// ID is the row's identifier, the event's id and the Nats-Msg-Id.
	ID string
	// Subject is the NATS subject.
	Subject string
	// CESubject is what the event is about: the Organization's identifier, or
	// empty where the event names none.
	CESubject string
	Payload   json.RawMessage
	CreatedAt time.Time
	Attempts  int
}

// Statements returns the table definition, for the migration of a service
// that owns an outbox. Every statement may run again, and while a program of
// an earlier version uses the table: nothing is dropped, renamed or narrowed.
func Statements() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS event_outbox (
			id           TEXT PRIMARY KEY,
			subject      TEXT NOT NULL,
			ce_subject   TEXT NOT NULL DEFAULT '',
			payload      JSONB NOT NULL,
			created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
			published_at TIMESTAMPTZ,
			attempts     INT NOT NULL DEFAULT 0,
			last_error   TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS event_outbox_due_idx
		   ON event_outbox (created_at) WHERE published_at IS NULL`,
		// For the deletion of published rows.
		`CREATE INDEX IF NOT EXISTS event_outbox_published_idx
		   ON event_outbox (published_at) WHERE published_at IS NOT NULL`,
		// For the order of one Organization's rows.
		`CREATE INDEX IF NOT EXISTS event_outbox_organization_idx
		   ON event_outbox (ce_subject, created_at) WHERE ce_subject <> ''`,
		// The metrics exporter of the database reads as pg_monitor how old the
		// oldest row is that has not left; payload and last_error stay closed
		// to it. Granted once: a second start changes nothing in the catalog.
		`DO $$ BEGIN
			IF NOT (SELECT bool_and(has_column_privilege('pg_monitor', 'event_outbox', c, 'SELECT'))
			        FROM unnest(ARRAY['id', 'subject', 'created_at', 'published_at']) AS c) THEN
				GRANT SELECT (id, subject, created_at, published_at) ON event_outbox TO pg_monitor;
			END IF;
		END $$`,
	}
}

// InsertTx writes one event that names no Organization inside the caller's
// transaction and returns its identifier.
func InsertTx(ctx context.Context, tx *sql.Tx, subject string, payload []byte) (string, error) {
	form, err := check(subject, payload)
	if err != nil {
		return "", err
	}
	if form == formLegacy {
		return "", fmt.Errorf("outbox: an event on %s names its Organization", subject)
	}
	id, err := NewID(time.Now())
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_outbox (id, subject, payload) VALUES ($1, $2, $3)`,
		id, subject, payload,
	); err != nil {
		return "", fmt.Errorf("outbox: insert on %s: %w", subject, err)
	}
	return id, nil
}

// InsertForOrganizationTx writes one event about an Organization inside the
// caller's transaction and returns its identifier.
//
// The events of one Organization go out in the order in which their
// transactions wrote them: the insert takes a lock on the Organization's part
// of the outbox until the transaction ends, so a second transaction waits for
// the first one's commit, and its row is later than every row before it. Call
// it after the transaction locked the Organization's own row, so that all
// transactions take the two locks in the same order. Between two Organizations
// there is no order. The order needs the default isolation, READ COMMITTED: a
// transaction with an older snapshot does not see the first one's row.
func InsertForOrganizationTx(ctx context.Context, tx *sql.Tx, subject, organization string, payload []byte) (string, error) {
	event, err := NewForOrganization(subject, organization, payload)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('event_outbox order ' || current_schema() || ' ' || $1::text, 0))`,
		organization,
	); err != nil {
		return "", fmt.Errorf("outbox: lock the order of the Organization's events: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_outbox (id, subject, ce_subject, payload, created_at)
		 VALUES ($1, $2, $3, $4, GREATEST(clock_timestamp(),
		   (SELECT max(created_at) + interval '1 microsecond' FROM event_outbox
		     WHERE ce_subject = $3 AND ce_subject <> '')))`,
		event.ID, subject, organization, payload,
	); err != nil {
		return "", fmt.Errorf("outbox: insert on %s: %w", subject, err)
	}
	return event.ID, nil
}

// NewForOrganization returns a new event about an Organization, checked as an
// insert checks it, for a service whose database has no event_outbox: a
// document store that writes one document at a time keeps the event inside the
// document it is about, so that one write holds the change and its event. Such
// a store gives its due events to the Relay as a Store.
func NewForOrganization(subject, organization string, payload []byte) (Event, error) {
	if _, err := check(subject, payload); err != nil {
		return Event{}, err
	}
	if organization == "" {
		return Event{}, fmt.Errorf("outbox: an event on %s without its Organization", subject)
	}
	now := time.Now()
	id, err := NewID(now)
	if err != nil {
		return Event{}, err
	}
	return Event{ID: id, Subject: subject, CESubject: organization, Payload: payload, CreatedAt: now.UTC()}, nil
}

// check refuses at the insert, where the caller's transaction still can fail,
// what the relay could never send.
func check(subject string, payload []byte) (form, error) {
	f, ok := forms[subject]
	if !ok {
		return 0, fmt.Errorf("outbox: %q is no subject of the outbox", subject)
	}
	if len(payload) > MaxPayload {
		return 0, fmt.Errorf("outbox: the payload on %s has %d bytes, the limit is %d", subject, len(payload), MaxPayload)
	}
	return f, nil
}

// crockford is the alphabet of the identifier.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID returns a 26-character ULID: 48 bits of milliseconds since the epoch,
// then 80 random bits, in Crockford base32, so identifiers sort by time.
func NewID(now time.Time) (string, error) {
	ms := now.UnixMilli()
	if ms < 0 {
		return "", errors.New("outbox: id: the time is before the epoch")
	}
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(ms)<<16)
	if _, err := rand.Read(b[6:]); err != nil {
		return "", fmt.Errorf("outbox: id: %w", err)
	}
	return EncodeID(b), nil
}

// EncodeID writes the 128 bits of b as 26 base32 characters; the 130 bits the
// characters hold begin with two zero bits.
func EncodeID(b [16]byte) string {
	var out [26]byte
	for i := range out {
		v := 0
		for j := 0; j < 5; j++ {
			bit := i*5 + j - 2
			v <<= 1
			if bit >= 0 && b[bit/8]&(0x80>>(bit%8)) != 0 {
				v |= 1
			}
		}
		out[i] = crockford[v]
	}
	return string(out[:])
}
