// deployments_delete.go — record-only delete for the operator's
// deployments admin list (issue #178).
//
// Two delete modes are exposed to operators on the /sovereign/deployments
// page:
//
//   - "Delete record only" — calls DELETE /api/v1/deployments/{id} (this
//     file). Removes the in-memory row, the on-disk record, the access
//     files of every region and the work folder of every provider. Does
//     NOT touch the cloud: a Sovereign that still stands KEEPS RUNNING,
//     and the answer names its machines and every file that stays.
//     Useful when the customer Sovereign has been handed over but the
//     breadcrumb row is no longer wanted in the admin UI, or when a
//     stuck record persists after a manual cleanup.
//
//   - "Delete record AND wipe Sovereign" — the UI calls POST
//     /api/v1/deployments/{id}/wipe FIRST (existing wipe.go handler,
//     which already destroys Hetzner + deletes the on-disk record on
//     success). The "deep delete" toggle on the modal simply chooses
//     which endpoint to POST against — both paths funnel back to
//     /sovereign/deployments with a refreshed list afterwards.
//
// Refusal rules — identical posture to ReleaseSubdomain (wipe.go) so an
// operator can't surprise themselves into orphaning a still-converging
// Sovereign or stripping the breadcrumb of a customer-adopted one:
//
//	200/204 — record deleted (or already absent)
//	404     — unknown deployment id (also returned on ownership mismatch
//	          per the issue #689 anti-enumeration posture)
//	409     — deployment is still in-flight (runProvisioning may still
//	          Commit the row), its wipe is running (not one that a restart
//	          cut), or its record keeps the note of a model key that may
//	          still be valid (AIP-623)
//	422     — deployment has been adopted by a customer; refuse so the
//	          handover breadcrumb stays intact; or the id is the Sovereign's
//	          own or one of its regions'

package handler

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudkeyuse"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// noteAppend joins a new note fragment onto an existing one with "; ".
func noteAppend(existing, add string) string {
	if existing == "" {
		return add
	}
	return existing + "; " + add
}

// deleteDeploymentResponse is the wire shape of DELETE
// /api/v1/deployments/{id}.
type deleteDeploymentResponse struct {
	DeploymentID  string `json:"deploymentId"`
	SovereignFQDN string `json:"sovereignFQDN,omitempty"`
	StoreDeleted  bool   `json:"storeDeleted"`
	PDMReleased   bool   `json:"pdmReleased,omitempty"`
	Mode          string `json:"mode"`
	Note          string `json:"note,omitempty"`
	lifecycle.RecordFiles
}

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
// This is the "record-only" delete: the deployment row is removed from
// catalyst-api but NO cloud resources are touched. For the destructive
// "kill the kid" path, the UI POSTs /wipe first; this handler is then
// not called (wipe.go already deletes the record on its way out).
func (h *Handler) DeleteDeployment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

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
	// The files under an own id are this Sovereign's access to its own regions.
	if own || h.chrootServesDeployment(dep) {
		writeJSON(w, http.StatusUnprocessableEntity, deleteDeploymentResponse{DeploymentID: id, SovereignFQDN: strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")), Mode: "record-only",
			Note: "nothing was deleted: this id belongs to the Sovereign you are signed in to or to one of its regions, not to an installation created from it"})
		return
	}

	dep.mu.Lock()
	status := dep.Status
	fqdn := dep.Request.SovereignFQDN
	adopted := dep.AdoptedAt != nil
	poolDomain := dep.pdmPoolDomain
	subdomain := dep.pdmSubdomain
	domainMode := dep.Request.SovereignDomainMode
	owner, req := dep.OwnerEmail, dep.Request
	wiping := dep.wipeInFlight
	var keepErr error
	if !adopted && !wiping && !isInFlightStatus(status) && req.ModelKeyStanding == "" {
		// The Sovereign may still run with its cloud key: the key's fingerprint and mark outlive the record (package cloudkeyuse).
		if kept, ok := cloudkeyuse.DeletedRecord(cloudkeyuse.HolderOf(id, status, owner, req, provisioner.New().WorkDir)); ok && h.store != nil {
			keepErr = h.store.KeepDeleted(kept)
		}
		// The in-memory row goes first: background work that still holds it
		// reads that it is gone and writes no file again after Step 1. It
		// goes under this lock, so no wipe starts between check and removal.
		if keepErr == nil {
			h.deployments.Delete(id)
		}
	}
	dep.mu.Unlock()

	// Adopted deployments are customer-owned Sovereigns: the handover
	// breadcrumb stays, the customer Sovereign's own admin surface removes it.
	if adopted {
		writeJSON(w, http.StatusUnprocessableEntity, deleteDeploymentResponse{
			DeploymentID:  id,
			SovereignFQDN: fqdn,
			Mode:          "record-only",
			Note:          "deployment has been adopted by a customer; the breadcrumb record is protected and cannot be deleted here",
		})
		return
	}

	// The record is the one place that names a key that may still be valid; the janitor asks again and then removes it.
	if req.ModelKeyStanding != "" {
		writeJSON(w, http.StatusConflict, deleteDeploymentResponse{DeploymentID: id, SovereignFQDN: fqdn, Mode: "record-only",
			Note: "nothing was deleted, the record goes by itself once the key is ended: " + req.ModelKeyStanding})
		return
	}
	// runProvisioning may still Commit the row of a deployment in flight. A
	// running wipe needs the work folders: without them it finds nothing to destroy.
	if wiping || isInFlightStatus(status) {
		note := "deployment is still in-flight (status=" + status + "); wait for terminal state or use POST /wipe to destroy + delete in one shot"
		if wiping {
			note = "a wipe of this deployment is running and needs its files; nothing was removed, wait until the wipe has ended"
		}
		writeJSON(w, http.StatusConflict, deleteDeploymentResponse{
			DeploymentID:  id,
			SovereignFQDN: fqdn,
			Mode:          "record-only",
			Note:          note,
		})
		return
	}

	out := deleteDeploymentResponse{
		DeploymentID:  id,
		SovereignFQDN: fqdn,
		Mode:          "record-only",
	}

	if keepErr != nil {
		h.log.Error("delete-deployment: the fingerprint of the cloud key was not kept; nothing was deleted", "id", id, "err", keepErr)
		out.Note = "nothing was deleted: the fingerprint of the cloud key could not be kept: " + keepErr.Error()
		writeJSON(w, http.StatusInternalServerError, out)
		return
	}
	h.loops.Wake(id) // its standing loops end now
	notifyRegistrar(h).Remove(id)

	// Steps 1 and 2 — the access files of ALL its regions, then its cached
	// clusters (the cache reads the folder again), then the record, then the
	// work folders of every provider group (lifecycle/record_files.go tells why
	// in this order). First-boot logs stay.
	var storeErr error
	out.RecordFiles, out.Note, storeErr = lifecycle.RemoveRecordFiles(custodyChildren{h: h}.Places(), id, status == "wiped", func(left []lifecycle.RemainingFile) error {
		if len(left) > 0 {
			h.log.Warn("delete-deployment: kubeconfig delete failed", "id", id, "remains", left)
		}
		if h.k8sCache != nil {
			h.k8sCache.RemoveDeployment(id)
			h.k8sCache.UnquarantineDeployment(id)
		}
		if h.store == nil {
			return nil
		}
		return h.store.Delete(id) // a missing file is no error
	})
	if out.StoreDeleted = storeErr == nil; !out.StoreDeleted {
		h.log.Warn("delete-deployment: store delete failed", "id", id, "err", storeErr)
	}

	// Step 2b (Refs #3728) — release the pool subdomain ONLY when the
	// Sovereign's infra is already destroyed (wiped/failed). This closes
	// the leak where a record-only delete of an already-wiped breadcrumb
	// left the `active` pool_allocations row orphaned → permanent 409 on
	// re-fire of the same subdomain. We deliberately do NOT release for a
	// LIVE deployment being orphaned (status ready/converged/…): that
	// Sovereign still serves DNS from the pool child zone, and dropping it
	// would break the running cluster. Best-effort + ErrNotFound-as-success
	// on a background context (independent of the inbound request).
	if domainMode == "pool" && (poolDomain == "" || subdomain == "") {
		if idx := strings.IndexByte(fqdn, '.'); idx > 0 {
			subdomain = fqdn[:idx]
			poolDomain = fqdn[idx+1:]
		}
	}
	if domainMode == "pool" && destroyedTerminalStatus(status) && poolDomain != "" && subdomain != "" {
		if h.pdm == nil {
			out.Note = noteAppend(out.Note, "pool release skipped: pool-domain-manager client not configured")
		} else {
			relCtx, relCancel := context.WithTimeout(context.Background(), 90*time.Second)
			if err := h.pdm.ReleaseWithRetry(relCtx, poolDomain, subdomain, pdm.CommitRetryConfig{}); err != nil && !errors.Is(err, pdm.ErrNotFound) {
				h.log.Warn("delete-deployment: pdm release failed",
					"id", id, "poolDomain", poolDomain, "subdomain", subdomain, "err", err)
				out.Note = noteAppend(out.Note, "pdm release: "+err.Error())
			} else {
				out.PDMReleased = true
			}
			relCancel()
		}
	}

	h.log.Info("delete-deployment: record-only delete complete",
		"id", id,
		"sovereignFQDN", fqdn,
		"priorStatus", status,
		"storeDeleted", out.StoreDeleted,
		"localCleaned", out.LocalCleaned, "remains", out.Remains, "machines", out.Machines,
	)

	writeJSON(w, http.StatusOK, out)
}
