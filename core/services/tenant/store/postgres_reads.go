package store

import (
	"context"
	"database/sql"
	"fmt"
)

// The reads. They take no lock, and a change never waits for one. In the steps
// of a launch they see what that launch has written. An error that came because
// the caller's time ended is ErrReadEnded; an answer is always a whole one.

// list returns what the query finds, an empty list for nothing.
func list[T any](ctx context.Context, s *Tables, read func(interface{ Scan(...any) error }) (T, error), query string, args ...any) ([]T, error) {
	tx := s.transactionOf(ctx)
	var rows *sql.Rows
	var err error
	if tx != nil {
		rows, err = tx.tx.QueryContext(ctx, query, args...)
	} else {
		rows, err = s.db.QueryContext(ctx, query, args...)
	}
	found := []T{}
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			one, err := read(rows)
			if err != nil {
				return nil, unanswered(ctx, err)
			}
			found = append(found, one)
		}
		err = rows.Err()
	}
	if err != nil {
		if tx != nil {
			err = tx.ends(err)
		}
		return nil, unanswered(ctx, err)
	}
	return found, nil
}

// records is list for the records that fulfil the rest of a query.
func (s *Tables) records(ctx context.Context, where string, args ...any) ([]Tenant, error) {
	return list(ctx, s, func(from interface{ Scan(...any) error }) (Tenant, error) {
		r, err := scan(from)
		if err != nil {
			return Tenant{}, err
		}
		return *r.Tenant, nil
	}, `SELECT `+columns+` FROM organizations `+where, args...)
}

// GetTenant returns the record of the Organization, nil when there is none.
func (s *Tables) GetTenant(ctx context.Context, id string) (*Tenant, error) {
	found, err := s.records(ctx, `WHERE id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("store: get tenant %s: %w", id, err)
	}
	if len(found) == 0 {
		return nil, nil
	}
	return &found[0], nil
}

// TenantsBySlug is Organizations.TenantsBySlug.
func (s *Tables) TenantsBySlug(ctx context.Context, slug string) ([]Tenant, error) {
	found, err := s.records(ctx, `WHERE slug = $1 ORDER BY created_at, id`, slug)
	if err != nil {
		return nil, fmt.Errorf("store: tenants by slug %s: %w", slug, err)
	}
	return found, nil
}

// byName is the order in which the document store sorts a name.
const byName = ` ORDER BY data->>'name' COLLATE "C", id`

// ListTenantsByOwner returns the Organizations that the user is a member of and
// that are not deleted.
func (s *Tables) ListTenantsByOwner(ctx context.Context, ownerID string) ([]Tenant, error) {
	found, err := s.records(ctx, `WHERE status <> 'deleted' AND id IN
		(SELECT organization_id FROM organization_members WHERE user_id = $1 AND user_id <> '')`+byName, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list tenants by owner: %w", err)
	}
	return found, nil
}

// ListOwnedOrganizations returns the Organizations whose owner is the user and
// that are not deleted.
func (s *Tables) ListOwnedOrganizations(ctx context.Context, userID string) ([]Tenant, error) {
	found, err := s.records(ctx, `WHERE owner_id = $1 AND status <> 'deleted' ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list Organizations owned by %s: %w", userID, err)
	}
	return found, nil
}

// ListAllTenants returns one page of all Organizations, the newest first, and
// how many there are. limit 0 is the whole rest, as in the document store.
func (s *Tables) ListAllTenants(ctx context.Context, offset, limit int) ([]Tenant, int64, error) {
	totals, err := list(ctx, s, func(from interface{ Scan(...any) error }) (n int64, err error) {
		return n, from.Scan(&n)
	}, `SELECT count(*) FROM organizations`)
	if err != nil {
		return nil, 0, fmt.Errorf("store: count tenants: %w", err)
	}
	found, err := s.records(ctx, `ORDER BY created_at DESC, id OFFSET $1 LIMIT NULLIF($2, 0)`, offset, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list all tenants: %w", err)
	}
	return found, totals[0], nil
}

// SearchTenants returns the Organizations whose name or slug contains the text
// query, in any spelling of its letters. The text is taken as it is; the
// document store reads it as a pattern.
func (s *Tables) SearchTenants(ctx context.Context, query string) ([]Tenant, error) {
	found, err := s.records(ctx, `WHERE strpos(lower(data->>'name'), lower($1)) > 0 OR strpos(lower(slug), lower($1)) > 0`+byName, query)
	if err != nil {
		return nil, fmt.Errorf("store: search tenants: %w", err)
	}
	return found, nil
}

// ListMembers returns the members of the Organization, the oldest first.
func (s *Tables) ListMembers(ctx context.Context, tenantID string) ([]Member, error) {
	found, err := list(ctx, s, scanMember,
		`SELECT `+memberColumns+` FROM organization_members WHERE organization_id = $1 ORDER BY joined_at, id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store: list members for %s: %w", tenantID, err)
	}
	return found, nil
}

// GetMemberRole returns the role of a person in an Organization, "" for nobody.
func (s *Tables) GetMemberRole(ctx context.Context, tenantID, userID string) (string, error) {
	found, err := list(ctx, s, func(from interface{ Scan(...any) error }) (role string, err error) {
		return role, from.Scan(&role)
	}, `SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2 AND user_id <> ''`, tenantID, userID)
	if err != nil {
		return "", fmt.Errorf("store: get member role: %w", err)
	}
	if len(found) == 0 {
		return "", nil
	}
	return found[0], nil
}
