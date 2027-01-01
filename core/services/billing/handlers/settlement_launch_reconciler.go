// settlement_launch_reconciler.go — #6242. A settled order whose launch call was
// lost must still reach the tenant service.
//
// THE DEFECT
// ----------
// Since #4956 the marketplace funnel creates the Organization with
// `defer_launch: true`: the Org row is persisted but parked at
// `pending_payment`, and it is launched ONLY when billing settles the checkout.
// That launch is one HTTP call — `POST /tenant/internal/tenants/{id}/launch`,
// made from launchPaidOrg (handlers.go) with a 3s timeout.
//
// By the time it is made the customer has already paid. `CreditOnlyCheckout`
// has committed the order as `completed` and burned the voucher redemption; on
// the Stripe leg the webhook has already settled. The call is therefore the
// LAST leg of a transaction whose earlier legs are durable — and it was the only
// one with no recovery. Before this file, every failure path in launchTenant
// ended in a bare `return` after an slog line, so a tenant service that was
// rolling, a NetworkPolicy that had not converged, a 3s timeout, or a billing
// pod restarting between the DB commit and the POST left the customer with a
// paid order and an Organization that would never provision. `grep -rn
// pending_payment --include=*.go core/services/` found twelve non-test sites and
// not one of them was a sweeper.
//
// The code said so itself, twice, in its own log strings:
//
//	launchTenant: tenant launch call failed — paid Org may be left parked at pending_payment (#4956)
//	launchTenant: tenant launch non-200 — paid Org may be left parked at pending_payment (#4956)
//
// A comment that names the hole is not a producer that closes it.
//
// WHY THE ORDERS TABLE IS THE RIGHT DRIVER
// ----------------------------------------
// `order.placed` is published to NATS and is durable, but on a Sovereign it is
// an observer — it launches nothing (see launchPaidOrg's own comment). The
// durable record of "this customer paid" is the `orders` row, written inside the
// same transaction that spends the credit. Sweeping THAT is what makes the
// recovery survive a process restart: an in-memory retry queue dies with the
// pod that owned it, and the pod dying between commit and POST is one of the
// exact failures this exists to survive.
//
// WHY RE-OFFERING IS SAFE
// -----------------------
// `InternalLaunchTenant` (core/services/tenant/handlers/handlers.go) wins an
// atomic `pending_payment -> provisioning` transition before firing anything,
// and answers `{"launched": false}` for a tenant already past that state. So the
// idempotency is enforced by the endpoint, on the row, under a CAS — not by this
// sweep's bookkeeping. That is deliberate: a filter HERE deciding which orders
// "still need" launching would be a second opinion that can be stale, and a
// stale skip is exactly the failure being fixed. This file's job is to keep
// OFFERING; the tenant service's job is to decide.
//
// WHEN AN ORDER IS CLOSED
// -----------------------
// An order is offered until the tenant service says that its Organization is
// active, or that it is deleted; no age ends it (BSS-614). recordLaunch writes
// down only what that service answered: a sweep that could not reach it knows
// only that, and tries again on the next tick. The payment for an Organization
// that was deleted before any launch of it was taken goes back to the wallet;
// after a launch no money moves by itself. The order is marked in the
// sovereign-admin's list of orders while it waits, and when a person has to
// decide about its payment: he may pay it back (pay_back.go).
//
// Refs #6242 · #4956 (the settlement gate) · #3376 · #3860.

package handlers

import (
	"context"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

// Settlement-launch reconciler defaults. Both are overridable by the
// caller so main.go can tune them from env per Inviolable Principle #4.
const (
	// DefaultSettlementLaunchInterval is how often the sweep runs. A funnel
	// customer is watching a provisioning page, so the recovery has to be
	// measured in a minute or two, not an hour.
	DefaultSettlementLaunchInterval = 2 * time.Minute

	// DefaultSettlementLaunchBatch is how many orders a pass reads at once. A
	// pass offers every open order, one after the other, and holds no more than
	// one such page and the id of each Organization it offered.
	DefaultSettlementLaunchBatch = 100
)

// settlementLaunchStore is the store subset the reconciler needs. Narrow by
// design so a test can drive the real Run loop without a database.
type settlementLaunchStore interface {
	ListOrdersAwaitingLaunch(ctx context.Context, limit int) ([]store.Order, error)
	launchRecorder
}

// settlementLauncher is the launch leg. In production this is the Handler's own
// launchTenant, so the reconciler exercises the SAME call site the settlement
// path uses — not a parallel re-implementation that could drift from it.
type settlementLauncher interface {
	// launchTenant launches the Organization the settled order paid for.
	// It takes the ORDER (not just its TenantID) because the launch body
	// carries the order's purchase — package sku, BSS add-on SKUs, price
	// provenance, order id (#6971 item 8) — so a reconciler-recovered launch
	// mints the same spec.commerce as the settlement-time one.
	launchTenant(ctx context.Context, order *store.Order) (launchOutcome, error)
}

// SettlementLaunchReconciler re-offers the tenant launch for every open order, on
// a ticker.
type SettlementLaunchReconciler struct {
	// Store reads the settled orders. Required; a nil Store makes Run a no-op.
	Store settlementLaunchStore

	// Launcher performs the launch call. Required; wire the billing Handler.
	Launcher settlementLauncher

	// PayBacks takes up the pay-backs that began and did not end (pay_back.go);
	// main.go wires the billing Handler. Such an order is offered to no launch.
	PayBacks payBackResumer

	// Interval and Batch default to the Default… constants above
	// when left zero.
	Interval time.Duration
	Batch    int
}

func (r *SettlementLaunchReconciler) interval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return DefaultSettlementLaunchInterval
}

func (r *SettlementLaunchReconciler) batch() int {
	if r.Batch > 0 {
		return r.Batch
	}
	return DefaultSettlementLaunchBatch
}

// Run sweeps until ctx is done. It is safe to call once per process; the
// endpoint's CAS makes concurrent billing replicas safe too.
func (r *SettlementLaunchReconciler) Run(ctx context.Context) {
	if r == nil || r.Store == nil || r.Launcher == nil {
		slog.Warn("settlement-launch reconciler not wired — a settled order whose launch call is lost will stay parked at pending_payment (#6242)")
		return
	}
	interval := r.interval()
	slog.Info("settlement-launch reconciler started (#6242)",
		"interval", interval, "batch", r.batch())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		// Sweep first, then wait. A billing pod that restarted mid-settlement
		// is the case most in need of the sweep, and making it wait a full
		// interval before the first attempt would add the interval to the
		// customer's outage for no gain.
		r.Sweep(ctx)
		select {
		case <-ctx.Done():
			slog.Info("settlement-launch reconciler stopped", "reason", ctx.Err())
			return
		case <-ticker.C:
		}
	}
}

// Sweep performs exactly one pass. Exported so a test drives the real pass
// rather than a stand-in, and so an operator surface could trigger one.
//
// Returns the number of orders the tenant service answered for this pass. That is
// a DELIVERY count, not a launch count.
func (r *SettlementLaunchReconciler) Sweep(ctx context.Context) int {
	if r == nil || r.Store == nil || r.Launcher == nil {
		return 0
	}
	if r.PayBacks != nil {
		r.PayBacks.resumePayBacks(ctx, r.batch())
	}
	// An offered order goes behind those that were not offered yet, so the next
	// page begins with them. The pass ends with a page that is not full or holds
	// no other Organization, and with one of which the tenant service answered
	// for none: it is away, and the next pass begins with the rest.
	seen := map[string]bool{}
	read, delivered := 0, 0
	for ctx.Err() == nil {
		orders, err := r.Store.ListOrdersAwaitingLaunch(ctx, r.batch())
		if err != nil {
			slog.Error("settlement-launch sweep: could not read settled orders — a stranded paid Org stays stranded this pass (#6242)",
				"error", err)
			break
		}
		read += len(orders)
		answered := r.offer(ctx, orders, seen)
		delivered += answered
		if len(orders) < r.batch() || answered == 0 {
			break
		}
	}
	if read > 0 {
		slog.Info("settlement-launch sweep complete (#6242)",
			"orders_read", read, "distinct_tenants", len(seen), "delivered", delivered)
	}
	return delivered
}

// offer offers the launch of each Organization of orders that is not in seen,
// and returns for how many the tenant service answered.
//
// De-duplicated by tenant: CreditOnlyCheckout lets one order of a tenant be
// paid, but orders from before that rule can share one. The newest is offered,
// and once: more calls would have no extra effect.
func (r *SettlementLaunchReconciler) offer(ctx context.Context, orders []store.Order, seen map[string]bool) int {
	delivered := 0
	for _, o := range orders {
		if ctx.Err() != nil {
			return delivered
		}
		if o.TenantID == "" || seen[o.TenantID] {
			continue
		}
		seen[o.TenantID] = true
		// The whole row goes over, not just its TenantID: the launch body
		// carries the order's purchase (#6971 item 8), so a recovered launch
		// mints the same spec.commerce a first-time settlement would.
		outcome, err := r.Launcher.launchTenant(ctx, &o)
		recordLaunch(ctx, r.Store, &o, outcome, err)
		if err == nil {
			delivered++
		}
	}
	return delivered
}
