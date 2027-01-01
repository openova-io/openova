package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// resumeAfterRestart takes up the work a previous Pod left in flight. main calls it once
// every option of h is applied (after buildRouter, before ListenAndServe):
//
//  1. handler.StartRestored starts the background work of the deployments handler.New
//     restored from the store (resumed Phase-1 watches, mesh reconciles, retry calls,
//     orphaned PDM releases, unfinished wipes, ...). New holds that work: it reads fields main sets after
//     New returns (the console gate, the k8s cache, the hand-over signer, ...), and
//     started inside New it raced those writes.
//  2. Custody.Resume finishes what a release of a child left to remove, from the note
//     on the child's tombstone. It holds up no start.
//  3. ResumeInterruptedCutover re-fires a Self-Sovereignty Cutover a restart interrupted.
//  4. handler.StartNotificationCallers registers every child whose kubeconfig is stored
//     here with this Sovereign's notification service, and publishNotifyDomain publishes
//     the sender domain it offers (ADR-0044).
//  5. publishOwnMailDomain keeps the mail records of this Sovereign's own domain
//     equal to what its mail server signs with (SVC-623).
//
// Before all of that h receives the Git writer of the wiring between regions (SOV-650) and
// the writer of the installation's list of parent domains (SVC-677).
func resumeAfterRestart(ctx context.Context, h *handler.Handler) {
	h.WiringGit = newWiringGit(slog.Default(), os.Getenv)
	h.ParentDomainList = newParentDomainList(slog.Default(), os.Getenv)
	handler.StartRestored(h)
	go newCustody(slog.Default(), h).Resume()
	h.ResumeInterruptedCutover(ctx)
	handler.StartNotificationCallers(h)
	go publishNotifyDomain(ctx, mailZones{})
	go publishOwnMailDomain(ctx, mailZones{})
}
