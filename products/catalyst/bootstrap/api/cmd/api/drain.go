package main

import (
	"context"
	"log/slog"
	"os"
	"time"
)

// defaultDrainBudget caps the HTTP drain.
//
// Kubernetes' default terminationGracePeriodSeconds is 30s. Overrunning it does
// not buy a cleaner exit — the kubelet just SIGKILLs, which is the abrupt kill
// this whole change exists to remove, only later. 25s leaves headroom for the
// orphan-release join that follows the drain.
const defaultDrainBudget = 25 * time.Second

// httpDrainer is the http.Server surface drainOnSignal needs. Narrowed to one
// method so a test can substitute a fake without standing up a real listener.
type httpDrainer interface {
	Shutdown(ctx context.Context) error
}

// orphanReleaseJoiner is the handler surface drainOnSignal needs.
type orphanReleaseJoiner interface {
	WaitOrphanReleases()
	// StopCutoverEngine (#6289) cancels a running sovereignty-cutover engine
	// and waits for it to yield + release its Lease, so the incoming Pod's
	// resume is the ONLY driver. Bounded by ctx.
	StopCutoverEngine(ctx context.Context)
}

// runJoiner is the provisioning-run surface drainOnSignal needs (the handler's
// rungroup.Group, h.Provisioning).
type runJoiner interface {
	// Wait joins the provisioning runs a create or a retry started, their
	// last persist included. Bounded by ctx; it reports whether every run
	// had returned.
	Wait(ctx context.Context) bool
}

// drainOnSignal blocks until sigCh delivers, then shuts the HTTP server down,
// joins the provisioning runs within the budget, ends the loops that keep the
// links between regions, and joins the in-flight orphan-release goroutines — in
// that order (#5767). A request can start a provisioning run, so that join, too,
// comes after the drain; the end of a run can start a link loop, so their end
// (stopLinks, handler.StopLinkLoops) comes after that join.
//
// The order is the substance of this function, not an implementation detail.
// Draining first and joining second is what makes the join terminate: past
// Shutdown no new request can arrive, so no new orphan-release work can be
// spawned. Joining first would race — a request landing mid-join spawns a
// goroutine the join has already passed, and we would exit while it is still
// writing to the store.
//
// Extracted from main() so the ordering is testable without delivering a real
// signal to the test process.
func drainOnSignal(
	sigCh <-chan os.Signal,
	srv httpDrainer,
	joiner orphanReleaseJoiner,
	provisioning runJoiner,
	stopLinks func(context.Context) bool,
	budget time.Duration,
	log *slog.Logger,
) {
	sig := <-sigCh
	log.Info("shutdown signal received; draining", "signal", sig.String())

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		// Deliberately not fatal, and deliberately still followed by the
		// join. A drain that overran its budget leaves in-flight requests
		// cut, but an orphan-release goroutine killed mid-persistDeployment
		// is the worse outcome (#489 subdomain lock), so we still wait for
		// it rather than returning early on this error.
		log.Warn("http drain did not finish inside the budget; continuing to the orphan-release join",
			"err", err, "budget", budget.String())
	}

	// #6289 — yield the cutover state machine BEFORE the successor's resume
	// can take it: cancel the engine, let it release the Lease. Without this
	// the outgoing Pod kept stepping the chain through its whole grace
	// period while the incoming Pod drove it too.
	joiner.StopCutoverEngine(ctx)
	log.Info("cutover engine stopped (yielded + lease released if one was held)")

	// A provisioning run persists its deployment after its status turns
	// terminal; one that ends inside the budget lands that write before the
	// exit. One still running when the budget ends is restored by the next
	// Pod from the record it last wrote.
	if provisioning.Wait(ctx) {
		log.Info("provisioning runs joined, no provisioning persist left in flight")
	} else {
		log.Warn("provisioning runs still in flight at the end of the drain budget; continuing to the orphan-release join",
			"budget", budget.String())
	}

	// Only now: a provisioning run joined above can wait for the regions a link
	// loop links. When the runs used up the budget the loops are still told to
	// end; only the wait for them is over.
	if stopLinks(ctx) {
		log.Info("the loops of the links between regions ended")
	} else {
		log.Warn("a loop of the links between regions was still in a pass at the end of the drain budget",
			"budget", budget.String())
	}

	joiner.WaitOrphanReleases()
	log.Info("drain complete — orphan PDM releases joined, no persist left in flight")
}
