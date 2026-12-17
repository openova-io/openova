package store

// The idempotency keys and the payments.
//
// A creating operation of the payment documents carries an idempotency key. Reserve records the
// key with the hash of the body and the resource the call makes, unless a live record of the same
// client, operation and key exists; then it returns that record and writes nothing, so a repeated
// call finds the resource of the first. A record is live until its ExpiresAt; a call made at that
// moment or later takes the key over. AddPayment does the same for a payment and writes the
// payment in the same write, so a key never points at a payment that was not stored, and a consent
// never has two payments.
//
// A recurring payment is one of many on the same consent, as a variable recurring payment consent
// makes them. AddRecurring reads the earlier payments of the consent and writes the new one in one
// write that holds the consent, so two payments made at the same time are checked one after the
// other against the limits of the consent and never both against the same earlier payments.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/openova-io/openova/products/fingate/internal/consent"
)

// Idempotency is one idempotency key a client sent to a creating operation.
type Idempotency struct {
	ClientID  string
	Operation string // the creating operation the key was sent to
	Key       string
	Hash      string // the hash of the body of the first call
	Resource  string // the identifier of the resource the first call makes
	CreatedAt time.Time
	ExpiresAt time.Time // the record is live before this moment
}

// Payment is one payment made on a payment consent.
type Payment struct {
	ID           string
	ConsentID    string
	ClientID     string
	LedgerID     string // the ledger's identifier; empty until the ledger answered the submission
	Status       string // the ledger's status: pending, accepted, settled or rejected
	StatusReason string
	StatusAt     time.Time
	CreatedAt    time.Time
	// Recurring marks a payment of a consent that pays many times; AddRecurring sets it.
	Recurring bool
	// Amount and Currency are the instructed amount of a recurring payment, the amount as the
	// decimal text the client sent, so the limits of the consent add it up exactly.
	Amount, Currency string
	// Request is the body of the call that made a recurring payment, kept byte for byte.
	Request json.RawMessage
}

// The statuses of a payment, as the ledger names them.
const (
	PaymentPending  = "pending"
	PaymentAccepted = "accepted"
	PaymentSettled  = "settled"
	PaymentRejected = "rejected"
)

// ErrPaid is returned when a payment is added to a consent that has one already.
var ErrPaid = errors.New("store: the consent has a payment already")

// ErrFinal is returned when the status of a settled or rejected payment would change.
var ErrFinal = errors.New("store: the payment is settled or rejected already")

// PaidError is the error of a payment added to a consent that has one: it wraps ErrPaid and
// names the payment the consent has.
type PaidError struct{ ConsentID, PaymentID string }

func (e *PaidError) Error() string {
	return fmt.Sprintf("%v: %s has the payment %s", ErrPaid, e.ConsentID, e.PaymentID)
}

// Unwrap returns ErrPaid.
func (e *PaidError) Unwrap() error { return ErrPaid }

// final reports whether a status is the last one of a payment.
func final(status string) bool { return status == PaymentSettled || status == PaymentRejected }

// Payments keeps the idempotency keys and the payments.
type Payments interface {
	// Reserve records rec unless a live record of the same client, operation and key exists. It
	// returns the record that holds the key and whether it is rec.
	Reserve(ctx context.Context, rec Idempotency) (Idempotency, bool, error)
	// Key returns the record of the key, live or not.
	Key(ctx context.Context, clientID, operation, key string) (Idempotency, bool, error)
	// AddPayment reserves rec and stores p in the same write; rec.Resource is p.ID. When a live
	// record holds the key, it returns that record and writes nothing. A consent that has a
	// payment returns a *PaidError that names it and wraps ErrPaid, a consent that does not exist
	// ErrNotFound; then nothing is written either.
	AddPayment(ctx context.Context, rec Idempotency, p Payment) (Idempotency, bool, error)
	// AddRecurring reserves rec and stores p as a recurring payment of its consent in the same
	// write; rec.Resource is p.ID. When a live record holds the key, it returns that record and
	// writes nothing. Otherwise it calls allow with the state of the consent and its earlier
	// payments, oldest first, while neither another payment nor a transition of the consent can be
	// written; an error of allow is returned as it is and nothing is written. A consent that does
	// not exist returns ErrNotFound. A recurring payment never counts as the one payment
	// AddPayment allows.
	AddRecurring(ctx context.Context, rec Idempotency, p Payment, allow func(state consent.State, prior []Payment) error) (Idempotency, bool, error)
	// Payment returns the payment.
	Payment(ctx context.Context, id string) (Payment, bool, error)
	// SetPayment writes the ledger's identifier and the status of the payment p.ID. The ledger's
	// identifier is written once: a different one returns an error and changes nothing. A settled
	// or rejected payment keeps its status: another status returns an error that wraps ErrFinal
	// and changes nothing.
	SetPayment(ctx context.Context, p Payment) (Payment, error)
}

// keyID identifies an idempotency record.
type keyID struct{ client, operation, key string }

func (r Idempotency) check() error {
	if r.ClientID == "" || r.Operation == "" || r.Key == "" || r.Hash == "" || r.Resource == "" {
		return fmt.Errorf("store: an idempotency record needs a client, an operation, a key, a hash and a resource, got %q, %q, %q, %q, %q",
			r.ClientID, r.Operation, r.Key, r.Hash, r.Resource)
	}
	if !r.ExpiresAt.After(r.CreatedAt) {
		return fmt.Errorf("store: the idempotency record %s expires at %s, not after its creation at %s", r.Key, r.ExpiresAt, r.CreatedAt)
	}
	return nil
}

func (p Payment) check(rec Idempotency) error {
	if p.ID == "" || p.ConsentID == "" || p.ClientID == "" {
		return fmt.Errorf("store: a payment needs an identifier, a consent and a client, got %q, %q, %q", p.ID, p.ConsentID, p.ClientID)
	}
	if p.ID != rec.Resource || p.ClientID != rec.ClientID {
		return fmt.Errorf("store: the payment %s of %s is not the resource %s of the key of %s", p.ID, p.ClientID, rec.Resource, rec.ClientID)
	}
	if p.Recurring && (p.Amount == "" || p.Currency == "" || len(p.Request) == 0) {
		return fmt.Errorf("store: the recurring payment %s needs an amount, a currency and its request", p.ID)
	}
	return checkStatus(p)
}

// byCreation orders payments oldest first, then by identifier.
func byCreation(a, b Payment) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

func checkStatus(p Payment) error {
	if !slices.Contains([]string{PaymentPending, PaymentAccepted, PaymentSettled, PaymentRejected}, p.Status) {
		return fmt.Errorf("store: the payment %s has the unknown status %q", p.ID, p.Status)
	}
	return nil
}

// Reserve implements Payments.
func (m *Memory) Reserve(_ context.Context, rec Idempotency) (Idempotency, bool, error) {
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, fresh := m.reserve(rec)
	return cur, fresh, nil
}

// reserve returns the live record of the key, or stores rec. The caller holds m.mu.
func (m *Memory) reserve(rec Idempotency) (Idempotency, bool) {
	id := keyID{rec.ClientID, rec.Operation, rec.Key}
	if cur, ok := m.keys[id]; ok && cur.ExpiresAt.After(rec.CreatedAt) {
		return cur, false
	}
	m.keys[id] = rec
	return rec, true
}

// Key implements Payments.
func (m *Memory) Key(_ context.Context, clientID, operation, key string) (Idempotency, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.keys[keyID{clientID, operation, key}]
	return rec, ok, nil
}

// AddPayment implements Payments.
func (m *Memory) AddPayment(_ context.Context, rec Idempotency, p Payment) (Idempotency, bool, error) {
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	if err := p.check(rec); err != nil {
		return Idempotency{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := keyID{rec.ClientID, rec.Operation, rec.Key}
	if cur, ok := m.keys[id]; ok && cur.ExpiresAt.After(rec.CreatedAt) {
		return cur, false, nil
	}
	if _, ok := m.rows[p.ConsentID]; !ok {
		return Idempotency{}, false, fmt.Errorf("%w: %s", ErrNotFound, p.ConsentID)
	}
	if _, ok := m.payments[p.ID]; ok {
		return Idempotency{}, false, fmt.Errorf("%w: payment %s", ErrExists, p.ID)
	}
	for _, q := range m.payments {
		if q.ConsentID == p.ConsentID && !q.Recurring {
			return Idempotency{}, false, &PaidError{ConsentID: p.ConsentID, PaymentID: q.ID}
		}
	}
	p.Recurring = false
	cur, _ := m.reserve(rec)
	m.payments[p.ID] = p
	return cur, true, nil
}

// AddRecurring implements Payments.
func (m *Memory) AddRecurring(_ context.Context, rec Idempotency, p Payment, allow func(state consent.State, prior []Payment) error) (Idempotency, bool, error) {
	p.Recurring = true
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	if err := p.check(rec); err != nil {
		return Idempotency{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := keyID{rec.ClientID, rec.Operation, rec.Key}
	if cur, ok := m.keys[id]; ok && cur.ExpiresAt.After(rec.CreatedAt) {
		return cur, false, nil
	}
	row, ok := m.rows[p.ConsentID]
	if !ok {
		return Idempotency{}, false, fmt.Errorf("%w: %s", ErrNotFound, p.ConsentID)
	}
	if _, ok := m.payments[p.ID]; ok {
		return Idempotency{}, false, fmt.Errorf("%w: payment %s", ErrExists, p.ID)
	}
	var prior []Payment
	for _, q := range m.payments {
		if q.ConsentID == p.ConsentID {
			prior = append(prior, q)
		}
	}
	slices.SortFunc(prior, byCreation)
	if err := allow(row.State, prior); err != nil {
		return Idempotency{}, false, err
	}
	cur, _ := m.reserve(rec)
	m.payments[p.ID] = p
	return cur, true, nil
}

// Payment implements Payments.
func (m *Memory) Payment(_ context.Context, id string) (Payment, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.payments[id]
	return p, ok, nil
}

// SetPayment implements Payments.
func (m *Memory) SetPayment(_ context.Context, p Payment) (Payment, error) {
	if err := checkStatus(p); err != nil {
		return Payment{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.payments[p.ID]
	if !ok {
		return Payment{}, fmt.Errorf("%w: payment %s", ErrNotFound, p.ID)
	}
	if cur.LedgerID != "" && cur.LedgerID != p.LedgerID {
		return Payment{}, fmt.Errorf("store: the payment %s has the ledger identifier %s, not %q", p.ID, cur.LedgerID, p.LedgerID)
	}
	if final(cur.Status) && p.Status != cur.Status {
		return Payment{}, fmt.Errorf("%w: payment %s is %s, not %s", ErrFinal, p.ID, cur.Status, p.Status)
	}
	if cur.Status != p.Status {
		m.appendEvent(cur.ClientID, cur.ID, paymentRTY(cur.Recurring), m.now())
	}
	cur.LedgerID, cur.Status, cur.StatusReason, cur.StatusAt = p.LedgerID, p.Status, p.StatusReason, p.StatusAt
	m.payments[p.ID] = cur
	return cur, nil
}

// reserveSQL inserts a record, or takes over the key of a record that expired by its creation.
const reserveSQL = `INSERT INTO idempotency (client_id, operation, key, hash, resource, created_at, expires_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7)
	ON CONFLICT (client_id, operation, key) DO UPDATE SET hash = EXCLUDED.hash, resource = EXCLUDED.resource,
		created_at = EXCLUDED.created_at, expires_at = EXCLUDED.expires_at
	WHERE idempotency.expires_at <= EXCLUDED.created_at
	RETURNING client_id`

// Reserve implements Payments.
func (p *Postgres) Reserve(ctx context.Context, rec Idempotency) (Idempotency, bool, error) {
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	return reserve(ctx, p.pool, rec)
}

func reserve(ctx context.Context, q querier, rec Idempotency) (Idempotency, bool, error) {
	rec.CreatedAt, rec.ExpiresAt = dbTime(rec.CreatedAt), dbTime(rec.ExpiresAt)
	var client string
	err := q.QueryRow(ctx, reserveSQL, rec.ClientID, rec.Operation, rec.Key, rec.Hash, rec.Resource, rec.CreatedAt, rec.ExpiresAt).Scan(&client)
	if err == nil {
		return rec, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Idempotency{}, false, fmt.Errorf("store: reserve the key %s: %w", rec.Key, err)
	}
	cur, ok, err := readKey(ctx, q, rec.ClientID, rec.Operation, rec.Key)
	if err != nil {
		return Idempotency{}, false, err
	}
	if !ok {
		return Idempotency{}, false, fmt.Errorf("store: the key %s was held and is gone", rec.Key)
	}
	return cur, false, nil
}

// Key implements Payments.
func (p *Postgres) Key(ctx context.Context, clientID, operation, key string) (Idempotency, bool, error) {
	return readKey(ctx, p.pool, clientID, operation, key)
}

func readKey(ctx context.Context, q querier, clientID, operation, key string) (Idempotency, bool, error) {
	rec := Idempotency{ClientID: clientID, Operation: operation, Key: key}
	err := q.QueryRow(ctx, `SELECT hash, resource, created_at, expires_at FROM idempotency
		WHERE client_id = $1 AND operation = $2 AND key = $3`, clientID, operation, key).Scan(&rec.Hash, &rec.Resource, &rec.CreatedAt, &rec.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Idempotency{}, false, nil
	}
	if err != nil {
		return Idempotency{}, false, fmt.Errorf("store: read the key %s: %w", key, err)
	}
	rec.CreatedAt, rec.ExpiresAt = rec.CreatedAt.UTC(), rec.ExpiresAt.UTC()
	return rec, true, nil
}

// AddPayment implements Payments.
func (p *Postgres) AddPayment(ctx context.Context, rec Idempotency, pay Payment) (Idempotency, bool, error) {
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	if err := pay.check(rec); err != nil {
		return Idempotency{}, false, err
	}
	var (
		out   Idempotency
		fresh bool
	)
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var err error
		out, fresh, err = reserve(ctx, tx, rec)
		if err != nil || !fresh {
			return err
		}
		pay.Recurring = false
		return insertPayment(ctx, tx, pay)
	})
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == "payment_pkey":
		return Idempotency{}, false, fmt.Errorf("%w: payment %s", ErrExists, pay.ID)
	case errors.As(err, &pe) && pe.Code == "23505":
		paid := &PaidError{ConsentID: pay.ConsentID}
		if qerr := p.pool.QueryRow(ctx, `SELECT id FROM payment WHERE consent_id = $1 AND NOT recurring`, pay.ConsentID).Scan(&paid.PaymentID); qerr != nil {
			return Idempotency{}, false, errors.Join(paid, fmt.Errorf("store: read the payment of consent %s: %w", pay.ConsentID, qerr))
		}
		return Idempotency{}, false, paid
	case errors.As(err, &pe) && pe.Code == "23503":
		return Idempotency{}, false, fmt.Errorf("%w: %s", ErrNotFound, pay.ConsentID)
	case err != nil:
		return Idempotency{}, false, fmt.Errorf("store: add the payment %s: %w", pay.ID, err)
	}
	return out, fresh, nil
}

// insertPayment writes a new payment row.
func insertPayment(ctx context.Context, q querier, pay Payment) error {
	var request *string
	if len(pay.Request) > 0 {
		r := string(pay.Request)
		request = &r
	}
	_, err := q.Exec(ctx, `INSERT INTO payment (id, consent_id, client_id, ledger_id, status, status_reason, status_at, created_at,
		recurring, amount, currency, request)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::json)`, pay.ID, pay.ConsentID, pay.ClientID, pay.LedgerID, pay.Status,
		pay.StatusReason, dbTime(pay.StatusAt), dbTime(pay.CreatedAt), pay.Recurring, pay.Amount, pay.Currency, request)
	return err
}

// AddRecurring implements Payments.
func (p *Postgres) AddRecurring(ctx context.Context, rec Idempotency, pay Payment, allow func(state consent.State, prior []Payment) error) (Idempotency, bool, error) {
	pay.Recurring = true
	if err := rec.check(); err != nil {
		return Idempotency{}, false, err
	}
	if err := pay.check(rec); err != nil {
		return Idempotency{}, false, err
	}
	var (
		out     Idempotency
		fresh   bool
		refused error
	)
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// The lock on the consent row orders every recurring payment of the consent: the next one
		// reads the earlier payments only after this write committed or rolled back, and a
		// revocation of the consent waits for it or is seen by it.
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM consent WHERE id = $1 FOR UPDATE`, pay.ConsentID).Scan(&state); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: %s", ErrNotFound, pay.ConsentID)
			}
			return err
		}
		var err error
		out, fresh, err = reserve(ctx, tx, rec)
		if err != nil || !fresh {
			return err
		}
		rows, _ := tx.Query(ctx, selectPayment+` WHERE consent_id = $1 ORDER BY created_at, id`, pay.ConsentID)
		prior, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Payment, error) { return scanPayment(row) })
		if err != nil {
			return fmt.Errorf("store: read the payments of consent %s: %w", pay.ConsentID, err)
		}
		if refused = allow(consent.State(state), prior); refused != nil {
			return refused
		}
		return insertPayment(ctx, tx, pay)
	})
	var pe *pgconn.PgError
	switch {
	case refused != nil:
		return Idempotency{}, false, refused
	case errors.Is(err, ErrNotFound):
		return Idempotency{}, false, err
	case errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == "payment_pkey":
		return Idempotency{}, false, fmt.Errorf("%w: payment %s", ErrExists, pay.ID)
	case err != nil:
		return Idempotency{}, false, fmt.Errorf("store: add the recurring payment %s: %w", pay.ID, err)
	}
	return out, fresh, nil
}

// selectPayment reads the columns scanPayment scans.
const selectPayment = `SELECT id, consent_id, client_id, ledger_id, status, status_reason, status_at, created_at,
	recurring, amount, currency, COALESCE(request::text, '') FROM payment`

func scanPayment(row pgx.Row) (Payment, error) {
	var (
		pay     Payment
		request string
	)
	err := row.Scan(&pay.ID, &pay.ConsentID, &pay.ClientID, &pay.LedgerID, &pay.Status, &pay.StatusReason, &pay.StatusAt, &pay.CreatedAt,
		&pay.Recurring, &pay.Amount, &pay.Currency, &request)
	if err != nil {
		return Payment{}, err
	}
	if request != "" {
		pay.Request = json.RawMessage(request)
	}
	pay.StatusAt, pay.CreatedAt = pay.StatusAt.UTC(), pay.CreatedAt.UTC()
	return pay, nil
}

// Payment implements Payments.
func (p *Postgres) Payment(ctx context.Context, id string) (Payment, bool, error) {
	pay, err := scanPayment(p.pool.QueryRow(ctx, selectPayment+` WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, false, nil
	}
	if err != nil {
		return Payment{}, false, fmt.Errorf("store: read the payment %s: %w", id, err)
	}
	return pay, true, nil
}

// SetPayment implements Payments.
func (p *Postgres) SetPayment(ctx context.Context, pay Payment) (Payment, error) {
	if err := checkStatus(pay); err != nil {
		return Payment{}, err
	}
	// The row is locked first, so of two concurrent changes to the same status only the first
	// sees the status change and appends the event. The update leaves a settled or rejected
	// payment as it is; the trigger payment_final_status refuses it too.
	var changed int64
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var prev, clientID string
		var recurring bool
		err := tx.QueryRow(ctx, `SELECT status, client_id, recurring FROM payment WHERE id = $1 FOR UPDATE`, pay.ID).Scan(&prev, &clientID, &recurring)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: read the payment %s: %w", pay.ID, err)
		}
		tag, err := tx.Exec(ctx, `UPDATE payment SET ledger_id = $2, status = $3, status_reason = $4, status_at = $5
			WHERE id = $1 AND (ledger_id = '' OR ledger_id = $2) AND (status NOT IN ('settled', 'rejected') OR status = $3)`,
			pay.ID, pay.LedgerID, pay.Status, pay.StatusReason, dbTime(pay.StatusAt))
		if err != nil {
			return fmt.Errorf("store: write the payment %s: %w", pay.ID, err)
		}
		changed = tag.RowsAffected()
		if changed > 0 && prev != pay.Status {
			return appendEvent(ctx, tx, clientID, pay.ID, paymentRTY(recurring), p.stamp())
		}
		return nil
	})
	if err != nil {
		return Payment{}, err
	}
	cur, ok, err := p.Payment(ctx, pay.ID)
	switch {
	case err != nil:
		return Payment{}, err
	case !ok:
		return Payment{}, fmt.Errorf("%w: payment %s", ErrNotFound, pay.ID)
	case changed > 0:
		return cur, nil
	case cur.LedgerID != "" && cur.LedgerID != pay.LedgerID:
		return Payment{}, fmt.Errorf("store: the payment %s has the ledger identifier %s, not %q", pay.ID, cur.LedgerID, pay.LedgerID)
	}
	return Payment{}, fmt.Errorf("%w: payment %s is %s, not %s", ErrFinal, pay.ID, cur.Status, pay.Status)
}
