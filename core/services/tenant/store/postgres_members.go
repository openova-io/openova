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
// of several open ones, which an older record may have, the newest, because its
// role is the one that counts (InvitationsOf). That is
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

// member is the newest member row that fulfils the condition, nil for none.
func (tx *transaction) member(ctx context.Context, condition string, args ...any) (*Member, error) {
	m, err := scanMember(tx.tx.QueryRowContext(ctx, `SELECT `+memberColumns+` FROM organization_members WHERE `+condition+
		` ORDER BY joined_at DESC, id DESC LIMIT 1`, args...))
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

// MembershipsAndInvitations is Organizations.MembershipsAndInvitations.
func (s *Tables) MembershipsAndInvitations(ctx context.Context, userID string) ([]Member, error) {
	members, err := list(ctx, s, scanMember,
		`SELECT `+memberColumns+` FROM organization_members WHERE user_id IN ('', $1) ORDER BY joined_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list the rows of a person and the invitations: %w", err)
	}
	return members, nil
}

// InvitationsOf is Organizations.InvitationsOf. The address is compared as it
// stands: in lower case, a letter outside ASCII can become one inside it, and
// the address another person's.
func (s *Tables) InvitationsOf(ctx context.Context, email string) ([]Member, error) {
	if email == "" {
		return nil, nil
	}
	members, err := list(ctx, s, scanMember,
		`SELECT `+memberColumns+` FROM organization_members WHERE user_id = '' AND email = $1 ORDER BY joined_at DESC, id DESC`, email)
	if err != nil {
		return nil, fmt.Errorf("store: list invitations: %w", err)
	}
	return members, nil
}

// LockTeam is Organizations.LockTeam. The lock is this process's own and no
// lock of the database: the change it protects waits for a commit in Git, and
// no transaction stays open for that. The service runs in one process, whose
// Pod is taken away before the next one starts. What a second process could do
// to the same team meanwhile is still one of the single changes below, each
// decided on the row as it is then.
func (s *Tables) LockTeam(ctx context.Context, tenantID string) (release func(), err error) {
	release, _, err = s.teams.acquire(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", ErrStillChanging, ErrAnotherChange, err)
	}
	// The running change has ended once the row was held.
	err = s.write(ctx, func(ctx context.Context, tx *transaction) error {
		_, err := tx.hold(ctx, tenantID)
		return err
	})
	if err != nil {
		release()
		return nil, fmt.Errorf("store: hold the team of %s: %w", tenantID, err)
	}
	return release, nil
}

// SetMemberRole is Organizations.SetMemberRole.
func (s *Tables) SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error {
	n, err := s.changeMember(ctx, tenantID,
		`UPDATE organization_members SET email = $3, role = $4 WHERE organization_id = $1 AND id = $2`, tenantID, memberID, email, role)
	if err != nil {
		return fmt.Errorf("store: set role of member %s: %w", memberID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: member %s not found", memberID)
	}
	return nil
}

// RemoveMemberByID is Organizations.RemoveMemberByID.
func (s *Tables) RemoveMemberByID(ctx context.Context, tenantID, memberID string) error {
	if _, err := s.changeMember(ctx, tenantID,
		`DELETE FROM organization_members WHERE organization_id = $1 AND id = $2`, tenantID, memberID); err != nil {
		return fmt.Errorf("store: remove member %s from %s: %w", memberID, tenantID, err)
	}
	return nil
}

// BindInvitation is Organizations.BindInvitation.
func (s *Tables) BindInvitation(ctx context.Context, tenantID, memberID, userID string) error {
	if _, err := s.changeMember(ctx, tenantID,
		`UPDATE organization_members SET user_id = $3 WHERE organization_id = $1 AND id = $2 AND user_id = ''
			AND NOT EXISTS (SELECT 1 FROM organization_members WHERE organization_id = $1 AND user_id = $3)`,
		tenantID, memberID, userID); err != nil {
		return fmt.Errorf("store: bind invitation %s: %w", memberID, err)
	}
	return nil
}

// changeMember runs one statement on the members of the Organization while it
// is held, and says how many rows it changed.
func (s *Tables) changeMember(ctx context.Context, tenantID, statement string, args ...any) (n int64, err error) {
	err = s.write(ctx, func(ctx context.Context, tx *transaction) error {
		if _, err := tx.hold(ctx, tenantID); err != nil {
			return err
		}
		var err error
		n, err = tx.exec(ctx, statement, args...)
		return err
	})
	return n, err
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
