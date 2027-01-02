package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ErrAlreadyMember says that the person is a member of the Organization with
// another role. Nothing was written.
var ErrAlreadyMember = errors.New("store: already a member with another role")

const memberColumns = "id, organization_id, user_id, email, role, joined_at"

func scanMember(from interface{ Scan(...any) error }) (Member, error) {
	var m Member
	err := from.Scan(&m.ID, &m.TenantID, &m.UserID, &m.Email, &m.Role, &m.JoinedAt)
	m.JoinedAt = m.JoinedAt.UTC()
	return m, err
}

// AddMember writes a member row. A person is a member once: the same call again
// changes nothing and gives back the row that is there, and one with another
// role is refused (ErrAlreadyMember).
//
// A row without a user id is an open invitation. One more for the same mail
// address, in any spelling of its letters, changes the open one and adds none;
// of several open ones, which an older record may have, the oldest. That is
// decided while the Organization is held, so two invitations at the same moment
// leave one.
func (s *Tables) AddMember(ctx context.Context, m *Member) error {
	given := *m
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		*m = given
		cur, err := tx.hold(ctx, m.TenantID)
		if err != nil {
			return err
		}
		if cur == nil {
			return fmt.Errorf("%w: %s", ErrTenantNotFound, m.TenantID)
		}
		return tx.addMember(ctx, m)
	})
	if err != nil {
		return fmt.Errorf("store: add member: %w", err)
	}
	return nil
}

// addMember is AddMember for the Organization that the transaction holds or has
// just created.
func (tx *transaction) addMember(ctx context.Context, m *Member) error {
	if m.ID == "" {
		m.ID = uuid.New().String()
	}
	if m.JoinedAt.IsZero() {
		m.JoinedAt = tx.tables.now()
	}
	if m.UserID != "" {
		there, err := tx.member(ctx, `organization_id = $1 AND user_id = $2`, m.TenantID, m.UserID)
		if err != nil {
			return err
		}
		if there != nil {
			if there.Role != m.Role {
				return fmt.Errorf("%w: %s", ErrAlreadyMember, there.Role)
			}
			*m = *there
			return nil
		}
	}
	if m.Email != "" {
		open, err := tx.member(ctx, `organization_id = $1 AND user_id = '' AND lower(email) = lower($2)`, m.TenantID, m.Email)
		if err != nil {
			return err
		}
		if open != nil {
			m.ID, m.JoinedAt = open.ID, open.JoinedAt
			_, err := tx.exec(ctx, `UPDATE organization_members SET user_id = $2, email = $3, role = $4 WHERE id = $1`,
				m.ID, m.UserID, m.Email, m.Role)
			return err
		}
	}
	_, err := tx.exec(ctx, `INSERT INTO organization_members (`+memberColumns+`) VALUES ($1, $2, $3, $4, $5, $6)`,
		m.ID, m.TenantID, m.UserID, m.Email, m.Role, m.JoinedAt)
	return err
}

// member is the oldest member row that fulfils the condition, nil for none.
func (tx *transaction) member(ctx context.Context, condition string, args ...any) (*Member, error) {
	m, err := scanMember(tx.tx.QueryRowContext(ctx, `SELECT `+memberColumns+` FROM organization_members WHERE `+condition+
		` ORDER BY joined_at, id LIMIT 1`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, tx.ends(err)
	}
	return &m, nil
}

// role is the role of a person in the Organization that the transaction holds,
// "" for nobody.
func (tx *transaction) role(ctx context.Context, tenantID, userID string) (string, error) {
	if userID == "" {
		return "", nil // the open invitations have no user id, and they are nobody
	}
	m, err := tx.member(ctx, `organization_id = $1 AND user_id = $2`, tenantID, userID)
	if err != nil || m == nil {
		return "", err
	}
	return m.Role, nil
}

// RemoveMember is Organizations.RemoveMember.
func (s *Tables) RemoveMember(ctx context.Context, tenantID, userID string, allowed func(role string) error) error {
	return s.write(ctx, func(ctx context.Context, tx *transaction) error {
		if _, err := tx.hold(ctx, tenantID); err != nil {
			return err
		}
		role, err := tx.role(ctx, tenantID, userID)
		if err != nil {
			return err
		}
		if err := allowed(role); err != nil {
			return err
		}
		if role == "" {
			return fmt.Errorf("store: member %s not found in tenant %s", userID, tenantID)
		}
		_, err = tx.exec(ctx, `DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, tenantID, userID)
		return err
	})
}

// DeleteMembersByTenant is Organizations.DeleteMembersByTenant. A member row
// cannot outlive its Organization here (foreign key), so for one that is gone
// there is nothing left to remove.
func (s *Tables) DeleteMembersByTenant(ctx context.Context, tenantID string) (n int64, applied bool, err error) {
	if tenantID == "" {
		return 0, false, nil
	}
	err = s.write(ctx, func(ctx context.Context, tx *transaction) error {
		n, applied = 0, false
		cur, err := tx.hold(ctx, tenantID)
		if err != nil || cur != nil && cur.Status != "deleted" {
			return err
		}
		applied = true
		n, err = tx.exec(ctx, `DELETE FROM organization_members WHERE organization_id = $1`, tenantID)
		return err
	})
	if err != nil {
		return 0, false, fmt.Errorf("store: delete members for tenant %s: %w", tenantID, err)
	}
	return n, applied, nil
}
