package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"
)

// THE EVENT OUTBOX. An event the engine sends on the platform's bus is a row
// of event_outbox, written by its writer in the SAME transaction as the state
// change it reports (EnqueueEvent takes that transaction): the change and its
// event are committed together or not at all. The relay of internal/bus reads
// the rows that are not yet published, oldest first, publishes each with the
// NATS header Nats-Msg-Id set to the row's id, and marks it published only
// after the bus acknowledged it. So:
//
//   - a restart between the commit and the publish loses nothing: the row
//     waits in the table and the next relay publishes it;
//   - the bus down for hours fails no request: the writer's transaction only
//     inserts a row, and the table grows until the bus is back;
//   - a row is published at least once, and a second publish of the same row
//     (a crash between the acknowledgement and MarkPublished, two replicas)
//     is harmless: the id is the CloudEvents id and the Nats-Msg-Id, so the
//     stream drops the repeat within its duplicate window, and a consumer
//     keys on the id after that.
//
// With the adapter off nothing writes the table (every writer sits behind
// the adapter) and no relay runs (cmd/chargeback).

const eventOutboxMigrationSQL = `
CREATE TABLE IF NOT EXISTS event_outbox (
	id TEXT PRIMARY KEY,
	subject TEXT NOT NULL,
	ce_subject TEXT NOT NULL DEFAULT '',
	payload JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
	published_at TIMESTAMPTZ,
	attempts INT NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS event_outbox_due_idx ON event_outbox (created_at) WHERE published_at IS NULL;
`

// MigrationEventOutbox is the schema_migrations version of the event-outbox
// migration, located by content like the others.
var MigrationEventOutbox = func() int {
	for i, m := range migrations {
		if m == eventOutboxMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// eventSubject is the form of a NATS subject registered in contract C3
// (docs/contracts/C3-event-subjects.yaml): catalyst.<domain>.<event>.v<major>.
var eventSubject = regexp.MustCompile(`^catalyst\.[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*\.v[0-9]+$`)

// maxEventError bounds the last_error kept on a row.
const maxEventError = 512

// OutboxEvent is one row of event_outbox.
type OutboxEvent struct {
	ID          string          // ULID: the CloudEvents id and the Nats-Msg-Id
	Subject     string          // the NATS subject
	CESubject   string          // the CloudEvents subject attribute (an Organization slug), or ""
	Payload     json.RawMessage // the CloudEvents data
	CreatedAt   time.Time       // when the writer inserted it: the CloudEvents time
	PublishedAt *time.Time      // when the bus acknowledged it; nil while it waits
	Attempts    int             // failed publishes so far
	LastError   string          // the error of the last failed publish
}

// EnqueueEvent writes one event into event_outbox inside tx, the transaction
// of the state change the event reports, and returns its id. Nothing is
// published until tx commits; a rolled-back tx leaves no event. subject must
// be a subject of contract C3, and payload a JSON object.
func EnqueueEvent(ctx context.Context, tx *sql.Tx, subject, ceSubject string, payload json.RawMessage) (string, error) {
	if tx == nil {
		return "", errors.New("store: EnqueueEvent needs the transaction of the state change")
	}
	if !eventSubject.MatchString(subject) {
		return "", fmt.Errorf("%w: event subject %q is not catalyst.<domain>.<event>.v<major>", ErrInvalid, subject)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return "", fmt.Errorf("%w: event payload is not a JSON object", ErrInvalid)
	}
	id := NewEventID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO event_outbox (id, subject, ce_subject, payload) VALUES ($1, $2, $3, $4)`,
		id, subject, ceSubject, []byte(payload)); err != nil {
		return "", mapErr(err)
	}
	return id, nil
}

// DueEvents returns at most limit events that are not yet published, in the
// order they were written (created_at, then id).
func (s *Store) DueEvents(ctx context.Context, limit int) ([]OutboxEvent, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, subject, ce_subject, payload, created_at, attempts, last_error
		FROM event_outbox WHERE published_at IS NULL ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		var payload []byte
		if err := rows.Scan(&e.ID, &e.Subject, &e.CESubject, &payload, &e.CreatedAt, &e.Attempts, &e.LastError); err != nil {
			return nil, mapErr(err)
		}
		e.Payload = json.RawMessage(payload)
		e.CreatedAt = e.CreatedAt.UTC()
		out = append(out, e)
	}
	return out, mapErr(rows.Err())
}

// MarkPublished records that the bus acknowledged event id. Call it only
// after the acknowledgement; a row already marked keeps its first time.
func (s *Store) MarkPublished(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE event_outbox SET published_at = now() WHERE id = $1 AND published_at IS NULL`, id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM event_outbox WHERE id = $1)`, id).Scan(&exists); err != nil {
			return mapErr(err)
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// MarkEventFailed counts one failed publish of event id and keeps its error,
// so a row the bus has refused for a while says why.
func (s *Store) MarkEventFailed(ctx context.Context, id, reason string) error {
	if len(reason) > maxEventError {
		reason = reason[:maxEventError]
	}
	res, err := s.db.ExecContext(ctx, `UPDATE event_outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1 AND published_at IS NULL`, id, reason)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// EventByID reads one row of event_outbox, published or not.
func (s *Store) EventByID(ctx context.Context, id string) (OutboxEvent, error) {
	var e OutboxEvent
	var payload []byte
	var published sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT id, subject, ce_subject, payload, created_at, published_at, attempts, last_error
		FROM event_outbox WHERE id = $1`, id).Scan(&e.ID, &e.Subject, &e.CESubject, &payload, &e.CreatedAt, &published, &e.Attempts, &e.LastError)
	if err != nil {
		return e, mapErr(err)
	}
	e.Payload = json.RawMessage(payload)
	e.CreatedAt = e.CreatedAt.UTC()
	e.PublishedAt = timePtr(published)
	return e, nil
}

// crockford is the alphabet of a ULID: base 32 without I, L, O and U.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ulidSource makes the ids of one process: 48 bits of Unix milliseconds and
// 80 random bits, the random part raised by one when the millisecond repeats,
// so the ids one process writes sort in the order it wrote them.
type ulidSource struct {
	mu      sync.Mutex
	entropy io.Reader
	lastMS  int64
	last    [10]byte
}

var eventIDs = &ulidSource{entropy: rand.Reader}

// NewEventID returns a new ULID, the id of an outbox row. It panics when the
// system has no randomness, like uuid.New.
func NewEventID() string {
	id, err := eventIDs.next(time.Now())
	if err != nil {
		panic("store: no event id: " + err.Error())
	}
	return id
}

func (u *ulidSource) next(t time.Time) (string, error) {
	ms := t.UnixMilli()
	if ms < 0 || ms >= 1<<48 {
		return "", fmt.Errorf("the time %s is outside the range of a ULID", t.UTC().Format(time.RFC3339))
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if ms <= u.lastMS {
		// The same millisecond (or a clock that stepped back): keep the
		// last time and raise the random part by one; when it overflows,
		// the time moves on by one millisecond.
		ms = u.lastMS
		carry := true
		for i := len(u.last) - 1; i >= 0 && carry; i-- {
			u.last[i]++
			carry = u.last[i] == 0
		}
		if carry {
			if ms++; ms >= 1<<48 {
				return "", errors.New("the time is outside the range of a ULID")
			}
			u.lastMS = ms
		}
	} else {
		if _, err := io.ReadFull(u.entropy, u.last[:]); err != nil {
			return "", err
		}
		u.lastMS = ms
	}
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(ms)<<16) //nolint:gosec // G115: ms is checked above to lie in [0, 2^48)
	copy(b[6:], u.last[:])
	// 128 bits are 26 groups of 5 bits, the last group first; the first
	// character holds the 3 bits that are left.
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	var out [26]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:]), nil
}

// THE PUBLISHED OFFER. offer_versions holds every offer the engine published
// (internal/offerpub): one row per version, 1, 2, 3 ..., never reused, written
// in the same transaction as the event_outbox row of its event
// catalyst.offer.published.v1. committed_at is set when the committed offer
// reaches the cluster (BSS-107).
const offerVersionsMigrationSQL = `
CREATE TABLE IF NOT EXISTS offer_versions (
	version BIGINT PRIMARY KEY,
	content_hash TEXT NOT NULL,
	document JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	committed_at TIMESTAMPTZ
);
`

// offerLockKey is the transaction-level advisory lock of BeginOffer.
const offerLockKey = 7106

// BeginOffer opens the transaction of one publication of the offer and
// returns the newest row of offer_versions (0 and "" when there is none). The
// transaction holds an advisory lock that every other BeginOffer waits for,
// also in the other replica, so a publisher reads the state after the one
// before it committed. The caller commits or rolls back.
func (s *Store) BeginOffer(ctx context.Context) (tx *sql.Tx, version int64, hash string, err error) {
	if tx, err = s.db.BeginTx(ctx, nil); err != nil {
		return nil, 0, "", mapErr(err)
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, offerLockKey); err == nil {
		err = tx.QueryRowContext(ctx, `SELECT version, content_hash FROM offer_versions ORDER BY version DESC LIMIT 1`).Scan(&version, &hash)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, 0, "", mapErr(err)
	}
	return tx, version, hash, nil
}

// InsertOfferVersion writes one published version inside tx, the transaction
// of BeginOffer.
func InsertOfferVersion(ctx context.Context, tx *sql.Tx, version int64, hash string, document json.RawMessage) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO offer_versions (version, content_hash, document) VALUES ($1, $2, $3)`, version, hash, []byte(document))
	return mapErr(err)
}
