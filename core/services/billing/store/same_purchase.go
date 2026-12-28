package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

// AlreadyOrderedError reports a checkout whose purchase the customer has
// already ordered. Nothing was written.
type AlreadyOrderedError struct{ OrderID, TenantID string }

func (e *AlreadyOrderedError) Error() string {
	return "the customer already ordered this purchase: order " + e.OrderID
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
// newest paid order of the same purchase, or any for the same Organization,
// which is launched once and never needs a second order.
//
// The customer may want the purchase once more, for another Organization: the
// request then names, in besides, the order he was shown. Because that must be
// his newest order of the purchase, two requests that consent beside the same
// one make one more, not two.
//
// For a checkout q is the transaction that holds the customer's row lock, so of
// several at once each sees the order of the one before it.
func refuseSamePurchase(ctx context.Context, q queryer, order *Order, besides string) error {
	asked, err := purchaseOf(order)
	if err != nil {
		return fmt.Errorf("compare purchase: %w", err)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT id, tenant_id, plan_id, COALESCE(package_sku, ''), apps, addons, topology,
		        COALESCE(overage_mode, ''), grow_ceiling, COALESCE(spend_limit_month, '')
		   FROM orders WHERE customer_id = $1 AND status = 'completed'
		  ORDER BY created_at DESC, id`, order.CustomerID)
	if err != nil {
		return fmt.Errorf("read the customer's orders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	consented := false
	for rows.Next() {
		var o Order
		var apps, addons, ceiling []byte
		if err := rows.Scan(&o.ID, &o.TenantID, &o.PlanID, &o.PackageSKU, &apps, &addons, &o.Topology,
			&o.OverageMode, &ceiling, &o.SpendLimitMonth); err != nil {
			return fmt.Errorf("read the customer's orders: %w", err)
		}
		o.Apps, o.Addons, o.GrowCeiling = apps, addons, ceiling
		if o.TenantID != order.TenantID {
			// A row whose lists do not read is not the purchase that was asked for.
			if was, err := purchaseOf(&o); consented || err != nil || !reflect.DeepEqual(was, asked) {
				continue
			}
			if o.ID == besides {
				consented = true
				continue
			}
		}
		return &AlreadyOrderedError{OrderID: o.ID, TenantID: o.TenantID}
	}
	return rows.Err()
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
