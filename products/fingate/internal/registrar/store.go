package registrar

// The tables the registrar writes and the partner portal reads, in PostgreSQL.
//
// Open applies the migrations of the folder migrations, each at most once, under an advisory
// lock of the registrar's own; registrar_migrations records them. Every lease, every fence on a
// lease and every time of a signing is the database's clock (now() in the statement), never the
// registrar's, so two registrars whose clocks differ still agree on who holds a request. The clock
// given to Open stamps only updated_at and applied_at; times are stored to the microsecond.

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// migrationLock is the key of the advisory lock taken while the migrations are applied.
const migrationLock = 0x7265676973747261 // "registra"

// RequestsChannel is the channel a new certificate request is announced on.
const RequestsChannel = "registrar_certificate_requests"

// Lease is how long a claimed request is kept from another registrar.
const Lease = 2 * time.Minute

// ErrClaimLost is the answer to an outcome written for a request the caller no longer holds:
// its lease ran out, or another registrar claimed it since. Nothing is written.
var ErrClaimLost = errors.New("the claim on the request is lost: its lease ran out or another registrar holds it")

// ErrClientChanged is the answer to a client row written after another pass wrote the row since
// it was read: nothing is written.
var ErrClientChanged = errors.New("the client's row changed since it was read")

var migrationName = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

// Store is the registrar's tables in one database. It is safe for concurrent use. Each Store
// claims requests under a holder name of its own, drawn at random when it opens.
type Store struct {
	pool   *pgxpool.Pool
	now    func() time.Time
	holder string
}

// Request is one pending certificate request, claimed by Holder until Until.
type Request struct {
	ID            int64
	PartnerID     string
	ApplicationID string
	Text          string
	Holder        string
	Until         time.Time
}

// ClientRow is one row of registrar_clients: the request the registrar writes as a
// PartnerClient object, and the organization controller's answer to it. Desired is active or
// suspended; State is requested, ready or refused; Message is the controller's reason, or why
// the client is suspended.
type ClientRow struct {
	ClientID      string
	PartnerID     string
	ApplicationID string
	RedirectURIs  []string
	Thumbprint    string
	Desired       string
	State         string
	Message       string
}

// equal reports whether r and o are the same row.
func (r ClientRow) equal(o ClientRow) bool {
	return r.ClientID == o.ClientID && r.PartnerID == o.PartnerID && r.ApplicationID == o.ApplicationID &&
		slices.Equal(r.RedirectURIs, o.RedirectURIs) && r.Thumbprint == o.Thumbprint &&
		r.Desired == o.Desired && r.State == o.State && r.Message == o.Message
}

// Open connects to the database at url, applies the migrations and returns the store. now may be
// nil: time.Now.
func Open(ctx context.Context, url string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("registrar store: draw the holder name: %w", err)
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("registrar store: %w", err)
	}
	s := &Store{pool: pool, now: now, holder: hex.EncodeToString(id[:])}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Close closes every connection of the store.
func (s *Store) Close() { s.pool.Close() }

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) stamp() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

type migrationFile struct {
	version int
	name    string
}

// migrationFiles lists the folder migrations of fsys in order, and refuses a file not named
// <four digits>_<name>.sql or a numbering that does not run 0001, 0002 and on without a gap.
func migrationFiles(fsys fs.FS) ([]migrationFile, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("registrar store: %w", err)
	}
	var out []migrationFile
	for _, e := range entries {
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("registrar store: migration file %q is not named <four digits>_<name>.sql", e.Name())
		}
		v, _ := strconv.Atoi(m[1])
		out = append(out, migrationFile{version: v, name: e.Name()})
	}
	// fs.ReadDir gives the names in order, and four digits sort as their numbers do.
	for i, f := range out {
		if f.version != i+1 {
			return nil, fmt.Errorf("registrar store: migration %s is not number %04d: the numbers start at 0001 and have no gap", f.name, i+1)
		}
	}
	return out, nil
}

func (s *Store) migrate(ctx context.Context) error {
	files, err := migrationFiles(migrations)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(migrationLock)); err != nil {
			return fmt.Errorf("registrar store: lock the migrations: %w", err)
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS registrar_migrations (
			version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL)`); err != nil {
			return fmt.Errorf("registrar store: create registrar_migrations: %w", err)
		}
		rows, err := tx.Query(ctx, `SELECT version FROM registrar_migrations`)
		if err != nil {
			return fmt.Errorf("registrar store: read registrar_migrations: %w", err)
		}
		done, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return fmt.Errorf("registrar store: read registrar_migrations: %w", err)
		}
		for _, f := range files {
			if slices.Contains(done, f.version) {
				continue
			}
			sql, err := migrations.ReadFile("migrations/" + f.name)
			if err != nil {
				return fmt.Errorf("registrar store: %w", err)
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("registrar store: apply %s: %w", f.name, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO registrar_migrations (version, name, applied_at) VALUES ($1, $2, $3)`,
				f.version, f.name, s.stamp()); err != nil {
				return fmt.Errorf("registrar store: record %s: %w", f.name, err)
			}
		}
		return nil
	})
}

// Client reads the row of one client, runs change on it with no transaction open and no row
// locked, and writes the row change returns only while the row's version is still the one read;
// otherwise it writes nothing and returns ErrClientChanged. A client without a row is given an
// empty one with only its identifier; when change returns the row it was given, nothing is
// written, so an empty row is never stored.
func (s *Store) Client(ctx context.Context, clientID string, change func(ClientRow) ClientRow) error {
	row := ClientRow{ClientID: clientID}
	version := int64(-1)
	err := s.pool.QueryRow(ctx, `SELECT partner_id, application_id, redirect_uris, certificate_thumbprint, desired,
		state, message, version FROM registrar_clients WHERE client_id = $1`, clientID).
		Scan(&row.PartnerID, &row.ApplicationID, &row.RedirectURIs, &row.Thumbprint, &row.Desired, &row.State,
			&row.Message, &version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("registrar store: read the client %s: %w", clientID, err)
	}
	out := change(row)
	if out.equal(row) {
		return nil
	}
	query := `UPDATE registrar_clients SET partner_id = $2, application_id = $3, redirect_uris = $4,
		certificate_thumbprint = $5, desired = $6, state = $7, message = $8, updated_at = $9, version = version + 1
		WHERE client_id = $1 AND version = $10`
	if version < 0 {
		// A new client: its row is added only if no other pass added it meanwhile.
		query = `INSERT INTO registrar_clients (client_id, partner_id, application_id, redirect_uris,
			certificate_thumbprint, desired, state, message, updated_at)
			SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9 WHERE $10::bigint < 0 ON CONFLICT (client_id) DO NOTHING`
	}
	uris := out.RedirectURIs
	if uris == nil {
		uris = []string{}
	}
	tag, err := s.pool.Exec(ctx, query, clientID, out.PartnerID, out.ApplicationID, uris, out.Thumbprint,
		out.Desired, out.State, out.Message, s.stamp(), version)
	if err != nil {
		return fmt.Errorf("registrar store: write the client %s: %w", clientID, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("registrar store: client %s: %w", clientID, ErrClientChanged)
	}
	return nil
}

// State returns the recorded state of one client: suspended when the registrar asks for it to be
// suspended, else requested, ready or refused; "" when the registrar holds no row for it.
func (s *Store) State(ctx context.Context, clientID string) (string, error) {
	var st string
	err := s.pool.QueryRow(ctx, `SELECT CASE WHEN desired = 'suspended' THEN 'suspended' ELSE state END
		FROM registrar_clients WHERE client_id = $1`, clientID).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("registrar store: read the state of the client %s: %w", clientID, err)
	}
	return st, nil
}

// Clients returns the rows of registrar_clients, by client identifier. It is how the registrar
// knows its clients: the PartnerClient objects are written from these rows.
func (s *Store) Clients(ctx context.Context) ([]ClientRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT client_id, partner_id, application_id, redirect_uris,
		certificate_thumbprint, desired, state, message FROM registrar_clients ORDER BY client_id`)
	if err != nil {
		return nil, fmt.Errorf("registrar store: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ClientRow, error) {
		var c ClientRow
		err := r.Scan(&c.ClientID, &c.PartnerID, &c.ApplicationID, &c.RedirectURIs, &c.Thumbprint, &c.Desired,
			&c.State, &c.Message)
		return c, err
	})
}

// Claim takes the oldest pending request whose lease has run out by the database's clock or that
// no registrar holds, names this store its holder and keeps it for the Lease from the database's
// now. ok is false when there is none.
func (s *Store) Claim(ctx context.Context) (r Request, ok bool, err error) {
	err = s.pool.QueryRow(ctx, `UPDATE registrar_certificate_requests
		SET claimed_by = $1, claimed_until = now() + make_interval(secs => $2)
		WHERE id = (SELECT id FROM registrar_certificate_requests
			WHERE state = 'pending' AND (claimed_until IS NULL OR claimed_until <= now())
			ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, partner_id, application_id, request, claimed_by, claimed_until`, s.holder, Lease.Seconds()).
		Scan(&r.ID, &r.PartnerID, &r.ApplicationID, &r.Text, &r.Holder, &r.Until)
	if errors.Is(err, pgx.ErrNoRows) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, fmt.Errorf("registrar store: claim a request: %w", err)
	}
	r.Until = r.Until.UTC()
	return r, true, nil
}

// claimHeld is the condition every outcome is written under: the request is still pending, the
// claim r names is still the row's ($2 holder, $3 lease end), and its lease has not run out by
// the database's clock.
const claimHeld = `id = $1 AND state = 'pending' AND claimed_by = $2 AND claimed_until = $3 AND claimed_until > now()`

// Begin records, before the PKI is called, that the request r names is about to be signed, and
// returns the signing's identifier. It records it only while the claim is held and more of its
// lease remains, by the database's clock, than SignBound; otherwise it returns ErrClaimLost and
// the request is not signed.
func (s *Store) Begin(ctx context.Context, r Request) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `INSERT INTO registrar_signings (request_id, holder, lease_until)
		SELECT id, claimed_by, claimed_until FROM registrar_certificate_requests
		WHERE `+claimHeld+` AND claimed_until - now() > make_interval(secs => $4)
		RETURNING id`, r.ID, r.Holder, r.Until, SignBound.Seconds()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
	}
	if err != nil {
		return 0, fmt.Errorf("registrar store: record the signing of request %d: %w", r.ID, err)
	}
	return id, nil
}

// Signed commits the serial of the certificate the PKI signed for a signing, before the
// certificate is recorded on its request or answered to anyone.
func (s *Store) Signed(ctx context.Context, signing int64, serial string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE registrar_signings SET state = 'signed', serial = $2
		WHERE id = $1 AND state = 'signing'`, signing, serial)
	if err != nil {
		return fmt.Errorf("registrar store: record serial %s of signing %d: %w", serial, signing, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("registrar store: signing %d is not open: serial %s is not recorded", signing, serial)
	}
	return nil
}

// Issue records the certificate of a request and marks its signing issued, in one transaction,
// only while the caller still holds the claim r names and the signing is the signed one of the
// certificate's serial. Otherwise it writes nothing and returns ErrClaimLost: the certificate is
// not recorded and must not be answered; no client row holds it, so it is honoured nowhere.
func (s *Store) Issue(ctx context.Context, r Request, signing int64, c Issued) error {
	return s.inTx(ctx, fmt.Sprintf("record the certificate of request %d", r.ID), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE registrar_certificate_requests SET state = 'issued', message = '',
			certificate = $4, serial = $5, sha256 = $6, not_after = $7, finished_at = now(), claimed_until = NULL
			WHERE `+claimHeld, r.ID, r.Holder, r.Until, c.PEM, c.Serial, c.SHA256, c.NotAfter)
		if err != nil {
			return fmt.Errorf("registrar store: record the certificate of request %d: %w", r.ID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
		}
		tag, err = tx.Exec(ctx, `UPDATE registrar_signings SET state = 'issued'
			WHERE id = $1 AND request_id = $2 AND state = 'signed' AND serial = $3`, signing, r.ID, c.Serial)
		if err != nil {
			return fmt.Errorf("registrar store: record the certificate of request %d: %w", r.ID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("registrar store: request %d: signing %d of serial %s is no longer open: %w", r.ID, signing, c.Serial, ErrClaimLost)
		}
		return nil
	})
}

// Refuse records why a request is refused, only while the caller still holds the claim r names;
// erase empties its text, for a request that held a private key. A signing of this claim that
// the PKI refused is marked refused in the same transaction. Zero rows changed is ErrClaimLost.
func (s *Store) Refuse(ctx context.Context, r Request, message string, erase bool) error {
	return s.inTx(ctx, fmt.Sprintf("refuse request %d", r.ID), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE registrar_certificate_requests SET state = 'refused', message = $4,
			request = CASE WHEN $5 THEN '' ELSE request END, finished_at = now(), claimed_until = NULL
			WHERE `+claimHeld, r.ID, r.Holder, r.Until, message, erase)
		if err != nil {
			return fmt.Errorf("registrar store: refuse request %d: %w", r.ID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
		}
		if _, err := tx.Exec(ctx, `UPDATE registrar_signings SET state = 'refused'
			WHERE request_id = $1 AND holder = $2 AND lease_until = $3 AND state = 'signing'`, r.ID, r.Holder, r.Until); err != nil {
			return fmt.Errorf("registrar store: refuse request %d: %w", r.ID, err)
		}
		return nil
	})
}

// inTx runs f in one transaction; a failure to begin or commit it is told as what.
func (s *Store) inTx(ctx context.Context, what string, f func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("registrar store: %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("registrar store: %s: %w", what, err)
	}
	return nil
}

// Held is how long, by the database's clock, until the first lease on a pending request runs
// out; ok is false when no pending request is held.
func (s *Store) Held(ctx context.Context) (time.Duration, bool, error) {
	var ms *float64
	err := s.pool.QueryRow(ctx, `SELECT (EXTRACT(EPOCH FROM min(claimed_until) - now()) * 1000)::float8
		FROM registrar_certificate_requests WHERE state = 'pending' AND claimed_until > now()`).Scan(&ms)
	if err != nil {
		return 0, false, fmt.Errorf("registrar store: find the first lease to run out: %w", err)
	}
	if ms == nil {
		return 0, false, nil
	}
	return time.Duration(*ms * float64(time.Millisecond)), true, nil
}

// Listen sends on wake, without blocking, once as soon as it listens (for the requests added
// while no connection listened) and then each time a request is added, until ctx ends or the
// connection fails. It holds one connection of its own.
func (s *Store) Listen(ctx context.Context, wake chan<- struct{}) error {
	c, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("registrar store: listen: %w", err)
	}
	conn := c.Hijack()
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+RequestsChannel); err != nil {
		return fmt.Errorf("registrar store: listen: %w", err)
	}
	for {
		select {
		case wake <- struct{}{}:
		default:
		}
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return fmt.Errorf("registrar store: listen: %w", err)
		}
	}
}
