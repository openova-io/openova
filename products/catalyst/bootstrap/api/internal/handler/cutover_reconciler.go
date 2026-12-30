package handler

import (
	"context"
	"os"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/releasehold"
)

// #4635 — LEVEL-TRIGGERED sovereignty-cutover reconciler.
//
// The cutover used to be driven ONLY by edge-triggered events: the
// bp-self-sovereign-cutover Helm post-install hook (source="internal",
// fires once at chart-install) and the handover-seal path (handover.go's
// ReceiveTofuArchive fires the engine once, source="handover"). Both are
// fire-once. If either loses its timing race or the engine crashes/wedges
// mid-run, NOTHING re-fires it — the Sovereign sits sealed-but-uncut for
// hours until an unrelated chart roll happens to re-fire the upgrade hook
// (observed live on dep 8fd457a8: trigger 425'd, seal written 2 min later,
// cutover stuck at 0% for hours). That is non-deterministic.
//
// This reconciler closes the gap: it ensures the cutover engine is running
// whenever the cause (phase HandedOver) exists and the effect (the durable
// cutover-complete seal) does not. A FAILED step is repeated only within a
// bounded budget (SOV-242); a step that waits for the owner uses none of it.
//
// Safety: spawnCutoverEngine is fully idempotent — it no-ops when the
// durable cutover-complete seal exists (#3667), when a run is already in
// flight on this Pod, and (for source="internal") when handover is not yet
// sealed. We fire with source="reconcile", which is NOT the internal arm,
// so the handover-gate is skipped — but runCutoverReconcilePass only fires
// AFTER confirming the seal exists itself, so the engine never half-pivots
// the registry pre-handover. The net effect of a redundant pass is a cheap
// status read + an "already running"/"already complete" no-op.

const defaultCutoverReconcileInterval = 2 * time.Minute

// Warmup lets the handover-seal path in ReceiveTofuArchive (which also fires
// the engine) run first on a new Pod. A double fire is harmless; this keeps the
// logs clean. A variable only so that a test need not wait.
var cutoverReconcileWarmup = 90 * time.Second

// StartCutoverReconciler launches the level-triggered cutover reconciler in
// a background goroutine; ctx cancellation stops the loop. Run from main.go
// after the handler + OpenBao client are wired.
//
// Gated to Sovereigns configured to auto-cut-over: when
// CATALYST_FIRE_CUTOVER_ON_HANDOVER=false (the #4061 default on a PERMANENT
// customer Sovereign, where the cutover is a deliberate operator action via
// the BSS CTA) the reconciler stays dormant — it would otherwise re-fire a
// cutover the operator has not chosen to start. Disable with
// CATALYST_CUTOVER_RECONCILER_ENABLED=false. In both cases one thing stays: a
// cutover that rests in the hold before the parent lets go goes on by itself
// at the hold's end (releasehold.Pass, ADR-0061).
func (h *Handler) StartCutoverReconciler(ctx context.Context) {
	interval := durationEnv("CATALYST_CUTOVER_RECONCILE_INTERVAL", defaultCutoverReconcileInterval)
	afterHold := func(ctx context.Context) { releasehold.Pass(ctx, cutoverOps(h), h.log) }
	if os.Getenv("CATALYST_CUTOVER_RECONCILER_ENABLED") == "false" {
		h.log.Info("[CUTOVER-RECONCILE] disabled via CATALYST_CUTOVER_RECONCILER_ENABLED=false")
		go cutoverreconcile.Every(ctx, cutoverReconcileWarmup, interval, afterHold, h.log)
		return
	}
	if !fireCutoverOnHandover() {
		h.log.Info("[CUTOVER-RECONCILE] dormant: fireCutoverOnHandover=false (operator-gated Sovereign; cutover fires via the BSS CTA, #4061)")
		go cutoverreconcile.Every(ctx, cutoverReconcileWarmup, interval, afterHold, h.log)
		return
	}

	h.log.Info("[CUTOVER-RECONCILE] starting (level-triggered; a failed step is repeated within a bounded budget)",
		"intervalSec", int(interval.Seconds()), "warmupSec", int(cutoverReconcileWarmup.Seconds()))
	go cutoverreconcile.Every(ctx, cutoverReconcileWarmup, interval, h.runCutoverReconcilePass, h.log)
}

// runCutoverReconcilePass performs one idempotent reconcile pass. The decision
// lives in package cutoverreconcile; cutoverOps wires the engine into it.
func (h *Handler) runCutoverReconcilePass(ctx context.Context) {
	cutoverreconcile.Pass(ctx, cutoverOps(h), time.Now(), cutoverreconcile.DefaultPolicy, h.log)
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
	return ownerkey.DepsOf(func() cutoverreconcile.Ops { return cutoverOps(h) }, core, func() *openbao.Client { return h.openbao }, h.AuditBus)
}
