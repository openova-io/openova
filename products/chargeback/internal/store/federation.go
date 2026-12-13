package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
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
