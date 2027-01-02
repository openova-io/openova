// Phase-retry endpoint for the wizard's failed-phase UX (issue #125).
//
// When a provisioning phase fails, the wizard renders a "Retry phase"
// button; this endpoint accepts that retry and re-drives the phase:
//
//  1. Phase 0 phases (tofu-init, tofu-plan, tofu-apply, tofu-output,
//     flux-bootstrap) — catalyst-api owns the OpenTofu workdir, so it
//     re-runs `tofu apply` against it (idempotent; Phase 0 IS the
//     catalyst-api's job per docs/SOVEREIGN-PROVISIONING.md §3).
//  2. Phase 1 bootstrap-kit phases (cilium … bp-catalyst-platform) — Flux
//     HelmReleases on the NEW Sovereign. catalyst-api MUST NOT exec
//     kubectl/helm there (INVIOLABLE-PRINCIPLES.md #3, Lesson #24); Flux
//     retries on its own (install.remediation.retries: 3), and until the
//     Flux Receiver webhook is wired this endpoint emits an event pointing
//     the operator at the runbook's "Rollback procedures per phase".
//  3. phase1-watch — re-attaches only the Phase-1 watcher (#6795).
//
// Every accepted retry is one entry of the record's retry calls (gate
// check FND-G02, internal/retrycall). Events stream back through the
// deployment's SSE channel, re-opened after runProvisioning closed it.
package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// phase0Phases — the OpenTofu phases this catalyst-api directly owns.
// Re-running these drives `tofu apply` against the per-deployment
// workdir, which is idempotent.
var phase0Phases = map[string]bool{
	"tofu-init":      true,
	"tofu-plan":      true,
	"tofu-apply":     true,
	"tofu-output":    true,
	"flux-bootstrap": true,
}

// phase1Phases — the bootstrap-kit HelmReleases reconciled by Flux on
// the NEW Sovereign. catalyst-api does NOT exec kubectl on these per
// architectural contract — Flux owns the retry loop.
var phase1Phases = map[string]bool{
	"cilium":               true,
	"cert-manager":         true,
	"flux":                 true,
	"crossplane":           true,
	"sealed-secrets":       true,
	"spire":                true,
	"jetstream":            true,
	"openbao":              true,
	"keycloak":             true,
	"gitea":                true,
	"bp-catalyst-platform": true,
}

// rewatchPhases — #6795 / #6799. A Phase-1 timeout on a Sovereign that
// converged later has no honest other retry: Phase 0 re-runs `tofu apply`,
// which is not idempotent once the NAT-EIP rotation left region B's SNAT rule
// and EIP outside the tofu state, and Phase 1 only prints an event.
// `phase1-watch` re-runs only the helmwatch observer, without a cloud write,
// and on OutcomeReady takes the terminal path of a first watch.
var rewatchPhases = map[string]bool{
	"phase1-watch": true,
}

// RetryPhase handles POST /api/v1/deployments/:id/phases/:phase/retry.
//
// Response:
//
//	200 — retry accepted, streamURL points to the (refreshed) SSE channel
//	400 — unknown phase id
//	403 — a Phase-0 retry whose request lacks a credential that only a
//	      sovereign-admin may have filled from the parent's own
//	503 — a Phase-0 retry after a restart, while the secret store does not give
//	      the kept keys; with the keys still in memory it goes on with a warning
//	404 — unknown deployment id, or one the caller does not own
//	409 — deployment is still in-flight; can't retry while running
//	409 — a wipe was asked for it (only the wipe can be run again), or it was removed meanwhile
//	409 — `phase1-watch` only: a watch is already attached, or the
//	      watcher's inputs (Result + kubeconfig) were never produced;
//	      the body's `error` names which
func (h *Handler) RetryPhase(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	phase := chi.URLParam(r, "phase")

	val, ok := h.deployments.Load(id)
	if !ok || notifyRegistrar(h).RemovingRecord(id) {
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	dep := val.(*Deployment)
	if !h.checkOwnership(w, r, dep) || refuseReleased(w, dep) || refuseWipeAsked(w, dep) || refuseNothingMade(w, dep) {
		return
	}

	if phase0Phases[phase] { // the keys given with the create, also after a restart
		if err := dep.keys.Open(keyOwner(h, dep)); err != nil && !errors.Is(err, provisioner.ErrNoKeptKeys) {
			h.log.Error("retry refused: the kept keys could not be read", "id", id, "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "The secret store that keeps the keys of this installation does not answer, so nothing was started. Try again in a few minutes.",
			})
			return
		}
	}

	dep.mu.Lock()
	request := dep.Request
	stillRunning := dep.Status == "provisioning" || dep.Status == "tofu-applying"
	dep.mu.Unlock()
	if stillRunning {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "deployment is still in-flight — wait for the current phase to finish before retrying",
		})
		return
	}

	switch {
	case phase0Phases[phase]:
		// The provisioner fills an empty credential of the stored request from
		// the parent's own, exactly as the create does.
		if !admitParentCredentials(h, w, r, &request) {
			return
		}
		RecordRetryCall(h, dep, "", retrycall.RoutePhase, "phase "+phase, r)
		h.retryPhase0(w, dep, phase)
	case phase1Phases[phase]:
		RecordRetryCall(h, dep, "", retrycall.RoutePhase, "phase "+phase, r)
		h.retryPhase1(w, dep, phase)
	case rewatchPhases[phase]:
		h.retryPhase1Rewatch(w, r, dep, phase)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("unknown phase %q — see docs/RUNBOOK-PROVISIONING.md for the canonical phase list", phase),
		})
	}
}

// refuseWipeAsked: what a wipe began to destroy is not built up again, and a
// record with the mark never reaches its hand-over (docs/adr/0047).
func refuseWipeAsked(w http.ResponseWriter, dep *Deployment) bool {
	dep.mu.Lock()
	asked := dep.wipeAskedAt != nil
	dep.mu.Unlock()
	if asked {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "a wipe was asked for this deployment, so it cannot be retried — run the wipe again to its end",
		})
	}
	return asked
}

// retryPhase0 re-drives the OpenTofu workflow against the deployment's
// existing workdir. The retry runs the FULL phase 0 sequence (init →
// plan → apply → output → flux-bootstrap) because OpenTofu's plan/apply
// model is "the whole stack converges to declared state," not "re-run
// only this step." Idempotency means failed-on-apply with a transient
// error (e.g. Hetzner rate-limit) becomes a successful apply on retry.
func (h *Handler) retryPhase0(w http.ResponseWriter, dep *Deployment, phase string) {
	// CLD-162: the tofu commands of the retry use the installation the record
	// stores; a record from before stores none, and the one resolved is stored.
	installation, err := provisioner.RecordInstallation(context.Background(), provisioner.ResolveProvider(&dep.Request), dep.Request.CloudAccount(provisioner.ResolveProvider(&dep.Request)), dep.Request.Installation)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-field", "field": "installation", "message": err.Error()})
		return
	}
	// The channels of the last run are closed: a client that connects again reads
	// the history and then these.
	dep.mu.Lock()
	dep.Request.Installation = installation
	events, done := make(chan provisioner.Event, 256), make(chan struct{})
	dep.eventsCh, dep.done = events, done
	dep.Status = "provisioning"
	dep.Error = ""
	dep.FinishedAt = time.Time{}
	if dep.Result != nil {
		dep.Result.Phase1Outcome = "" // the old watch says nothing about this run
	}
	dep.mu.Unlock()

	// On disk before the goroutine starts: a restart in between takes it up. A record that was
	// removed meanwhile is not built up again: nobody could reach what it creates.
	if err := saveDeployment(h, dep); errors.Is(err, store.ErrNotHeld) {
		close(events)
		close(done)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this deployment was removed meanwhile, so nothing was retried"})
		return
	} else if err != nil {
		h.log.Error("retry: its start was not saved", "id", dep.ID, "err", err)
	}

	h.Provisioning.Run(dep.ID, func(run context.Context) { h.runProvisioningRetry(run, dep, phase) })

	writeJSON(w, http.StatusOK, map[string]string{
		"id":        dep.ID,
		"status":    "provisioning",
		"phase":     phase,
		"streamURL": fmt.Sprintf("/api/v1/deployments/%s/logs", dep.ID),
		"message":   fmt.Sprintf("Phase 0 retry accepted — re-running tofu apply against the existing workdir (idempotent). Reopen the SSE stream to follow progress."),
	})
}

// retryPhase1 emits a structured event explaining that Flux owns the
// HelmRelease retry loop and pointing the operator at the runbook for
// manual reconciliation if Flux's automatic remediation has already
// exhausted (`install.remediation.retries: 3`).
//
// We do NOT exec kubectl here — that would violate Lesson #24. The
// architectural retry primitive for Phase 1 is Flux's own
// remediation, plus a notification-controller Receiver webhook on the
// new Sovereign (wired through a separate ticket).
func (h *Handler) retryPhase1(w http.ResponseWriter, dep *Deployment, phase string) {
	dep.mu.Lock()
	dep.eventsCh = make(chan provisioner.Event, 16)
	dep.done = make(chan struct{})
	dep.mu.Unlock()

	// Emit the structured event into a goroutine so the SSE client
	// reconnecting to /logs sees it immediately and can render it. We
	// record the event into the durable buffer too so a late connection
	// after `done` fires still sees the operator instructions.
	go func() {
		defer close(dep.eventsCh)
		defer close(dep.done)
		ev := provisioner.Event{
			Time:  time.Now().UTC().Format(time.RFC3339),
			Phase: phase,
			Level: "info",
			Message: "Phase 1 retry: this HelmRelease is reconciled by Flux on the new Sovereign (not by catalyst-api). " +
				"Flux applies install.remediation.retries=3 automatically; if those exhausted, the operator runs " +
				"`kubectl annotate --overwrite helmrelease/bp-" + phase + " -n flux-system reconcile.fluxcd.io/requestedAt=$(date +%s)` " +
				"on the new Sovereign's kube-context. See docs/RUNBOOK-PROVISIONING.md " +
				"§Rollback-procedures-per-phase for the full procedure.",
		}
		recorded := h.recordEventAndPersist(dep, ev)
		select {
		case dep.eventsCh <- recorded:
		default:
		}
	}()

	writeJSON(w, http.StatusOK, map[string]string{
		"id":        dep.ID,
		"status":    "manual-retry-required",
		"phase":     phase,
		"streamURL": fmt.Sprintf("/api/v1/deployments/%s/logs", dep.ID),
		"runbook":   "docs/RUNBOOK-PROVISIONING.md#rollback-procedures-per-phase",
		"message":   fmt.Sprintf("Phase 1 (%s) is owned by Flux on the new Sovereign — operator action required if automatic remediation exhausted.", phase),
	})
}

// retryPhase1Rewatch re-attaches ONLY the Phase-1 helmwatch observer to a
// terminal deployment (#6795 / #6799). It performs no `tofu apply` and no
// cloud write of any kind: the watcher reads HelmRelease status through
// the kubeconfig the Sovereign PUT back during its first run.
//
// State transitions:
//
//	failed (phase1Outcome=timeout|…)  ──POST phase1-watch──▶  phase1-watching
//	phase1-watching  ──watch OutcomeReady──▶  ready   (+ fireHandover, same as first launch)
//	phase1-watching  ──any other outcome──▶   failed  (Error names the outcome)
//
// Preconditions (409 with a naming `error` otherwise): no watch is
// currently attached, the record is not adopted, Phase 0 produced a
// Result, and a kubeconfig exists on disk — either the stamped
// Result.KubeconfigPath or the conventional <kubeconfigsDir>/<id>.yaml
// (#3153: the stamp is `omitempty` and can be lost across a mothership
// roll while the file survives on the PVC).
//
// The reset mirrors PutKubeconfig's relaunch and resumePhase1Watch: clear
// the terminal markers and phase1Started, allocate a fresh eventsCh/done
// pair, and close it here, because runProvisioning is not on this path.
func (h *Handler) retryPhase1Rewatch(w http.ResponseWriter, r *http.Request, dep *Deployment, phase string) {
	// Resolve the kubeconfig BEFORE taking dep.mu — the helper takes the
	// lock itself and stats the file on disk.
	kubeconfigPath, haveKubeconfig := h.resolvePrimaryKubeconfigPath(dep)
	if !standing(h, w, dep.ID) {
		return
	}
	defer removing.Unlock()

	dep.mu.Lock()
	var refuse string
	switch {
	case dep.Status == "phase1-watching" || dep.liveWatcher != nil:
		refuse = "a Phase-1 watch is already attached to this deployment — wait for it to terminate before re-watching"
	case dep.Status == "adopted":
		refuse = "deployment is already adopted — the handover has completed; nothing to re-watch"
	case dep.Result == nil:
		refuse = "Phase 0 never produced a result for this deployment (no tofu outputs) — the watcher has nothing to observe; use a Phase 0 retry instead"
	case !haveKubeconfig:
		refuse = "no kubeconfig was ever posted for this deployment (Result.kubeconfigPath empty and no <kubeconfigsDir>/<id>.yaml on disk) — the watcher needs it; verify cloud-init completed the kubeconfig PUT"
	}
	if refuse != "" {
		dep.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{
			"id":    dep.ID,
			"phase": phase,
			"error": refuse,
		})
		return
	}

	dep.Result.KubeconfigPath = kubeconfigPath
	dep.Result.Phase1Outcome = ""
	dep.Result.Phase1FinishedAt = nil
	dep.Result.ComponentStates = nil
	dep.Status = "phase1-watching"
	dep.Error = ""
	dep.FinishedAt = time.Time{}
	dep.phase1Started = false
	dep.eventsCh = make(chan provisioner.Event, 256)
	dep.done = make(chan struct{})
	dep.mu.Unlock()
	RecordRetryCall(h, dep, "", retrycall.RoutePhase, "phase "+phase, r)
	takeUpDelegation(h, dep) // one that stopped after the last watch ended

	// Record the banner into the durable buffer (this also persists the
	// phase1-watching flip, so a Pod restart mid-watch rehydrates as
	// resumable rather than as the stale "failed") and offer it to the
	// live SSE channel without blocking.
	recorded := h.recordEventAndPersist(dep, provisioner.Event{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Phase:   phase,
		Level:   "info",
		Message: "Phase-1 re-watch initiated — no tofu, no cloud writes. Re-attaching the HelmRelease watcher through the existing kubeconfig; status flips to ready (and the handover fires) only when every component reports installed.",
	})
	select {
	case dep.eventsCh <- recorded:
	default:
	}

	h.log.Info("phase 1 re-watch initiated (no tofu, no cloud writes)",
		"id", dep.ID,
		"kubeconfigPath", kubeconfigPath,
	)

	// phase1WatchWG is the test-only WaitGroup resumePhase1Watch honours
	// so a test can await the goroutine before its TempDir is removed.
	if h.phase1WatchWG != nil {
		h.phase1WatchWG.Add(1)
	}
	go func() {
		if h.phase1WatchWG != nil {
			defer h.phase1WatchWG.Done()
		}
		h.runPhase1Watch(dep)
		// markPhase1Done flips Status terminal but does not close the
		// channels — runProvisioning owns that on the first-launch path.
		// Here we allocated them, so we close them. Same nil-check +
		// recover defence as resumePhase1Watch against a concurrent wipe
		// that nils eventsCh after closing it.
		defer func() { _ = recover() }()
		dep.mu.Lock()
		evCh := dep.eventsCh
		doneCh := dep.done
		dep.mu.Unlock()
		select {
		case <-doneCh:
		default:
			if evCh != nil {
				close(evCh)
			}
			if doneCh != nil {
				close(doneCh)
			}
		}
	}()

	writeJSON(w, http.StatusOK, map[string]string{
		"id":        dep.ID,
		"status":    "phase1-watching",
		"phase":     phase,
		"streamURL": fmt.Sprintf("/api/v1/deployments/%s/logs", dep.ID),
		"message":   "Phase-1 re-watch accepted — no tofu, no cloud writes. Reopen the SSE stream to follow convergence; the record flips to ready and the handover fires when every component is installed.",
	})
}

// runProvisioningRetry mirrors runProvisioning but re-uses the existing
// deployment workdir (no fresh fqdn check, no fresh tofu init if .terraform/
// already exists). The provisioner.Provision call itself is idempotent
// against an existing workdir.
func (h *Handler) runProvisioningRetry(run context.Context, dep *Deployment, retriedPhase string) {
	// Sealed again: the entry of the run before may be on its way out.
	dep.mu.Lock()
	request := dep.Request
	dep.mu.Unlock()
	if err := keepKeys(h, dep, request, true); err != nil {
		h.log.Warn("retry: its keys could not be sealed; after a restart they have to be given again", "id", dep.ID, "err", err)
	}
	// Every event of the retry goes into the history, as in runProvisioning.
	producer := make(chan provisioner.Event, 256)
	teeDone := make(chan struct{})
	go func() {
		defer close(teeDone)
		for ev := range producer {
			// As in runProvisioning: every event lands on disk, so a Pod
			// restart mid-retry still has the full history. The lock orders
			// the send with a wipe that puts its own stream there.
			recorded := h.recordEventAndPersist(dep, ev)
			dep.mu.Lock()
			select {
			case dep.eventsCh <- recorded:
			default:
			}
			dep.mu.Unlock()
		}
	}()

	prov := provisioner.New()
	ctx, cancel := context.WithTimeout(run, 180*time.Minute) // as the first run: a given server is installed by a retry after its one restart
	defer cancel()

	producer <- provisioner.Event{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Phase:   retriedPhase,
		Level:   "info",
		Message: fmt.Sprintf("Retry initiated for phase %q — running `tofu apply` against existing workdir (idempotent).", retriedPhase),
	}

	result, err := prov.Provision(ctx, dep.Request, producer)
	close(producer)
	<-teeDone

	if err != nil {
		dep.mu.Lock()
		if !dep.wipeInFlight { // else the status is the wipe's
			dep.FinishedAt, dep.Status, dep.Error = time.Now(), "failed", err.Error()
		}
		dep.mu.Unlock()
		h.log.Error("retry provision failed", "id", dep.ID, "phase", retriedPhase, "err", err)
		h.persistDeployment(dep)
		closeRun(dep)
		return
	}

	// #5381: a retry runs the same chain as a first apply (status, DNS,
	// delegation, phase-1 watch). Without it a retried deployment read ready
	// with no DNS record and no watch behind it.
	h.log.Info("retry provision complete: running the post-apply chain",
		"id", dep.ID, "phase", retriedPhase)
	applyComplete(h, dep, result)

	dep.mu.Lock()
	dep.FinishedAt = time.Now()
	dep.mu.Unlock()
	// Terminal persist for the retry, before done closes: as in runProvisioning.
	h.persistDeployment(dep)
	closeRun(dep)
}

// validatePhaseID — exported helper for tests.
func validatePhaseID(phase string) error {
	if strings.TrimSpace(phase) == "" {
		return errors.New("phase id required")
	}
	if !phase0Phases[phase] && !phase1Phases[phase] && !rewatchPhases[phase] {
		return fmt.Errorf("unknown phase %q", phase)
	}
	return nil
}
