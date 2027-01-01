package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/lib/pq"
)

// PlacedOrder is a paid order and the Organization it was made for.
type PlacedOrder struct {
	OrderID  string `json:"order_id"`
	TenantID string `json:"tenant_id"`
}

// AlreadyOrderedError reports a checkout whose purchase the customer has
// already ordered, or whose Organization one of its people has. Nothing was
// written. Older holds the other orders of the purchase, newest first: a client
// that knows the Organization of the named order to be gone, while this service
// was not told yet, shows one of those.
type AlreadyOrderedError struct {
	PlacedOrder
	Older []PlacedOrder
}

func (e *AlreadyOrderedError) Error() string {
	return "this purchase is already ordered: order " + e.OrderID
}

// deletedOrganizationsTable records the Organizations that the event
// tenant.deleted reported as gone: the ids alone, nothing of the customer. An
// order outlives its Organization as the record of what was bought, but it is
// not a purchase the customer still has. A table of its own and no column of the
// orders, so it also holds for an order written after the event was handled.
//
// A row says that an Organization was deleted once, not that it still is: it may
// have been set back since, and no event tells that. ReportedDeleted therefore
// only names whom to ask the tenant service about.
const deletedOrganizationsTable = `CREATE TABLE IF NOT EXISTS deleted_organizations (
			tenant_id TEXT PRIMARY KEY,
			deleted_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`

// During a rolling update an instance of the release before the checkout key
// serves beside this one, on the same database. It takes the same customer row
// lock but never looks at the customer's earlier orders, so a repeat that
// reaches it would be paid again. Its code is out already; what both versions
// share is the database, so the rule for it stands there: an order whose row
// does not say that refuseSamePurchase judged it is compared by the trigger.
//
// The older version's transaction then rolls back whole: no order, no debit, its
// voucher is not redeemed. It answers 500, and the client asks again until this
// version names the order that was paid.
const samePurchaseJudgedColumn = `ALTER TABLE orders ADD COLUMN IF NOT EXISTS same_purchase_judged BOOLEAN NOT NULL DEFAULT false`

// refuseUnjudgedRepeat refuses what refuseSamePurchase refuses, but for
// the same purchase for another Organization only within an hour: the older
// version has no way to be told that the customer wants one more, and the
// trigger stays in the database after a return to that release. An Organization
// that was reported deleted does not count; the database cannot ask whether it
// was restored. The statements run in one transaction; its lock lets instances
// that start at once replace the function one after another.
const refuseUnjudgedRepeat = `SELECT pg_advisory_xact_lock(hashtext('orders_refuse_unjudged_repeat'));
CREATE OR REPLACE FUNCTION orders_refuse_unjudged_repeat() RETURNS trigger AS $$
DECLARE
	placed UUID;
BEGIN
	SELECT o.id INTO placed FROM orders o
	 WHERE o.customer_id = NEW.customer_id AND o.status = 'completed'
	   AND (o.tenant_id = NEW.tenant_id OR (
	            o.created_at > now() - interval '1 hour'
	        AND NOT EXISTS (SELECT 1 FROM deleted_organizations d WHERE d.tenant_id = o.tenant_id)
	        AND o.plan_id = NEW.plan_id
	        AND COALESCE(o.package_sku, '') = COALESCE(NEW.package_sku, '')
	        AND o.topology = NEW.topology
	        AND o.overage_mode = NEW.overage_mode
	        AND COALESCE(o.spend_limit_month, '') = COALESCE(NEW.spend_limit_month, '')
	        AND NULLIF(o.grow_ceiling, 'null') IS NOT DISTINCT FROM NULLIF(NEW.grow_ceiling, 'null')
	        AND COALESCE(NULLIF(o.apps, 'null'), '[]') @> COALESCE(NULLIF(NEW.apps, 'null'), '[]')
	        AND COALESCE(NULLIF(o.apps, 'null'), '[]') <@ COALESCE(NULLIF(NEW.apps, 'null'), '[]')
	        AND COALESCE(NULLIF(o.addons, 'null'), '[]') @> COALESCE(NULLIF(NEW.addons, 'null'), '[]')
	        AND COALESCE(NULLIF(o.addons, 'null'), '[]') <@ COALESCE(NULLIF(NEW.addons, 'null'), '[]')))
	 ORDER BY o.created_at DESC LIMIT 1;
	IF FOUND THEN
		RAISE EXCEPTION 'the customer already ordered this purchase: order %', placed
			USING ERRCODE = 'integrity_constraint_violation';
	END IF;
	RETURN NEW;
END
$$ LANGUAGE plpgsql;
CREATE OR REPLACE TRIGGER orders_refuse_unjudged_repeat
	BEFORE INSERT ON orders FOR EACH ROW
	WHEN (NEW.status = 'completed' AND NOT NEW.same_purchase_judged)
	EXECUTE FUNCTION orders_refuse_unjudged_repeat()`

// findUnjudgedOrderTx returns an AlreadyOrderedError when an older version of
// billing placed the customer's order for this Organization. It kept no key, so
// nobody can say that a key it was sent has paid nothing.
func findUnjudgedOrderTx(ctx context.Context, tx *sql.Tx, customerID, tenantID string) error {
	placed := PlacedOrder{TenantID: tenantID}
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM orders
		  WHERE customer_id = $1 AND tenant_id = $2 AND status = 'completed' AND NOT same_purchase_judged
		  ORDER BY created_at DESC, id LIMIT 1`, customerID, tenantID).Scan(&placed.OrderID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: find an order without a key: %w", err)
	}
	return &AlreadyOrderedError{PlacedOrder: placed}
}

// MarkOrganizationDeleted records that an Organization was deleted. Repeating it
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
// order whose Organization is in gone is not one he still has; gone holds what the
// tenant service confirmed, so an Organization that was restored, or of which only
// the event is known, still counts.
//
// The customer may want the purchase once more, for another Organization: the
// request then names, in besides, the order named here. Because that must be the
// newest one he still has, two requests that consent beside the same one make
// one more, not two, and a consent beside a deleted one is none.
//
// For a checkout q is the transaction that holds the customer's row lock and the
// Organization's (lockOrganizationOrders), so of several at once each sees the
// order of the one before it.
func refuseSamePurchase(ctx context.Context, q queryer, order *Order, besides string, gone []string) error {
	asked, err := purchaseOf(order)
	if err != nil {
		return fmt.Errorf("compare purchase: %w", err)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT id, tenant_id, plan_id, COALESCE(package_sku, ''), apps, addons, topology,
		        COALESCE(overage_mode, ''), grow_ceiling, COALESCE(spend_limit_month, '')
		   FROM orders WHERE (customer_id = $1 OR tenant_id = NULLIF($2, '')) AND status = 'completed'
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
		if o.TenantID != order.TenantID && slices.Contains(gone, o.TenantID) {
			continue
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
// this service keeps no row of an Organization that could be locked instead. An
// order without an Organization waits for nobody.
func lockOrganizationOrders(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if tenantID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('order-payment:' || $1::text, 0))`, tenantID); err != nil {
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
func (s *Store) FindSamePurchase(ctx context.Context, order *Order, besides string, gone []string) error {
	return refuseSamePurchase(ctx, s.db, order, besides, gone)
}

// ReportedDeleted lists the Organizations of the customer's other orders of the
// same purchase that were reported as deleted. Only the tenant service knows
// whether they still are.
func (s *Store) ReportedDeleted(ctx context.Context, order *Order) ([]string, error) {
	err := refuseSamePurchase(ctx, s.db, order, "", nil)
	var placed *AlreadyOrderedError
	if !errors.As(err, &placed) {
		return nil, err
	}
	var ids []string
	for _, p := range append([]PlacedOrder{placed.PlacedOrder}, placed.Older...) {
		if p.TenantID != order.TenantID {
			ids = append(ids, p.TenantID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id FROM deleted_organizations WHERE tenant_id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("read the deleted organizations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reported []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the deleted organizations: %w", err)
		}
		reported = append(reported, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the deleted organizations: %w", err)
	}
	return reported, nil
}
