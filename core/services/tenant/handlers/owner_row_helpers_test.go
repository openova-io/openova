package handlers

import (
	"context"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// The names under which the tests of this package reach what is a function of
// the store's package, or one handed over with a change, today.
const roleOwner = store.RoleOwner

func (h *Handler) announceDeleted(t *store.Tenant) {
	_ = tenantDeleted(context.Background(), h.Producer, t)
}

// corrections are the Organizations over the one record of a test.
type corrections struct{ orders *oneTenantStore }

func (c corrections) CorrectOwner(ctx context.Context, t *store.Tenant, address string, bought store.Commerce, is store.LaunchStatuses, send store.Announce) (*store.Tenant, error) {
	return store.CorrectOwner(ctx, c.orders, t, address, bought, is, send)
}

func createOwned(ctx context.Context, s store.OwnerRecords, t *store.Tenant) error {
	return store.CreateOwned(ctx, s, t)
}

func takeUpUnpaidOrder(ctx context.Context, s store.OwnerRecords, t *store.Tenant) (bool, error) {
	return store.TakeUpUnpaid(ctx, s, t, statusPendingPayment)
}
