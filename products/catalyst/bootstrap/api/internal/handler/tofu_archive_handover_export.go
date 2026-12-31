// tofu_archive_handover_export.go — the parent sends the deployment's Phase-0
// OpenTofu work folders to the child at the hand-over (#3052, #3376):
//
//	POST https://api.<sovereign-fqdn>/api/v1/handover/tofu-archive
//
// The child (ReceiveTofuArchive, handover.go) seals the archive in its OpenBao;
// its cutover waits for that. The hand-over and a re-mint of the hand-over
// token start archiveLoop, which sends until the child confirms (SOV-661).
package handler

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// archiveLoop wires the sending of the archive (lifecycle.ArchiveLoop). It is
// due while the parent holds this very record, can sign the call, and nobody
// asked to wipe the installation.
func archiveLoop(h *Handler, dep *Deployment) lifecycle.ArchiveLoop {
	return lifecycle.ArchiveLoop{
		Loops: &h.Loops, Log: h.log, ID: dep.ID, State: &dep.archive,
		Send: func() error {
			dep.mu.Lock()
			fqdn := dep.Request.SovereignFQDN
			dep.mu.Unlock()
			return h.exportTofuArchiveToChild(dep.ID, fqdn)
		},
		Due: func() bool {
			if h.handoverSigner == nil || !holdsRecord(h, dep) || h.chrootServesDeployment(dep) {
				return false
			}
			dep.mu.Lock()
			defer dep.mu.Unlock()
			return dep.wipeAskedAt == nil && !dep.wipeInFlight && dep.Status != "wiping" && dep.Status != "wiped" && dep.Status != lifecycle.StatusReleased
		},
		Save: func() { h.persistDeployment(dep) },
	}
}

// archiveDue: a restart found an archive that is still owed, or a Sovereign
// that is handed over with no confirmation on record. It reads the record alone:
// main restores the records before it sets the signer, and the loop asks the
// rest when it begins.
func archiveDue(dep *Deployment) bool {
	dep.mu.Lock()
	handedOver := dep.Result != nil && (dep.Result.HandoverFiredAt != nil || dep.Result.HandoverCompletedAt != nil)
	dep.mu.Unlock()
	return (handedOver || dep.archive.Get() != nil) && !dep.archive.Settled()
}

// exportTofuArchiveToChild builds the deployment's phase0 tofu archive
// from the mothership workdir and POSTs it to the child's
// /api/v1/handover/tofu-archive with retry, with its release token
// (mintReleaseToken). nil: the child confirmed it.
//
// It does not delete the work folder, which a re-mint sends again: the child's
// release (lifecycle.Custody.Finalise) purges it.
func (h *Handler) exportTofuArchiveToChild(depID, fqdn string) error {
	// One send at a time per child, from the mint to the end of the send, so
	// the token the child confirms is the one it sealed last.
	defer lifecycle.LockMint(depID)()
	prov := provisioner.New()
	workdir := filepath.Join(prov.WorkDir, depID)
	archive, err := buildTofuArchive(workdir)
	// The directories of any further provider groups go with it, each under
	// its own name, so the archive holds the state of every group.
	if dep, ok := (custodyChildren{h}).dep(depID); ok && err == nil {
		dep.mu.Lock() // a release takes the credentials off the request meanwhile
		req := dep.Request
		dep.mu.Unlock()
		err = providergroup.AddArchives(archive, prov.WorkDir, depID, req, buildTofuArchive)
	}
	if err != nil {
		return fmt.Errorf("build the archive of %s: %w", workdir, err)
	}
	if len(archive) == 0 {
		// Empty workdir means it was already cleaned (the child released
		// its parent, or this is a slim post-handover record). Nothing to
		// ship — the archive is presumably already sealed on the child.
		return lifecycle.ErrNothingToSend
	}
	token, err := mintReleaseToken(h, depID)
	if err != nil {
		return err
	}

	url := "https://api." + fqdn + "/api/v1/handover/tofu-archive"
	if h.handoverTargetURL != "" {
		url = h.handoverTargetURL
	}
	client := h.handoverHTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // child's LE cert may be seconds behind handover, same rationale as exportDeploymentToChild
			},
		}
	}
	body, err := json.Marshal(tofuArchiveRequest{
		DeploymentID:  depID,
		SovereignFQDN: fqdn,
		Files:         archive,
		CapturedAt:    time.Now().UTC().Format(time.RFC3339),
		ReleaseToken:  token,
	})
	if err != nil {
		return fmt.Errorf("marshal the archive: %w", err)
	}
	h.log.Info("tofu-archive-export: shipping phase0 archive to child",
		"id", depID, "url", url, "files", len(archive),
	)
	if err := h.postTofuArchiveWithRetry(parentcall.Client(client, h.handoverSigner, fqdn, parentcall.TofuArchive), url, body, depID); err != nil {
		return err
	}
	confirmReleaseToken(h, depID, token)
	return nil
}

// mintReleaseToken returns the release token for a send: that of the last send
// if the child did not confirm it, else a new one, whose hash it saves before
// the send beside the valid ones (lifecycle/custody.go). It sends nothing for a
// released child, or when the hash cannot be saved. The token is never logged.
func mintReleaseToken(h *Handler, depID string) (string, error) {
	defer lifecycle.LockRelease(depID)()
	v, ok := h.deployments.Load(depID)
	dep, isDep := v.(*Deployment)
	if !ok || !isDep {
		return "", errors.New("no deployment to mint a release token for; nothing sent")
	}
	token, hash, err := lifecycle.MintReleaseToken()
	if err != nil {
		return "", fmt.Errorf("release token not minted; nothing sent: %w", err)
	}
	dep.mu.Lock()
	if dep.Status == lifecycle.StatusReleased {
		dep.mu.Unlock()
		return "", errors.New("the child is released; nothing sent")
	}
	if sent := dep.releaseToken; sent != "" {
		dep.mu.Unlock()
		return sent, nil
	}
	old := dep.custody.UnconfirmedReleaseTokenHashes
	dep.custody.UnconfirmedReleaseTokenHashes = append(slices.Clone(old), hash)
	dep.mu.Unlock()
	err = saveDeployment(h, dep)
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if err != nil {
		dep.custody.UnconfirmedReleaseTokenHashes = old
		return "", fmt.Errorf("the hash of the release token was not saved; nothing sent: %w", err)
	}
	dep.releaseToken = token
	return token, nil
}

// confirmReleaseToken makes token, which the child confirmed, the only one that
// releases it. Where the save fails, the record on disk still takes this one
// and the ones before it.
func confirmReleaseToken(h *Handler, depID, token string) {
	defer lifecycle.LockRelease(depID)()
	dep, ok := (custodyChildren{h}).dep(depID)
	if !ok {
		return // deleted during the send: nothing is written back
	}
	dep.mu.Lock()
	if dep.releaseToken != token {
		dep.mu.Unlock()
		return // released during the send: a tombstone holds no token
	}
	hashes := dep.custody.UnconfirmedReleaseTokenHashes
	dep.custody.ReleaseTokenHash = hashes[len(hashes)-1]
	dep.custody.UnconfirmedReleaseTokenHashes, dep.releaseToken = nil, ""
	dep.mu.Unlock()
	h.persistDeployment(dep)
}

// postTofuArchiveWithRetry POSTs body to url via the shared handover-export
// retry policy (#3747): backoff doubles from 5s to the ceiling, total budget
// defaults to 20m, 5xx retries, 4xx gives up. A 503 from the receiver ("not handover target" —
// OpenBao token not yet wired) is a 5xx and IS retried, because the child's
// catalyst-api k8s-auth login (#3376) may still be settling. nil: the child
// confirmed the archive; else the error carries its last answer.
func (h *Handler) postTofuArchiveWithRetry(client *http.Client, url string, body []byte, depID string) error {
	var last error
	released := false
	outcome := postHandoverExportWithRetry(client, url, body, func(attempt int, kind string, status int, err error) {
		last = err
		switch kind {
		case "request-error":
			h.log.Error("tofu-archive-export: NewRequest failed",
				"id", depID, "url", url, "err", err,
			)
		case "conn-error":
			h.log.Warn("tofu-archive-export: POST failed (will retry)",
				"id", depID, "url", url, "attempt", attempt, "err", err,
			)
		case "5xx":
			h.log.Warn("tofu-archive-export: child 5xx (will retry — receiver may still be wiring its OpenBao token)",
				"id", depID, "url", url, "attempt", attempt, "status", status, "err", err,
			)
		case "4xx":
			if released = status == http.StatusUnauthorized && err.Error() == parentcall.CodeReleased; released {
				return
			}
			h.log.Error("tofu-archive-export: child 4xx (giving up for now)",
				"id", depID, "url", url, "attempt", attempt, "status", status, "err", err,
			)
		case "ok":
			h.log.Info("tofu-archive-export: phase0 archive sealed on child",
				"id", depID, "url", url, "attempt", attempt,
			)
		}
	})
	switch outcome {
	case handoverExportSucceeded:
		return nil
	case handoverExportGaveUpBudget:
		h.log.Error("tofu-archive-export: gave up after export budget exhausted; the child is not marked handed over until a later round of sending succeeds",
			"id", depID, "url", url, "budget", handoverExportBudget().String(), "err", last,
		)
	}
	if released {
		return lifecycle.ErrReleasedFromParent
	}
	return fmt.Errorf("the child did not take the archive: %w", last)
}
