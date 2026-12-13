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
	"strings"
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
	if err := insertEvent(ctx, tx, id, subject, ceSubject, payload); err != nil {
		return "", err
	}
	return id, nil
}

// insertEvent writes the row of event id inside tx.
func insertEvent(ctx context.Context, tx *sql.Tx, id, subject, ceSubject string, payload json.RawMessage) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO event_outbox (id, subject, ce_subject, payload) VALUES ($1, $2, $3, $4)`,
		id, subject, ceSubject, []byte(payload))
	return mapErr(err)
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

// insertCommittedOfferVersion writes, inside tx, a version the engine did not
// publish but adopted from the cluster (AdoptCommittedOffer): it is committed
// already, so committed_at is now, and no event is written for it.
func insertCommittedOfferVersion(ctx context.Context, tx *sql.Tx, version int64, hash string, document json.RawMessage) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO offer_versions (version, content_hash, document, committed_at) VALUES ($1, $2, $3, now())`, version, hash, []byte(document))
	return mapErr(err)
}

// MarkOfferCommitted records that the offer of this version and content hash
// is the one the cluster holds: committed_at is set on that row, once. A
// version the engine never wrote, a different hash or a row marked already
// changes nothing, and a version that was superseded before it reached the
// cluster stays unmarked. marked reports whether this call set it.
func (s *Store) MarkOfferCommitted(ctx context.Context, version int64, hash string) (marked bool, err error) {
	res, err := s.db.ExecContext(ctx, `UPDATE offer_versions SET committed_at = now() WHERE version = $1 AND content_hash = $2 AND committed_at IS NULL`, version, hash)
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, mapErr(err)
}

// OfferNotCommitted returns the newest published version when the cluster
// has not received it yet and it was written at least age ago: the
// publication whose outcome is still open. ok is false when the newest
// version is committed, younger than age, or there is none.
func (s *Store) OfferNotCommitted(ctx context.Context, age time.Duration) (version int64, createdAt time.Time, ok bool, err error) {
	var committed sql.NullTime
	err = s.db.QueryRowContext(ctx, `SELECT version, created_at, committed_at FROM offer_versions ORDER BY version DESC LIMIT 1`).Scan(&version, &createdAt, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return 0, time.Time{}, false, mapErr(err)
	}
	if committed.Valid || time.Since(createdAt) < age {
		return version, createdAt, false, nil
	}
	return version, createdAt, true, nil
}

// ENTITLEMENT DECISIONS. A decision of the engine about an Organization
// (suspend, resume, overage-stop, overage-resume) is one row of
// entitlement_decisions with an identifier, a ULID, and a sequence that rises
// with each decision about the same Organization. The receiver applies a
// decision only when its sequence is above the one the Organization carries,
// so a redelivered or an older decision changes nothing there.
//
// RecordDecision writes the row, and with publish the event_outbox row of
// subject catalyst.entitlement.decision.v1, in ONE transaction: never the one
// without the other. The event's id is the decision's id, so the CloudEvents
// id and the Nats-Msg-Id of every delivery of a decision are its identifier.
const entitlementDecisionsMigrationSQL = `
CREATE TABLE IF NOT EXISTS entitlement_decisions (
	id TEXT PRIMARY KEY,
	customer_id UUID NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
	org_slug TEXT NOT NULL,
	sequence BIGINT NOT NULL CHECK (sequence > 0),
	decision TEXT NOT NULL CHECK (decision IN ('suspend','resume','overage-stop','overage-resume')),
	reason TEXT NOT NULL DEFAULT '',
	until TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL,
	applied_at TIMESTAMPTZ,
	UNIQUE (org_slug, sequence)
);
`

// EntitlementDecisionSubject is the subject of contract C3 a published
// decision is sent on; its payload is DecisionEvent, whose schema is
// docs/contracts/C3-entitlement-decision-v1.schema.json.
const EntitlementDecisionSubject = "catalyst.entitlement.decision.v1"

// The four decisions, as the event names them.
const (
	DecisionSuspend       = "suspend"
	DecisionResume        = "resume"
	DecisionOverageStop   = "overage-stop"
	DecisionOverageResume = "overage-resume"
)

// maxDecisionReason bounds the reason a decision keeps and publishes, in
// characters: the receiver keeps no more.
const maxDecisionReason = 512

// decisionLockKey is the first key of the transaction-level advisory lock of
// RecordDecision; the second is the hash of the Organization slug. Decisions
// about one Organization, also from the other replica, are numbered one
// after the other.
const decisionLockKey = 7111

// orgSlugPattern is an Organization slug a decision may name: the pattern of
// the payload's organization.
var orgSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// Decision is one row of entitlement_decisions.
type Decision struct {
	ID         string     `json:"id"`              // ULID: the decisionId, and the id of its event
	CustomerID string     `json:"customer_id"`     // the customer of the Organization
	OrgSlug    string     `json:"org_slug"`        // the Organization
	Sequence   int64      `json:"sequence"`        // above zero; rises with each decision about OrgSlug
	Decision   string     `json:"decision"`        // one of the Decision constants
	Reason     string     `json:"reason"`          // at most 512 characters
	Until      *time.Time `json:"until,omitempty"` // when an overage stop lapses; overage-stop only
	CreatedAt  time.Time  `json:"created_at"`      // the store's present when it was recorded
	// AppliedAt is when the Organization was seen carrying THIS decision, by
	// its id; null until then. A decision overtaken by a later one of another
	// id is never applied: it is superseded.
	AppliedAt *time.Time `json:"applied_at"`
	// SupersededAt is when the Organization was seen carrying a later
	// decision of another id (the receiver never applies an older sequence),
	// so this one will never be applied; null while that was not seen.
	SupersededAt *time.Time `json:"superseded_at"`
	// SupersededBy is the id of the decision the Organization carried over
	// this one; empty while it is not superseded.
	SupersededBy string `json:"superseded_by,omitempty"`
	// NotifiedAt is when the operators were told the decision was not
	// applied in time; null while nobody was. It is for the operators only
	// and never leaves the engine in an answer to the Organization's members.
	NotifiedAt *time.Time `json:"-"`
}

// DecisionEvent is the data of the event catalyst.entitlement.decision.v1.
type DecisionEvent struct {
	DecisionID   string `json:"decisionId"`
	Sequence     int64  `json:"sequence"`
	Organization string `json:"organization"`
	Decision     string `json:"decision"`
	Reason       string `json:"reason,omitempty"`
	Until        string `json:"until,omitempty"`
}

// RecordDecision records a decision about the Organization orgSlug and
// returns its id and sequence. With publish it also writes the decision's
// event into event_outbox, in the same transaction; without it no event is
// written (the caller delivers the decision itself).
//
// The sequence is the larger of the Organization's last sequence plus one
// and the store's present in Unix milliseconds, so it stays above a sequence
// the sovereign-admin API numbered by its own clock. An advisory lock per
// Organization, held to the commit, makes two replicas number one after the
// other.
//
// A call that repeats the Organization's newest decision (the same decision
// and until, recorded with the same publish) returns that decision and
// writes nothing: a retry after a failed or timed-out delivery carries the
// identifier and the sequence of the first attempt, so a receiver that got
// the first applies it once. The reason of the repeat is not kept. A newest
// decision that is superseded is never repeated: the Organization carries a
// later sequence and would not apply it, so the call records a new decision.
//
// Refused with ErrInvalid: an unknown decision, a slug that is no
// Organization slug, overage-stop without until, until on another decision.
// ErrNotFound: no customer bills the Organization.
func (s *Store) RecordDecision(ctx context.Context, orgSlug, decision, reason string, until *time.Time, publish bool) (string, int64, error) {
	slug := strings.ToLower(strings.TrimSpace(orgSlug))
	switch {
	case decision != DecisionSuspend && decision != DecisionResume && decision != DecisionOverageStop && decision != DecisionOverageResume:
		return "", 0, fmt.Errorf("%w: decision %q is not suspend, resume, overage-stop or overage-resume", ErrInvalid, decision)
	case !orgSlugPattern.MatchString(slug):
		return "", 0, fmt.Errorf("%w: %q is not an Organization slug", ErrInvalid, orgSlug)
	case decision == DecisionOverageStop && until == nil:
		return "", 0, fmt.Errorf("%w: overage-stop needs until", ErrInvalid)
	case decision != DecisionOverageStop && until != nil:
		return "", 0, fmt.Errorf("%w: only overage-stop has until", ErrInvalid)
	}
	if until != nil {
		// The event carries until in whole seconds; the row keeps the
		// same instant, so a retry compares equal.
		u := until.UTC().Truncate(time.Second)
		until = &u
	}
	if r := []rune(strings.TrimSpace(reason)); len(r) > maxDecisionReason {
		reason = string(r[:maxDecisionReason])
	} else {
		reason = string(r)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, mapErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, decisionLockKey, slug); err != nil {
		return "", 0, mapErr(err)
	}
	var customerID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM customers
		WHERE lower(btrim(COALESCE(NULLIF(btrim(org_slug), ''), slug))) = $1
		ORDER BY (lower(btrim(org_slug)) = $1) IS TRUE DESC, created_at, id LIMIT 1`, slug).Scan(&customerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("%w: no customer bills the Organization %q", ErrNotFound, slug)
	}
	if err != nil {
		return "", 0, mapErr(err)
	}
	var last Decision
	var lastUntil sql.NullTime
	var lastPublished, lastSuperseded bool
	err = tx.QueryRowContext(ctx, `SELECT d.id, d.sequence, d.decision, d.until, EXISTS (SELECT 1 FROM event_outbox e WHERE e.id = d.id), d.superseded_at IS NOT NULL
		FROM entitlement_decisions d WHERE d.org_slug = $1 ORDER BY d.sequence DESC LIMIT 1`, slug).
		Scan(&last.ID, &last.Sequence, &last.Decision, &lastUntil, &lastPublished, &lastSuperseded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, mapErr(err)
	}
	if last.ID != "" && !lastSuperseded && last.Decision == decision && sameInstant(timePtr(lastUntil), until) && lastPublished == publish {
		return last.ID, last.Sequence, nil
	}
	now := s.now()
	seq := max(last.Sequence+1, now.UnixMilli())
	id, err := eventIDs.next(now)
	if err != nil {
		return "", 0, fmt.Errorf("store: no decision id: %w", err)
	}
	var untilArg any
	if until != nil {
		untilArg = until.UTC()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO entitlement_decisions (id, customer_id, org_slug, sequence, decision, reason, until, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, customerID, slug, seq, decision, reason, untilArg, now.UTC()); err != nil {
		return "", 0, mapErr(err)
	}
	if publish {
		ev := DecisionEvent{DecisionID: id, Sequence: seq, Organization: slug, Decision: decision, Reason: reason}
		if until != nil {
			ev.Until = until.UTC().Format(time.RFC3339)
		}
		data, err := json.Marshal(ev)
		if err != nil {
			return "", 0, err
		}
		if err := insertEvent(ctx, tx, id, EntitlementDecisionSubject, slug, data); err != nil {
			return "", 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", 0, mapErr(err)
	}
	return id, seq, nil
}

// sameInstant reports whether a and b are both nil or the same instant.
func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// DecisionsOf returns the decisions about the Organization orgSlug, oldest
// first (by sequence, which is unique per Organization).
func (s *Store) DecisionsOf(ctx context.Context, orgSlug string) ([]Decision, error) {
	return s.decisions(ctx, `SELECT `+decisionColumns+`
		FROM entitlement_decisions WHERE org_slug = $1 ORDER BY sequence`, strings.ToLower(strings.TrimSpace(orgSlug)))
}

// DecisionsOfCustomer returns the decisions about every Organization the
// customer customerID bills, newest first.
func (s *Store) DecisionsOfCustomer(ctx context.Context, customerID string) ([]Decision, error) {
	return s.decisions(ctx, `SELECT `+decisionColumns+`
		FROM entitlement_decisions WHERE customer_id = $1 ORDER BY created_at DESC, org_slug, sequence DESC`, customerID)
}

// decisionColumns are the columns decisions scans, in its order.
const decisionColumns = `id, customer_id, org_slug, sequence, decision, reason, until, created_at, applied_at, superseded_at, superseded_by, notified_at`

// decisions runs a query that selects decisionColumns and scans its rows.
func (s *Store) decisions(ctx context.Context, query string, args ...any) ([]Decision, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []Decision
	for rows.Next() {
		var d Decision
		var until, applied, superseded, notified sql.NullTime
		var supersededBy sql.NullString
		if err := rows.Scan(&d.ID, &d.CustomerID, &d.OrgSlug, &d.Sequence, &d.Decision, &d.Reason, &until, &d.CreatedAt, &applied, &superseded, &supersededBy, &notified); err != nil {
			return nil, mapErr(err)
		}
		d.Until, d.AppliedAt, d.NotifiedAt, d.CreatedAt = timePtr(until), timePtr(applied), timePtr(notified), d.CreatedAt.UTC()
		d.SupersededAt, d.SupersededBy = timePtr(superseded), supersededBy.String
		out = append(out, d)
	}
	return out, mapErr(rows.Err())
}

// THE OUTCOME OF A DECISION. The receiver writes the decision it applied into
// the Organization: the annotations catalyst.openova.io/decision-id and
// catalyst.openova.io/decision-seq, which Flux puts on the Organization the
// adapter watches. When the adapter sees them it marks that decision applied,
// and an earlier one it overtook superseded; a decision neither applied nor
// superseded a while after it was recorded is told to the operators once.
const decisionNoticeMigrationSQL = `
ALTER TABLE entitlement_decisions ADD COLUMN IF NOT EXISTS notified_at TIMESTAMPTZ;
ALTER TABLE entitlement_decisions ADD COLUMN IF NOT EXISTS superseded_at TIMESTAMPTZ;
ALTER TABLE entitlement_decisions ADD COLUMN IF NOT EXISTS superseded_by TEXT;
UPDATE entitlement_decisions SET notified_at = created_at WHERE applied_at IS NULL AND notified_at IS NULL;
`

// MigrationDecisionNotice is the schema version that adds notified_at,
// superseded_at and superseded_by; located by content, so its test can stand
// a database at the version before it.
var MigrationDecisionNotice = func() int {
	for i, m := range migrations {
		if m == decisionNoticeMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// MarkDecisionsCarried records that the Organization orgSlug carries the
// decision decisionID of sequence seq, at at. Only the decision of that id is
// applied from then on. Every earlier decision about the Organization neither
// applied nor superseded yet, of another id and a sequence up to seq, is
// superseded by decisionID: the receiver applies a decision only above the
// sequence it carries, so it never applies those. An empty decisionID marks
// nothing (no decision can be named applied without its id); a seq of zero or
// less marks the decision decisionID only. It returns how many decisions it
// marked applied and how many superseded; a decision marked before keeps its
// time, and a superseded one is applied after all if the Organization is
// later seen carrying its own id.
func (s *Store) MarkDecisionsCarried(ctx context.Context, orgSlug, decisionID string, seq int64, at time.Time) (applied, superseded int64, err error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE entitlement_decisions
		SET applied_at = CASE WHEN id = $2::text THEN $4::timestamptz END,
			superseded_at = CASE WHEN id = $2::text THEN NULL ELSE $4::timestamptz END,
			superseded_by = CASE WHEN id = $2::text THEN NULL ELSE $2::text END
		WHERE org_slug = $1::text AND applied_at IS NULL AND $2::text <> ''
			AND (id = $2::text OR (superseded_at IS NULL AND $3::bigint > 0 AND sequence <= $3::bigint))
		RETURNING id = $2::text`,
		strings.ToLower(strings.TrimSpace(orgSlug)), strings.TrimSpace(decisionID), seq, at.UTC())
	if err != nil {
		return 0, 0, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var own bool
		if err := rows.Scan(&own); err != nil {
			return 0, 0, mapErr(err)
		}
		if own {
			applied++
		} else {
			superseded++
		}
	}
	return applied, superseded, mapErr(rows.Err())
}

// DecisionsNotApplied returns, per Organization, its newest decision when that
// one is neither applied nor superseded, was recorded at or before
// createdBefore, and nobody was told about it yet; oldest first.
func (s *Store) DecisionsNotApplied(ctx context.Context, createdBefore time.Time) ([]Decision, error) {
	return s.decisions(ctx, `SELECT `+decisionColumns+` FROM (
		SELECT DISTINCT ON (org_slug) `+decisionColumns+`
		FROM entitlement_decisions ORDER BY org_slug, sequence DESC) newest
		WHERE applied_at IS NULL AND superseded_at IS NULL AND notified_at IS NULL AND created_at <= $1
		ORDER BY created_at, org_slug`, createdBefore.UTC())
}

// ClaimDecisionNotice claims the notice that the decisions about orgSlug up to
// sequence seq are not applied: it sets the notified_at of those neither
// applied nor superseded to at and reports whether it set any. Of two
// replicas only one claims, so the operators are told once.
func (s *Store) ClaimDecisionNotice(ctx context.Context, orgSlug string, seq int64, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE entitlement_decisions SET notified_at = $3
		WHERE org_slug = $1 AND sequence <= $2 AND applied_at IS NULL AND superseded_at IS NULL AND notified_at IS NULL`,
		strings.ToLower(strings.TrimSpace(orgSlug)), seq, at.UTC().Truncate(time.Microsecond))
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, mapErr(err)
}

// ReleaseDecisionNotice gives back a claim ClaimDecisionNotice made at at,
// when the notice could not be sent, so the next sweep tries again. at is
// kept to the microsecond, as the column keeps it.
func (s *Store) ReleaseDecisionNotice(ctx context.Context, orgSlug string, seq int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE entitlement_decisions SET notified_at = NULL
		WHERE org_slug = $1 AND sequence <= $2 AND notified_at = $3`,
		strings.ToLower(strings.TrimSpace(orgSlug)), seq, at.UTC().Truncate(time.Microsecond))
	return mapErr(err)
}

// THE LEDGER-WRITE HOOK. The spend limits and the budgets are evaluated when
// the ledger is written, not on a timer (internal/spendlimit Worker): every
// writer of usage rows tells the store which Sources it changed, AFTER its
// transaction committed.

// OnUsageWritten registers fn as the hook UsageWritten calls; nil removes it.
// The engine registers it once, before any writer starts. fn must not block:
// it is called on the writer's goroutine.
func (s *Store) OnUsageWritten(fn func(sourceIDs []string)) {
	if fn == nil {
		s.usageWritten.Store(nil)
		return
	}
	s.usageWritten.Store(&fn)
}

// UsageWritten tells the hook that the usage rows of these Sources changed.
// A writer calls it after its transaction COMMITTED, never inside it: a
// rolled-back write is not evaluated, and an evaluation started before the
// commit would not see the rows. Each Source is passed once; empty ids are
// dropped. UpsertUsage and the two usage deletes call it; a writer with a
// transaction of its own calls it the same way after its Commit.
func (s *Store) UsageWritten(sourceIDs ...string) {
	fn := s.usageWritten.Load()
	if fn == nil {
		return
	}
	seen := make(map[string]bool, len(sourceIDs))
	ids := make([]string, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		(*fn)(ids)
	}
}
