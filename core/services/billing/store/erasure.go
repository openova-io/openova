package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// The erasure of a customer (BSS-623) is a saga by choreography. Billing
// records the request and writes ErasureRequestedSubject into its outbox in
// one transaction; each service of ErasureServices erases its own rows and
// answers on ErasureAnsweredSubject; the report is the request's row and one
// row per service. Nothing here calls another service, and nothing is rolled
// back: a service that has not answered stands in the report as missing.
const (
	ErasureRequestedSubject = "catalyst.erasure.requested.v1"
	ErasureAnsweredSubject  = "catalyst.erasure.answered.v1"
)

// ErasureServices are the services that hold rows about a person and so owe
// an answer. The list is written into each erasure when it is requested, but
// for those that are not installed (ErasureDetails.NotInstalled). A service is
// on it because it holds the data, whether or not it answers yet: left out, a
// service that keeps a person's data would not be seen.
var ErasureServices = []string{"auth", "billing", "chargeback", "notification", "organization"}

// The keeping time of the records of a purchase, in months.
const (
	MinPurchaseRecordsKeepMonths = 1
	MaxPurchaseRecordsKeepMonths = 600
)

var (
	// ErrErasureNoCustomer: no customer has this user id.
	ErrErasureNoCustomer = errors.New("store: erasure: no customer with this user id")
	// ErrErasureNoAddress: the customer holds no address and no erasure of
	// it is recorded, so no service could find its rows by the digest.
	ErrErasureNoAddress = errors.New("store: erasure: the customer holds no address")
	// ErrErasureKeepingTimeUnset: this Sovereign has not recorded how long
	// the records of a purchase are kept.
	ErrErasureKeepingTimeUnset = errors.New("store: erasure: the keeping time of purchase records is not set")
	// ErrErasureFinished: a number or a name was added to an erasure that every
	// service has answered. The digests are gone, so nothing can be looked for.
	ErrErasureFinished = errors.New("store: erasure: it is finished")
	// ErrErasureTooMany: the erasure would name more numbers or names than its
	// request can carry.
	ErrErasureTooMany = errors.New("store: erasure: too many numbers or names")
	// ErrErasureUnknown: an answer names an erasure that is not recorded.
	ErrErasureUnknown = errors.New("store: erasure: unknown erasure id")
)

// ErasureRequested is the payload of ErasureRequestedSubject
// (docs/contracts/C3-erasure-requested-v1.schema.json).
type ErasureRequested struct {
	ErasureID     string   `json:"erasureId"`
	UserID        string   `json:"userId"`
	AddressDigest string   `json:"addressDigest"`
	KeepMonths    int      `json:"keepMonths"`
	PhoneDigests  []string `json:"phoneDigests,omitempty"`
	NameDigests   []string `json:"nameDigests,omitempty"`
}

// ErasureRemoved is one kind of record a service erased.
type ErasureRemoved struct {
	What  string `json:"what"`
	Count int64  `json:"count"`
}

// ErasureKept is one kind of record a service kept, and why. Until nil means
// no end is known; the report then says null, never nothing.
type ErasureKept struct {
	What   string  `json:"what"`
	Count  int64   `json:"count"`
	Reason string  `json:"reason"`
	Until  *string `json:"until"`
}

// ErasureAnswer is the payload of ErasureAnsweredSubject
// (docs/contracts/C3-erasure-answered-v1.schema.json).
type ErasureAnswer struct {
	ErasureID string           `json:"erasureId"`
	Service   string           `json:"service"`
	Removed   []ErasureRemoved `json:"removed"`
	Kept      []ErasureKept    `json:"kept"`
}

// The two results a service can have in the report.
const (
	ErasureResultAnswered = "answered"
	ErasureResultMissing  = "missing"
)

// ErasureServiceResult is one service's line of the report.
type ErasureServiceResult struct {
	Service    string           `json:"service"`
	Result     string           `json:"result"`
	AnsweredAt *time.Time       `json:"answered_at"`
	Removed    []ErasureRemoved `json:"removed"`
	Kept       []ErasureKept    `json:"kept"`
}

// ErasureReport is the one report of an erasure. Complete is true only when
// every service has answered.
type ErasureReport struct {
	ID          string                 `json:"id"`
	UserID      string                 `json:"user_id"`
	RequestedBy string                 `json:"requested_by"`
	RequestedAt time.Time              `json:"requested_at"`
	KeepMonths  int                    `json:"purchase_records_keep_months"`
	Complete    bool                   `json:"complete"`
	CompletedAt *time.Time             `json:"completed_at"`
	Services    []ErasureServiceResult `json:"services"`
	// Accounts are all accounts of the person, the one the request names first.
	Accounts []ErasureAccount `json:"accounts"`
	// Ended is what billing deleted since, because its keeping time was over.
	Ended []ErasureEnded `json:"ended"`
}

// erasureMigrations is appended to the migrations of Migrate. The keeping
// time has no default: the law differs by country, so each Sovereign records
// its own. The address itself is never written here; its digest goes
// from customer_erasures when the last service has answered and stays in
// erased_addresses, by which a later write is judged.
var erasureMigrations = append([]string{
	`ALTER TABLE settings ADD COLUMN IF NOT EXISTS purchase_records_keep_months INT
		CHECK (purchase_records_keep_months BETWEEN 1 AND 600)`,
	`CREATE TABLE IF NOT EXISTS customer_erasures (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		address_digest TEXT NOT NULL,
		keep_months INT NOT NULL,
		requested_by TEXT NOT NULL,
		requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		completed_at TIMESTAMPTZ
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS customer_erasures_open_uq
	   ON customer_erasures (user_id) WHERE completed_at IS NULL`,
	`CREATE TABLE IF NOT EXISTS customer_erasure_results (
		erasure_id TEXT NOT NULL REFERENCES customer_erasures(id),
		service TEXT NOT NULL,
		removed JSONB NOT NULL DEFAULT '[]',
		kept JSONB NOT NULL DEFAULT '[]',
		answered_at TIMESTAMPTZ,
		PRIMARY KEY (erasure_id, service)
	)`,
	erasureOwnAnswer,
	`ALTER TABLE customer_erasures ADD COLUMN IF NOT EXISTS phone_digests TEXT[] NOT NULL DEFAULT '{}'`,
	`ALTER TABLE customer_erasures ADD COLUMN IF NOT EXISTS name_digests TEXT[] NOT NULL DEFAULT '{}'`,
}, erasureGuards...)

// ErasureAddressDigest is how a request names an address without carrying it:
// the hex SHA-256 of "<erasure id>:<address in lower case>". The erasure id
// makes two erasures of one address differ. It is a pseudonym, not an
// anonymous value: who holds the event can test a guessed address against it.
func ErasureAddressDigest(erasureID, address string) string {
	sum := sha256.Sum256([]byte(erasureID + ":" + strings.ToLower(strings.TrimSpace(address))))
	return hex.EncodeToString(sum[:])
}

// PurchaseRecordsKeepMonths returns the recorded keeping time, nil when this
// Sovereign has not recorded one.
func (s *Store) PurchaseRecordsKeepMonths(ctx context.Context) (*int, error) {
	var months sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT purchase_records_keep_months FROM settings WHERE id = 1`).Scan(&months)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: get keeping time: %w", err)
	}
	if !months.Valid {
		return nil, nil
	}
	n := int(months.Int64)
	return &n, nil
}

// SetPurchaseRecordsKeepMonths records the keeping time. An erasure already
// requested keeps the time it was requested with.
func (s *Store) SetPurchaseRecordsKeepMonths(ctx context.Context, months int) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE settings SET purchase_records_keep_months = $1, updated_at = now() WHERE id = 1`, months)
	if err != nil {
		return fmt.Errorf("store: set keeping time: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set keeping time: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("store: set keeping time: %d settings rows changed, want 1", n)
	}
	return nil
}

// RequestErasure records the erasure of a customer and writes the request
// into the outbox, in one transaction. Repeated while the erasure is open it
// records nothing new and sends the same request once more, so a service that
// lost it can still answer; what more details names goes into it, and the list
// of the services that owe an answer follows what is installed now. Repeated
// after the last answer it returns the finished report, unless the customer has
// an address again: that is new data and a new erasure.
func (s *Store) RequestErasure(ctx context.Context, userID, requestedBy string, details ErasureDetails) (*ErasureReport, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: erasure: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The customer's row is locked first: two requests at once become one.
	var address string
	known := true
	err = tx.QueryRowContext(ctx,
		`SELECT email FROM customers WHERE user_id = $1 FOR UPDATE`, userID).Scan(&address)
	if errors.Is(err, sql.ErrNoRows) {
		known = false
	} else if err != nil {
		return nil, fmt.Errorf("store: erasure: read customer: %w", err)
	}
	address = strings.TrimSpace(address)

	req := ErasureRequested{UserID: userID}
	var completed sql.NullTime
	err = tx.QueryRowContext(ctx,
		`SELECT id, address_digest, keep_months, completed_at, phone_digests, name_digests FROM customer_erasures
		 WHERE user_id = $1 ORDER BY completed_at DESC NULLS FIRST LIMIT 1`, userID,
	).Scan(&req.ErasureID, &req.AddressDigest, &req.KeepMonths, &completed, pq.Array(&req.PhoneDigests), pq.Array(&req.NameDigests))
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: erasure: read erasure: %w", err)
	}

	switch {
	case found && !completed.Valid:
		// Open: the same request goes out again.
	case found && address == "":
		if len(details.Phones)+len(details.Names) > 0 {
			return nil, ErrErasureFinished
		}
		return s.erasureReport(ctx, tx, req.ErasureID)
	case !known:
		return nil, ErrErasureNoCustomer
	case address == "":
		return nil, ErrErasureNoAddress
	default:
		if err := insertErasureTx(ctx, tx, &req, address, requestedBy); err != nil {
			return nil, err
		}
	}
	if err := addErasureDetailsTx(ctx, tx, &req, details); err != nil {
		return nil, err
	}
	closed, err := closeErasureTx(ctx, tx, req.ErasureID)
	if err != nil {
		return nil, err
	}
	if closed { // the only services still missing are not installed
		report, err := s.erasureReport(ctx, tx, req.ErasureID)
		if err != nil {
			return nil, err
		}
		return report, tx.Commit()
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("store: erasure: marshal request: %w", err)
	}
	if _, err := outbox.InsertTx(ctx, tx, ErasureRequestedSubject, payload); err != nil {
		return nil, fmt.Errorf("store: erasure: write outbox: %w", err)
	}
	report, err := s.erasureReport(ctx, tx, req.ErasureID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: erasure: commit: %w", err)
	}
	return report, nil
}

// insertErasureTx records a new erasure with the accounts of the person, and
// completes req. addErasureDetailsTx adds the services that have to answer.
func insertErasureTx(ctx context.Context, tx *sql.Tx, req *ErasureRequested, address, requestedBy string) error {
	var months sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT gen_random_uuid()::text, (SELECT purchase_records_keep_months FROM settings WHERE id = 1)`,
	).Scan(&req.ErasureID, &months); err != nil {
		return fmt.Errorf("store: erasure: read keeping time: %w", err)
	}
	if !months.Valid {
		return ErrErasureKeepingTimeUnset
	}
	req.KeepMonths = int(months.Int64)
	req.AddressDigest = ErasureAddressDigest(req.ErasureID, address)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO customer_erasures (id, user_id, address_digest, keep_months, requested_by)
		 VALUES ($1, $2, $3, $4, $5)`,
		req.ErasureID, req.UserID, req.AddressDigest, req.KeepMonths, requestedBy); err != nil {
		return fmt.Errorf("store: erasure: record: %w", err)
	}
	return recordErasureAccounts(ctx, tx, req.ErasureID, req.UserID, address)
}

// RecordErasureAnswer writes one service's answer into the report. The first
// answer of a service stays: a repeated one finds nothing left to remove and
// would hide what the first removed. The last answer closes the erasure and
// clears the digests.
func (s *Store) RecordErasureAnswer(ctx context.Context, a ErasureAnswer) error {
	removed, err := marshalErasureItems(a.Removed)
	if err != nil {
		return err
	}
	kept, err := marshalErasureItems(a.Kept)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: erasure answer: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Answers of one erasure go in one after another, so the last one sees
	// all others when it asks whether any is missing.
	var id string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM customer_erasures WHERE id = $1 FOR UPDATE`, a.ErasureID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrErasureUnknown
	}
	if err != nil {
		return fmt.Errorf("store: erasure answer: read erasure: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO customer_erasure_results AS r (erasure_id, service, removed, kept, answered_at)
		 VALUES ($1, $2, $3, $4, now())
		 ON CONFLICT (erasure_id, service) DO UPDATE
		 SET removed = EXCLUDED.removed, kept = EXCLUDED.kept, answered_at = EXCLUDED.answered_at
		 WHERE r.answered_at IS NULL`,
		a.ErasureID, a.Service, removed, kept); err != nil {
		return fmt.Errorf("store: erasure answer: record: %w", err)
	}
	if _, err := closeErasureTx(ctx, tx, a.ErasureID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: erasure answer: commit: %w", err)
	}
	return nil
}

// closeErasureTx closes an erasure to which no service owes an answer any more,
// and says whether it did.
func closeErasureTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE customer_erasures SET completed_at = now(), address_digest = '', phone_digests = '{}', name_digests = '{}'
		 WHERE id = $1 AND completed_at IS NULL AND NOT EXISTS (
			SELECT 1 FROM customer_erasure_results WHERE erasure_id = $1 AND answered_at IS NULL)`, id)
	if err != nil {
		return false, fmt.Errorf("store: erasure: close: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func marshalErasureItems[T any](items []T) ([]byte, error) {
	if items == nil {
		items = []T{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("store: erasure answer: marshal: %w", err)
	}
	return b, nil
}

// GetErasure returns the report of an erasure, ErrErasureUnknown when no
// erasure has this id.
func (s *Store) GetErasure(ctx context.Context, id string) (*ErasureReport, error) {
	return s.erasureReport(ctx, s.db, id)
}

type erasureQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) erasureReport(ctx context.Context, q erasureQuerier, id string) (*ErasureReport, error) {
	rep := ErasureReport{Services: []ErasureServiceResult{}}
	err := q.QueryRowContext(ctx,
		`SELECT id, user_id, requested_by, requested_at, keep_months, completed_at
		 FROM customer_erasures WHERE id = $1`, id,
	).Scan(&rep.ID, &rep.UserID, &rep.RequestedBy, &rep.RequestedAt, &rep.KeepMonths, &rep.CompletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrErasureUnknown
	}
	if err != nil {
		return nil, fmt.Errorf("store: erasure report: %w", err)
	}
	rep.Complete = rep.CompletedAt != nil

	rows, err := q.QueryContext(ctx,
		`SELECT service, removed, kept, answered_at FROM customer_erasure_results
		 WHERE erasure_id = $1 ORDER BY service`, id)
	if err != nil {
		return nil, fmt.Errorf("store: erasure report: results: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		line := ErasureServiceResult{Result: ErasureResultMissing}
		var removed, kept []byte
		if err := rows.Scan(&line.Service, &removed, &kept, &line.AnsweredAt); err != nil {
			return nil, fmt.Errorf("store: erasure report: scan: %w", err)
		}
		if line.AnsweredAt != nil {
			line.Result = ErasureResultAnswered
		}
		if err := errors.Join(json.Unmarshal(removed, &line.Removed), json.Unmarshal(kept, &line.Kept)); err != nil {
			return nil, fmt.Errorf("store: erasure report: %s: %w", line.Service, err)
		}
		rep.Services = append(rep.Services, line)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: erasure report: results: %w", err)
	}
	if err := rep.readEndedAndAccounts(ctx, q); err != nil {
		return nil, err
	}
	return &rep, nil
}
