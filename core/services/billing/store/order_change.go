package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// unnamedOrderWait is how long a paid order holds the next one back when the
// Organization's record names no order at all (a record older than the field).
const unnamedOrderWait = 24 * time.Hour

// OrderPendingError: the Organization's newest order is not the one its record
// holds, or its payment goes back. Nothing was written.
type OrderPendingError struct{ OrderID string }

func (e *OrderPendingError) Error() string {
	return "store: order " + e.OrderID + " is paid and not applied yet, or is being paid back"
}

// refuseOrderTx says whether the Organization may have this order. An order for
// a new Organization is its only one. An order that changes a running one
// (Order.Change) comes after the one the Organization has. The caller holds
// lockOrganizationOrders.
func refuseOrderTx(ctx context.Context, tx *sql.Tx, order *Order, key *CheckoutKey) error {
	if len(order.Change) > 0 {
		if order.TenantID == "" || order.AppliedOrder == nil {
			return errors.New("store: a change order names no Organization that was asked for it")
		}
		return refusePendingOrderTx(ctx, tx, order.TenantID, *order.AppliedOrder)
	}
	if key != nil {
		if err := refuseSamePurchase(ctx, tx, order, key.BesidesOrder, key.Gone); err != nil {
			return err
		}
	}
	return refuseSecondPaymentTx(ctx, tx, order.TenantID)
}

// refusePendingOrderTx refuses the next order of an Organization while its
// newest one is not applied. The debit is the whole plan again and the
// Organization takes only the newest order, so a second one placed meanwhile
// would charge for something the customer never gets. The lock is on the
// Organization, not the customer: two of its owners are two customers. applied
// was read before the lock; when it is stale the newest order differs from it
// and the answer is a refusal, never a debit too many.
//
// An order whose pay-back began refuses too, whichever it is. One that is paid
// back refuses for good, because its Organization was closed, unless it was a
// change: that one was withdrawn and the Organization goes on. A change may be
// in force and paid back all the same, when its Organization was deleted before
// billing heard of it and was set back later. The record names it then, and it
// counts as applied.
func refusePendingOrderTx(ctx context.Context, tx *sql.Tx, tenantID, applied string) error {
	var back string
	err := tx.QueryRowContext(ctx,
		`SELECT o.id FROM orders o
		  WHERE o.tenant_id = $1 AND (o.status = '`+OrderPaidBack+`' AND o.org_change IS NULL OR o.status = 'completed' AND `+payingBack+`)
		  ORDER BY o.created_at DESC LIMIT 1`, tenantID).Scan(&back)
	if err == nil {
		return &OrderPendingError{OrderID: back}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: read the Organization's pay-backs: %w", err)
	}
	var newest string
	var recent bool
	err = tx.QueryRowContext(ctx,
		`SELECT id, created_at > now() - make_interval(secs => $2)
		   FROM orders WHERE tenant_id = $1 AND (status = 'completed' OR status = '`+OrderPaidBack+`' AND id::text = $3)
		  ORDER BY created_at DESC, id LIMIT 1`, tenantID, unnamedOrderWait.Seconds(), applied).Scan(&newest, &recent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read the Organization's newest order: %w", err)
	}
	if newest == applied || (applied == "" && !recent) {
		return nil
	}
	return &OrderPendingError{OrderID: newest}
}
