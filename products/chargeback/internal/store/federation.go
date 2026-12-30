package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"
)

// One engine can be the parent of other engines: each child instance is a
// source of kind bss-instance of the customer that owns it, and its usage
// reaches the parent as signed daily statements (internal/federation). This
// file holds what the parent keeps for that: its own instance identity, the
// child's source with its link secret and link mode, and the one write that
// takes a statement in.

// MigrationFederation is the schema version that adds the instance identity,
// the link mode of a source and the statements a child instance has sent.
// Located by content, like the others.
var MigrationFederation = func() int {
	for i, m := range migrations {
		if m == federationMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// federationMigrationSQL writes the instance identity once: the row is keyed
// by a constant, so running the migration again finds it and keeps it. A
// source of kind bss-instance names the child's instance id as its project
// id, and one child belongs to one customer at a time, which the partial
// unique index holds. instance_statements keeps, per child and day, the
// revision taken in and the hash of the body it came in, which is what
// decides whether a statement sent again is the same one.
const federationMigrationSQL = `
CREATE TABLE IF NOT EXISTS instance_identity (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	one BOOLEAN NOT NULL DEFAULT true UNIQUE CHECK (one),
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO instance_identity DEFAULT VALUES ON CONFLICT (one) DO NOTHING;
ALTER TABLE cost_sources ADD COLUMN IF NOT EXISTS link_mode TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS cost_sources_bss_instance_uniq ON cost_sources (project_id) WHERE kind = 'bss-instance';
CREATE TABLE IF NOT EXISTS instance_statements (
	source_id UUID NOT NULL REFERENCES cost_sources(id) ON DELETE CASCADE,
	day DATE NOT NULL,
	revision INT NOT NULL CHECK (revision > 0),
	body_hash TEXT NOT NULL,
	received_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (source_id, day)
);
`

// instanceStaleStatusFmt is the status column of a source as it is read: a
// child instance that pushes its usage and sent nothing for 48 hours before
// the store's present (the bound parameter) reads as StatusStale. Nothing
// writes that status, so the next statement taken in clears it.
const instanceStaleStatusFmt = `CASE WHEN s.kind = 'bss-instance' AND s.link_mode = 'push' AND s.status <> 'disabled'
		AND COALESCE(s.last_collected_at, s.created_at) < $%[1]d::timestamptz - interval '48 hours' THEN 'stale' ELSE s.status END`

const (
	// StatusStale is the status a child instance that pushes its usage reads
	// as when no statement reached this instance for 48 hours.
	StatusStale = "stale"
	// LinkModePush is a child instance that posts signed statements with
	// the link secret issued when its source was created.
	LinkModePush = "push"
	// LinkModeNone is a child instance that was given no link secret; any
	// statement it sends is refused.
	LinkModeNone = "none"
)

// ValidLinkMode reports whether m is a link mode a bss-instance source takes.
func ValidLinkMode(m string) bool { return m == LinkModePush || m == LinkModeNone }

// instanceIDPattern is the form of an instance id: a UUID in lower case,
// the way instance_identity renders it.
var instanceIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidInstanceID reports whether id is an instance id.
func ValidInstanceID(id string) bool { return instanceIDPattern.MatchString(id) }

// InstanceStatement is one day of a child instance's usage, already
// verified against its link secret and parsed.
type InstanceStatement struct {
	SourceID   string
	InstanceID string
	// Day is the UTC midnight the statement covers; its lines are the usage
	// of [Day, Day+24h).
	Day      time.Time
	Revision int
	// BodyHash is the hash of the body the statement came in.
	BodyHash string
	Lines    []InstanceStatementLine
}

// InstanceStatementLine is the day's total of one SKU.
type InstanceStatementLine struct {
	SKU      string
	Unit     string
	Quantity Decimal
}

// StatementAcceptance is what taking a statement in did.
type StatementAcceptance struct {
	// Lines is how many usage records the statement wrote.
	Lines int
	// ReplacedRevision is the revision held for the day before, 0 when none.
	ReplacedRevision int
	// Duplicate is a statement equal to the revision already held: nothing
	// was written.
	Duplicate bool
}

// StaleRevisionError refuses a statement whose revision is not above the
// one held for its day.
type StaleRevisionError struct{ Current int }

func (e *StaleRevisionError) Error() string {
	return fmt.Sprintf("revision %d is already held for the day; send a higher one", e.Current)
}

// Unwrap makes the refusal an ErrConflict.
func (e *StaleRevisionError) Unwrap() error { return ErrConflict }

// PeriodClosedError refuses a statement for a day that no longer takes
// usage: a statement of the customer past draft bills it, or the finance
// month it falls in is closed.
type PeriodClosedError struct {
	// IssuedThrough is the last day of the statement that bills the day, ""
	// when the closed month is the reason.
	IssuedThrough string
	// ClosedMonth is the closed finance month (YYYY-MM) the day falls in, ""
	// when an issued statement is the reason.
	ClosedMonth string
}

func (e *PeriodClosedError) Error() string {
	if e.IssuedThrough != "" {
		return fmt.Sprintf("the day is billed by a statement issued through %s", e.IssuedThrough)
	}
	return fmt.Sprintf("the day falls in the finance month %s, which is closed", e.ClosedMonth)
}

// Unwrap makes the refusal an ErrConflict.
func (e *PeriodClosedError) Unwrap() error { return ErrConflict }

// InstanceID returns this instance's identity, written once by the
// migration.
func (s *Store) InstanceID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id::text FROM instance_identity`).Scan(&id)
	return id, mapErr(err)
}

// CreateInstanceSource creates the customer's source for a child instance,
// or returns the one it already has; created reports which happened. A new
// source of link mode push stores sealedSecret as its credential of kind
// hmac, in the same transaction; an existing source keeps the secret it was
// issued, and sealedSecret is not stored. A child instance already the
// source of another customer is refused with ErrConflict. A priceBookID
// that is not empty is checked first, in the same transaction, and set on
// the source (on an existing one only when its link mode matches): a book
// that does not exist or is not of the platform layer is refused with
// ErrInvalid and nothing is created.
func (s *Store) CreateInstanceSource(ctx context.Context, customerID, instanceID, linkMode, priceBookID string, sealedSecret []byte) (src CostSource, created bool, err error) {
	if !ValidInstanceID(instanceID) {
		return CostSource{}, false, fmt.Errorf("%w: the instance id must be a UUID in lower case", ErrInvalid)
	}
	if !ValidLinkMode(linkMode) {
		return CostSource{}, false, fmt.Errorf("%w: link_mode must be %s or %s", ErrInvalid, LinkModePush, LinkModeNone)
	}
	if linkMode == LinkModePush && len(sealedSecret) == 0 {
		return CostSource{}, false, fmt.Errorf("%w: a source that pushes its usage needs a link secret", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CostSource{}, false, mapErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	layer := LayerOfKind(SourceKindBSSInstance)
	if priceBookID != "" {
		var scope string
		if err := tx.QueryRowContext(ctx, `SELECT scope FROM price_books WHERE id = $1`, priceBookID).Scan(&scope); err != nil {
			if errors.Is(mapErr(err), ErrNotFound) {
				return CostSource{}, false, fmt.Errorf("%w: price book %s does not exist", ErrInvalid, priceBookID)
			}
			return CostSource{}, false, mapErr(err)
		}
		if scope != layer {
			return CostSource{}, false, fmt.Errorf("%w: price book scope %s does not match source layer %s", ErrInvalid, scope, layer)
		}
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id, layer, link_mode, price_book_id) VALUES ($1, $2, '', $3, $4, $5, NULLIF($6, '')::uuid)
		ON CONFLICT (customer_id, kind, region, project_id) DO UPDATE SET price_book_id = CASE WHEN cost_sources.link_mode = EXCLUDED.link_mode
			THEN COALESCE(EXCLUDED.price_book_id, cost_sources.price_book_id) ELSE cost_sources.price_book_id END RETURNING id, (xmax = 0)`,
		customerID, SourceKindBSSInstance, instanceID, layer, linkMode, priceBookID).Scan(&id, &created)
	if err != nil {
		var pqe *pq.Error
		if errors.As(err, &pqe) && pqe.Code == "23505" && pqe.Constraint == "cost_sources_bss_instance_uniq" {
			return CostSource{}, false, fmt.Errorf("%w: the instance %s is already the source of another customer", ErrConflict, instanceID)
		}
		return CostSource{}, false, mapErr(err)
	}
	if created && linkMode == LinkModePush {
		var credID string
		if err := tx.QueryRowContext(ctx, `INSERT INTO credentials (customer_id, kind, access_key, secret_key_enc) VALUES ($1, 'hmac', $2, $3) RETURNING id`,
			customerID, instanceID, sealedSecret).Scan(&credID); err != nil {
			return CostSource{}, false, mapErr(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cost_sources SET credential_id = $2 WHERE id = $1`, id, credID); err != nil {
			return CostSource{}, false, mapErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return CostSource{}, false, mapErr(err)
	}
	src, err = s.GetSource(ctx, OperatorScope, id)
	return src, created, err
}

// FindInstanceSource returns the source that names a child instance, of
// whichever customer owns it.
func (s *Store) FindInstanceSource(ctx context.Context, instanceID string) (CostSource, error) {
	if !ValidInstanceID(instanceID) {
		return CostSource{}, ErrNotFound
	}
	out, err := s.querySources(ctx, `WHERE s.kind = $1 AND s.project_id = $2`, SourceKindBSSInstance, instanceID)
	if err != nil {
		return CostSource{}, err
	}
	if len(out) == 0 {
		return CostSource{}, ErrNotFound
	}
	return out[0], nil
}

// instanceResourcePrefix starts the resource id of a child instance's usage
// records: one resource per child.
const instanceResourcePrefix = "instance:"

// AcceptInstanceStatement takes one day of a child instance's usage in, in
// one transaction that holds the source the way an import does: the day's
// usage records are replaced as a whole, the revision and body hash are
// kept, and the source is marked collected and verified. In order:
//
//   - the source must be the child's, enabled and of a customer, or the
//     call is ErrNotFound;
//   - the revision already held with the same body hash is a duplicate and
//     writes nothing;
//   - a day a statement of the customer past draft covers, or a day of a
//     closed finance month, is refused with a *PeriodClosedError;
//   - a revision not above the one held is refused with a
//     *StaleRevisionError.
//
// Any read that fails returns its error and writes nothing.
func (s *Store) AcceptInstanceStatement(ctx context.Context, in InstanceStatement) (StatementAcceptance, error) {
	if err := validInstanceStatement(in); err != nil {
		return StatementAcceptance{}, err
	}
	day := in.Day.UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockUsageSource(ctx, tx, in.SourceID); err != nil {
		return StatementAcceptance{}, err
	}
	var customer sql.NullString
	var status, kind, projectID string
	// The row lock holds a disable that commits meanwhile until this
	// transaction ends, so its status is never overwritten below.
	if err := tx.QueryRowContext(ctx, `SELECT customer_id, status, kind, project_id FROM cost_sources WHERE id = $1 FOR NO KEY UPDATE`, in.SourceID).
		Scan(&customer, &status, &kind, &projectID); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	if kind != SourceKindBSSInstance || projectID != in.InstanceID || status == StatusDisabled || !customer.Valid {
		return StatementAcceptance{}, ErrNotFound
	}
	held, heldHash := 0, ""
	err = tx.QueryRowContext(ctx, `SELECT revision, body_hash FROM instance_statements WHERE source_id = $1 AND day = $2 FOR UPDATE`, in.SourceID, day).
		Scan(&held, &heldHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return StatementAcceptance{}, mapErr(err)
	}
	if held == in.Revision && heldHash == in.BodyHash {
		return StatementAcceptance{Duplicate: true, ReplacedRevision: held}, nil
	}
	var issuedThrough sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT to_char(max(period_end), 'YYYY-MM-DD') FROM statements
		WHERE customer_id = $1 AND status <> 'draft' AND period_start <= $2::date AND period_end >= $2::date`,
		customer.String, day.Format(time.DateOnly)).Scan(&issuedThrough); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	if issuedThrough.Valid {
		return StatementAcceptance{}, &PeriodClosedError{IssuedThrough: issuedThrough.String}
	}
	month := day.Format("2006-01")
	var monthClosed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM finance_periods WHERE period = $1 AND status = 'closed')`, month).
		Scan(&monthClosed); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	if monthClosed {
		return StatementAcceptance{}, &PeriodClosedError{ClosedMonth: month}
	}
	if held >= in.Revision {
		return StatementAcceptance{}, &StaleRevisionError{Current: held}
	}
	resource := instanceResourcePrefix + in.InstanceID
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_records WHERE source_id = $1 AND resource_id = $2 AND window_start = $3`,
		in.SourceID, resource, day); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	recs := make([]UsageRecord, 0, len(in.Lines))
	ref := fmt.Sprintf("statement:%s:r%d", day.Format(time.DateOnly), in.Revision)
	for _, l := range in.Lines {
		recs = append(recs, UsageRecord{
			CustomerID:   customer.String,
			SourceID:     in.SourceID,
			ResourceID:   resource,
			ResourceKind: SourceKindBSSInstance,
			SKU:          l.SKU,
			Quantity:     l.Quantity,
			Unit:         l.Unit,
			WindowStart:  day,
			WindowEnd:    day.Add(24 * time.Hour),
			RawRef:       ref,
			ChargeClass:  ChargeClassCharge,
			MeterClass:   cmp.Or(PlatformMeterClass(l.SKU), MeterClassOther),
		})
	}
	n, err := writeUsage(ctx, tx, dedupeUsage(recs))
	if err != nil {
		return StatementAcceptance{}, err
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO instance_statements (source_id, day, revision, body_hash, received_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (source_id, day) DO UPDATE SET revision = EXCLUDED.revision, body_hash = EXCLUDED.body_hash, received_at = EXCLUDED.received_at`,
		in.SourceID, day, in.Revision, in.BodyHash, now); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE cost_sources SET last_collected_at = $2, status = 'verified', verified_at = COALESCE(verified_at, $2), last_error = NULL WHERE id = $1`,
		in.SourceID, now); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	if err := tx.Commit(); err != nil {
		return StatementAcceptance{}, mapErr(err)
	}
	s.UsageWritten(in.SourceID)
	return StatementAcceptance{Lines: n, ReplacedRevision: held}, nil
}

// validInstanceStatement refuses a statement the parser would not have
// produced: the store is the last line, not the only one.
func validInstanceStatement(in InstanceStatement) error {
	switch {
	case strings.TrimSpace(in.SourceID) == "":
		return fmt.Errorf("%w: the statement names no source", ErrInvalid)
	case !ValidInstanceID(in.InstanceID):
		return fmt.Errorf("%w: the instance id must be a UUID in lower case", ErrInvalid)
	case in.Day.IsZero() || !in.Day.UTC().Truncate(24*time.Hour).Equal(in.Day):
		return fmt.Errorf("%w: the day must be a UTC midnight", ErrInvalid)
	case in.Revision < 1:
		return fmt.Errorf("%w: the revision must be 1 or more", ErrInvalid)
	case strings.TrimSpace(in.BodyHash) == "":
		return fmt.Errorf("%w: the statement carries no body hash", ErrInvalid)
	}
	seen := make(map[string]bool, len(in.Lines))
	for _, l := range in.Lines {
		if l.SKU == "" || l.Unit == "" || l.Quantity == "" {
			return fmt.Errorf("%w: a line needs a SKU, a unit and a quantity", ErrInvalid)
		}
		if seen[l.SKU] {
			return fmt.Errorf("%w: the SKU %s appears twice", ErrInvalid, l.SKU)
		}
		seen[l.SKU] = true
	}
	return nil
}

// The child side. An instance that runs on another one reports its usage
// to that parent: the uplink row says whether it does and where to, each
// day it reported keeps its revision and the hash of its lines in
// uplink_statements, and the statement itself leaves through the commercial
// outbox, so it is retried and shown like every other document.

// OutboxUsageStatement is the outbox document type of one day of this
// instance's usage sent to its parent.
const OutboxUsageStatement = "usage-statement"

// MigrationUplink is the schema version that adds the uplink and the days
// it reported. Located by content, like the others.
var MigrationUplink = func() int {
	for i, m := range migrations {
		if m == uplinkMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// uplinkMigrationSQL writes the one uplink row, mode none, keyed by a
// constant so running the migration again keeps it. lines_hash is the hash
// of the day's lines without the revision, which is what decides whether
// the day changed since it was last queued.
const uplinkMigrationSQL = `
CREATE TABLE IF NOT EXISTS uplink (
	id SMALLINT PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL DEFAULT 'none' CHECK (mode IN ('none', 'push')),
	url TEXT NOT NULL DEFAULT '',
	secret_enc BYTEA,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO uplink (id) VALUES (1) ON CONFLICT (id) DO NOTHING;
CREATE TABLE IF NOT EXISTS uplink_statements (
	day DATE PRIMARY KEY,
	revision INT NOT NULL CHECK (revision > 0),
	lines_hash TEXT NOT NULL,
	queued_at TIMESTAMPTZ NOT NULL,
	accepted_at TIMESTAMPTZ,
	closed BOOLEAN NOT NULL DEFAULT false
);
`

// Uplink is where this instance reports its usage. SecretEnc is the sealed
// link secret its parent issued, nil when none was given.
type Uplink struct {
	Mode      string
	URL       string
	SecretEnc []byte
	UpdatedAt time.Time
}

// UplinkDay is the state of one day this instance reported.
type UplinkDay struct {
	Day        string     `json:"day"`
	Revision   int        `json:"revision"`
	QueuedAt   time.Time  `json:"queued_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	Closed     bool       `json:"closed"`
}

// UplinkQueued is what queuing a day did: Queued is false when the day's
// lines are the ones of the revision already queued, and nothing was
// written.
type UplinkQueued struct {
	Revision int
	Queued   bool
}

// GetUplink returns the uplink row.
func (s *Store) GetUplink(ctx context.Context) (Uplink, error) {
	var u Uplink
	err := s.db.QueryRowContext(ctx, `SELECT mode, url, secret_enc, updated_at FROM uplink WHERE id = 1`).Scan(&u.Mode, &u.URL, &u.SecretEnc, &u.UpdatedAt)
	return u, mapErr(err)
}

// ValidUplinkURL refuses a parent address the statements cannot be posted
// to safely: it must be an https URL with a host and nothing after the path.
func ValidUplinkURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "":
		return fmt.Errorf("%w: the parent address must be an https URL", ErrInvalid)
	case u.User != nil || strings.ContainsAny(raw, "?#"):
		return fmt.Errorf("%w: the parent address takes no user, query or fragment", ErrInvalid)
	}
	return nil
}

// SetUplink writes the uplink. A nil secretEnc keeps the secret stored. Mode
// push needs a parent address and a secret, given or stored. The address is
// the one given, empty included; the secret is kept, so turning the uplink
// back on needs only the address.
func (s *Store) SetUplink(ctx context.Context, mode, rawURL string, secretEnc []byte) (Uplink, error) {
	rawURL = strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if !ValidLinkMode(mode) {
		return Uplink{}, fmt.Errorf("%w: the mode must be push or none", ErrInvalid)
	}
	if rawURL != "" {
		if err := ValidUplinkURL(rawURL); err != nil {
			return Uplink{}, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Uplink{}, mapErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	var stored []byte
	if err := tx.QueryRowContext(ctx, `SELECT secret_enc FROM uplink WHERE id = 1 FOR UPDATE`).Scan(&stored); err != nil {
		return Uplink{}, mapErr(err)
	}
	if secretEnc == nil {
		secretEnc = stored
	}
	if mode == LinkModePush && (rawURL == "" || len(secretEnc) == 0) {
		return Uplink{}, fmt.Errorf("%w: reporting to a parent needs its address and the link secret it issued", ErrInvalid)
	}
	var u Uplink
	if err := tx.QueryRowContext(ctx, `UPDATE uplink SET mode = $1, url = $2, secret_enc = $3, updated_at = now() WHERE id = 1
		RETURNING mode, url, secret_enc, updated_at`, mode, rawURL, secretEnc).Scan(&u.Mode, &u.URL, &u.SecretEnc, &u.UpdatedAt); err != nil {
		return Uplink{}, mapErr(err)
	}
	if err := tx.Commit(); err != nil {
		return Uplink{}, mapErr(err)
	}
	return u, nil
}

// UplinkLines returns, per UTC day of [from, to) ("YYYY-MM-DD"), this
// instance's total of each platform SKU: every customer and every charge
// class, because the parent bills what the instance ran, not what it
// charged. The usage a child of this instance reported is left out; it was
// that child's, and its own parent is this instance. A SKU measured in two
// units, or a total below zero, is an error: the day cannot be stated.
func (s *Store) UplinkLines(ctx context.Context, from, to time.Time) (map[string][]InstanceStatementLine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT to_char(u.window_start AT TIME ZONE 'UTC', 'YYYY-MM-DD'), u.sku, u.unit, trim_scale(sum(u.quantity))::text, sum(u.quantity) < 0
		FROM usage_records u JOIN cost_sources s ON s.id = u.source_id
		WHERE u.window_start >= $1 AND u.window_start < $2 AND s.kind <> $3
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, from.UTC(), to.UTC(), SourceKindBSSInstance)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]InstanceStatementLine{}
	for rows.Next() {
		var day string
		var l InstanceStatementLine
		var negative bool
		if err := rows.Scan(&day, &l.SKU, &l.Unit, &l.Quantity, &negative); err != nil {
			return nil, mapErr(err)
		}
		if PlatformMeterClass(l.SKU) == "" {
			continue
		}
		if negative {
			return nil, fmt.Errorf("%w: the total of %s on %s is below zero", ErrInvalid, l.SKU, day)
		}
		if n := len(out[day]); n > 0 && out[day][n-1].SKU == l.SKU {
			return nil, fmt.Errorf("%w: %s on %s is measured in %s and in %s", ErrInvalid, l.SKU, day, out[day][n-1].Unit, l.Unit)
		}
		out[day] = append(out[day], l)
	}
	return out, mapErr(rows.Err())
}

// QueueUplinkStatement queues the day's statement for the parent, in one
// transaction: a day the parent closed is refused with ErrConflict; lines
// hashing to the revision already queued write nothing; anything else takes
// the next revision, asks build for the document of that revision and adds
// it to the outbox under the key "YYYY-MM-DD/<revision>". Queues are
// serialised on the uplink row, so two cannot take the same revision.
func (s *Store) QueueUplinkStatement(ctx context.Context, day time.Time, linesHash string, build func(revision int) ([]byte, error)) (UplinkQueued, error) {
	day = day.UTC()
	if day.IsZero() || !day.Truncate(24*time.Hour).Equal(day) || linesHash == "" {
		return UplinkQueued{}, fmt.Errorf("%w: a day is queued at a UTC midnight with the hash of its lines", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UplinkQueued{}, mapErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM uplink WHERE id = 1 FOR UPDATE`); err != nil {
		return UplinkQueued{}, mapErr(err)
	}
	held, heldHash, closed := 0, "", false
	err = tx.QueryRowContext(ctx, `SELECT revision, lines_hash, closed FROM uplink_statements WHERE day = $1 FOR UPDATE`, day).Scan(&held, &heldHash, &closed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return UplinkQueued{}, mapErr(err)
	}
	if closed {
		return UplinkQueued{Revision: held}, fmt.Errorf("%w: the parent takes no more usage for %s", ErrConflict, day.Format(time.DateOnly))
	}
	if held > 0 && heldHash == linesHash {
		return UplinkQueued{Revision: held}, nil
	}
	rev := held + 1
	doc, err := build(rev)
	if err != nil {
		return UplinkQueued{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO uplink_statements (day, revision, lines_hash, queued_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (day) DO UPDATE SET revision = EXCLUDED.revision, lines_hash = EXCLUDED.lines_hash, queued_at = EXCLUDED.queued_at, accepted_at = NULL`,
		day, rev, linesHash, s.now()); err != nil {
		return UplinkQueued{}, mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO commercial_outbox (doc_type, idempotency_key, document) VALUES ($1, $2, $3::jsonb)
		ON CONFLICT (doc_type, idempotency_key) DO NOTHING`, OutboxUsageStatement, fmt.Sprintf("%s/%d", day.Format(time.DateOnly), rev), string(doc)); err != nil {
		return UplinkQueued{}, mapErr(err)
	}
	if err := tx.Commit(); err != nil {
		return UplinkQueued{}, mapErr(err)
	}
	return UplinkQueued{Revision: rev, Queued: true}, nil
}

// UplinkAccepted records that the parent took the day's revision; an older
// revision taken after a newer one was queued records nothing.
func (s *Store) UplinkAccepted(ctx context.Context, day time.Time, revision int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE uplink_statements SET accepted_at = $3 WHERE day = $1 AND revision = $2`, day.UTC(), revision, s.now())
	return mapErr(err)
}

// UplinkClosed records that the parent takes no more usage for the day;
// flipped is false when it was already recorded.
func (s *Store) UplinkClosed(ctx context.Context, day time.Time) (flipped bool, err error) {
	res, err := s.db.ExecContext(ctx, `UPDATE uplink_statements SET closed = true WHERE day = $1 AND NOT closed`, day.UTC())
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, mapErr(err)
}

// UplinkStale records that the parent holds revision current of the day
// and refused the revision sent: the day takes current as its revision and
// forgets its hash, so the next queue sends current+1. A refusal of an
// older revision than the one queued since changes nothing; changed says
// which happened.
func (s *Store) UplinkStale(ctx context.Context, day time.Time, sent, current int) (changed bool, err error) {
	res, err := s.db.ExecContext(ctx, `UPDATE uplink_statements SET revision = GREATEST(revision, $3), lines_hash = '', accepted_at = NULL
		WHERE day = $1 AND revision <= $2 AND NOT closed`, day.UTC(), sent, current)
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, mapErr(err)
}

// ListUplinkDays returns the days this instance reported, the latest first.
func (s *Store) ListUplinkDays(ctx context.Context, limit int) ([]UplinkDay, error) {
	if limit < 1 || limit > 400 {
		limit = 40
	}
	rows, err := s.db.QueryContext(ctx, `SELECT to_char(day, 'YYYY-MM-DD'), revision, queued_at, accepted_at, closed FROM uplink_statements ORDER BY day DESC LIMIT $1`, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []UplinkDay{}
	for rows.Next() {
		var d UplinkDay
		if err := rows.Scan(&d.Day, &d.Revision, &d.QueuedAt, &d.AcceptedAt, &d.Closed); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, d)
	}
	return out, mapErr(rows.Err())
}

// DueUplinkOutbox is DueOutbox for the usage statements only: the lane an
// instance with no billing-system exporter still delivers, without touching
// the documents that wait for one.
func (s *Store) DueUplinkOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxEntry, error) {
	if limit < 1 || limit > 200 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+outboxColumns+`, o.document
		FROM commercial_outbox o LEFT JOIN customers c ON c.id = o.customer_id
		WHERE o.delivered_at IS NULL AND o.doc_type = $3 AND o.next_attempt_at <= $1
		ORDER BY o.next_attempt_at, o.id LIMIT $2`, now.UTC(), limit, OutboxUsageStatement)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []OutboxEntry{}
	for rows.Next() {
		var doc []byte
		e, err := scanOutbox(rows, true, &doc)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, mapErr(rows.Err())
}

// OutboxNeverDue is the next attempt of a document the far end refused for
// good: no delivery pass reaches it, and only a Retry makes it due again.
var OutboxNeverDue = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// OutboxSuperseded starts the external reference of a document the far end
// did not take because it holds a newer revision of it; the reason follows.
const OutboxSuperseded = "superseded: "

// CloseOutboxEntry takes a document the far end refused for good off the
// lane without delivering it: lastError keeps the refusal in the far end's
// words and the next attempt moves to OutboxNeverDue, so the row stays
// undelivered, counts as failed and shows on the outbox until a Retry sends
// it again. A row already delivered or already refused is left as it is.
func (s *Store) CloseOutboxEntry(ctx context.Context, id int64, refusal string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE commercial_outbox SET last_error = $2, external_ref = '', attempts = attempts + 1, next_attempt_at = $3, updated_at = now()
		WHERE id = $1 AND delivered_at IS NULL AND next_attempt_at < $3`, id, cutReason(refusal), OutboxNeverDue)
	return mapErr(err)
}

// SupersedeOutboxEntry closes a document the far end holds a newer revision
// of: it is done, not refused and not failed, and its external reference
// says so with the far end's reason. A row already delivered is left as it is.
func (s *Store) SupersedeOutboxEntry(ctx context.Context, id int64, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE commercial_outbox SET delivered_at = now(), last_error = '', external_ref = $2, attempts = attempts + 1, updated_at = now()
		WHERE id = $1 AND delivered_at IS NULL`, id, cutReason(OutboxSuperseded+reason))
	return mapErr(err)
}

// cutReason keeps a far end's sentence to 2000 bytes, cut on a character.
func cutReason(s string) string {
	if len(s) > 2000 {
		return strings.ToValidUTF8(s[:2000], "")
	}
	return s
}
