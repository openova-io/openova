// Package spendlimit enforces a grow Source's monthly spend limit while the
// period runs (DESIGN.md §22.11, founder direction 2026-10-10): the limit
// STOPS the usage above the package, it does not forgive it on the bill.
//
// The evaluator runs for a customer when its ledger is written (Worker: the
// store's OnUsageWritten hook, debounced per customer) and once a day for
// every customer as a safety tick. It rates the current period so far —
// through rating.AccruedOverage, the same pipeline the statement run uses —
// and when a Source's usage above its package has reached its limit it:
//
//  1. records the stop once per (Source, period) in spend_stops (an insert
//     that a second replica or an overlapping evaluation cannot repeat);
//  2. holds the Organization at its package headline until the next period
//     start — platform.OverageClient.StopOverage, which stamps
//     spec.overageStoppedUntil on the Organization CR through the
//     sovereign-admin API's ServiceAccount door; the org-controller renders
//     the ResourceQuota and the application storage quota as capped until
//     then. A failed call is recorded and the customer evaluated again;
//  3. tells the customer: the overage.spend_limit_reached notice to the
//     customer's admin, and an audit entry. The Source document carries
//     overage_stopped_until for the console.
//
// At the next period start the stop is lifted (ResumeOverage, cleared_at):
// the controller already returns to grow on its own at that instant, so the
// resume only tidies the CR. A stop is lifted early when the customer
// raises the limit above what has accrued, or leaves grow mode; the row is
// then deleted, so the next crossing in the period is a crossing again.
//
// A standing the evaluator cannot judge — the database did not answer, a
// usage row above the package has no rate, the customer has no price book —
// is NOT under the limit: it is reported in Report.Unknown with its reason
// and evaluated again.
package spendlimit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/notify"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/rating"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Evaluator evaluates the spend-limited grow Sources: of some customers
// (RunFor) or of every one (RunOnce).
type Evaluator struct {
	Store    *store.Store
	Platform platform.OverageClient
	// Notify sends the notice; nil sends none (the stop is still enforced
	// and audited).
	Notify *notify.Notifier
	// Accrued rates the period so far; nil is rating.AccruedOverage.
	Accrued func(ctx context.Context, st *store.Store, c store.Customer, from, now time.Time) (map[string]*big.Rat, error)
	// Now defaults to time.Now.
	Now func() time.Time
}

// Unknown is a customer whose standing could not be judged, and why. It is
// never taken for "under the limit": the Worker evaluates it again.
type Unknown struct {
	CustomerID string `json:"customer_id"`
	Reason     string `json:"reason"`
}

// Report counts what one evaluation did.
type Report struct {
	Sources int `json:"sources"`
	Stopped int `json:"stopped"`
	Applied int `json:"applied"`
	Lifted  int `json:"lifted"`
	Errors  int `json:"errors"`
	// Unknown lists the customers whose standing against the limit is not
	// known, or whose stop or lift could not be applied or recorded.
	Unknown []Unknown `json:"unknown"`
}

func (r *Report) unknown(customerID, reason string) {
	r.Unknown = append(r.Unknown, Unknown{CustomerID: customerID, Reason: reason})
}

func (e *Evaluator) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// PeriodOf is the billing period containing t: [first of the month, first
// of the next).
func PeriodOf(t time.Time) (time.Time, time.Time) {
	t = t.UTC()
	from := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 1, 0)
}

// RunOnce evaluates the current period of every customer once.
func (e *Evaluator) RunOnce(ctx context.Context) (Report, error) {
	return e.run(ctx, nil)
}

// RunFor evaluates the current period of these customers once: their
// spend-limited Sources and their open stops. No customer evaluates nothing.
func (e *Evaluator) RunFor(ctx context.Context, customerIDs []string) (Report, error) {
	only := make(map[string]bool, len(customerIDs))
	for _, id := range customerIDs {
		only[id] = true
	}
	if len(only) == 0 {
		return Report{}, nil
	}
	return e.run(ctx, only)
}

// run evaluates the customers in only, every customer when only is nil.
func (e *Evaluator) run(ctx context.Context, only map[string]bool) (Report, error) {
	var rep Report
	now := e.now()
	from, until := PeriodOf(now)
	sources, err := e.Store.SpendLimitedSources(ctx)
	if err != nil {
		return rep, err
	}
	limited := map[string]store.CostSource{}
	byCustomer := map[string][]store.CostSource{}
	var order []string
	for _, s := range sources {
		if only != nil && !only[s.CustomerID] {
			continue
		}
		limited[s.ID] = s
		if _, ok := byCustomer[s.CustomerID]; !ok {
			order = append(order, s.CustomerID)
		}
		byCustomer[s.CustomerID] = append(byCustomer[s.CustomerID], s)
	}
	accruedFn := e.Accrued
	if accruedFn == nil {
		accruedFn = rating.AccruedOverage
	}
	accruedOf := map[string]*big.Rat{}
	for _, cid := range order {
		c, err := e.Store.GetCustomer(ctx, store.OperatorScope, cid)
		if err != nil {
			rep.Errors++
			rep.unknown(cid, "read the customer: "+err.Error())
			continue
		}
		if c.OrgCandidateUID != "" {
			rep.unknown(cid, "whose record this is waits for the sovereign-admin")
			continue
		}
		// partial is why the sums are only lower bounds ("" when exact): a
		// Source at or over its limit by a lower bound is over it; any other
		// is not known to be under it.
		partial := ""
		acc, err := accruedFn(ctx, e.Store, c, from, now)
		var lower *rating.UnpricedError
		switch {
		case errors.As(err, &lower):
			acc, partial = lower.Accrued, lower.Error()
		case errors.Is(err, rating.ErrNoPriceBook):
			rep.unknown(cid, "the customer has no price book: its usage above the package cannot be rated")
			continue
		case err != nil:
			rep.Errors++
			rep.unknown(cid, "rate the period so far: "+err.Error())
			continue
		}
		for _, src := range byCustomer[cid] {
			rep.Sources++
			used := acc[src.ID]
			limit, ok := new(big.Rat).SetString(string(*src.SpendLimitMonth))
			if !ok {
				rep.unknown(cid, fmt.Sprintf("source %s: the spend limit %q is not a number", src.ID, string(*src.SpendLimitMonth)))
				continue
			}
			if used == nil {
				rep.unknown(cid, "source "+src.ID+": not rated in the period")
				continue
			}
			accruedOf[src.ID] = used
			if used.Cmp(limit) < 0 {
				if partial != "" {
					delete(accruedOf, src.ID) // a lower bound under the limit proves nothing
					rep.unknown(cid, "source "+src.ID+": "+partial)
				}
				continue
			}
			// THE ACTION happens once per crossing: only the call whose insert
			// wrote the (Source, period) row of spend_stops audits and
			// notifies. A later write, a restart or a second replica finds
			// the row and does nothing; an early lift deletes it, so the next
			// crossing inserts again.
			inserted, err := e.Store.RecordSpendStop(ctx, store.SpendStop{SourceID: src.ID, PeriodStart: from, StoppedAt: now, Until: until,
				Accrued: store.Decimal(used.FloatString(6)), SpendLimit: *src.SpendLimitMonth})
			if err != nil {
				rep.Errors++
				rep.unknown(cid, "record the stop of source "+src.ID+": "+err.Error())
				slog.Warn("spend-limit evaluator: record the stop", "source", src.ID, "error", err)
				continue
			}
			if !inserted {
				continue
			}
			rep.Stopped++
			details := map[string]any{"source_id": src.ID, "period": from.Format("2006-01"), "accrued": used.FloatString(6), "spend_limit": string(*src.SpendLimitMonth), "until": until.Format(time.RFC3339)}
			if err := e.Store.Audit(ctx, &c.ID, "system", "overage.spend_limit_reached", details); err != nil {
				rep.Errors++
			}
			e.notice(ctx, c, src, used, from, until)
			if err := e.Store.MarkSpendStop(ctx, src.ID, from, "notified_at", now, ""); err != nil {
				rep.Errors++
			}
		}
	}
	// Apply the open stops of this period, lift the past ones and those the
	// customer raised the limit above (or left grow mode for).
	stops, err := e.Store.OpenSpendStops(ctx)
	if err != nil {
		return rep, err
	}
	for _, ss := range stops {
		cid, slug, err := e.holder(ctx, ss.SourceID)
		switch {
		case errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalid):
			// A Source that lost its customer: no Organization to hold.
			rep.Errors++
			slog.Warn("spend-limit evaluator: a stop without a customer", "source", ss.SourceID, "error", err)
			continue
		case err != nil:
			// The database did not answer: whose stop this is is not known,
			// so the whole evaluation is evaluated again.
			return rep, fmt.Errorf("the customer of the stop of source %s: %w", ss.SourceID, err)
		}
		if only != nil && !only[cid] {
			continue
		}
		if slug == "" {
			continue // undecided: the stop stays open and touches nobody
		}
		lift := !ss.Until.After(now)
		if !lift {
			src, still := limited[ss.SourceID]
			switch {
			case !still:
				lift = true // capped now, or no limit any more
			case accruedOf[ss.SourceID] != nil:
				limit, ok := new(big.Rat).SetString(string(*src.SpendLimitMonth))
				lift = ok && accruedOf[ss.SourceID].Cmp(limit) < 0
			}
		}
		if lift {
			if err := e.Platform.ResumeOverage(ctx, slug); err != nil {
				rep.Errors++
				rep.unknown(cid, "lift the stop of source "+ss.SourceID+": "+err.Error())
				_ = e.Store.SpendStopError(ctx, ss.SourceID, ss.PeriodStart, err.Error())
				continue
			}
			if err := e.Store.MarkSpendStop(ctx, ss.SourceID, ss.PeriodStart, "cleared_at", now, ""); err != nil {
				rep.Errors++
				rep.unknown(cid, "record the lift of source "+ss.SourceID+": "+err.Error())
				continue
			}
			if ss.Until.After(now) {
				// Lifted early: the period may stop again at the new limit.
				if err := e.Store.DeleteSpendStop(ctx, ss.SourceID, ss.PeriodStart); err != nil {
					rep.Errors++
					rep.unknown(cid, "forget the lifted stop of source "+ss.SourceID+": "+err.Error())
				}
			}
			rep.Lifted++
			continue
		}
		if ss.AppliedAt != nil {
			continue
		}
		reason := fmt.Sprintf("monthly spend limit %s reached for %s (%s accrued above the package)", ss.SpendLimit, ss.PeriodStart.Format("2006-01"), ss.Accrued)
		if err := e.Platform.StopOverage(ctx, slug, ss.Until, reason); err != nil {
			rep.Errors++
			rep.unknown(cid, "hold the Organization at its package: "+err.Error())
			_ = e.Store.SpendStopError(ctx, ss.SourceID, ss.PeriodStart, err.Error())
			slog.Warn("spend-limit evaluator: hold the Organization at its package", "org", slug, "error", err)
			continue
		}
		if err := e.Store.MarkSpendStop(ctx, ss.SourceID, ss.PeriodStart, "applied_at", now, ""); err != nil {
			rep.Errors++
			rep.unknown(cid, "record the hold of source "+ss.SourceID+": "+err.Error())
			continue
		}
		rep.Applied++
	}
	return rep, nil
}

// holder is the customer of a platform Source and the Organization it
// bills: the customer's Organization slug, else the customer's own slug
// (the platform Source of an Organization is keyed by its slug). The
// Organization is empty while a sovereign-admin decides whose record it is.
func (e *Evaluator) holder(ctx context.Context, sourceID string) (string, string, error) {
	src, err := e.Store.GetSource(ctx, store.OperatorScope, sourceID)
	if err != nil {
		return "", "", err
	}
	c, err := e.Store.GetCustomer(ctx, store.OperatorScope, src.CustomerID)
	if err != nil {
		return "", "", err
	}
	if c.OrgCandidateUID != "" {
		return c.ID, "", nil
	}
	if c.OrgSlug != nil && *c.OrgSlug != "" {
		return c.ID, *c.OrgSlug, nil
	}
	return c.ID, c.Slug, nil
}

// notice sends overage.spend_limit_reached to the customer's admin. A
// failure is logged: the stop is enforced whether or not the mail went out.
func (e *Evaluator) notice(ctx context.Context, c store.Customer, src store.CostSource, used *big.Rat, from, until time.Time) {
	if e.Notify == nil || c.AdminEmail == "" {
		return
	}
	org := c.Slug
	if c.OrgSlug != nil && *c.OrgSlug != "" {
		org = *c.OrgSlug
	}
	currency := "OMR"
	if src.PriceBookID != nil {
		if pb, err := e.Store.GetPriceBook(ctx, *src.PriceBookID); err == nil && pb.Currency != "" {
			currency = pb.Currency
		}
	}
	payload := map[string]any{
		"customer_name": c.Name,
		"organization":  org,
		"package":       store.PlanName(c.PlanSlug),
		"accrued":       used.FloatString(3),
		"limit":         string(*src.SpendLimitMonth),
		"currency":      currency,
		"period":        from.Format("2006-01"),
		"until":         until.Format("2006-01-02"),
	}
	cid := c.ID
	if _, err := e.Notify.Send(ctx, notify.Request{Event: notify.EventOverageSpendLimit, To: c.AdminEmail, CustomerID: &cid, Payload: payload}); err != nil {
		slog.Warn("spend-limit evaluator: notice", "customer", c.Slug, "error", err)
	}
}
