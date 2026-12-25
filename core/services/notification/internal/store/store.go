// Package store keeps the notices, their idempotency keys and the outbox in
// the service's own PostgreSQL database (ADR-0044 N4, N5, N15, N16).
package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// The answers a caller of the store must tell apart.
var (
	ErrNotFound    = errors.New("notice not found")
	ErrKeyInUse    = errors.New("idempotency key in use") // Accept returns the first notice with it
	ErrLeaseLost   = errors.New("lease lost")             // another dispatcher owns the row now
	ErrUnavailable = errors.New("database unavailable")   // 503 at intake (N16)
)

// New is a notice to accept. Request.Values is empty when Sealed is set.
type New struct {
	ID             string
	Caller         caller.Caller
	Request        notice.Request
	Credential     bool
	Sealed         *credential.Sealed
	RecipientHash  []byte
	IdempotencyKey string
	RequestMAC     credential.MAC
}

// Accepted is a stored notice, with the fingerprint of the request that made
// it, so that intake can tell a repeat from a conflict.
type Accepted struct {
	Status     notice.Status
	RequestMAC credential.MAC
}

// Kind is what an outbox row asks for.
type Kind string

// The two kinds of outbox row.
const (
	Delivery Kind = "delivery" // hand the notice to a channel
	Event    Kind = "event"    // publish to the stream
)

// Lease is the right to work on one outbox row until Until. Token is new at
// every claim: a holder that comes back late is refused.
type Lease struct {
	RowID int64
	Token string
	Until time.Time
}

// Work is one claimed outbox row.
type Work struct {
	Lease    Lease
	Kind     Kind
	NoticeID string
	Attempt  int
	Notice   *New   // a Delivery's
	Subject  string // an Event's
	EventID  string // an Event's: the deduplication id
	Payload  []byte // an Event's: the whole envelope
}

// Outcome is the final state of a delivery.
type Outcome struct {
	State       notice.State
	Channel     string
	Reason      notice.Reason
	ProviderRef string
}

// Store is the persistence port of intake and dispatcher.
type Store interface {
	// Accept writes the notice, its key, its delivery row and its event row in
	// one transaction.
	Accept(ctx context.Context, n New) (Accepted, error)
	// Get answers ErrNotFound for another caller's notice as for none.
	Get(ctx context.Context, callerID, noticeID string) (notice.Status, error)

	// Claim leases up to limit due rows with FOR UPDATE SKIP LOCKED.
	Claim(ctx context.Context, k Kind, limit int, lease time.Duration) ([]Work, error)
	// Settle writes the final state, deletes the sealed values and adds the
	// event row in one transaction.
	Settle(ctx context.Context, l Lease, o Outcome) error
	// Retry gives the row back until next.
	Retry(ctx context.Context, l Lease, next time.Time) error
	// Published closes an event row.
	Published(ctx context.Context, l Lease) error

	// Expire fails what is past its expiry and deletes its sealed values.
	Expire(ctx context.Context) (int, error)
	// Purge applies the retention fields.
	Purge(ctx context.Context) (int, error)
}

// Signals carries PostgreSQL notifications between the replicas: a row became
// due, a notice changed its state. A lost signal costs time, never a notice.
type Signals interface {
	WorkDue() <-chan struct{}
	// Changed returns a channel closed at the notice's next change of state,
	// and a function that stops listening.
	Changed(noticeID string) (<-chan struct{}, func())
}

// Postgres is the Store.
type Postgres struct {
	db    *sql.DB
	clock clock.Clock
}

var _ Store = (*Postgres)(nil)

// NewPostgres returns the store.
func NewPostgres(db *sql.DB, c clock.Clock) *Postgres { return &Postgres{db: db, clock: c} }

// Accept is not built.
func (*Postgres) Accept(context.Context, New) (Accepted, error) {
	return Accepted{}, notice.ErrNotBuilt
}

// Get is not built.
func (*Postgres) Get(context.Context, string, string) (notice.Status, error) {
	return notice.Status{}, notice.ErrNotBuilt
}

// Claim is not built.
func (*Postgres) Claim(context.Context, Kind, int, time.Duration) ([]Work, error) {
	return nil, notice.ErrNotBuilt
}

// Settle is not built.
func (*Postgres) Settle(context.Context, Lease, Outcome) error { return notice.ErrNotBuilt }

// Retry is not built.
func (*Postgres) Retry(context.Context, Lease, time.Time) error { return notice.ErrNotBuilt }

// Published is not built.
func (*Postgres) Published(context.Context, Lease) error { return notice.ErrNotBuilt }

// Expire is not built.
func (*Postgres) Expire(context.Context) (int, error) { return 0, notice.ErrNotBuilt }

// Purge is not built.
func (*Postgres) Purge(context.Context) (int, error) { return 0, notice.ErrNotBuilt }
