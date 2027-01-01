package store

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// RoleOwner is the role of the member who created the Organization.
const RoleOwner = "owner"

// OwnerRecords keeps an Organization and the member row of its owner together.
type OwnerRecords interface {
	AddMember(ctx context.Context, m *Member) error
	GetMemberRole(ctx context.Context, tenantID, userID string) (string, error)
	CreateTenant(ctx context.Context, t *Tenant) error
	ReplaceUnpaidTenant(ctx context.Context, t *Tenant, unpaid string) (bool, error)
}

// takeUpLimit is how long the caller of a take-up waits for another change of
// the order: once for his turn, and once for the change itself.
const takeUpLimit = 5 * time.Second

// CreateOwned stores a new Organization with the member row of its owner. Every
// later request, the payment first, asks for that row, so an Organization
// without it holds its name and can be used by nobody.
//
// The database has no transaction over two documents, so the row comes first,
// and a failure removes nothing: a failed answer does not prove that the
// Organization was not stored, and a removal could take the row from a stored
// one. What a failure can leave is a row without an Organization, which opens
// nothing because no other creation gets its id, or an Organization with its
// row, which its creator takes up again while it is an unpaid order.
func CreateOwned(ctx context.Context, s OwnerRecords, t *Tenant) error {
	t.ID = uuid.New().String()
	if err := addOwnerRow(ctx, s, t); err != nil {
		return err
	}
	return s.CreateTenant(ctx, t)
}

// TakeUpUnpaid puts the order t in the place of the caller's own unpaid one,
// which has the status unpaid. The caller of this function has found that the
// record names him as its creator; only by that is a missing owner row written
// again. false: the order was paid in the meantime, or the caller has another
// role there by now.
func TakeUpUnpaid(ctx context.Context, s OwnerRecords, t *Tenant, unpaid string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, takeUpLimit)
	defer cancel()
	role, err := s.GetMemberRole(ctx, t.ID, t.OwnerID)
	if err != nil {
		return false, err
	}
	switch role {
	case RoleOwner:
	case "":
		if err := addOwnerRow(ctx, s, t); err != nil {
			return false, err
		}
		slog.Warn("CreateOrg: the missing owner row of an unpaid order was written again",
			"tenant_id", t.ID, "slug", t.Slug)
	default:
		return false, nil
	}
	return s.ReplaceUnpaidTenant(ctx, t, unpaid)
}

func addOwnerRow(ctx context.Context, s OwnerRecords, t *Tenant) error {
	if err := s.AddMember(ctx, &Member{TenantID: t.ID, UserID: t.OwnerID, Role: RoleOwner}); err != nil {
		return fmt.Errorf("owner row of %s: %w", t.ID, err)
	}
	return nil
}
