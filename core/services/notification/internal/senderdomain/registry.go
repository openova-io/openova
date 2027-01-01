// Package senderdomain holds the domain a product wants to send its notices
// from, and decides whether it may (ADR-0044 N12).
//
// The proof is the DKIM record: each registration has a key pair of its own,
// and only who controls the DNS of the domain can publish that public key
// there. The private key never leaves this service, and a product names no
// sender in a request: the domain is looked up by the caller that the token
// review named.
package senderdomain

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/dkim"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// The answers a caller of the registry must tell apart.
var (
	ErrNotFound = errors.New("no sender domain")
	ErrInvalid  = errors.New("not a public domain name")
	ErrReserved = errors.New("a domain of the environment")
	ErrTooSoon  = errors.New("a new key was made a moment ago")
)

// The states of a registration. Only with Verified does a mail carry the domain.
const (
	Pending  = "pending"
	Verified = "verified"
	Taken    = "taken"    // another product, or the environment itself, uses the domain
	Unusable = "unusable" // the private key does not open any more
)

const (
	keyBits = 2048

	// KeyPause is the time between two new keys of one Organization: making
	// one costs the service far more than the request costs the caller.
	KeyPause = 10 * time.Second

	lookupLimit = 5 * time.Second
	checkPause  = 30 * time.Second // between two checks of one domain
	// trusted is how long a domain stays in use while DNS gives no answer. An
	// answer without the records ends it at once.
	trusted = 24 * time.Hour

	idName       = "sender-domain/" // in front of the id a private key is bound to
	uniqueBroken = "23505"
)

// Record is one DNS record the owner of the domain publishes.
type Record struct {
	Purpose string `json:"purpose"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Value   string `json:"value"`
	State   string `json:"state"`
}

// Status is what a product reads about its sender domain.
type Status struct {
	Domain    string     `json:"domain"`
	State     string     `json:"state"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	Records   []Record   `json:"records"`
}

// Callers keeps the row of a caller, which a registration belongs to.
type Callers interface {
	Registered(ctx context.Context, c caller.Caller, do func(*sql.Tx, time.Time) error) error
}

// Registry is the registry on the database of the service.
type Registry struct {
	db       *sql.DB
	callers  Callers
	vault    credential.Vault
	dns      DNS
	clock    clock.Clock
	reserved []string

	mu   sync.Mutex
	made map[string]time.Time // the last new key of an Organization
}

// New returns the registry. No product gets a domain that is one of reserved,
// or lies above or below one.
func New(db *sql.DB, callers Callers, vault credential.Vault, dns DNS, c clock.Clock, reserved []string) *Registry {
	r := &Registry{db: db, callers: callers, vault: vault, dns: dns, clock: c, made: map[string]time.Time{}}
	for _, domain := range reserved {
		r.reserved = append(r.reserved, strings.ToLower(strings.TrimSuffix(domain, ".")))
	}
	return r
}

// registration is one row.
type registration struct {
	id, callerID, domain string
	dkimRecord           string
	sealed               credential.Sealed
	state, dkim, dmarc   string
	createdAt            time.Time
	checkedAt, foundAt   sql.NullTime
}

const columns = `id, caller_id, domain, dkim_record, sealed_key_id, sealed_key, state, dkim_state, dmarc_state,
	created_at, checked_at, found_at`

func scan(row *sql.Row) (registration, error) {
	var g registration
	err := row.Scan(&g.id, &g.callerID, &g.domain, &g.dkimRecord, &g.sealed.KeyID, &g.sealed.Data,
		&g.state, &g.dkim, &g.dmarc, &g.createdAt, &g.checkedAt, &g.foundAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return g, clean(err)
}

func (g registration) selector() string  { return "notice-" + strings.ToLower(g.id) }
func (g registration) dkimName() string  { return g.selector() + "._domainkey." + g.domain }
func (g registration) dmarcName() string { return "_dmarc." + g.domain }

func (g registration) status() Status {
	s := Status{Domain: g.domain, State: g.state, Records: []Record{
		{Purpose: "dkim", Type: "TXT", Name: g.dkimName(), Value: g.dkimRecord, State: g.dkim},
		{Purpose: "dmarc", Type: "TXT", Name: g.dmarcName(), Value: suggestedPolicy, State: g.dmarc},
	}}
	if g.checkedAt.Valid {
		at := g.checkedAt.Time.UTC()
		s.CheckedAt = &at
	}
	return s
}

// Put names the sender domain of this product and says what to publish. The
// same domain again changes nothing; another one starts again with a new key.
func (r *Registry) Put(ctx context.Context, c caller.Caller, domain string) (Status, error) {
	if c.Organization() == "" {
		return Status{}, caller.ErrForbidden
	}
	domain, ok := normal(domain)
	if !ok {
		return Status{}, ErrInvalid
	}
	if r.isReserved(domain) {
		return Status{}, ErrReserved
	}
	g, err := r.of(ctx, c.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Status{}, err
	}
	if err != nil || g.domain != domain {
		if err := r.register(ctx, c, domain); err != nil {
			return Status{}, err
		}
	}
	return r.Get(ctx, c)
}

func (r *Registry) register(ctx context.Context, c caller.Caller, domain string) error {
	if !r.mayMakeKey(c.Organization()) {
		return ErrTooSoon
	}
	id, err := store.NewID(r.now())
	if err != nil {
		return err
	}
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return fmt.Errorf("senderdomain: %w", err)
	}
	record, err := dkim.Record(&key.PublicKey)
	if err != nil {
		return err
	}
	plain, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("senderdomain: %w", err)
	}
	sealed, err := r.vault.Seal(idName+id, plain)
	if err != nil {
		return err
	}
	return r.callers.Registered(ctx, c, func(tx *sql.Tx, now time.Time) error {
		// Another request of the same product may have been faster.
		var same bool
		err := tx.QueryRowContext(ctx, `SELECT domain = $2 FROM sender_domains WHERE caller_id = $1`, c.ID, domain).Scan(&same)
		if same || (err != nil && !errors.Is(err, sql.ErrNoRows)) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sender_domains WHERE caller_id = $1`, c.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sender_domains
			(id, caller_id, domain, dkim_record, sealed_key_id, sealed_key, created_at, next_check_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`, id, c.ID, domain, record, sealed.KeyID, sealed.Data, now)
		return err
	})
}

// Get says how far the domain of this product is. It reads DNS again when the
// last check is old enough.
func (r *Registry) Get(ctx context.Context, c caller.Caller) (Status, error) {
	now := r.now()
	g, err := scan(r.db.QueryRowContext(ctx, `UPDATE sender_domains SET claimed_at = $2
		WHERE caller_id = $1 AND (claimed_at IS NULL OR claimed_at <= $3) RETURNING `+columns,
		c.ID, now, now.Add(-checkPause)))
	if err == nil {
		err = r.check(ctx, g, now)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Status{}, err
	}
	g, err = r.of(ctx, c.ID)
	if err != nil {
		return Status{}, err
	}
	return g.status(), nil
}

// Remove gives the domain back. The next mail leaves from the environment's
// own sender.
func (r *Registry) Remove(ctx context.Context, c caller.Caller) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM sender_domains WHERE caller_id = $1`, c.ID)
	if err != nil {
		return clean(err)
	}
	if rows, err := res.RowsAffected(); err != nil || rows > 0 {
		return clean(err)
	}
	return ErrNotFound
}

// Sender returns the domain this caller sends from with its key, or nil: its
// mail then leaves from the environment's own sender.
func (r *Registry) Sender(ctx context.Context, callerID string) (*dkim.Signer, error) {
	g, err := r.of(ctx, callerID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if g.state != Verified || !recent(g.foundAt, r.now()) || r.isReserved(g.domain) {
		return nil, nil
	}
	key, _, err := r.open(g)
	if err != nil {
		slog.Error("the key of a sender domain does not open; the mail leaves from the environment's own sender",
			"caller", callerID, "error", err)
		return nil, nil
	}
	return &dkim.Signer{Domain: g.domain, Selector: g.selector(), Key: key}, nil
}

// Run checks every domain whose time has come until ctx ends: one that is not
// published yet, and one in use, whose owner may have taken the records away.
func (r *Registry) Run(ctx context.Context) {
	tick := time.NewTicker(checkPause)
	defer tick.Stop()
	for {
		for {
			did, err := r.checkDue(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Error("the sender domains cannot be checked", "error", err)
			}
			if err != nil || !did {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// checkDue checks the one domain that waits longest. Replicas share the work.
func (r *Registry) checkDue(ctx context.Context) (bool, error) {
	now := r.now()
	g, err := scan(r.db.QueryRowContext(ctx, `UPDATE sender_domains SET claimed_at = $1 WHERE id = (
			SELECT id FROM sender_domains WHERE next_check_at <= $1 AND (claimed_at IS NULL OR claimed_at <= $2)
			ORDER BY next_check_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+columns, now, now.Add(-checkPause)))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, r.check(ctx, g, now)
}

// check reads the records of a claimed row and writes what follows from them.
func (r *Registry) check(ctx context.Context, g registration, claimed time.Time) error {
	was := g.state
	g.dkim, g.dmarc = r.readRecords(ctx, g)
	if err := ctx.Err(); err != nil {
		return err // no answer because nobody waits any more says nothing about DNS
	}
	_, plain, keyErr := r.open(g)
	if keyErr == nil {
		// The current vault key seals it from now on, so that an old one can go.
		sealed, err := r.vault.Seal(idName+g.id, plain)
		if err != nil {
			return err
		}
		if sealed.KeyID != g.sealed.KeyID {
			g.sealed = sealed
		}
	} else {
		slog.Error("the key of a sender domain does not open", "caller", g.callerID, "error", keyErr)
	}

	found := g.dkim == Found && g.dmarc == Found
	answered := g.dkim != Unread && g.dmarc != Unread
	contradicted := g.dkim == Missing || g.dkim == Different || g.dmarc == Missing || g.dmarc == Different
	if found {
		g.foundAt = sql.NullTime{Time: claimed, Valid: true}
	}
	switch {
	case r.isReserved(g.domain):
		g.state = Taken
	case keyErr != nil:
		g.state = Unusable
	case found:
		g.state = Verified
	case was == Verified && !contradicted && recent(g.foundAt, claimed):
	default:
		g.state = Pending
	}

	next := claimed.Add(pause(g, answered, claimed))
	err := r.write(ctx, g, claimed, next)
	var refused *pq.Error
	if errors.As(err, &refused) && refused.Code == uniqueBroken {
		g.state = Taken
		err = r.write(ctx, g, claimed, next)
	}
	if err != nil {
		return clean(err)
	}
	if g.state != was {
		slog.Info("a sender domain changed its state", "caller", g.callerID, "from", was, "to", g.state,
			"dkim", g.dkim, "dmarc", g.dmarc)
	}
	return nil
}

// write changes nothing when the row was replaced, or claimed again by a later
// check, while this one read DNS.
func (r *Registry) write(ctx context.Context, g registration, claimed, next time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE sender_domains SET state = $3, dkim_state = $4, dmarc_state = $5,
			checked_at = $2, found_at = $6, next_check_at = $7, sealed_key_id = $8, sealed_key = $9
		WHERE id = $1 AND claimed_at = $2`,
		g.id, claimed, g.state, g.dkim, g.dmarc, g.foundAt, next, g.sealed.KeyID, g.sealed.Data)
	return err
}

func (r *Registry) readRecords(ctx context.Context, g registration) (dkimState, dmarcState string) {
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	var both sync.WaitGroup
	both.Add(1)
	go func() {
		defer both.Done()
		dmarcState = lookup(ctx, r.dns, g.dmarcName(), policy)
	}()
	dkimState = lookup(ctx, r.dns, g.dkimName(), sameKey(g.dkimRecord))
	both.Wait()
	return dkimState, dmarcState
}

// pause is the time to the next check: short while somebody waits for the
// domain, an hour once it is settled.
func pause(g registration, answered bool, now time.Time) time.Duration {
	age := now.Sub(g.createdAt)
	switch {
	case g.state == Verified && answered:
		return time.Hour
	case g.state == Verified:
		return 5 * time.Minute
	case age < time.Hour:
		return time.Minute
	case age < 24*time.Hour:
		return 10 * time.Minute
	}
	return time.Hour
}

func recent(at sql.NullTime, now time.Time) bool {
	return at.Valid && now.Sub(at.Time) <= trusted
}

// open returns the private key, and the bytes it was sealed as.
func (r *Registry) open(g registration) (*rsa.PrivateKey, []byte, error) {
	plain, err := r.vault.Open(idName+g.id, g.sealed)
	if err != nil {
		return nil, nil, err
	}
	key, err := x509.ParsePKCS8PrivateKey(plain)
	if err != nil {
		return nil, nil, errors.New("senderdomain: the opened value is no key")
	}
	private, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("senderdomain: the opened key has another type")
	}
	return private, plain, nil
}

func (r *Registry) of(ctx context.Context, callerID string) (registration, error) {
	return scan(r.db.QueryRowContext(ctx, `SELECT `+columns+` FROM sender_domains WHERE caller_id = $1`, callerID))
}

func (r *Registry) isReserved(domain string) bool {
	for _, own := range r.reserved {
		if within(domain, own) || within(own, domain) {
			return true
		}
	}
	return false
}

func (r *Registry) mayMakeKey(organization string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for name, at := range r.made {
		if now.Sub(at) >= KeyPause {
			delete(r.made, name)
		}
	}
	if _, waits := r.made[organization]; waits {
		return false
	}
	r.made[organization] = now
	return true
}

// now has the precision of the database, so that a written time compares equal.
func (r *Registry) now() time.Time { return r.clock.Now().UTC().Truncate(time.Microsecond) }

// clean keeps the server's own text out of the logs: it can repeat a value.
func clean(err error) error {
	var refused *pq.Error
	if errors.As(err, &refused) {
		return fmt.Errorf("senderdomain: the database refused a statement (%s)", refused.Code)
	}
	return err
}
