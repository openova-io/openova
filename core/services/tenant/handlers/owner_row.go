package handlers

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/tenant/store"
)

const (
	roleOwner = "owner"

	// orderNotSaved is a sentence, because the storefront shows a 503's
	// sentence to the customer as it is.
	orderNotSaved = "Your order could not be saved. Nothing was charged. Please try again in a moment."
)

// ownerStore is the part of the store that keeps an Organization and the
// member row of its owner together.
type ownerStore interface {
	AddMember(ctx context.Context, m *store.Member) error
	GetMemberRole(ctx context.Context, tenantID, userID string) (string, error)
	CreateTenant(ctx context.Context, t *store.Tenant) error
	ReplaceUnpaidTenant(ctx context.Context, t *store.Tenant, unpaid string) (bool, error)
}

// createOwned stores a new Organization with the member row of its owner. Every
// later request, the payment first, asks for that row, so an Organization
// without it holds its name and can be used by nobody.
//
// The database has no transaction over two documents, so the row comes first,
// and a failure removes nothing: a failed answer does not prove that the
// Organization was not stored, and a removal could take the row from a stored
// one. What a failure can leave is a row without an Organization, which opens
// nothing because no other creation gets its id, or an Organization with its
// row, which its creator takes up again while it is an unpaid order.
func createOwned(ctx context.Context, s ownerStore, t *store.Tenant) error {
	t.ID = uuid.New().String()
	if err := addOwnerRow(ctx, s, t); err != nil {
		return err
	}
	return s.CreateTenant(ctx, t)
}

// takeUpUnpaidOrder puts the order t in the place of the caller's own unpaid
// one. takenSlugRefusal has found that the record names him as its creator;
// only by that is a missing owner row written again. false: the order was paid
// in the meantime, or the caller has another role there by now.
func takeUpUnpaidOrder(ctx context.Context, s ownerStore, t *store.Tenant) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, userWait)
	defer cancel()
	role, err := s.GetMemberRole(ctx, t.ID, t.OwnerID)
	if err != nil {
		return false, err
	}
	switch role {
	case roleOwner:
	case "":
		if err := addOwnerRow(ctx, s, t); err != nil {
			return false, err
		}
		slog.Warn("CreateOrg: the missing owner row of an unpaid order was written again",
			"tenant_id", t.ID, "slug", t.Slug)
	default:
		return false, nil
	}
	return s.ReplaceUnpaidTenant(ctx, t, statusPendingPayment)
}

func addOwnerRow(ctx context.Context, s ownerStore, t *store.Tenant) error {
	if err := s.AddMember(ctx, &store.Member{TenantID: t.ID, UserID: t.OwnerID, Role: roleOwner}); err != nil {
		return fmt.Errorf("owner row of %s: %w", t.ID, err)
	}
	return nil
}
