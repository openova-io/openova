package handler

import (
	"context"
	"os"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/egresshold"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/releasehold"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wayback"
)

// #4635 — LEVEL-TRIGGERED sovereignty-cutover reconciler.
// Two events start the cutover, each fired once: the chart's post-install hook
// and the hand-over. If one loses its race or the engine ends mid-run, neither
// fires again. This reconciler closes the gap (package cutoverreconcile). A
// FAILED step is repeated only within a bounded budget (SOV-242).
//
// spawnCutoverEngine does nothing when the cutover is sealed complete (#3667),
// was taken back (package wayback) or runs on this Pod; source="reconcile" skips
// its handover gate, so a pass confirms the hand-over itself first.

const defaultCutoverReconcileInterval = 2 * time.Minute

// Warmup lets the handover-seal path in ReceiveTofuArchive (which also fires the
// engine) run first on a new Pod. A variable only so that a test need not wait.
var cutoverReconcileWarmup = 90 * time.Second

// StartCutoverReconciler launches the reconciler in the background until ctx
// ends. Run from main.go after the handler + OpenBao client are wired.
//
// It is dormant when CATALYST_FIRE_CUTOVER_ON_HANDOVER=false (the #4061 default
// on a PERMANENT customer Sovereign: a person starts the cutover) and disabled
// with CATALYST_CUTOVER_RECONCILER_ENABLED=false. In both cases a cutover in the
// hold before the parent lets go goes on by itself at the hold's end
// (releasehold.Pass, ADR-0061), and the parent's silence is put on record.
func (h *Handler) StartCutoverReconciler(ctx context.Context) {
	interval := durationEnv("CATALYST_CUTOVER_RECONCILE_INTERVAL", defaultCutoverReconcileInterval)
	pass := func(ctx context.Context) {
		releasehold.Pass(ctx, cutoverOps(h), h.log)
		settleParentAccess(ctx, h)
	}
	switch {
	case os.Getenv("CATALYST_CUTOVER_RECONCILER_ENABLED") == "false":
		h.log.Info("[CUTOVER-RECONCILE] disabled via CATALYST_CUTOVER_RECONCILER_ENABLED=false")
	case !fireCutoverOnHandover():
		h.log.Info("[CUTOVER-RECONCILE] dormant: fireCutoverOnHandover=false (operator-gated Sovereign; cutover fires via the BSS CTA, #4061)")
	default:
		pass = h.runCutoverReconcilePass
		h.log.Info("[CUTOVER-RECONCILE] starting (level-triggered; a failed step is repeated within a bounded budget)",
			"intervalSec", int(interval.Seconds()), "warmupSec", int(cutoverReconcileWarmup.Seconds()))
	}
	go cutoverreconcile.Every(ctx, cutoverReconcileWarmup, interval, pass, h.log)
	watchEgressHold(ctx, h)
}

// watchEgressHold opens, in every mode and from the first moment, the regions
// the independence proof left closed (SOV-694), until ctx or the engine ends.
func watchEgressHold(ctx context.Context, h *Handler) {
	engine, stop := context.WithCancel(h.cutoverEngineContext())
	context.AfterFunc(ctx, stop)
	go h.egressHold.Watch(engine, func() (egresshold.Installation, bool) {
		deps, err := h.cutoverDepsFor()
		if err != nil {
			return egresshold.Installation{}, false // a Sovereign without the cutover chart
		}
		return egressHoldOf(h, deps), true
	})
}

// runCutoverReconcilePass performs one idempotent reconcile pass. The decision
// lives in package cutoverreconcile; cutoverOps wires the engine into it.
func (h *Handler) runCutoverReconcilePass(ctx context.Context) {
	ops := cutoverOps(h)
	releasehold.Restore(ctx, ops, h.log) // the hand-over seal lies in the status that may be gone
	cutoverreconcile.Pass(ctx, ops, time.Now(), cutoverreconcile.DefaultPolicy, h.log)
	settleParentAccess(ctx, h)
}

// settleParentAccess puts the parent's silence after its release on record.
func settleParentAccess(ctx context.Context, h *Handler) {
	if deps, err := h.cutoverDepsFor(); err == nil {
		h.parentAccess.Settle(ctx, parentAccessOf(h, deps))
	}
}

// parentAccessOf hands package parentaccess what its report needs.
func parentAccessOf(h *Handler, deps *cutoverDeps) parentaccess.Installation {
	return parentaccess.InstallationOf(cutoverOps(h), pivotRegions(deps, h.resolveCutoverDeployment, h.coreFactory), h.k8sCache)
}

// cutoverOps answers the engine's operations for one pass or one request: Read
// comes first, the others use the client it found.
func cutoverOps(h *Handler) cutoverreconcile.Ops {
	var deps *cutoverDeps
	return cutoverreconcile.Ops{
		HandoverSealed: h.sovereignHandedOver,
		CutoverSealed:  h.sovereignCutoverComplete,
		Read: func(ctx context.Context) (status map[string]string, err error) {
			if deps, err = h.cutoverDepsFor(); err != nil {
				return nil, cutoverreconcile.ErrNoChart // a Sovereign without the cutover chart — benign, skip
			}
			return readCutoverStatus(ctx, deps)
		},
		Record: func(ctx context.Context, m map[string]string) error { return patchCutoverStatus(ctx, deps, m) },
		Fire: func(ctx context.Context) (bool, error) {
			res, err := h.fireCutoverEngine(ctx, deps, "reconcile")
			return err == nil && res.outcome == cutoverSpawnStarted, err
		},
		Ended: func(ctx context.Context, step string) bool {
			_, cond, _ := findExistingTerminalJobForStep(ctx, deps, step)
			return cond == batchv1.JobComplete
		},
		Publish: func(snap string) {
			h.publishCutoverEvent(h.cutoverBusFor(), cutoverEvent{Phase: cutoverPhaseSnapshot, Level: "info", Message: snap})
		},
	}
}

// OwnerKeyDeps hands package ownerkey what its route needs of the platform.
func OwnerKeyDeps(h *Handler) ownerkey.Deps {
	core := func() (kubernetes.Interface, error) {
		deps, err := h.cutoverDepsFor()
		if err != nil {
			return nil, err
		}
		return deps.core, nil
	}
	return ownerkey.DepsOf(func() cutoverreconcile.Ops { return cutoverOps(h) }, core, ownerkey.RunNowBy(h.dynamicClientOrFallback, createJobFromCronJob), func() *openbao.Client { return h.openbao }, h.AuditBus)
}

// WayBackRoute is the owner's request to take an unfinished cutover back.
func WayBackRoute(h *Handler) *wayback.Route {
	return wayback.New(h.log, func() cutoverreconcile.Ops { return cutoverOps(h) }, func() *audit.Bus { return h.auditBus },
		func(ctx context.Context) (bool, error) {
			deps, err := h.cutoverDepsFor()
			if err != nil {
				return false, err
			}
			return wayback.Jobs{Core: deps.core, NS: deps.ns}.Released(ctx)
		})
}
