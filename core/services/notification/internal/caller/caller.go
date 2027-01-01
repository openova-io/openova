// Package caller answers who is calling, and keeps the child Sovereigns that
// may call from outside with their public signing keys (ADR-0044 N3, N7).
package caller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/openova-io/openova/core/services/notification/internal/clock"
)

// Kind is one of the three kinds of caller.
type Kind string

// The kinds. An Organization is read from the service account's namespace.
const (
	Service      Kind = "service"
	Organization Kind = "organization"
	Sovereign    Kind = "sovereign"
)

// The refusals of a caller. ErrUnauthenticated is 401, ErrSuspended and
// ErrForbidden are 403.
var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrSuspended       = errors.New("caller-suspended")
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("caller not registered")
	ErrKeyTaken        = errors.New("key registered for another caller")
)

// Caller is an authenticated caller.
type Caller struct {
	ID   string // a child's is its deployment id
	Kind Kind
	// Account is the identity of a product's service account. Kubernetes gives
	// each account its own and never one twice, so that of a later Organization
	// of the same name differs. Empty: unknown.
	Account     string
	DisplayName string
	Admin       bool // may register and remove callers
}

// Organization returns the slug of the Organization of a product, or "".
func (c Caller) Organization() string {
	if c.Kind != Organization {
		return ""
	}
	slug, _, _ := strings.Cut(strings.TrimPrefix(c.ID, "organization/"), "/")
	return slug
}

// Authenticator turns a bearer token into a caller.
type Authenticator interface {
	Authenticate(ctx context.Context, bearer string) (Caller, error)
}

// TokenReviewer asks this Sovereign's API server about a token. The
// implementation is lifted out of the billing service into core/services/shared.
type TokenReviewer interface {
	Review(ctx context.Context, token string) (username string, err error)
}

// Key is one public signing key of one cluster of a child.
type Key struct {
	Cluster string          `json:"cluster"`
	JWK     json.RawMessage `json:"jwk"`
}

// Registration is the body of PUT /v1/callers/{id}.
type Registration struct {
	DisplayName string `json:"displayName"`
	Subject     string `json:"subject"` // the one service account that may call
	// Suspended is nil in a registration that does not speak of it: the state
	// stays as it is. The console registers each Sovereign again and again, and
	// that must not end a suspension. Get always sets it.
	Suspended *bool `json:"suspended,omitempty"`
	Keys      []Key `json:"keys"`
}

// Registry keeps the registered children. Every read goes to the database, so
// a removal takes effect at the next call.
type Registry interface {
	Get(ctx context.Context, id string) (Registration, error)
	// Put replaces the registration and drops keys it does not name at once.
	Put(ctx context.Context, id string, r Registration) error
	// RotateKeys replaces the keys of the clusters it names; the old keys stay
	// valid for a short overlap.
	RotateKeys(ctx context.Context, id string, keys []Key) error
	Remove(ctx context.Context, id string) error
}

// Config is what the authenticator compares with.
type Config struct {
	PublicURL     string   // audiences from outside are <PublicURL>/callers/<id>
	AdminSubjects []string // service accounts that may register callers
	OfferOutside  bool     // false in the mode parent: no child is served (N3)
}

// Tokens is the Authenticator: TokenReview for a token of this Sovereign, the
// registered key set for a child's.
type Tokens struct {
	cfg      Config
	inside   TokenReviewer
	children Registry
	clock    clock.Clock
}

var _ Authenticator = (*Tokens)(nil)

// NewTokens returns the authenticator.
func NewTokens(cfg Config, inside TokenReviewer, children Registry, c clock.Clock) *Tokens {
	return &Tokens{cfg: cfg, inside: inside, children: children, clock: c}
}

// Postgres is the Registry.
type Postgres struct {
	db    *sql.DB
	clock clock.Clock
}

var _ Registry = (*Postgres)(nil)

// NewPostgres returns the registry over the service's own database.
func NewPostgres(db *sql.DB, c clock.Clock) *Postgres { return &Postgres{db: db, clock: c} }
