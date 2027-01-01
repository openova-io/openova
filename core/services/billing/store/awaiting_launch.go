package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// OrderPaidBack is the status of an order whose payment went back to the
// wallet: its Organization was deleted before any launch of it was taken, or a
// sovereign-admin paid it back (pay_back.go).
const OrderPaidBack = "refunded"

// A paid order stays open until its Organization runs or is deleted.
// orders.launch_state says which:
//
//	waits     paid by CreditOnlyCheckout and not launched, as far as known
//	starts    its launch was taken and the Organization is being set up; it
//	          waits again when that fails
//	launched  the tenant service said that the Organization is active
//	ended     its Organization was deleted after a launch of it was taken and
//	          before it was seen active, or the order is from before this column
//	          and was offered before the deletion was seen: nobody knows whether
//	          it was launched earlier; a person decides about the payment
//	          (pay_back.go)
//	gone      from before this column, and its Organization was deleted when it
//	          was first asked for: most ran for a while, nothing is paid back
//	''        from before this column, or paid by an instance of the release
//	          before it during a rolling update; offered like a waiting one
//
// launch_tried_at is the last time the launch was offered. launch_started_at is
// the first time the tenant service said that a launch was taken, and it is
// never cleared: from then on the customer may have used the Organization,
// whatever its status says later. A setup is called failed when one application
// takes too long, and nobody calls it active when that application is ready.
const (
	LaunchWaits  = "waits"
	LaunchStarts = "starts"
	LaunchDone   = "launched"
)

var awaitingLaunchMigrations = []string{
	`ALTER TABLE orders ADD COLUMN IF NOT EXISTS launch_state TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN IF NOT EXISTS launch_tried_at TIMESTAMPTZ`,
	`ALTER TABLE orders ADD COLUMN IF NOT EXISTS launch_started_at TIMESTAMPTZ`,
	`ALTER TABLE orders ADD COLUMN IF NOT EXISTS launch_failure TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS orders_awaiting_launch_idx ON orders (launch_tried_at)
	  WHERE status = 'completed' AND launch_state IN ('', 'waits', 'starts')`,
}

// awaitingLaunch selects the open orders of `orders o`.
const awaitingLaunch = `o.status = 'completed' AND o.tenant_id <> '' AND o.launch_state IN ('', 'waits', 'starts')`

// offered selects those a launch is offered to: an order that is being paid
// back is offered none.
const offered = awaitingLaunch + ` AND NOT ` + payingBack

// seenWaiting selects those the sovereign-admin is shown as not launched.
const seenWaiting = `(o.launch_tried_at IS NOT NULL AND o.launch_state <> 'starts' AND ` + offered + `)`

// changeFailure is Order.ChangeFailure of `orders o`.
const changeFailure = `CASE WHEN o.org_change IS NULL OR NOT ` + seenWaiting + ` THEN ''
	WHEN o.launch_failure = '' THEN 'no try of it has ended yet' ELSE o.launch_failure END`

// seenEnded selects those the sovereign-admin is shown as paid for an
// Organization that was deleted after its launch.
const seenEnded = `(o.status = 'completed' AND o.launch_state = 'ended' AND NOT ` + payingBack + `)`

// NoteLaunch records an offer of the launch and what came of it (one of the
// Launch constants) for the open orders of its Organization; LaunchDone closes
// them. orderID is the order that was offered. An order placed after it stays as
// it is: the answer says nothing about a change that was not part of the offer.
// taken: the answer shows that a launch was taken, by this offer or before.
// An order from before the column keeps its empty state until then.
func (s *Store) NoteLaunch(ctx context.Context, orderID, state string, taken bool) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE orders o SET launch_tried_at = now(),
		        launch_started_at = CASE WHEN $3 THEN COALESCE(o.launch_started_at, now()) ELSE o.launch_started_at END,
		        launch_state = CASE WHEN o.launch_state = '' AND $2 <> 'launched' THEN '' ELSE $2 END
		   FROM orders asked
		  WHERE asked.id = $1 AND o.tenant_id = asked.tenant_id AND o.created_at <= asked.created_at
		    AND `+awaitingLaunch, orderID, state, taken); err != nil {
		return fmt.Errorf("store: note the launch of order %s: %w", orderID, err)
	}
	return nil
}

// NoteChangeFailure records why the last try of a change order failed.
func (s *Store) NoteChangeFailure(ctx context.Context, orderID, reason string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE orders SET launch_failure = left($2, 500) WHERE id = $1`, orderID, reason); err != nil {
		return fmt.Errorf("store: note the failure of order %s: %w", orderID, err)
	}
	return nil
}

// CloseDeletedOrder closes an open order whose Organization the tenant service
// calls deleted. When no launch of it was ever taken, the payment goes back to
// the wallet, exactly what was debited, in the transaction that ends the order,
// so it goes back once however often this is called. When one was taken, no
// money moves and the order stays marked for the sovereign-admin. So does an
// order from before the column that was offered since: its Organization was
// deleted while the order waited for its launch.
//
// noRecord: the tenant service has no record of the Organization. That alone
// does not say that it was deleted; the deletion billing was told of does.
// Without it the order stays open.
func (s *Store) CloseDeletedOrder(ctx context.Context, orderID string, noRecord bool) (paidBack bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store: close order %s: %w", orderID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockCustomerOfOrder(ctx, tx, orderID); err != nil {
		return false, err
	}
	err = tx.QueryRowContext(ctx,
		`UPDATE orders o SET launch_tried_at = now(),
		        launch_state = CASE WHEN o.launch_started_at IS NOT NULL
		                              OR o.launch_state = '' AND o.launch_tried_at IS NOT NULL THEN 'ended'
		                            WHEN o.launch_state = '' THEN 'gone' ELSE o.launch_state END
		  WHERE o.id = $1 AND `+offered+`
		    AND (NOT $2 OR EXISTS (SELECT 1 FROM deleted_organizations d WHERE d.tenant_id = o.tenant_id))
		 RETURNING o.launch_state NOT IN ('ended', 'gone')`, orderID, noRecord).Scan(&paidBack)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `UPDATE orders SET launch_tried_at = now() WHERE id = $1`, orderID); err != nil {
			return false, fmt.Errorf("store: close order %s: %w", orderID, err)
		}
		return false, tx.Commit()
	}
	if err != nil {
		return false, fmt.Errorf("store: close order %s: %w", orderID, err)
	}
	if paidBack {
		if _, err := payBackTx(ctx, tx, orderID, PayBackByBilling, "its Organization was deleted before its launch"); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: close order %s: %w", orderID, err)
	}
	return paidBack, nil
}
