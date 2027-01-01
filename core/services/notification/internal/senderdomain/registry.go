// Package senderdomain holds the domain a product wants to send its notices
// from, and decides whether it may (ADR-0044 N12).
//
// The proof is the DKIM record: each registration has a key pair of its own,
// and only who controls the DNS of the domain can publish that public key
// there. The private key never leaves this service, and a product names no
// sender in a request: the domain is looked up by the caller that the token
// review named, and by the identity of that caller's service account, which a
// later Organization of the same name does not have.
//
// The owner changes the key without a pause: the next key waits beside the one
// in use until its record was read, then it takes the place in one statement.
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

	// settle is how long the record of a next key was there before that key
	// signs: by then the other name servers of the domain have it too.
	settle = 10 * time.Minute
	// keepOld is how long the record of a replaced key has to stay published:
	// longer than a mail server keeps trying to deliver a mail signed with it.
	keepOld = 7 * 24 * time.Hour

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
	Domain string `json:"domain"`
	State  string `json:"state"`
	// Reserved says why the state is Taken: the domain is one of the
	// environment's own. Without it another product sends from the domain.
	Reserved  bool       `json:"reserved,omitempty"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	Records   []Record   `json:"records"`
	NextKey   *NextKey   `json:"nextKey,omitempty"`
	OldKey    *OldKey    `json:"oldKey,omitempty"`
}

// KeyWaitsError refuses another next key while one waits.
type KeyWaitsError struct{ Since time.Time }

func (e KeyWaitsError) Error() string {
	return "a key change is under way since " + e.Since.Format(time.RFC3339)
}

// NextKey is the key that takes over once its record was read.
type NextKey struct {
	RequestedAt time.Time `json:"requestedAt"`
	Record      Record    `json:"record"`
}

// OldKey is the key that signed before. Its record stays until the time named.
type OldKey struct {
	Name      string    `json:"name"`
	KeepUntil time.Time `json:"keepUntil"`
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
		if domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), ".")); domain != "" {
			r.reserved = append(r.reserved, domain)
		}
	}
	return r
}

// key is a key pair with the record that proves it.
type key struct {
	id     string // the selector is made of it, and the private key is bound to it
	record string
	sealed credential.Sealed
}

// registration is one row. The id of the row is that of the key in use.
type registration struct {
	key
	callerID, account, domain string
	state, dkim, dmarc        string
	createdAt                 time.Time
	checkedAt, foundAt        sql.NullTime

	next             key // no id: none waits
	nextState        string
	nextAt, nextSeen sql.NullTime // asked for; its record first read
	oldID            string
	oldUntil         sql.NullTime
}

const columns = `id, caller_id, account, domain, dkim_record, sealed_key_id, sealed_key, state, dkim_state, dmarc_state,
	created_at, checked_at, found_at, COALESCE(next_id, ''), COALESCE(next_record, ''), COALESCE(next_sealed_key_id, ''),
	next_sealed_key, COALESCE(next_state, ''), next_at, next_seen_at, COALESCE(old_id, ''), old_until`

func scan(row *sql.Row) (registration, error) {
	var g registration
	err := row.Scan(&g.id, &g.callerID, &g.account, &g.domain, &g.record, &g.sealed.KeyID, &g.sealed.Data,
		&g.state, &g.dkim, &g.dmarc, &g.createdAt, &g.checkedAt, &g.foundAt,
		&g.next.id, &g.next.record, &g.next.sealed.KeyID, &g.next.sealed.Data, &g.nextState, &g.nextAt, &g.nextSeen,
		&g.oldID, &g.oldUntil)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return g, clean(err)
}

func selector(id string) string { return "notice-" + strings.ToLower(id) }

func (g registration) dkimName(id string) string { return selector(id) + "._domainkey." + g.domain }
func (g registration) dmarcName() string         { return "_dmarc." + g.domain }

func (g registration) status(now time.Time) Status {
	s := Status{Domain: g.domain, State: g.state, Records: []Record{
		{Purpose: "dkim", Type: "TXT", Name: g.dkimName(g.id), Value: g.record, State: g.dkim},
		{Purpose: "dmarc", Type: "TXT", Name: g.dmarcName(), Value: suggestedPolicy, State: g.dmarc},
	}}
	if g.checkedAt.Valid {
		at := g.checkedAt.Time.UTC()
		s.CheckedAt = &at
	}
	if g.next.id != "" {
		s.NextKey = &NextKey{RequestedAt: g.nextAt.Time.UTC(), Record: Record{
			Purpose: "dkim", Type: "TXT", Name: g.dkimName(g.next.id), Value: g.next.record, State: g.nextState}}
	}
	if g.oldID != "" && now.Before(g.oldUntil.Time) {
		s.OldKey = &OldKey{Name: g.dkimName(g.oldID), KeepUntil: g.oldUntil.Time.UTC()}
	}
	return s
}

// Put names the sender domain of this product and says what to publish. The
// same domain again changes nothing; another one starts again with a new key.
func (r *Registry) Put(ctx context.Context, c caller.Caller, domain string) (Status, error) {
	if c.Organization() == "" || c.Account == "" {
		return Status{}, caller.ErrForbidden
	}
	domain, ok := normal(domain)
	if !ok {
		return Status{}, ErrInvalid
	}
	if r.isReserved(domain) {
		return Status{}, ErrReserved
	}
	g, err := r.of(ctx, c.ID, c.Account)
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

// NewKey makes the next key of this product's domain and says what to publish.
// The key in use signs until the record of the next one was read. While one
// waits it is never replaced, also when it does not open here: its record may be
// published, and another replica may hold the vault key already. A domain that
// became one of the environment's own gets none: no key signs for it.
func (r *Registry) NewKey(ctx context.Context, c caller.Caller) (Status, error) {
	if c.Organization() == "" || c.Account == "" {
		return Status{}, caller.ErrForbidden
	}
	g, err := r.of(ctx, c.ID, c.Account)
	if err != nil {
		return Status{}, err
	}
	if r.isReserved(g.domain) {
		return Status{}, ErrReserved
	}
	if g.next.id != "" {
		return Status{}, KeyWaitsError{Since: g.nextAt.Time.UTC()}
	}
	k, err := r.newKey(c.Organization())
	if err != nil {
		return Status{}, err
	}
	// Of two requests at once the first wins. The registration keeps its age:
	// the deletion of its Organization still takes it.
	res, err := r.db.ExecContext(ctx, `UPDATE sender_domains SET next_id = $2, next_record = $3,
			next_sealed_key_id = $4, next_sealed_key = $5, next_state = 'unread', next_at = $6, next_seen_at = NULL,
			next_check_at = $6
		WHERE id = $1 AND next_id IS NULL`,
		g.id, k.id, k.record, k.sealed.KeyID, k.sealed.Data, r.now())
	if err != nil {
		return Status{}, clean(err)
	}
	if rows, err := res.RowsAffected(); err != nil {
		return Status{}, clean(err)
	} else if rows == 0 {
		g, err := r.of(ctx, c.ID, c.Account)
		if err == nil && g.next.id != "" {
			err = KeyWaitsError{Since: g.nextAt.Time.UTC()}
		} else if err == nil {
			err = ErrTooSoon // the registration itself is a new one
		}
		return Status{}, err
	}
	return r.Get(ctx, c)
}

func (r *Registry) newKey(organization string) (key, error) {
	if !r.mayMakeKey(organization) {
		return key{}, ErrTooSoon
	}
	id, err := store.NewID(r.now())
	if err != nil {
		return key{}, err
	}
	pair, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return key{}, fmt.Errorf("senderdomain: %w", err)
	}
	record, err := dkim.Record(&pair.PublicKey)
	if err != nil {
		return key{}, err
	}
	plain, err := x509.MarshalPKCS8PrivateKey(pair)
	if err != nil {
		return key{}, fmt.Errorf("senderdomain: %w", err)
	}
	sealed, err := r.vault.Seal(idName+id, plain)
	return key{id: id, record: record, sealed: sealed}, err
}

func (r *Registry) register(ctx context.Context, c caller.Caller, domain string) error {
	k, err := r.newKey(c.Organization())
	if err != nil {
		return err
	}
	return r.callers.Registered(ctx, c, func(tx *sql.Tx, now time.Time) error {
		// Another request of the same product may have been faster.
		var same bool
		err := tx.QueryRowContext(ctx, `SELECT domain = $2 AND account = $3 FROM sender_domains WHERE caller_id = $1`,
			c.ID, domain, c.Account).Scan(&same)
		if same || (err != nil && !errors.Is(err, sql.ErrNoRows)) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sender_domains WHERE caller_id = $1`, c.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sender_domains
			(id, caller_id, account, domain, dkim_record, sealed_key_id, sealed_key, created_at, next_check_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`, k.id, c.ID, c.Account, domain, k.record, k.sealed.KeyID, k.sealed.Data, now)
		return err
	})
}

// Get says how far the domain of this product is. It reads DNS again when the
// last check is old enough. A domain that became one of the environment's own
// reads as taken from that moment, as it signs from that moment nothing more.
func (r *Registry) Get(ctx context.Context, c caller.Caller) (Status, error) {
	if _, err := r.of(ctx, c.ID, c.Account); err != nil {
		return Status{}, err
	}
	now := r.now()
	g, err := scan(r.db.QueryRowContext(ctx, `UPDATE sender_domains SET claimed_at = $2
		WHERE caller_id = $1 AND account = $4 AND (claimed_at IS NULL OR claimed_at <= $3) RETURNING `+columns,
		c.ID, now, now.Add(-checkPause), c.Account))
	if err == nil {
		err = r.check(ctx, g, now)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Status{}, err
	}
	g, err = r.of(ctx, c.ID, c.Account)
	if err != nil {
		return Status{}, err
	}
	s := g.status(r.now())
	if r.isReserved(g.domain) {
		s.State, s.Reserved = Taken, true
	}
	return s, nil
}

// Remove gives the domain back. The next mail leaves from the environment's
// own sender.
func (r *Registry) Remove(ctx context.Context, c caller.Caller) error {
	if _, err := r.of(ctx, c.ID, c.Account); err != nil {
		return err
	}
	res, err := r.db.ExecContext(ctx, `DELETE FROM sender_domains WHERE caller_id = $1 AND account = $2`, c.ID, c.Account)
	if err != nil {
		return clean(err)
	}
	if rows, err := res.RowsAffected(); err != nil || rows > 0 {
		return clean(err)
	}
	return ErrNotFound
}

// Sender returns the domain this caller sends from with its key, or nil: its
// mail then leaves from the environment's own sender. account is the identity
// that handed the notice over.
func (r *Registry) Sender(ctx context.Context, callerID, account string) (*dkim.Signer, error) {
	g, err := r.of(ctx, callerID, account)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if g.state != Verified || !recent(g.foundAt, r.now()) || r.isReserved(g.domain) {
		return nil, nil
	}
	private, _, err := r.open(g.key)
	if err != nil {
		slog.Error("the key of a sender domain does not open; the mail leaves from the environment's own sender",
			"caller", callerID, "error", err)
		return nil, nil
	}
	return &dkim.Signer{Domain: g.domain, Selector: selector(g.id), Key: private}, nil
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
	read, was := g, g.state
	r.readRecords(ctx, &g)
	if err := ctx.Err(); err != nil {
		return err // no answer because nobody waits any more says nothing about DNS
	}
	keyErr, err := r.reseal(&g.key)
	if err != nil {
		return err
	}
	if g.next.id != "" {
		nextErr, err := r.reseal(&g.next)
		if err != nil {
			return err
		}
		switch {
		case g.nextState == Found && !g.nextSeen.Valid:
			g.nextSeen = sql.NullTime{Time: claimed, Valid: true}
		case g.nextState == Missing || g.nextState == Different:
			g.nextSeen = sql.NullTime{}
		}
		// The key in use proves nothing any more: nothing to wait for.
		ended := keyErr != nil || g.dkim == Missing || g.dkim == Different
		if nextErr == nil && g.nextState == Found && (ended || claimed.Sub(g.nextSeen.Time) >= settle) {
			g.changeKey(claimed)
			keyErr = nil
			slog.Info("a sender domain signs with its next key", "caller", g.callerID)
		}
		if nextErr != nil {
			slog.Error("the next key of a sender domain does not open", "caller", g.callerID, "error", nextErr)
		}
	}
	if keyErr != nil {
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
	err = r.write(ctx, read, g, claimed, next)
	var refused *pq.Error
	if errors.As(err, &refused) && refused.Code == uniqueBroken {
		g.state = Taken
		err = r.write(ctx, read, g, claimed, next)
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

// changeKey puts the next key in the place of the one in use. The private half
// of the replaced key is gone with it.
func (g *registration) changeKey(now time.Time) {
	if g.foundAt.Valid { // it may have signed a mail that is still on its way
		g.oldID, g.oldUntil = g.id, sql.NullTime{Time: now.Add(keepOld), Valid: true}
	}
	g.key, g.dkim = g.next, g.nextState
	g.next, g.nextState, g.nextAt, g.nextSeen = key{}, "", sql.NullTime{}, sql.NullTime{}
}

// reseal seals the key with the current vault key, so that an old one can go.
// opens says why the key does not open. A vault that cannot seal says nothing
// about the key.
func (r *Registry) reseal(k *key) (opens, err error) {
	_, plain, opens := r.open(*k)
	if opens != nil {
		return opens, nil
	}
	sealed, err := r.vault.Seal(idName+k.id, plain)
	if err == nil && sealed.KeyID != k.sealed.KeyID {
		k.sealed = sealed
	}
	return nil, err
}

// write changes nothing when the row was replaced, claimed again by a later
// check, or given another next key, while this check read DNS.
func (r *Registry) write(ctx context.Context, read, g registration, claimed, next time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE sender_domains SET state = $4, dkim_state = $5, dmarc_state = $6,
			checked_at = $2, found_at = $7, next_check_at = $8, id = $9, dkim_record = $10, sealed_key_id = $11, sealed_key = $12,
			next_id = NULLIF($13, ''), next_record = NULLIF($14, ''), next_sealed_key_id = NULLIF($15, ''), next_sealed_key = NULLIF($16::bytea, ''),
			next_state = NULLIF($17, ''), next_at = $18, next_seen_at = $19, old_id = NULLIF($20, ''), old_until = $21
		WHERE id = $1 AND claimed_at = $2 AND COALESCE(next_id, '') = $3`,
		read.id, claimed, read.next.id, g.state, g.dkim, g.dmarc, g.foundAt, next, g.id, g.record, g.sealed.KeyID, g.sealed.Data,
		g.next.id, g.next.record, g.next.sealed.KeyID, g.next.sealed.Data, g.nextState, g.nextAt, g.nextSeen, g.oldID, g.oldUntil)
	return err
}

func (r *Registry) readRecords(ctx context.Context, g *registration) {
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	asked := *g // the answers are written into g meanwhile
	var all sync.WaitGroup
	ask := func(state *string, name string, judge func([]string) string) {
		all.Add(1)
		go func() {
			defer all.Done()
			*state = lookup(ctx, r.dns, name, judge)
		}()
	}
	ask(&g.dkim, asked.dkimName(asked.id), sameKey(asked.record))
	ask(&g.dmarc, asked.dmarcName(), policy)
	if asked.next.id != "" {
		ask(&g.nextState, asked.dkimName(asked.next.id), sameKey(asked.next.record))
	}
	all.Wait()
}

// pause is the time to the next check: short while somebody waits for the
// domain, an hour once it is settled.
func pause(g registration, answered bool, now time.Time) time.Duration {
	wait := waiting(now.Sub(g.createdAt))
	switch {
	case g.state == Verified && answered:
		wait = time.Hour
	case g.state == Verified:
		wait = 5 * time.Minute
	}
	if g.next.id != "" {
		wait = min(wait, waiting(now.Sub(g.nextAt.Time)))
	}
	return wait
}

func waiting(age time.Duration) time.Duration {
	switch {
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
func (r *Registry) open(k key) (*rsa.PrivateKey, []byte, error) {
	plain, err := r.vault.Open(idName+k.id, k.sealed)
	if err != nil {
		return nil, nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(plain)
	if err != nil {
		return nil, nil, errors.New("senderdomain: the opened value is no key")
	}
	private, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("senderdomain: the opened key has another type")
	}
	return private, plain, nil
}

// of returns the registration of this caller. One that another account made
// under the same name is none, and one without an account belongs to nobody:
// its owner names the domain again and proves it with a new key.
func (r *Registry) of(ctx context.Context, callerID, account string) (registration, error) {
	g, err := scan(r.db.QueryRowContext(ctx, `SELECT `+columns+` FROM sender_domains WHERE caller_id = $1`, callerID))
	if err == nil && (account == "" || g.account != account) {
		return registration{}, ErrNotFound
	}
	return g, err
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
