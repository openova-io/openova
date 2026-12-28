package main

import (
	"context"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// resumeAfterRestart takes up the work a previous Pod left in flight. main calls it once
// every option of h is applied (after buildRouter, before ListenAndServe):
//
//  1. handler.StartRestored starts the background work of the deployments handler.New
//     restored from the store (resumed Phase-1 watches, mesh reconciles, retry calls,
//     orphaned PDM releases, ...). New holds that work: it reads fields main sets after
//     New returns (the console gate, the k8s cache, the hand-over signer, ...), and
//     started inside New it raced those writes.
//  2. ResumeInterruptedCutover re-fires a Self-Sovereignty Cutover a restart interrupted.
//  3. handler.StartNotificationCallers registers every child whose kubeconfig is stored
//     here with this Sovereign's notification service, and publishNotifyDomain publishes
//     the sender domain it offers (ADR-0044).
//  4. publishOwnMailDomain keeps the mail records of this Sovereign's own domain
//     equal to what its mail server signs with (SVC-623).
func resumeAfterRestart(ctx context.Context, h *handler.Handler) {
	handler.StartRestored(h)
	h.ResumeInterruptedCutover(ctx)
	handler.StartNotificationCallers(h)
	publishNotifyDomain(ctx, handler.PowerDNSZones(h))
	publishOwnMailDomain(ctx, handler.PowerDNSZones(h))
}
