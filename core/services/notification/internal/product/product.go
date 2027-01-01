// Package product holds what a product tells this service about itself: the name
// its recipients read, and its own notice types.
package product

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// The answers a caller of the registry must tell apart.
var (
	ErrNotFound    = errors.New("notice type not found")
	ErrInvalidName = errors.New("invalid display name")
	ErrTooMany     = errors.New("too many registrations")
)

// The limits keep one Organization from filling the database, and from getting
// more quota with ever more service accounts.
const (
	maxCallers  = 20  // per Organization
	maxTypes    = 50  // in use, per caller
	maxVersions = 200 // per caller, with the retired ones that a notice still needs
	// The versions of an Organization, also those of callers that gave their place away.
	maxKept     = maxCallers * maxVersions
	keepRetired = time.Hour
)

// Type is the version in use of one notice type.
type Type struct {
	*catalogue.Product
	ID         string
	CallerName string // the display name of its caller
}

// Postgres is the registry.
type Postgres struct {
	db    *sql.DB
	clock clock.Clock
}

// NewPostgres returns the registry on the database of the service.
func NewPostgres(db *sql.DB, c clock.Clock) *Postgres { return &Postgres{db: db, clock: c} }

// Rename sets the display name of the caller. It is one line that cannot look
// like an address.
func (p *Postgres) Rename(ctx context.Context, c caller.Caller, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 || strings.ContainsAny(name, "@<>") ||
		strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ErrInvalidName
	}
	return p.registered(ctx, c, func(tx *sql.Tx, now time.Time) error {
		_, err := tx.ExecContext(ctx, `UPDATE product_callers SET display_name = $2, named_at = $3,
			updated_at = CASE WHEN display_name = $2 THEN updated_at ELSE $3 END
			WHERE id = $1`, c.ID, name, now)
		return err
	})
}

// Put registers a type or its next version. The same definition again only
// confirms it, so that the deletion of an older Organization leaves it.
func (p *Postgres) Put(ctx context.Context, c caller.Caller, name string, definition []byte) error {
	if _, err := catalogue.NewProduct(c.Organization(), name, definition); err != nil {
		return err
	}
	return p.registered(ctx, c, func(tx *sql.Tx, now time.Time) error {
		var same bool
		err := tx.QueryRowContext(ctx, `SELECT definition = $3::jsonb FROM notice_types
			WHERE caller_id = $1 AND name = $2 AND retired_at IS NULL`, c.ID, name, string(definition)).Scan(&same)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if same {
			_, err := tx.ExecContext(ctx, `UPDATE notice_types SET confirmed_at = $3
				WHERE caller_id = $1 AND name = $2 AND retired_at IS NULL`, c.ID, name, now)
			return err
		}
		if err := retire(ctx, tx, c.ID, name, now, nil); err != nil {
			return err
		}
		var kept, versions, inUse int
		if err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE caller_id = $1),
				count(*) FILTER (WHERE caller_id = $1 AND retired_at IS NULL)
			FROM notice_types WHERE caller_id IN (SELECT id FROM product_callers WHERE organization = $2)`,
			c.ID, c.Organization()).Scan(&kept, &versions, &inUse); err != nil {
			return err
		}
		if kept >= maxKept || versions >= maxVersions || inUse >= maxTypes {
			return ErrTooMany
		}
		id, err := store.NewID(now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO notice_types (id, caller_id, name, definition, created_at, confirmed_at)
			VALUES ($1, $2, $3, $4::jsonb, $5, $5)`, id, c.ID, name, string(definition), now)
		return err
	})
}

// Remove ends a type. Notices that were accepted with it still go out.
func (p *Postgres) Remove(ctx context.Context, c caller.Caller, name string) error {
	return p.inTx(ctx, func(tx *sql.Tx) error {
		return retire(ctx, tx, c.ID, name, p.clock.Now().UTC(), ErrNotFound)
	})
}

func retire(ctx context.Context, tx *sql.Tx, callerID, name string, now time.Time, none error) error {
	res, err := tx.ExecContext(ctx, `UPDATE notice_types SET retired_at = $3
		WHERE caller_id = $1 AND name = $2 AND retired_at IS NULL`, callerID, name, now)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err != nil || rows > 0 {
		return err
	}
	return none
}

// Get returns one type of this caller. The type of another caller is not found.
func (p *Postgres) Get(ctx context.Context, c caller.Caller, name string) (Type, error) {
	types, err := p.read(ctx, c, &name)
	if err == nil && len(types) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Type{}, err
	}
	return types[0], nil
}

// List returns the types of this caller by name.
func (p *Postgres) List(ctx context.Context, c caller.Caller) ([]Type, error) {
	return p.read(ctx, c, nil)
}

// read returns the types of this caller, or the one with this name.
func (p *Postgres) read(ctx context.Context, c caller.Caller, only *string) ([]Type, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT t.id, t.name, t.definition, c.display_name
		FROM notice_types t JOIN product_callers c ON c.id = t.caller_id
		WHERE t.caller_id = $1 AND t.retired_at IS NULL AND ($2::text IS NULL OR t.name = $2)
		ORDER BY t.name`, c.ID, only)
	if err != nil {
		return nil, clean(err)
	}
	defer func() { _ = rows.Close() }()
	var out []Type
	for rows.Next() {
		var t Type
		var name string
		var definition []byte
		if err := rows.Scan(&t.ID, &name, &definition, &t.CallerName); err != nil {
			return nil, clean(err)
		}
		if t.Product, err = catalogue.NewProduct(c.Organization(), name, definition); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, clean(rows.Err())
}

// registered runs do with the caller's row in place. The lock makes the
// registrations of one Organization wait for each other, so the limits hold.
//
// A caller holds one of the places with a type in use or a sender domain, and
// for an hour after its last type or its name: without the hour, ever new
// service accounts would give more quota. A version that only a notice still
// needs holds no place.
func (p *Postgres) registered(ctx context.Context, c caller.Caller, do func(*sql.Tx, time.Time) error) error {
	organization := c.Organization()
	if organization == "" {
		return caller.ErrForbidden
	}
	now := p.clock.Now().UTC()
	old := now.Add(-keepRetired)
	return p.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockOrganization(ctx, tx, organization); err != nil {
			return err
		}
		// The hour covers a notice that intake checked and has not stored yet.
		if _, err := tx.ExecContext(ctx, `DELETE FROM notice_types t WHERE retired_at <= $2
			AND caller_id IN (SELECT id FROM product_callers WHERE organization = $1)
			AND NOT EXISTS (SELECT 1 FROM notices WHERE notice_type_id = t.id)`, organization, old); err != nil {
			return err
		}
		var known, holds bool
		var others, holders int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE id = $2) > 0, count(*) FILTER (WHERE id = $2 AND holds) > 0,
				count(*) FILTER (WHERE id <> $2), count(*) FILTER (WHERE id <> $2 AND holds)
			FROM (SELECT id, updated_at > $3 OR EXISTS (SELECT 1 FROM notice_types
					WHERE caller_id = p.id AND (retired_at IS NULL OR retired_at > $3))
				OR EXISTS (SELECT 1 FROM sender_domains WHERE caller_id = p.id) AS holds
				FROM product_callers p WHERE organization = $1) callers`,
			organization, c.ID, old).Scan(&known, &holds, &others, &holders); err != nil {
			return err
		}
		if !holds && holders >= maxCallers {
			return ErrTooMany
		}
		if !known && others >= maxCallers {
			if _, err := tx.ExecContext(ctx, `DELETE FROM product_callers p WHERE organization = $1 AND updated_at <= $2
				AND NOT EXISTS (SELECT 1 FROM notice_types WHERE caller_id = p.id)
				AND NOT EXISTS (SELECT 1 FROM sender_domains WHERE caller_id = p.id)`, organization, old); err != nil {
				return err
			}
		}
		if !known {
			if _, err := tx.ExecContext(ctx, `INSERT INTO product_callers (id, organization, display_name, created_at, updated_at, named_at)
				VALUES ($1, $2, $3, $4, $4, $4)`, c.ID, organization, c.DisplayName, now); err != nil {
				return err
			}
		}
		return do(tx, now)
	})
}

// lockOrganization makes the registrations of one Organization, and its
// deletion, wait for each other until tx ends.
func lockOrganization(ctx context.Context, tx *sql.Tx, slug string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, slug)
	return err
}

func (p *Postgres) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return clean(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return clean(err)
	}
	return clean(tx.Commit())
}

// clean keeps the server's own text out of the logs: it can repeat a value.
func clean(err error) error {
	var refused *pq.Error
	if errors.As(err, &refused) {
		return fmt.Errorf("product: the database refused a statement (%s)", refused.Code)
	}
	return err
}
