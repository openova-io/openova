// deployments_delete.go — record-only delete for the deployments admin list (issue #178).
//
// The /sovereign/deployments page offers two delete modes:
//
//   - "Delete record only" — DELETE /api/v1/deployments/{id} (this file).
//     Removes the right of the Sovereign to send notices through this one, the
//     access files of every region, its clusters in the informer cache, its
//     record and the work folder of every provider. Does NOT touch the cloud:
//     a Sovereign that still stands KEEPS RUNNING, and the answer names its
//     machines and every file that stays. Useful once the customer Sovereign is
//     handed over, or when a stuck record persists after a manual cleanup.
//
//   - "Delete record AND wipe Sovereign" — the UI calls POST
//     /api/v1/deployments/{id}/wipe instead (wipe.go), which destroys the
//     cloud resources and deletes the record on success.
//
// Refusal rules — identical posture to ReleaseSubdomain (wipe.go):
//
//	200/204 — record deleted (or already absent)
//	404     — unknown deployment id, or another owner's (issue #689)
//	409     — deployment is still in-flight (runProvisioning may still
//	          Commit the row), a wipe or the clean-up removes it (not one that a restart
//	          cut), a retry has just begun, or
//	          its record names a model key that may still be valid (AIP-623)
//	500     — not everything could be removed: the record stays and this
//	          Sovereign finishes the removal by itself, or a second DELETE
//	422     — deployment has been adopted by a customer and its account is
//	          still known, or the closing is not confirmed (lifecycle.JudgeClose);
//	          or the id is the Sovereign's own or one of its regions'

package handler

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudkeyuse"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
)

// deleteDeploymentResponse is the wire shape of DELETE /api/v1/deployments/{id}.
type deleteDeploymentResponse = lifecycle.RecordDeleted

// destroyedTerminalStatus reports whether a deployment's infra is already
// gone (wiped or failed-before-materialising). Refs #3728 — the
// record-only delete releases the pool subdomain ONLY in these states, so
// a deliberately-orphaned but LIVE Sovereign keeps its DNS records intact
// (releasing would drop its PowerDNS child zone out from under it).
func destroyedTerminalStatus(s string) bool {
	return s == "wiped" || s == "failed"
}

// DeleteDeployment handles DELETE /api/v1/deployments/{id}.
//
// This is the "record-only" delete: NO cloud resource is touched (see above).
func (h *Handler) DeleteDeployment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	// A release that runs would save its tombstone after the removal: wait for it. Only a known id takes the lock (Finalise).
	if _, known := h.deployments.Load(id); known {
		defer lifecycle.LockRelease(id)()
	}
	val, _ := h.deployments.Load(id)
	dep, _ := val.(*Deployment)
	// A region has no record: who may ask about it is read from the Sovereign's.
	ids, self := ownDeployment(h)
	own := k8scache.BelongsTo(ids, id)
	if dep == nil && own {
		dep = self
	}
	if dep == nil {
		// Per issue #689 "not found" and "exists but not yours" read
		// the same, and a second DELETE is a clean 404.
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}

	// Ownership first, so ids cannot be probed; checkOwnership writes the 404.
	if !h.checkOwnership(w, r, dep) || refuseReleased(w, dep) {
		return
	}
	dep.mu.Lock()
	status := dep.Status
	fqdn := dep.Request.SovereignFQDN
	adopted := dep.AdoptedAt != nil
	owner, req, last := dep.OwnerEmail, dep.Request, dep.lastReading
	wiping, run, seen := dep.wipeInFlight, dep.removal, reapTarget{ID: id, Status: status, FinishedAt: dep.FinishedAt}
	dep.mu.Unlock()
	// The files under an own id are this Sovereign's access to its own regions; a parent's own record is not closed either.
	if name := removal.OwnInstallation(ids...); own || h.chrootServesDeployment(dep) || name.ID(id) || name.Request(req) {
		writeJSON(w, http.StatusUnprocessableEntity, deleteDeploymentResponse{DeploymentID: id, SovereignFQDN: strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")), Mode: "record-only",
			Note: "nothing was deleted: this id belongs to the Sovereign you are signed in to or to one of its regions, not to an installation created from it"})
		return
	}
	out := deleteDeploymentResponse{DeploymentID: id, SovereignFQDN: fqdn, Mode: "record-only"}

	// runProvisioning may still Commit the row of a deployment in flight.
	if isInFlightStatus(status) {
		out.Note = "deployment is still in-flight (status=" + status + "); wait for terminal state or use POST /wipe to destroy + delete in one shot"
		writeJSON(w, http.StatusConflict, out)
		return
	}
	// The record is where a wipe writes what it could not destroy, and it destroys from the work folders.
	if wiping {
		out.Note = "nothing was deleted: " + removal.Running(run) + ", and it needs the files; wait for its end"
		writeJSON(w, http.StatusConflict, out)
		return
	}
	release, err := lockRemoval(h, id, dep) // a removal in another process
	if err != nil {
		out.Note = "nothing was deleted: " + err.Error() + "; ask again later"
		writeJSON(w, http.StatusConflict, out)
		return
	}
	defer release()
	// The record of an adopted one stays, unless nothing tells its account any more and the person confirms.
	closes, refused := lifecycle.JudgeClose(r, lifecycle.CloseAsk{ID: id, Request: req, Status: status, Adopted: adopted, Admin: callerIsSovereignAdmin(r), Workdirs: h.tofuWorkDir(), Last: last})
	if refused != "" {
		out.Note = refused
		writeJSON(w, http.StatusUnprocessableEntity, out)
		return
	}
	// The record is the one place that names a model key that may still be valid. No wipe and no pass of the janitor
	// closes the record of an unknown account (providergroup.ErrAccountUnknown), so this step ends the key itself.
	standing := req.ModelKeyStanding
	if closes || destroyedTerminalStatus(status) {
		standing = provisioner.EndModelKeyOfRequest(&dep.mu, &dep.Request, id, func(_, _, msg string) { h.log.Error("delete-deployment: "+msg, "id", id) }, func() { h.persistDeployment(dep) })
	}
	if standing != "" {
		out.Note = "nothing was deleted; delete the record again once the gateway answers: " + standing
		writeJSON(w, http.StatusConflict, out)
		return
	}

	if err := seen.endKeys(h, dep); err != nil {
		code := http.StatusServiceUnavailable
		if errors.Is(err, provisioner.ErrKeysInUse) {
			code = http.StatusConflict
		}
		out.Note = "nothing was deleted: " + err.Error()
		writeJSON(w, code, out)
		return
	}
	// The Sovereign may still run with its cloud key: the key's fingerprint and mark outlive the record (package cloudkeyuse).
	if kept, ok := cloudkeyuse.DeletedRecord(cloudkeyuse.HolderOf(id, status, owner, req, provisioner.New().WorkDir), last); ok && h.store != nil {
		if err := h.store.KeepDeleted(kept); err != nil {
			h.log.Error("delete-deployment: the fingerprint of the cloud key was not kept; nothing was deleted", "id", id, "err", err)
			out.Note = "nothing was deleted: the fingerprint of the cloud key could not be kept: " + err.Error()
			writeJSON(w, http.StatusInternalServerError, out)
			return
		}
	}

	if closes { // as a wipe that could not prove the account empty leaves it: the name goes back, after a restart too
		dep.mu.Lock()
		if seen.stands(dep) {
			dep.Status, dep.disksLeft, seen.Status = "failed", true, "failed"
		}
		dep.mu.Unlock()
		h.persistDeployment(dep)
	}
	// The note comes first: from here on the removal ends, whatever stops this process or the notification service.
	callers := notifyRegistrar(h)
	if err := seen.endHold(h, dep); err != nil {
		h.log.Error("delete-deployment: the removal did not begin; nothing was deleted", "id", id, "err", err)
		out.Note = "nothing was deleted: " + err.Error()
		code := http.StatusInternalServerError
		if errors.Is(err, errMoved) {
			code = http.StatusConflict
		}
		writeJSON(w, code, out)
		return
	}
	h.Provisioning.End(id)                          // only now: before the hold is ended this may be a retry's run, which a refused removal leaves alone
	out.PDMReleased, out.Note = releasePool(h, dep) // while the record stands, so an interrupted one is asked again
	files, note, err := removeDeployment(h, id)
	out.RecordFiles, out.Note = files, lifecycle.ClosingNote(closes, out.PDMReleased, status, out.Note, note)
	if err != nil {
		callers.End(id, finishRemoval(h, id))
		writeJSON(w, http.StatusInternalServerError, out)
		return
	}
	callers.End(id, nil)
	out.StoreDeleted = true
	h.log.Info("delete-deployment: record-only delete complete", "id", id, "sovereignFQDN", fqdn, "priorStatus", status,
		"localCleaned", out.LocalCleaned, "remains", out.Remains, "machines", out.Machines)
	writeJSON(w, http.StatusOK, out)
}

// removing is held by a removal, one at a time: a failed one puts the row back, never after another removed it. Who
// stores or starts something for a child holds it too, from its last look (standing) until the record is saved.
var removing sync.Mutex

// standing is the last look of a route that writes for a child, after all it waits for (a body, a cloud): the child may
// be removed or released by now. It then answers and is false; else it is true and the caller unlocks removing.
func standing(h *Handler, w http.ResponseWriter, id string) bool {
	removing.Lock()
	val, held := h.deployments.Load(id)
	if !held || notifyRegistrar(h).RemovingRecord(id) {
		http.Error(w, "deployment not found", http.StatusNotFound)
	} else if !refuseReleased(w, val.(*Deployment)) {
		return true
	}
	removing.Unlock()
	return false
}

// removeDeployment removes what this Sovereign holds of deployment id: the kubeconfigs of all its regions, its cached
// clusters and, last, its record: without one its clusters count as this Sovereign's own (childDeployments). While
// something is left the record stays, in memory too. First-boot logs stay. It may be repeated. The status says nothing
// here: it was read before the note, nothing starts after it (RemovingRecord), and a restart may leave it in flight.
//
// The files, the record and the work folders of every provider group go in the order of lifecycle.RemoveRecordFiles; out
// and note say what stays and what stood in the cloud.
func removeDeployment(h *Handler, id string) (out lifecycle.RecordFiles, note string, err error) {
	removing.Lock()
	defer removing.Unlock()
	wiped := false
	if v, ok := h.deployments.Load(id); ok {
		dep := v.(*Deployment)
		dep.mu.Lock()
		busy, rec := dep.wipeInFlight, dep.toRecord()
		dep.mu.Unlock()
		if busy {
			return out, "", errors.New("a wipe of this deployment runs")
		}
		wiped = rec.Status == "wiped"
		// Another row takes its place: background work that holds the old one reads that it is gone (holdsRecord).
		h.deployments.Store(id, fromRecord(rec))
	}
	h.Loops.Wake(id)       // whatever holds the old row ends now,
	defer h.Loops.Wake(id) // and what goes by the id, once the row is gone
	return lifecycle.RemoveRecordFiles(custodyChildren{h: h}.Places(), id, wiped, func(left []lifecycle.RemainingFile) error {
		if h.k8sCache != nil {
			h.k8sCache.RemoveDeployment(id)
			h.k8sCache.UnquarantineDeployment(id)
		}
		if len(left) > 0 {
			h.log.Warn("delete-deployment: kubeconfig delete failed", "id", id, "remains", left)
			return errors.New("an access file of it stays")
		}
		row, held := h.deployments.LoadAndDelete(id)
		err := lifecycle.RemoveKubeconfigs(id, h.kubeconfigsDir, secondaryKubeconfigsDir()) // again: a region may have called until the row went
		if err == nil && h.store != nil {
			err = h.store.Delete(id)
		}
		if err != nil {
			h.log.Warn("delete-deployment: store delete failed", "id", id, "err", err)
			if held {
				h.deployments.Store(id, row)
			}
		}
		return err
	})
}

// finishRemoval is removeDeployment for the repeats, which hold neither lock yet: a release that runs would save its
// tombstone after the record went, and another process may destroy what the record names. Then it is asked again later.
func finishRemoval(h *Handler, id string) func() error {
	return func() error {
		defer lifecycle.LockRelease(id)()
		release, err := removal.Lock(h.store, id)
		if err != nil {
			return err
		}
		defer release()
		_, _, err = removeDeployment(h, id)
		return err
	}
}

// resumeRemoval finishes the removal of a deployment that a restart interrupted.
func resumeRemoval(h *Handler, id string) {
	if v, ok := h.deployments.Load(id); ok {
		if _, note := releasePool(h, v.(*Deployment)); note != "" {
			h.log.Warn("delete-deployment: "+note, "id", id)
		}
	}
	notifyRegistrar(h).End(id, finishRemoval(h, id))
}

// releasePool gives the pool subdomain of dep back ONLY when its infra is destroyed (wiped/failed, Refs #3728): kept,
// it answers 409 to the same name for ever; released under a Sovereign that still runs, it takes that one's DNS zone.
// So neither is the name of another deployment that runs under it now, nor the one a create that made nothing never got.
// Best effort, on its own context.
func releasePool(h *Handler, dep *Deployment) (released bool, note string) {
	dep.mu.Lock()
	status, fqdn, mode := dep.Status, dep.Request.SovereignFQDN, dep.Request.SovereignDomainMode
	poolDomain, subdomain, named := dep.pdmPoolDomain, dep.pdmSubdomain, dep.Error != lifecycle.NothingMade
	dep.mu.Unlock()
	if poolDomain == "" || subdomain == "" {
		subdomain, poolDomain, _ = strings.Cut(fqdn, ".")
	}
	if !named || mode != "pool" || !destroyedTerminalStatus(status) || poolDomain == "" || subdomain == "" {
		return false, ""
	}
	if other := provisioner.NameHolder(holdersBeside(h, dep.ID), fqdn); other != "" {
		return false, "pool release skipped: deployment " + other + " has this name now"
	}
	if h.pdm == nil {
		return false, "pool release skipped: pool-domain-manager client not configured"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := h.pdm.ReleaseWithRetry(ctx, poolDomain, subdomain, pdm.CommitRetryConfig{}); err != nil && !errors.Is(err, pdm.ErrNotFound) {
		h.log.Warn("delete-deployment: pdm release failed", "id", dep.ID, "poolDomain", poolDomain, "subdomain", subdomain, "err", err)
		return false, "pdm release: " + err.Error()
	}
	return true, ""
}
