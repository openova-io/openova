package handler

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/latehandover"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The late hand-over (docs/adr/0047, which also keeps the history of #3319,
// #5253 and #6082): Flux reconciles on after the Phase-1 budget, so a record
// whose cluster demonstrably converged hands over. The record names the
// candidate; the live cluster decides.

// convergedLateLoop wires the standing look at one record (latehandover.Loop).
func convergedLateLoop(h *Handler, dep *Deployment) latehandover.Loop {
	return latehandover.Loop{
		Loops: &h.loops, Log: h.log, ID: dep.ID, Interval: h.convergedLateInterval,
		Candidate: func() bool { return lateHandoverDue(h, dep) },
		Pass:      func(loop string) lifecycle.Pass { return h.parentLoopPass(dep, loop) },
		Short: func() string {
			// The hand-over ends the parent's link loop: the link stands first.
			if len(dep.Request.Regions) > 1 && !dep.crossRegionLanded.IsSet() {
				return "the link between the regions has not landed"
			}
			return convergedLateShort(h, dep)
		},
		HandOver: func() bool { return convergedLateHandOver(h, dep) },
	}
}

// installationLoop wires the look at the installation document in every region
// (lifecycle.InstallationLoop). It is due while the parent holds this very
// record, a way into its cluster, and nobody asked to wipe it.
func installationLoop(h *Handler, dep *Deployment) lifecycle.InstallationLoop {
	return lifecycle.InstallationLoop{
		Loops: &h.loops, Log: h.log, ID: dep.ID, Clusters: h.k8sCache, State: &dep.installation,
		Request: func() *provisioner.Request {
			dep.mu.Lock()
			defer dep.mu.Unlock()
			req := dep.Request
			return &req
		},
		Due: func() bool {
			if !holdsRecord(h, dep) || h.chrootServesDeployment(dep) {
				return false
			}
			dep.mu.Lock()
			ended := dep.wipeAskedAt != nil || dep.wipeInFlight || dep.Status == "wiping" || dep.Status == "wiped" || dep.Status == lifecycle.StatusReleased
			dep.mu.Unlock()
			_, reachable := h.resolvePrimaryKubeconfigPath(dep)
			return !ended && reachable
		},
		HandedOver: func() bool {
			dep.mu.Lock()
			defer dep.mu.Unlock()
			return lifecycle.ReadHandover(dep.Result) == lifecycle.HandoverDone
		},
		Save: func() { h.persistDeployment(dep) },
	}
}

// resumeInstallation goes on after a restart, once the cache lists the regions.
func resumeInstallation(h *Handler, dep *Deployment) {
	latehandover.AwaitClusters(h.k8sCache.Clusters, dep.ID, len(dep.Request.Regions))
	installationLoop(h, dep).Run(nil)
}

// installationDue: a restart found a delivery that is not complete, or a record
// that is ready and not handed over. A Sovereign that was handed over with no
// delivery on record is left alone (SOV-340).
func installationDue(h *Handler, dep *Deployment) bool {
	loop := installationLoop(h, dep)
	dep.mu.Lock()
	past := dep.Status == "ready" || (dep.Result != nil && dep.Result.HandoverFiredAt != nil)
	dep.mu.Unlock()
	owed := dep.installation.Get() != nil || !loop.HandedOver()
	return h.k8sCache != nil && past && owed && !dep.installation.Complete() && loop.Due()
}

// lateHandoverDue: this parent still holds this very record, does not run on
// the installation itself, and the hand-over is outstanding.
func lateHandoverDue(h *Handler, dep *Deployment) bool {
	return holdsRecord(h, dep) && !h.chrootServesDeployment(dep) &&
		(convergedLateCandidate(dep) || readyNotHandedOver(h, dep))
}

// holdsRecord is false once the record was deleted or replaced: a loop that
// still points at the old one must neither act on it nor write it back.
func holdsRecord(h *Handler, dep *Deployment) bool {
	held, ok := h.deployments.Load(dep.ID)
	return ok && held == any(dep)
}

// convergedLateCandidate reads the record alone: it ended failed, on an outcome
// the cluster can outgrow, has not handed over, and nobody asked to wipe it. A
// wipe that did not finish leaves the record failed over a cluster that may
// still look converged.
//
// Every other outcome (no kubeconfig, no Flux, no CRDs, nothing observed) names
// a cluster the census cannot speak for.
func convergedLateCandidate(dep *Deployment) bool {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if dep.Status != "failed" || dep.wipeAskedAt != nil || dep.Result == nil || dep.Result.HandoverFiredAt != nil {
		return false
	}
	switch dep.Result.Phase1Outcome {
	case helmwatch.OutcomeTimeout, helmwatch.OutcomeReady, helmwatch.OutcomeFailed:
		return true
	}
	return false
}

// readyNotHandedOver: the record is ready, but its hand-over never completed (a
// restart during the certificate wait), and fireHandover could complete it.
func readyNotHandedOver(h *Handler, dep *Deployment) bool {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return h.handoverSigner != nil && dep.Status == "ready" && dep.wipeAskedAt == nil && dep.AdoptedAt == nil &&
		dep.Result != nil && dep.Result.HandoverFiredAt == nil &&
		strings.TrimSpace(dep.Request.SovereignFQDN) != "" &&
		strings.TrimSpace(dep.OwnerEmail+dep.Request.OrgEmail) != ""
}

// convergedLateShort asks the clusters once and says what is missing for the
// hand-over; "" = nothing.
func convergedLateShort(h *Handler, dep *Deployment) string {
	path, ok := h.resolvePrimaryKubeconfigPath(dep)
	if !ok {
		return "no kubeconfig of the primary region resolves"
	}
	ready, total, readyIDs, err := censusHelmReleases(path)
	if err != nil {
		return "the census of the primary region failed: " + err.Error()
	}
	if missing := latehandover.Missing(ready, total); missing != "" {
		return missing
	}
	// #6082: a component the record names as failed must be SEEN Ready. The
	// count alone cannot tell when its release is absent or suspended.
	if stillFailed := notRecoveredFailedComponents(dep, readyIDs); len(stillFailed) > 0 {
		return fmt.Sprintf("recorded as failed and not observed Ready: %v", stillFailed)
	}
	// #7902: ready means every region; the census above is the primary's alone.
	dep.mu.Lock()
	recorded := maps.Clone(dep.secondaryKubeconfigPaths)
	dep.mu.Unlock()
	followers := crossregion.FollowerKubeconfigs(h.kubeconfigsDir, dep.ID, recorded)
	if want := len(dep.Request.Regions) - 1; len(followers) < want {
		return fmt.Sprintf("only %d of %d other regions have handed in their kubeconfig", len(followers), want)
	}
	if short := crossregion.Shortfall(context.Background(), followers, h.clusterMeshDynamicClient, clusterMeshCallTimeout); len(short) > 0 {
		return fmt.Sprintf("another region has not converged: %v", short)
	}
	// #3971: the watch asks this before it says ready; so does this path.
	return h.evaluateStorageDurabilityGate(dep, path)
}

// convergedLateHandOver flips a failed record to ready and runs the hand-over
// chain, each step idempotent and self-guarding. False = not handed over.
func convergedLateHandOver(h *Handler, dep *Deployment) bool {
	// Probe the front door BEFORE the flip and outside the lock, as
	// markPhase1Done does: the census says nothing about it (UAT row 241).
	probed := h.consoleProbe != nil
	var consoleErr error
	if probed {
		consoleErr = h.consoleProbe(dep.Request.SovereignFQDN)
	}
	if !convergedLateFlip(h, dep, probed, consoleErr) {
		return false
	}
	h.persistDeployment(dep)
	h.log.Info("converged-late: the cluster has converged; the hand-over chain starts", "id", dep.ID)

	fireHandoverOf(h, dep, true)
	dep.mu.Lock()
	fired := dep.Result != nil && dep.Result.HandoverFiredAt != nil
	dep.mu.Unlock()
	if !fired {
		return false // refused or failed; what follows is for a handed-over record
	}
	h.runHandoverJobSweep(dep)
	// Deliver what the Sovereign reads after the hand-over on this path too.
	go h.runPostHandoverStateDelivery(dep)
	// #4212 — enroll the DR-capable spine into the object model on this path too.
	go h.runPostHandoverSpineApplications(dep)
	return true
}

// convergedLateFlip makes the record say ready. It reads the state again under
// the lock: a wipe, a deletion or a new watch since the census wins.
func convergedLateFlip(h *Handler, dep *Deployment, probed bool, consoleErr error) bool {
	now := time.Now().UTC()
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if dep.wipeAskedAt != nil || dep.Result == nil || !holdsRecord(h, dep) || (dep.Status != "failed" && dep.Status != "ready") {
		return false
	}
	if dep.Status == "failed" {
		dep.Status = "ready"
		if dep.Result.Phase1FinishedAt == nil {
			dep.Result.Phase1FinishedAt = &now
		}
		// A ready record must not carry an Error (/deployments/{id} renders it
		// as a hard failure). The console text of a pre-#5253 record moves to
		// the non-fatal surface; the text of a failed component or a spent
		// budget is obsolete, the census just saw all Ready (#6082).
		switch dep.Result.Phase1Outcome {
		case helmwatch.OutcomeReady:
			if dep.Error != "" {
				dep.Result.ConsoleDegraded = true
				dep.Result.ConsoleDegradedDetail = dep.Error
				dep.Error = ""
			}
		case helmwatch.OutcomeFailed, helmwatch.OutcomeTimeout:
			dep.Error = ""
		}
	}
	// UAT row 241 — the FRESH probe wins over anything moved above, in both
	// directions: `ready` with a shut door and no word of it is a false green.
	if probed {
		dep.Result.ConsoleDegraded = consoleErr != nil
		dep.Result.ConsoleDegradedDetail = ""
		if consoleErr != nil {
			dep.Result.ConsoleDegradedDetail = consoleErr.Error()
		}
	}
	return true
}

// notRecoveredFailedComponents returns the component ids the record stamped as
// FAILED that the census did NOT observe Ready=True. Only a record with the
// outcome Failed names any. readyIDs is a POSITIVE set, so a component that is
// absent, non-Ready or unobserved stays in the list: absence of evidence never
// reads as recovery (#6082).
func notRecoveredFailedComponents(dep *Deployment, readyIDs map[string]bool) []string {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if dep.Result == nil || dep.Result.Phase1Outcome != helmwatch.OutcomeFailed {
		return nil
	}
	var stillFailed []string
	for comp, state := range dep.Result.ComponentStates {
		if state == helmwatch.StateFailed && !readyIDs[comp] {
			stillFailed = append(stillFailed, comp)
		}
	}
	sort.Strings(stillFailed)
	return stillFailed
}

// censusHelmReleases is the test seam over latehandover.Census.
var censusHelmReleases = latehandover.Census
