package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

// PlacedOrder is a paid order and the Organization it was made for.
type PlacedOrder struct {
	OrderID  string `json:"order_id"`
	TenantID string `json:"tenant_id"`
}

// AlreadyOrderedError reports a checkout whose purchase the customer has
// already ordered, or whose Organization one of its people has. Nothing was
// written. Older holds the other orders of the purchase, newest first: a client that knows the Organization of the named
// order to be gone, while this service was not told yet, shows one of those.
type AlreadyOrderedError struct {
	PlacedOrder
	Older []PlacedOrder
}

func (e *AlreadyOrderedError) Error() string {
	return "this purchase is already ordered: order " + e.OrderID
}

// deletedOrganizationsTable records the Organizations that are gone, as the
// event tenant.deleted reports them: the ids alone, nothing of the customer. An
// order outlives its Organization as the record of what was bought, but it is
// not a purchase the customer still has. A table of its own and no column of the
// orders, so it also holds for an order written after the event was handled.
const deletedOrganizationsTable = `CREATE TABLE IF NOT EXISTS deleted_organizations (
			tenant_id TEXT PRIMARY KEY,
			deleted_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`

// MarkOrganizationDeleted records that an Organization is gone. Repeating it
// changes nothing.
func (s *Store) MarkOrganizationDeleted(ctx context.Context, tenantID string) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO deleted_organizations (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenantID); err != nil {
		return fmt.Errorf("store: record deleted organization %s: %w", tenantID, err)
	}
	return nil
}

// purchase is what makes two orders of one customer the same purchase: what was
// chosen, not how it was written down, what it cost that day, the voucher it was
// paid with, or the Organization it was made for. A client that lost the answer
// of its first sending repeats the purchase with another of the last two.
type purchase struct {
	plan, sku, topology, overage, limit string
	apps, addons                        []string
	ceiling                             any
}

func purchaseOf(o *Order) (purchase, error) {
	p := purchase{
		plan: o.PlanID, sku: o.PackageSKU, limit: o.SpendLimitMonth,
		topology: orderTopology(o.Topology), overage: orderOverageMode(o.OverageMode),
	}
	for _, part := range []struct {
		raw  json.RawMessage
		into any
	}{{o.Apps, &p.apps}, {o.Addons, &p.addons}, {o.GrowCeiling, &p.ceiling}} {
		if len(part.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(part.raw, part.into); err != nil {
			return p, err
		}
	}
	p.apps, p.addons = asSet(p.apps), asSet(p.addons)
	return p, nil
}

// asSet makes lists with the same members equal; none and empty are the same.
func asSet(list []string) []string {
	set := append([]string{}, list...)
	slices.Sort(set)
	return slices.Compact(set)
}

// refuseSamePurchase returns an AlreadyOrderedError that names the customer's
// newest paid order of the same purchase that he still has, whatever its age, or
// any for the same Organization, whoever of its people placed it: an Organization
// is launched once and never needs a second order. Of another person's orders only
// those for this Organization are read, never what else that person bought. An
// order whose Organization is deleted is not one he still has.
//
// The customer may want the purchase once more, for another Organization: the
// request then names, in besides, the order named here. Because that must be the
// newest one he still has, two requests that consent beside the same one make
// one more, not two, and a consent beside a deleted one is none.
//
// For a checkout q is the transaction that holds the customer's row lock and the
// Organization's (lockOrganizationOrders), so of several at once each sees the
// order of the one before it.
func refuseSamePurchase(ctx context.Context, q queryer, order *Order, besides string) error {
	asked, err := purchaseOf(order)
	if err != nil {
		return fmt.Errorf("compare purchase: %w", err)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT id, tenant_id, plan_id, COALESCE(package_sku, ''), apps, addons, topology,
		        COALESCE(overage_mode, ''), grow_ceiling, COALESCE(spend_limit_month, '')
		   FROM orders o WHERE (customer_id = $1 OR tenant_id = NULLIF($2, '')) AND status = 'completed'
		    AND (tenant_id = $2 OR NOT EXISTS (
		         SELECT 1 FROM deleted_organizations d WHERE d.tenant_id = o.tenant_id))
		  ORDER BY created_at DESC, id`, order.CustomerID, order.TenantID)
	if err != nil {
		return fmt.Errorf("read the customer's orders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	consented := false
	var found *AlreadyOrderedError
	for rows.Next() {
		var o Order
		var apps, addons, ceiling []byte
		if err := rows.Scan(&o.ID, &o.TenantID, &o.PlanID, &o.PackageSKU, &apps, &addons, &o.Topology,
			&o.OverageMode, &ceiling, &o.SpendLimitMonth); err != nil {
			return fmt.Errorf("read the customer's orders: %w", err)
		}
		o.Apps, o.Addons, o.GrowCeiling = apps, addons, ceiling
		if found != nil || o.TenantID != order.TenantID {
			// A row whose lists do not read is not the purchase that was asked for.
			if was, err := purchaseOf(&o); consented || err != nil || !reflect.DeepEqual(was, asked) {
				continue
			}
			if found == nil && o.ID == besides {
				consented = true
				continue
			}
		}
		placed := PlacedOrder{OrderID: o.ID, TenantID: o.TenantID}
		if found == nil {
			found = &AlreadyOrderedError{PlacedOrder: placed}
		} else {
			found.Older = append(found.Older, placed)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the customer's orders: %w", err)
	}
	if found != nil {
		return found
	}
	return nil
}

// lockOrganizationOrders makes the checkouts for one Organization wait for each
// other until tx ends. Two of its people hold two different customer rows, so
// those locks alone let both order. A transaction-scoped advisory lock, because
// this service keeps no row of an Organization that could be locked instead.
func lockOrganizationOrders(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('organization-order:' || $1::text, 0))`, tenantID); err != nil {
		return fmt.Errorf("lock the Organization's orders: %w", err)
	}
	return nil
}

// queryer is the database or a transaction on it.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// FindSamePurchase answers, without a write or a lock, whether a checkout of this
// order would be refused as already ordered: an AlreadyOrderedError, or nil. An
// order without an Organization is compared by its content alone.
func (s *Store) FindSamePurchase(ctx context.Context, order *Order, besides string) error {
	return refuseSamePurchase(ctx, s.db, order, besides)
}
