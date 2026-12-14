package portal

import (
	"context"
	"embed"
	"encoding/json"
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

const migrationLock = 0x706f7274616c // "portal"

var migrationName = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

// Request is one row of onboarding_request as its submitter sees it.
type Request struct {
	ID          int64           `json:"id"`
	PartnerID   string          `json:"partnerId"`
	LegalName   string          `json:"legalName"`
	Application json.RawMessage `json:"application"` // the Submission as submitted
	State       string          `json:"state"`       // submitted, approved or declined
	CreatedAt   time.Time       `json:"createdAt"`
	DecidedAt   *time.Time      `json:"decidedAt"`
	Registrar   *Registration   `json:"registrar,omitempty"` // approved rows only
}

// Registration is what the registrar holds for the client of an approved request.
type Registration struct {
	ClientID           string `json:"clientId"` // as the registrar wrote it; empty while it holds no row
	Client             string `json:"client"`   // suspended, requested, ready or refused; empty while the registrar holds no row
	ClientMessage      string `json:"clientMessage"`
	Certificate        string `json:"certificate"` // pending, issued or refused; empty without a certificate request
	CertificateMessage string `json:"certificateMessage"`
	CertificatePEM     string `json:"certificatePem"` // the issued certificate
}

// Requests keeps the onboarding requests.
type Requests interface {
	Create(ctx context.Context, submittedBy string, s Submission) (Request, error)
	Mine(ctx context.Context, submittedBy string) ([]Request, error)
}

// Store keeps the onboarding requests in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// Open connects to the database at url and applies the migrations. now may be nil: time.Now.
func Open(ctx context.Context, url string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("portal store: %w", err)
	}
	s := &Store{pool: pool, now: now}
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

func (s *Store) migrate(ctx context.Context) error {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("portal store: %w", err)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(migrationLock)); err != nil {
			return fmt.Errorf("portal store: lock the migrations: %w", err)
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS portal_migrations (
			version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL)`); err != nil {
			return fmt.Errorf("portal store: create portal_migrations: %w", err)
		}
		rows, err := tx.Query(ctx, `SELECT version FROM portal_migrations`)
		if err != nil {
			return fmt.Errorf("portal store: read portal_migrations: %w", err)
		}
		done, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return fmt.Errorf("portal store: read portal_migrations: %w", err)
		}
		// fs.ReadDir gives the names in order, and four digits sort as their numbers do.
		for i, e := range entries {
			v := 0
			if m := migrationName.FindStringSubmatch(e.Name()); m != nil {
				v, _ = strconv.Atoi(m[1])
			}
			if v != i+1 {
				return fmt.Errorf("portal store: migration %q is not number %04d of <four digits>_<name>.sql", e.Name(), i+1)
			}
			if slices.Contains(done, i+1) {
				continue
			}
			sql, err := migrations.ReadFile("migrations/" + e.Name())
			if err != nil {
				return fmt.Errorf("portal store: %w", err)
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("portal store: apply %s: %w", e.Name(), err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO portal_migrations (version, name, applied_at) VALUES ($1, $2, $3)`,
				i+1, e.Name(), s.now().UTC()); err != nil {
				return fmt.Errorf("portal store: record %s: %w", e.Name(), err)
			}
		}
		return nil
	})
}

// Create stores one submitted request and nothing else.
func (s *Store) Create(ctx context.Context, submittedBy string, sub Submission) (Request, error) {
	app, err := json.Marshal(sub)
	if err != nil {
		return Request{}, fmt.Errorf("portal store: %w", err)
	}
	r := Request{PartnerID: sub.PartnerID, LegalName: sub.LegalName, Application: app, State: "submitted",
		CreatedAt: s.now().UTC().Truncate(time.Microsecond)}
	err = s.pool.QueryRow(ctx, `INSERT INTO onboarding_request (partner_id, legal_name, application, submitted_by, created_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, r.PartnerID, r.LegalName, app, submittedBy, r.CreatedAt).Scan(&r.ID)
	if err != nil {
		return Request{}, fmt.Errorf("portal store: store the request: %w", err)
	}
	return r, nil
}

// Mine returns the latest 100 requests of one submitter, newest first. An approved request
// carries what the registrar holds for its client.
func (s *Store) Mine(ctx context.Context, submittedBy string) ([]Request, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, partner_id, legal_name, application, state, created_at, decided_at
		FROM onboarding_request WHERE submitted_by = $1 ORDER BY id DESC LIMIT 100`, submittedBy)
	if err != nil {
		return nil, fmt.Errorf("portal store: read the requests: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Request, error) {
		var r Request
		err := row.Scan(&r.ID, &r.PartnerID, &r.LegalName, &r.Application, &r.State, &r.CreatedAt, &r.DecidedAt)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("portal store: read the requests: %w", err)
	}
	for i := range out {
		if out[i].State != "approved" {
			continue
		}
		g, err := s.registration(ctx, out[i])
		if err != nil {
			return nil, err
		}
		out[i].Registrar = g
	}
	return out, nil
}

// registration reads what the registrar holds for the client of an approved request.
func (s *Store) registration(ctx context.Context, r Request) (*Registration, error) {
	var sub Submission
	_ = json.Unmarshal(r.Application, &sub)
	app := sub.Application
	var g Registration
	// The registrar names the client <partner>.<application>.<namespace>, so its row is found
	// by the partner and the application, and the client id is the one it wrote. A suspended
	// client may not sign in whatever its state, so suspended comes first, as the registrar's
	// own reader has it.
	err := s.pool.QueryRow(ctx, `SELECT coalesce(c.client_id, ''),
			coalesce(CASE WHEN c.desired = 'suspended' THEN 'suspended' ELSE c.state END, ''), coalesce(c.message, ''),
			coalesce(q.state, ''), coalesce(q.message, ''), coalesce(q.certificate, '')
		FROM (SELECT 1) AS one
		LEFT JOIN LATERAL (SELECT client_id, desired, state, message FROM registrar_clients
			WHERE partner_id = $1 AND application_id = $2 ORDER BY client_id LIMIT 1) c ON true
		LEFT JOIN LATERAL (SELECT state, message, certificate FROM registrar_certificate_requests
			WHERE partner_id = $1 AND application_id = $2 ORDER BY id DESC LIMIT 1) q ON true`,
		r.PartnerID, app.ID).Scan(&g.ClientID, &g.Client, &g.ClientMessage, &g.Certificate, &g.CertificateMessage, &g.CertificatePEM)
	if err != nil {
		return nil, fmt.Errorf("portal store: read the registrar status of %s.%s: %w", r.PartnerID, app.ID, err)
	}
	return &g, nil
}
