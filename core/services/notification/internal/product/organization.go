package product

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// ErrNoOrganization is a deletion that names no Organization or no time.
var ErrNoOrganization = errors.New("product: the deletion names no Organization or no time")

// slugs are the names an Organization can have. None holds a wildcard of LIKE.
var slugs = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// noticesAtOnce bounds one transaction of a deletion.
const noticesAtOnce = 500

// DeleteOrganization removes what the callers of an Organization left here up
// to the time of its deletion: their notices, types, names and sender domains,
// and with forget their counters. What a later Organization of the same name
// sent or registered itself is younger and stays.
//
// Younger is decided by times that no caller can set: this service's clock
// wrote the row, the organization-controller's the deletion.
//
// The sender domains go first and wait for no other store: a later
// Organization, or anybody else, must not meet the former one's key because the
// counters are away.
//
// Each step is a transaction of its own and forget runs before its commit. So
// a run that was cut, or whose forget failed, has either done a step whole or
// not at all; the next run does the rest, and one more finds nothing.
func (p *Postgres) DeleteOrganization(ctx context.Context, slug string, deleted time.Time, forget func(context.Context, []string) error) error {
	if !slugs.MatchString(slug) || deleted.IsZero() {
		return ErrNoOrganization
	}
	if err := p.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockOrganization(ctx, tx, slug); err != nil {
			return err
		}
		// The sealed private keys are in this row and nowhere else, and each mail
		// reads it anew. The age of the domain decides, not that of its caller,
		// and neither naming the same domain again nor a new key makes it
		// younger: only a new registration counts for a later Organization.
		_, err := tx.ExecContext(ctx, `DELETE FROM sender_domains WHERE created_at <= $2
			AND caller_id IN (SELECT id FROM product_callers WHERE organization = $1)`, slug, deleted)
		return err
	}); err != nil {
		return err
	}
	for {
		var notices int
		err := p.inTx(ctx, func(tx *sql.Tx) error {
			ids, callers, err := noticesOf(ctx, tx, slug, deleted)
			notices = len(ids)
			if err != nil || notices == 0 {
				return err
			}
			if err := store.DeleteNotices(ctx, tx, ids); err != nil {
				return err
			}
			return forget(ctx, callers)
		})
		if err != nil {
			return err
		}
		if notices < noticesAtOnce {
			break
		}
	}
	return p.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockOrganization(ctx, tx, slug); err != nil {
			return err
		}
		const old = ` WHERE confirmed_at <= $2 AND caller_id IN (SELECT id FROM product_callers WHERE organization = $1)`
		// A notice taken after the deletion can still need its text: such a
		// version is out of use, and the next registration removes it.
		if _, err := tx.ExecContext(ctx, `UPDATE notice_types SET retired_at = $3`+old+` AND retired_at IS NULL`,
			slug, deleted, p.clock.Now().UTC()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM notice_types t`+old+`
			AND NOT EXISTS (SELECT 1 FROM notices WHERE notice_type_id = t.id)`, slug, deleted); err != nil {
			return err
		}
		var callers []string
		if err := tx.QueryRowContext(ctx, `WITH gone AS (DELETE FROM product_callers p WHERE organization = $1 AND named_at <= $2
				AND NOT EXISTS (SELECT 1 FROM notice_types WHERE caller_id = p.id)
				AND NOT EXISTS (SELECT 1 FROM sender_domains WHERE caller_id = p.id) RETURNING id)
			SELECT COALESCE(array_agg(id), '{}') FROM gone`, slug, deleted).Scan(pq.Array(&callers)); err != nil {
			return err
		}
		// A caller that stays has types or a domain of the later Organization, but
		// the name is the older one's: it gets the name a new caller starts with.
		if _, err := tx.ExecContext(ctx, `UPDATE product_callers SET display_name = organization
			WHERE organization = $1 AND named_at <= $2`, slug, deleted); err != nil {
			return err
		}
		if len(callers) == 0 {
			return nil
		}
		return forget(ctx, callers)
	})
}

// noticesOf returns some notices of the Organization and the callers they are of.
func noticesOf(ctx context.Context, tx *sql.Tx, slug string, until time.Time) (ids, callers []string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, caller_id FROM notices
		WHERE caller_kind = 'organization' AND caller_id LIKE $1 AND created_at <= $2 ORDER BY id LIMIT $3`,
		"organization/"+slug+"/%", until, noticesAtOnce)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	for rows.Next() {
		var id, of string
		if err := rows.Scan(&id, &of); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		if !seen[of] {
			seen[of] = true
			callers = append(callers, of)
		}
	}
	return ids, callers, rows.Err()
}
