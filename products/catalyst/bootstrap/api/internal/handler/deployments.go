// Package handler — HTTP handlers wired to the OpenTofu-based provisioner.
//
// Per docs/INVIOLABLE-PRINCIPLES.md principle #3 + docs/ARCHITECTURE.md §10:
// Phase 0 cloud provisioning is OpenTofu's job, NOT bespoke Go code. This
// handler invokes `tofu apply` against the canonical infra/hetzner/ module
// and streams the output to the wizard via SSE.
//
// Phase 1 — bootstrap-kit installation (Cilium → cert-manager → Flux →
// Crossplane → ... → bp-catalyst-platform) — runs INSIDE the new
// Sovereign cluster via Flux reconciling clusters/<sovereign-fqdn>/ in
// the public OpenOva monorepo. catalyst-api does NOT orchestrate that
// (per Lesson #24, never call helm/kubectl), but it DOES OBSERVE Phase
// 1's HelmRelease state via a read-only client-go dynamic informer
// against the new Sovereign's kubeconfig (internal/helmwatch). The
// observed state flows back through the same SSE buffer Phase 0 used,
// surfacing per-component pills ("cilium installing → installed") for
// the Sovereign Admin's app cards.
package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudkeyuse"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverlink"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/latehandover"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgnames"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentadmission"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wiperesume"

	// Side-effect import: registers every CloudProvider adapter so
	// providers.Get(...) returns a live value in this package's tests
	// (which build without cmd/api's main.go).
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// EventBufferCap bounds the per-deployment in-memory event slice. A long-
// running multi-region `tofu apply` can emit thousands of stdout lines; if
// the buffer ever reaches this cap we drop the oldest entry (FIFO) so a
// runaway producer cannot OOM the catalyst-api Pod. 10,000 events ≈ 1MB at
// typical event size — well within the Pod's memory budget.
const EventBufferCap = 10000

// Deployment captures provisioning state for a single Sovereign run.
//
// Events flow lives in two parallel structures:
//
//   - eventsCh — the live SSE channel. runProvisioning closes this when
//     BOTH the Phase-0 OpenTofu provisioning AND (when launched) the
//     Phase-1 HelmRelease watch have finished. StreamLogs ranges over
//     it; when it closes, the SSE stream emits `event: done`.
//   - eventsBuf — a bounded, mutex-guarded slice of every event ever
//     emitted for this deployment. StreamLogs reads this on first
//     connection so a browser that lands on the page AFTER
//     provisioning finished still renders the full history. GET
//     /events surfaces the same slice as JSON for any client that
//     wants a one-shot snapshot.
//
// done is closed once runProvisioning has finished AND the Phase-1
// watch has either terminated or was never launched (Phase-0 failure).
// StreamLogs uses it to know when a deployment is fully complete
// (replay-then-emit-done) versus still running (replay-then-tail-
// channel).
type Deployment struct {
	ID         string
	Status     string // pending | provisioning | tofu-applying | flux-bootstrapping | phase1-watching | ready | failed | partial-failure
	Request    provisioner.Request
	Result     *provisioner.Result
	Error      string
	StartedAt  time.Time
	FinishedAt time.Time

	// eventsCh carries live events to the active SSE consumer.
	// runProvisioning + the Phase-1 watch goroutine both emit through
	// it; closed once both have finished.
	eventsCh chan provisioner.Event

	// eventsBuf is the durable history every emitted event lands in. Mutex
	// guarded by mu. Bounded at EventBufferCap with FIFO eviction.
	eventsBuf []provisioner.Event

	// done is closed when runProvisioning's full lifecycle (Phase 0 +
	// optional Phase 1 watch) has finished and the terminal fields
	// (Status, Result, Error, FinishedAt, ComponentStates,
	// Phase1FinishedAt) are committed under mu.
	done chan struct{}

	mu sync.Mutex

	// PDM reservation captured before `tofu apply` for managed-pool
	// deployments. The reservationToken is held until `tofu apply`
	// returns the LB IP, at which point we POST it to PDM /commit. On
	// `tofu destroy` (or a phase-0 retry that decides to abandon) we
	// DELETE /release.
	//
	// Empty for BYO deployments — those keep their own DNS off-platform.
	pdmReservationToken string
	pdmPoolDomain       string
	pdmSubdomain        string

	// AdoptedAt — set by the handover finalisation flow (issue #317) once
	// the customer has accepted operational ownership of their Sovereign.
	// Until set, the mothership console's /sovereign/<id> renders the normal
	// Catalyst-Zero admin shell. Once set, the UI's beforeLoad redirect
	// (issue #319) sends the operator to https://console.<sovereign-fqdn>
	// instead — the customer's Sovereign is now self-sufficient and
	// Catalyst-Zero retains only the minimum-retention surface (PDM
	// allocation row + parent-zone NS delegation for pool subdomains).
	//
	// This field is the contract between #317 (writer) and #319
	// (reader). #317's handover handler stamps it; #319's redirect +
	// decommission UI consume it.
	AdoptedAt *time.Time `json:"adoptedAt,omitempty"`

	// wipeAskedAt is the first wipe request (docs/adr/0047); see store.Record.
	wipeAskedAt *time.Time
	wipeOrder   *store.WipeOrder // store.Record.WipeOrder
	disksLeft   bool             // store.Record.DisksLeft

	// kubeconfigBearerHash — hex-encoded SHA-256 of the 32-byte bearer
	// token templated into the new Sovereign's cloud-init (issue #183).
	// Persisted on the on-disk record so a Pod restart can still
	// verify a delayed cloud-init PUT after the original Pod died.
	// The plaintext bearer NEVER lives on this struct — it is
	// generated in CreateDeployment, stamped onto the
	// provisioner.Request just long enough for writeTfvars to render
	// it, and then GC'd. The only durable copies are the cloud-init
	// template inside the Sovereign's user_data and the SHA-256 hash
	// here.
	kubeconfigBearerHash string

	// OwnerEmail — the email address of the operator who created this
	// deployment (issue #689). Stamped at CreateDeployment time from the
	// authenticated session (X-User-Email injected by RequireSession).
	// Read by checkOwnership() on every /deployments/{id}* handler so a
	// signed-in operator cannot read or mutate another operator's
	// deployment. Empty for legacy records persisted before #689 — the
	// check skips with a log warning when empty so an in-place upgrade
	// doesn't lock operators out of pre-existing rows.
	OwnerEmail string

	installation lifecycle.InstallationState // which regions hold the installation document (lifecycle.InstallationLoop)
	archive      lifecycle.ArchiveState      // whether the installation confirmed the hand-over archive (lifecycle.ArchiveLoop)

	retries retrycall.Log // the retry calls of the deployment, gate check FND-G02 (internal/retrycall)

	// phase1Started gates the at-most-once launch of the Phase-1
	// helmwatch goroutine. Two callers race to start it:
	//   - runProvisioning, after `tofu apply` finishes
	//   - PutKubeconfig, after cloud-init posts back the kubeconfig
	// In the typical happy path cloud-init reaches healthz before
	// `tofu apply` returns (the LB reconcile is the slowest part of
	// Phase 0), so PutKubeconfig wins. A guard ensures the loser is
	// a no-op rather than racing two informers against the same
	// HelmRelease list.
	phase1Started bool

	// jobsBridge — per-deployment helmwatch → Job/Execution/LogLine
	// bridge (issue #205, sub of epic #204). Allocated on first
	// component event in emitWatchEvent. Nil-tolerant: the emit path
	// no-ops the forward when bridge is nil OR the Handler's jobs
	// store is nil (tests without persistence).
	jobsBridge *jobs.Bridge

	// liveWatcher — pointer to the helmwatch.Watcher currently
	// driving Phase-1 events for this deployment, populated by
	// runPhase1Watch / resumePhase1Watch / refreshWatch. The
	// /components/state endpoint reads SnapshotComponents() off it
	// to return the in-memory informer cache as JSON; the
	// /refresh-watch endpoint short-circuits to "already running"
	// when this is non-nil. Cleared after Watch() returns so a
	// subsequent /refresh-watch can spin up a fresh informer (the
	// previous Watcher's GVR informer is single-shot).
	//
	// Holding a pointer here is safe — Watcher is goroutine-safe
	// for SnapshotComponents() and the GC reclaims the old one
	// once the field is overwritten.
	liveWatcher *helmwatch.Watcher

	// Multi-region kubeconfig PUT-back (operator mandate, 2026-05-12).
	// secondaryKubeconfigPaths maps region key (e.g. "nbg1-1",
	// "hel1-2") → on-disk path of the per-region kubeconfig file.
	// Populated by PutKubeconfig when ?region=<k> is set; consumed
	// by runPhase1Watch to spawn one helmwatch.Bridge per region so
	// the canvas surfaces install-* HRs from EVERY region, not just
	// primary. The primary's kubeconfig stays on Result.KubeconfigPath.
	//
	// secondaryWatchers parallels the map — one running helmwatch
	// .Watcher per region whose Snapshot is composed into the flow
	// snapshot. Cleared on wipe.
	secondaryKubeconfigPaths map[string]string
	secondaryWatchers        map[string]*helmwatch.Watcher

	// #7902 every-region gate (crossregion.Gate), in memory; mu guards the first two:
	// the gate is waiting (regionLinks: what is still to start, startRegionLinks);
	// its last verdict; the cross-region loop converged once.
	regionGateActive  bool
	regionLinks       func()
	regionGate        *crossregion.Verdict
	crossRegionLanded crossregion.Signal

	meshTold lifecycle.Told // what the ClusterMesh loop told last, in memory

	// wipeInFlight is true while a goroutine of this process removes what the
	// deployment made, a wipe or the clean-up; removal says which, also in the
	// record. beginRemoval sets both, guarded by mu. A loaded record starts
	// without them: its process ended, and takeUpWipe goes on with its wipe.
	removal      *store.Removal
	wipeInFlight bool

	// custody is the record's custody fields (SOV-430): the account, the
	// hash of the release token, the release. Guarded by mu.
	custody store.Custody
	// releaseToken is the release token of a send the child has not confirmed.
	// The next round sends the same one, so the record gains one hash per start
	// of the parent and not one per round. It is on no record.
	releaseToken string

	// lastWipeReport — the most recent wipeResponse produced by an
	// async wipe purge (#5193), surfaced via State() so GET
	// /deployments/{id} carries the same detail the old synchronous
	// 200 response used to return directly. Nil until the first wipe
	// completes.
	lastWipeReport *wipeResponse
	reapAfter      time.Duration // how long the wiped record stays in memory for the stream's last frames: 0 is 60 s (SOV-330: tests shorten it)

	// liveRegionCensus / liveRegionCensusDegraded / liveRegionCensusAt —
	// #5600. The most recent per-region HelmRelease census RE-DERIVED FROM
	// LIVE CLUSTER STATE after the Phase-1 watchers were torn down, plus
	// the wall-clock instant it was derived.
	//
	// Result.Regions / Result.ComponentStates are written EXACTLY ONCE, by
	// markPhase1Done, and never refreshed — so for the whole post-handover
	// lifetime the census described the cluster as it was the moment Phase 1
	// ended. Everything after that is invisible to it, including all 11
	// cutover steps (which suspend bp-catalyst-platform / bp-continuum /
	// bp-openova-mcp / bp-self-sovereign-cutover / bp-velero on the
	// secondary and install/patch HRs in BOTH regions). One Sovereign read
	// "region-b 57/65, degraded" off that frozen map while the live cluster
	// had 67 HRs with ZERO un-suspended non-Ready ones.
	//
	// These fields are the live re-derivation refreshLiveRegionCensus
	// publishes. Deliberately IN-MEMORY ONLY (never persisted via
	// toRecord/fromRecord): a rehydrated record must re-read the cluster
	// rather than inherit yet another frozen number.
	liveRegionCensus         []provisioner.RegionHealth
	liveRegionCensusDegraded bool
	liveRegionCensusAt       time.Time

	// liveRegionCensusAttemptAt / liveRegionCensusRefreshing gate how often
	// the live re-derivation runs: at most one attempt per
	// liveRegionCensusTTL per deployment, and never two concurrently. The
	// ATTEMPT (not the success) is what the TTL throttles, so an
	// unreachable cluster cannot turn every poll into a bounded-but-real
	// apiserver round trip.
	liveRegionCensusAttemptAt  time.Time
	liveRegionCensusRefreshing bool
}

// SlimForHandover returns a copy of the receiver retaining ONLY the
// fields a post-handover record needs:
//
//   - id, sovereignFQDN, createdAt (StartedAt), createdBy (Request.OrgEmail)
//     for audit;
//   - AdoptedAt (= adoptedAt) for the redirect contract consumed by
//     UI/router.tsx::maybeRedirectToCustomerConsole (issue #319).
//
// All operational/runtime state (Result, TofuState, kubeconfig path on
// Result.KubeconfigPath, PDM bearer hash, pdm reservation token,
// component states, error string, finishedAt) is zeroed, but for the
// name servers of a Sovereign whose pool delegation is owed (SOV-330). A
// released child keeps a tombstone of the same purpose
// (lifecycle.Tombstone) instead of losing its record — deletion would 404
// the redirect fetch and the customer console would never be reached.
//
// Per docs/INVIOLABLE-PRINCIPLES.md §0 minimum-retention: Catalyst-Zero
// keeps ONLY the structural breadcrumb required for the redirect to
// fire; everything else lives on the Sovereign side post-handover.
//
// The returned Deployment carries closed eventsCh + done channels so
// any leftover SSE consumer attempts on the slim record terminate
// immediately (matching the fromRecord rehydration shape).
func (d *Deployment) SlimForHandover(adoptedAt time.Time) *Deployment {
	closedCh := make(chan provisioner.Event)
	closedDone := make(chan struct{})
	close(closedCh)
	close(closedDone)

	stamped := adoptedAt.UTC()

	d.mu.Lock()
	id := d.ID
	startedAt := d.StartedAt
	orgName := d.Request.OrgName
	orgEmail := d.Request.OrgEmail
	sovereignFQDN := d.Request.SovereignFQDN
	orgNames := d.Request.OrgNames // SOV-330: the kept decision and each pool domain's registrar outlive the handover
	orgNames.PoolZones, orgNames.Delegated = slices.Clone(orgNames.PoolZones), slices.Clone(orgNames.Delegated)
	pools := slices.DeleteFunc(slices.Clone(d.Request.ParentDomains), func(pd provisioner.ParentDomain) bool { return pd.Role != provisioner.ParentDomainRoleOrgPool })
	var result *provisioner.Result // the Sovereign's name servers, names and address, while a pool delegation is owed: the parent takes it up at its start
	if len(provisioner.PoolZonesOwed(orgNames, d.Result)) > 0 {
		result = &provisioner.Result{NameServers: slices.Clone(d.Result.NameServers)}
	}
	d.mu.Unlock()

	return &Deployment{
		ID:     id,
		Status: "adopted",
		// Request retains ONLY the audit-minimum context (orgName,
		// orgEmail, sovereignFQDN). All credentials + sizing + region
		// detail are intentionally zeroed — they belong to the
		// Sovereign side now.
		Request: provisioner.Request{
			OrgName:       orgName,
			OrgEmail:      orgEmail,
			SovereignFQDN: sovereignFQDN,
			OrgNames:      orgNames,
			ParentDomains: pools,
		},
		Result:    result,
		StartedAt: startedAt,
		// FinishedAt is also "adoptedAt" semantically — set to the same
		// stamp so the wizard's terminal-state surfaces show a coherent
		// timeline.
		FinishedAt: stamped,
		AdoptedAt:  &stamped,
		eventsCh:   closedCh,
		done:       closedDone,
	}
}

// recordEvent appends ev to the durable history under the mutex, evicting
// the oldest entry when the buffer is at cap. Returns the event back so
// callers can fluently send it down the live channel.
func (d *Deployment) recordEvent(ev provisioner.Event) provisioner.Event {
	d.mu.Lock()
	if len(d.eventsBuf) >= EventBufferCap {
		// FIFO eviction — drop oldest, keep newest. Allocate a fresh slice
		// so the underlying array doesn't keep growing without bound when
		// the cap is hit repeatedly (a copy is O(n) but the cap is bounded
		// so the amortised cost is fine for the single emit-per-line rate).
		copy(d.eventsBuf, d.eventsBuf[1:])
		d.eventsBuf = d.eventsBuf[:len(d.eventsBuf)-1]
	}
	d.eventsBuf = append(d.eventsBuf, ev)
	d.mu.Unlock()
	return ev
}

// snapshotEvents returns a copy of the durable history for safe iteration
// outside the mutex. Used by StreamLogs (replay-on-connect) and the
// /events endpoint.
//
// A hand-over link never leaves the history: its token lives five minutes,
// the history as long as the record. Records written before the event stopped
// carrying the link still hold one, so the event's payload is rebuilt from the
// fact it stands for (internal/handoverlink) on the way out.
func (d *Deployment) snapshotEvents() []provisioner.Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]provisioner.Event, len(d.eventsBuf))
	copy(out, d.eventsBuf)
	for i := range out {
		if out[i].Phase == PhaseHandoverReady {
			out[i].Message = handoverlink.FiredPayload(out[i].Time)
		}
	}
	return out
}

// isDone reports whether the runProvisioning goroutine has finished. Used
// by StreamLogs to distinguish "completed deployment, replay everything
// then send done" from "in-flight, replay then tail channel".
func (d *Deployment) isDone() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// toRecord serializes the deployment for the on-disk store. Caller MUST
// hold dep.mu — every persistence path (recordEventAndPersist on append,
// runProvisioning on terminal state, CreateDeployment on row creation,
// retry handlers on retry-init) calls this under the lock. The record owns
// a copy of Result, because store.Save encodes it after dep.mu is released.
//
// The credential fields are dropped via store.Redact; see
// internal/store/store.go for the redaction list. The PDM reservation
// token is preserved (per-deployment opaque identifier) so a Pod
// restart in the gap between `tofu apply` returning and PDM /commit
// can still complete the commit on rehydration.
func (d *Deployment) toRecord() store.Record {
	return store.Record{
		ID:                   d.ID,
		Status:               d.Status,
		Request:              store.Redact(d.Request),
		Result:               d.Result.Clone(),
		Error:                d.Error,
		StartedAt:            d.StartedAt,
		FinishedAt:           d.FinishedAt,
		Events:               append([]provisioner.Event(nil), d.eventsBuf...),
		PDMReservationToken:  d.pdmReservationToken,
		PDMPoolDomain:        d.pdmPoolDomain,
		PDMSubdomain:         d.pdmSubdomain,
		KubeconfigBearerHash: d.kubeconfigBearerHash,
		AdoptedAt:            d.AdoptedAt,
		WipeAskedAt:          d.wipeAskedAt,
		Removal:              d.removal,
		WipeOrder:            d.wipeOrder,
		DisksLeft:            d.disksLeft,
		OwnerEmail:           d.OwnerEmail,
		RetryCalls:           d.retries.List(),
		RetryCallsSent:       d.retries.Sent(),
		Custody:              d.custody,
		Installation:         d.installation.Get(),
		Archive:              d.archive.Get(),
	}
}

// bearerHashOf is the hash of a stored record's post-back bearer, or nothing
// when the bearer has ended with the hand-over of the deployment: also for a
// record written before that rule existed.
func bearerHashOf(rec store.Record) string {
	return kubeconfigroute.StoredBearerHash(rec.KubeconfigBearerHash, len(rec.Request.Regions), rec.Result)
}

// fromRecord rehydrates a Deployment from an on-disk record. Used by
// Handler.restoreFromStore at startup.
//
// The eventsCh and done channels are created closed: the runProvisioning
// goroutine no longer exists for a deployment loaded from disk (the
// catalyst-api Pod that ran it died), so the SSE replay path must
// behave as if the deployment is finished. StreamLogs.isDone() is the
// branch that distinguishes "in-flight, tail the channel" from
// "completed, replay then emit done"; loaded deployments take the
// completed branch unconditionally.
//
// If the on-disk Status is in-flight ("provisioning" / "tofu-applying"
// / "pending"), it is rewritten to "failed" with an explanatory error
// per the architectural requirement: a Pod restart during `tofu apply`
// orphans real Hetzner resources, and the wizard's FailureCard MUST
// surface that to the operator instead of showing a stuck progress
// bar forever. The orphaned resources are listed in the error message
// so the operator knows where to clean up.
func fromRecord(rec store.Record) *Deployment {
	closedCh := make(chan provisioner.Event)
	closedDone := make(chan struct{})
	close(closedCh)
	close(closedDone)

	dep := &Deployment{
		ID:                   rec.ID,
		Status:               rec.Status,
		Request:              rec.Request.ToProvisionerRequest(),
		Result:               rec.Result,
		Error:                rec.Error,
		StartedAt:            rec.StartedAt,
		FinishedAt:           rec.FinishedAt,
		eventsCh:             closedCh,
		eventsBuf:            append([]provisioner.Event(nil), rec.Events...),
		done:                 closedDone,
		pdmReservationToken:  rec.PDMReservationToken,
		pdmPoolDomain:        rec.PDMPoolDomain,
		pdmSubdomain:         rec.PDMSubdomain,
		kubeconfigBearerHash: bearerHashOf(rec),
		AdoptedAt:            rec.AdoptedAt,
		wipeAskedAt:          rec.WipeAskedAt,
		wipeOrder:            rec.WipeOrder,
		disksLeft:            rec.DisksLeft,
		OwnerEmail:           rec.OwnerEmail,
		custody:              rec.Custody,
	}
	dep.retries.Set(rec.RetryCalls, rec.RetryCallsSent)
	dep.installation.Set(rec.Installation)
	dep.archive.Set(rec.Archive)
	// A wipe that stopped halfway before the mark existed left only this text.
	if dep.wipeAskedAt == nil && strings.HasPrefix(rec.Error, wipeNotComplete) {
		at := dep.FinishedAt
		dep.wipeAskedAt = &at
	}

	// Kubeconfig file lost across restart → mark as failed. If the
	// record claims a path but the file is missing, the helmwatch
	// goroutine has nothing to watch with. Per the spec for #183 we
	// surface this distinctly so the operator can investigate (PVC
	// unmount, accidental delete, fs corruption) instead of seeing a
	// stuck progress bar. The deployment record's Status was already
	// "ready" or "failed" pre-restart; we leave that alone, only
	// stamping a stricter Error message when KubeconfigPath has
	// drifted from the file system.
	if rec.Result != nil && rec.Result.KubeconfigPath != "" {
		if _, err := os.Stat(rec.Result.KubeconfigPath); err != nil {
			// Don't downgrade a healthy "ready" to "failed" silently;
			// only flag this when the deployment is otherwise
			// observable. The error message gives the operator
			// enough to grep the PVC.
			dep.Error = "kubeconfig file lost across catalyst-api restart: " + rec.Result.KubeconfigPath + " — " + err.Error()
		}
	}

	// Phase-0 in-flight at restart time → failed. The wizard's
	// FailureCard is the right surface for this state — operator must
	// purge the orphaned cloud resources by hand because catalyst-api
	// can't resume an OpenTofu run mid-apply (state-lock + the workdir
	// on /tmp emptyDir died with the previous Pod).
	//
	// "phase1-watching" is deliberately EXCLUDED from this rewrite (issue
	// #830 Bug 3). Phase 1 is purely observational — Phase 0 has already
	// committed its tofu state, the Hetzner resources exist and are
	// reachable, the kubeconfig is on the PVC, and the bootstrap-kit
	// HelmReleases keep reconciling on the Sovereign cluster regardless
	// of whether catalyst-api's in-memory watcher is alive. The new Pod
	// can re-attach the helmwatch informer and continue streaming
	// per-component state. The on-disk record retains Status=
	// "phase1-watching" so /deployments/{id} keeps reporting the truth
	// (the watch is in-flight, not failed) until the resumed watcher
	// terminates and markPhase1Done flips Status to ready/failed.
	//
	// Without this carve-out, a transient catalyst-api roll mid-Phase-1
	// (image bump, OOM, node maintenance) latches the deployment record
	// to status=failed even though the Sovereign cluster reaches Ready=
	// True for every HelmRelease seconds later — the auto-fire handover
	// then never triggers and the operator is stranded on the wizard
	// page. otech102 incident, 2026-05-04. The downstream resume happens
	// in restoreFromStore via shouldResumePhase1 + resumePhase1Watch.
	if isPhase0InFlightStatus(rec.Status) {
		dep.Status = "failed"
		dep.Error = "catalyst-api restarted during provisioning — this deployment was abandoned mid-apply. Cloud resources tagged with `catalyst-deployment-id=" + rec.ID + "` are orphans and must be purged manually (servers, load balancers, networks, firewalls, ssh keys) before retrying. The wizard cannot resume — start a new deployment." + rec.Request.CloudIdentity.Leftover() // SOV-405: a minted key not revoked
		dep.FinishedAt = time.Now()
	}
	return dep
}

// isInFlightStatus reports whether a deployment is operationally
// still running. Used by the orphan-PDM-release decision logic to
// avoid releasing a slot that's still active.
func isInFlightStatus(s string) bool {
	switch s {
	case "pending", "provisioning", "tofu-applying", "flux-bootstrapping", "phase1-watching":
		return true
	}
	return false
}

// isPhase0InFlightStatus reports whether a deployment was abandoned
// mid-Phase-0 (a state catalyst-api cannot resume — tofu workdir lives
// on /tmp emptyDir which dies with the Pod). These statuses get
// rewritten to "failed" on restart so the wizard renders FailureCard.
// "phase1-watching" is not one: Phase 1 resumes (fromRecord, #830).
func isPhase0InFlightStatus(s string) bool {
	switch s {
	case "pending", "provisioning", "tofu-applying", "flux-bootstrapping":
		return true
	}
	return false
}

// recordEventAndPersist appends ev to the durable history, persists the
// deployment and returns the event; every emit goes through here. A disk
// write that fails is logged and the in-memory state stays authoritative.
// The record is taken under d.mu, so concurrent emits cannot tear it, and
// the store's own mutex serializes the saves.
func (h *Handler) recordEventAndPersist(d *Deployment, ev provisioner.Event) provisioner.Event {
	d.mu.Lock()
	if len(d.eventsBuf) >= EventBufferCap {
		copy(d.eventsBuf, d.eventsBuf[1:])
		d.eventsBuf = d.eventsBuf[:len(d.eventsBuf)-1]
	}
	d.eventsBuf = append(d.eventsBuf, ev.KeepIdentity(&d.Request)) // SOV-405: the deployment keeps a minted cloud identity
	rec := d.toRecord()
	d.mu.Unlock()

	if err := saveHeld(h, d, rec); err != nil {
		h.log.Warn("persist deployment after event failed", "id", d.ID, "err", err)
	}
	return ev
}

// RecordRetryCall appends one retry call to the record of dep, or of the deployment id when dep is
// nil, and saves it; after the hand-over fired the parent sends the list on (internal/retrycall).
func RecordRetryCall(h *Handler, dep *Deployment, id, route, target string, r *http.Request) {
	if val, ok := h.deployments.Load(id); ok && dep == nil {
		dep = val.(*Deployment)
	}
	if dep == nil || !dep.retries.Add(route, target, retrycall.Caller(r)) {
		return
	}
	h.persistDeployment(dep)
	go deliverRetryCalls(h, dep)
}

// deliverRetryCalls sends dep's retry calls to its Sovereign until it confirms or refuses them (retrycall.Log.Deliver).
func deliverRetryCalls(h *Handler, dep *Deployment) {
	dep.retries.Deliver(h.store, h.log, dep.ID, func(round *retrycall.Round, url string, body []byte) (bool, bool) {
		dep.mu.Lock()
		client := parentcall.Client(round.Client(), h.handoverSigner, dep.Request.SovereignFQDN, parentcall.DeploymentsImport)
		dep.mu.Unlock()
		out := postHandoverExportWithRetry(client, url, body, round.Attempt)
		return out == handoverExportSucceeded, out == handoverExportGaveUpBudget
	}, func() { h.persistDeployment(dep) })
}

// heldRecord is the record the handler holds now for dep (the slim one after a
// handover); false, with dep itself, when it holds none.
func heldRecord(h *Handler, dep *Deployment) (*Deployment, bool) {
	if v, ok := h.deployments.Load(dep.ID); ok {
		return v.(*Deployment), true
	}
	return dep, false
}

// updateHeld changes and saves heldRecord.
func updateHeld(h *Handler, dep *Deployment, change func(cur *Deployment)) {
	cur, _ := heldRecord(h, dep)
	cur.mu.Lock()
	change(cur)
	cur.mu.Unlock()
	h.persistDeployment(cur)
}

// emitHeld emits ev on heldRecord; a record that was deleted is not saved again by it.
func emitHeld(h *Handler, dep *Deployment, ev provisioner.Event) {
	if cur, held := heldRecord(h, dep); held {
		h.emitWatchEvent(cur, ev)
	}
}

// delegationHolder is dep as its delegations see it: they go on while it is being installed, and one that stopped leaves
// its reason in the error of the deployment and in the log. A record that was deleted is not being installed and is not saved again.
func delegationHolder(h *Handler, dep *Deployment) provisioner.DelegationHolder {
	return provisioner.DelegationHolder{Installing: func() bool {
		cur, held := heldRecord(h, dep)
		cur.mu.Lock()
		defer cur.mu.Unlock()
		return held && isInFlightStatus(cur.Status)
	}, Reason: func(zone, text string) {
		if text != "" {
			h.log.Error("the parent stopped trying to delegate a zone", "id", dep.ID, "zone", zone, "reason", text)
		}
		if _, held := heldRecord(h, dep); held {
			updateHeld(h, dep, func(cur *Deployment) { cur.Error = provisioner.WithDelegationReason(cur.Error, zone, text) })
		}
	}}
}

// takeUpDelegation starts again what is decided and not completed: the zone of dep (SOV-310) or its pool zones (SOV-330).
func takeUpDelegation(h *Handler, dep *Deployment) {
	dep.mu.Lock()
	zone, pools, result := dep.Request.ZoneDelegation, dep.Request.OrgNames, dep.Result
	dep.mu.Unlock()
	if provisioner.DelegationOwed(zone, result) {
		startDelegation(h, dep, result)
	} else if len(provisioner.PoolZonesOwed(pools, result)) > 0 {
		startPoolZoneDelegation(h, dep, result)
	}
}

// takeUpWipe goes on with the wipe a restart broke off. It takes the removal before it returns, so a request after the
// start is refused as one during any wipe. While another process still holds the removal it waits for the end of that one,
// and the deployment says so; what that one left counts then, not the copy of the record from before.
func takeUpWipe(h *Handler, dep *Deployment) {
	_, end, err := beginRemoval(h, dep, removal.ByWipe, nil, func() bool { return false })
	if errors.Is(err, removal.ErrOver) || errors.Is(err, removal.ErrMoved) {
		// Another process had the wipe since this one read the records: its record stands here now (lockRemoval).
		if v, _ := h.deployments.Load(dep.ID); v != nil && v != any(dep) && v.(*Deployment).Status == "wiping" {
			takeUpWipe(h, v.(*Deployment))
		}
		return
	}
	if !errors.Is(err, removal.ErrRuns) {
		go goOnWithWipe(h, dep, end, err)
		return
	}
	waits := "the wipe waits: " + err.Error()
	claim := func(wiping bool, text string) {
		dep.mu.Lock()
		defer dep.mu.Unlock()
		dep.wipeInFlight, dep.Error = wiping, text
	}
	claim(true, waits)
	dep.recordEvent(wiperesume.Event(waits))
	go func() {
		release, err := removal.Wait(h.store, dep.ID)
		if err != nil {
			h.log.Error("a wipe that a restart broke off cannot go on", "id", dep.ID, "err", err)
			claim(false, waits+"; and that cannot be told any more: "+err.Error())
			return
		}
		cur := readAgain(h, dep)
		claim(false, "")
		if cur == nil || cur.Status != "wiping" {
			release()
			return
		}
		cur.recordEvent(wiperesume.Event("the wipe goes on; before that, " + waits))
		_, end, err := markRemoval(h, cur, release, removal.ByWipe, nil, func() bool { return false })
		goOnWithWipe(h, cur, end, err)
	}()
}

// goOnWithWipe goes on with the wipe of dep, whose removal it holds until end, or ends it as failed with the reason
// (wiperesume.Wipe.TakeUp). began is why the removal could not begin: then nothing is destroyed and nothing saved.
func goOnWithWipe(h *Handler, dep *Deployment, end func(), began error) {
	dep.mu.Lock()
	w := wiperesume.Wipe{ID: dep.ID, Request: dep.Request, Root: h.tofuWorkDir(), Order: dep.wipeOrder}
	dep.mu.Unlock()
	w.Own, w.Others = ownRecord(h, w.ID, w.Request), holdersBeside(h, w.ID)
	calls, report := w.TakeUp(h.log, func(order *store.WipeOrder) error {
		if began != nil {
			return began
		}
		dep.mu.Lock()
		dep.wipeOrder, dep.eventsCh = order, make(chan provisioner.Event, 256)
		dep.mu.Unlock()
		return saveDeployment(h, dep)
	})
	if report == nil {
		h.runWipePurge(dep, w.ID, calls, "wiping", end)
		return
	}
	dep.mu.Lock()
	dep.Status, dep.FinishedAt, dep.lastWipeReport = "failed", time.Now().UTC(), report
	dep.Error = wipeNotComplete + " " + report.NextStep + ": " + strings.Join(report.Errors, "; ")
	dep.mu.Unlock()
	if began == nil {
		end() // saves the record
	}
}

// readAgain puts what the store holds in the place of dep, nothing (nil) when the record is gone or cannot be read.
func readAgain(h *Handler, dep *Deployment) *Deployment {
	rec, err := h.store.Again(dep.ID)
	defer h.Loops.Wake(dep.ID) // the standing loops of dep end
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			h.deployments.CompareAndDelete(dep.ID, dep)
		} else {
			h.log.Error("the record of a deployment cannot be read again", "id", dep.ID, "err", err)
		}
		return nil
	}
	cur := fromRecord(rec)
	if !h.deployments.CompareAndSwap(dep.ID, dep, cur) {
		return nil
	}
	return cur
}

// ownRecord: id, with the request req, is the installation this program runs on, or one of its regions.
func ownRecord(h *Handler, id string, req provisioner.Request) bool {
	ids, _ := ownDeployment(h)
	own := removal.OwnInstallation(ids...)
	return own.ID(id) || own.Request(req)
}

// startDelegation starts the delegation of dep's zone (SOV-310, provisioner.StartDelegation) and keeps the zone it was written into.
func startDelegation(h *Handler, dep *Deployment, result *provisioner.Result) {
	dep.mu.Lock()
	decision := dep.Request.ZoneDelegation
	dep.mu.Unlock()
	provisioner.StartDelegation(provisioner.DelegationZonesOf(h.powerdnsZoneClient), decision, result, delegationHolder(h, dep), func(ev provisioner.Event) { emitHeld(h, dep, ev) }, func(zone string) {
		updateHeld(h, dep, func(cur *Deployment) { cur.Request.ZoneDelegation.MarkWritten(zone, result.NameServers) })
	})
	startPoolZoneDelegation(h, dep, result) // SOV-330: the Organization pool domains, given whole to this Sovereign
}

// startPoolZoneDelegation gives, on a parent only (poolRegistrarHere), the pool domains of dep to its Sovereign (SOV-330,
// provisioner.StartPoolZoneDelegation) and keeps each one given in the record the handler then holds (the slim one after a handover).
func startPoolZoneDelegation(h *Handler, dep *Deployment, result *provisioner.Result) {
	dep.mu.Lock()
	names, domains, here := dep.Request.OrgNames, append([]provisioner.ParentDomain(nil), dep.Request.ParentDomains...), poolRegistrarHere(dep.Request.SovereignFQDN)
	names.Delegated = append([]string(nil), names.Delegated...)
	dep.mu.Unlock()
	if !here {
		return
	}
	provisioner.StartPoolZoneDelegation(orgnames.RegistrarOf(h.pdm, h.dynadotAPIKey, h.dynadotAPISecret), names, domains, result, delegationHolder(h, dep), func(ev provisioner.Event) { emitHeld(h, dep, ev) }, func(zone string) {
		updateHeld(h, dep, func(cur *Deployment) {
			cur.Request.OrgNames.Delegated = append(cur.Request.OrgNames.Delegated, zone)
		})
	})
}

// poolRegistrarHere: only a parent (it has the pool-domain manager, POOL_DOMAIN_MANAGER_URL) runs the registrar step of
// the pool domains of the Sovereign fqdn, never for the record of its own Sovereign (one a child imported at the handover).
func poolRegistrarHere(fqdn string) bool {
	return strings.TrimSpace(os.Getenv("POOL_DOMAIN_MANAGER_URL")) != "" && (!isChroot() || !strings.EqualFold(strings.TrimSpace(fqdn), strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))))
}

var orgPoolMu sync.Mutex // SOV-330: CreateDeployment holds it from its check to its Store, so two creates never take one pool domain

// holdersBeside returns, each read under its lock, every deployment other than id that is not released
// (provisioner.Holder): a wiped one whose pool domain was not given back still counts (SOV-330).
func holdersBeside(h *Handler, id string) (out []provisioner.Holder) {
	h.deployments.Range(func(_, v any) bool {
		if dep, ok := v.(*Deployment); ok && dep.ID != id {
			dep.mu.Lock()
			o := provisioner.Holder{ID: dep.ID, Wiped: dep.Status == "wiped", Request: dep.Request}
			dep.mu.Unlock()
			if !o.Released() {
				out = append(out, o)
			}
		}
		return true
	})
	return out
}

// persistDeployment serializes the current state under the lock and writes it.
// Used at terminal state (runProvisioning end), at row creation (CreateDeployment)
// and for retry calls. Same best-effort policy as recordEventAndPersist.
func (h *Handler) persistDeployment(d *Deployment) {
	if err := saveDeployment(h, d); err != nil {
		h.log.Warn("persist deployment failed", "id", d.ID, "err", err)
	}
}

// saveDeployment is persistDeployment for a caller that must know the outcome.
func saveDeployment(h *Handler, d *Deployment) error {
	d.mu.Lock()
	rec := d.toRecord()
	d.mu.Unlock()
	return saveHeld(h, d, rec)
}

// saveHeld is the one place that saves rec, a state of d; it saves only while the handler holds d itself (store.SaveHeld)
// and no other process removes the deployment: the record is that one's then.
func saveHeld(h *Handler, d *Deployment, rec store.Record) error {
	if h.store == nil {
		return nil
	}
	if removal.Elsewhere(h.store, d.ID) {
		return fmt.Errorf("%w in another process: this copy of the record is not saved", removal.ErrRuns)
	}
	return h.store.SaveHeld(rec, func() bool { cur, ok := h.deployments.Load(d.ID); return ok && cur == d })
}

// wipeNotComplete begins the Error of a record whose wipe has to run again.
const wipeNotComplete = "wipe not complete:"

// markWipeAsked puts the wipe mark on disk before anything is destroyed
// (docs/adr/0047); on an error nothing may be destroyed and a mark set here is
// taken back. refuse is asked under the lock that sets the mark.
func markWipeAsked(h *Handler, dep *Deployment, refuse func() bool) error {
	dep.mu.Lock()
	if refuse() {
		dep.mu.Unlock()
		return fmt.Errorf("%w: its record changed or is gone", removal.ErrOver)
	}
	before := dep.wipeAskedAt
	if before == nil {
		now := time.Now().UTC()
		dep.wipeAskedAt = &now
	}
	dep.mu.Unlock()
	err := saveDeployment(h, dep)
	if err != nil {
		dep.mu.Lock()
		dep.wipeAskedAt = before
		dep.mu.Unlock()
	}
	return err
}

// restoreFromStore registers every record of h.store in h.deployments (from New()),
// so after a Pod restart /api/v1/deployments/<id> answers for every deployment the
// previous Pod knew. A record that fails to decode is logged and skipped. The
// background work of the records starts through h.restored, which New() holds.
func (h *Handler) restoreFromStore() {
	if h.store == nil {
		return
	}
	records, err := h.store.LoadAll(func(path string, e error) {
		h.log.Warn("skipping unreadable deployment record",
			"path", path,
			"err", e,
		)
	})
	if err != nil {
		h.log.Error("restoreFromStore: walk failed; running with empty in-memory state",
			"err", err,
		)
		return
	}

	resumed := 0
	meshReconciles := 0
	meshRetries := 0
	spineReconciles := 0
	for _, rec := range records {
		dep := fromRecord(rec)
		h.deployments.Store(dep.ID, dep)
		if dep.Status == lifecycle.StatusReleased || notifyRegistrar(h).RemovingRecord(dep.ID) {
			continue // SOV-430: the parent runs nothing for a released child, whose tombstone stays as it is, or a removed one
		}
		h.restored.Go(func() { deliverRetryCalls(h, dep) }) // FND-G02: send the retry calls the Sovereign never confirmed
		if dep.Status != "wiping" && dep.Status != "wiped" {
			takeUpDelegation(h, dep)
		}
		if dep.Status == "wiping" {
			h.restored.Do(func() { takeUpWipe(h, dep) })
			continue // nothing else starts for an installation that is being destroyed
		}
		// If the load step rewrote a stuck in-flight status to failed,
		// re-persist so the on-disk state matches what we serve. This
		// is the architectural promise: the wizard reading
		// /deployments/<id> after a Pod restart sees a coherent
		// terminal state, not a ghost still labelled "provisioning".
		if dep.Status != rec.Status && h.store != nil {
			if err := saveHeld(h, dep, dep.toRecord()); err != nil {
				h.log.Warn("re-persist rewritten in-flight record failed",
					"id", dep.ID,
					"err", err,
				)
			}
			// Pod-restart-orphan PDM release (issue #489). The previous
			// catalyst-api Pod owned the runProvisioning goroutine that
			// would have called pdm.Release on Phase-0 failure. The
			// goroutine died with the Pod; the reservation is now
			// orphaned in PDM, locking the subdomain forever. fromRecord
			// rewrites the status to "failed" precisely BECAUSE the
			// previous Pod was killed mid-apply — the same condition
			// means we MUST release the PDM slot here, otherwise a
			// retry under the same subdomain returns 409 conflict and
			// the franchise customer is forced to pick `acmeN+1` for
			// what should be a routine retry.
			//
			// Best-effort + asynchronous: a slow PDM at startup must
			// NOT block the rest of the rehydration loop (other
			// deployments need to land in sync.Map quickly so /events
			// poll works).
			if dep.Status == "failed" && rec.PDMReservationToken != "" &&
				rec.PDMPoolDomain != "" && rec.PDMSubdomain != "" &&
				dep.AdoptedAt == nil && h.pdm != nil {
				// Joined (GoJoined) so callers can wait for the goroutine's
				// FULL body — including the trailing persistDeployment
				// write (#5765). It counts from this call, before the `go`,
				// or Wait could return before the goroutine is scheduled.
				h.restored.GoJoined(func() { h.releaseOrphanedReservation(dep.ID, rec.PDMPoolDomain, rec.PDMSubdomain) })
			}
		}

		// Resume the Phase-1 helmwatch goroutine after a Pod restart
		// when the rehydrated deployment carries a KubeconfigPath
		// pointing at an existing file (issue #183 spec gate #6).
		// The previous Pod died mid-watch — the kubeconfig file
		// survived on the PVC, so the new Pod can re-attach the
		// informer and continue streaming per-component events to
		// any wizard that polls /events or reopens the SSE stream.
		//
		// We skip resume for deployments whose Phase-1 already
		// terminated (Result.Phase1FinishedAt != nil) — re-running
		// the watcher on a finished deployment would just emit
		// duplicate events. We also skip when the file is missing
		// (fromRecord already stamped a clear Error on dep) and
		// when Status is the rewritten-to-failed phase1-watching
		// case — those are operator-actionable failures, not
		// resumable runs.
		if h.shouldResumePhase1(dep, rec) {
			resumed++
			h.resumePhase1Watch(dep)
		} else {
			switch startLinkLoop(h, dep) {
			case loopClusterMesh:
				meshReconciles++
			case loopClusterMeshStartupRetry:
				meshRetries++
			}
		}
		// #3319 (founder, 2026-06-12) — converged-late handover. MUST be
		// an INDEPENDENT hook, not the else-arm above: #3317 made the
		// mesh branch accept failed+TIMEOUT records too, so as an
		// else-if this never evaluated (witnessed live: mothership
		// logged clusterMeshReconciles=1 for one Sovereign and no rescue). The
		// two are complementary — mesh reconcile AND rescue both fire
		// for a converged-late record, each idempotent; the rescue is a loop.
		if lateHandoverDue(h, dep) {
			h.restored.Go(convergedLateLoop(h, dep).Run)
		}
		// A region that does not hold its installation document yet gets it.
		if installationDue(h, dep) {
			h.restored.Go(func() { latehandover.ResumeInstallation(installationLoop(h, dep)) })
		}
		// An archive the installation has not confirmed is sent again.
		if archiveDue(dep) {
			h.restored.Go(archiveLoop(h, dep).Run)
		}

		// #4212 — level-triggered spine Application-CR enrollment on startup.
		// The spine producer (runPostHandoverSpineApplications) is otherwise
		// one-shot, so a Sovereign that handed over before the producer shipped
		// never enrolls its DR-capable spine and mints no Continuum CR. Independent
		// of the rescue hook above, which a normally-handed-over record never
		// enters. Idempotent (force:true server-side-apply).
		if h.shouldStartupSpineReconcile(dep) {
			spineReconciles++
			h.restored.Go(func() { h.runPostHandoverSpineApplications(dep) })
		}

		// #1907 — bake-time top-up of the canonical .omani.X org-pool: the record of
		// an import on a prior Pod may still be short of entries. No-op on the
		// mothership, idempotent. See chroot_parent_domains_seed.go.
		h.chrootEnsureOrgPoolSeed(dep)
	}
	h.log.Info("restored deployments from PVC",
		"count", len(records),
		"resumed", resumed,
		"clusterMeshReconciles", meshReconciles,
		"clusterMeshRetries", meshRetries,
		"spineReconciles", spineReconciles,
		"dir", h.store.Dir(),
	)
}

// startLinkLoop starts the loop that keeps the links between the regions of dep up to
// date and names the one it started ("" for none). It runs where a record enters the
// process: at the restore and at the import after the hand-over. h.Loops keeps one loop
// of a name per record. Without the primary login (#4811) the retry waits for it.
func startLinkLoop(h *Handler, dep *Deployment) string {
	if h.shouldStartupClusterMeshReconcile(dep) {
		h.restored.Go(func() { h.runAutoEstablishClusterMesh(dep) })
		return loopClusterMesh
	}
	if h.clusterMeshReconcileStatusGate(dep) {
		h.restored.Go(func() { h.retryStartupClusterMeshReconcile(dep) })
		return loopClusterMeshStartupRetry
	}
	return ""
}

// StopLinkLoops ends the loops of startLinkLoop when the server stops: none starts any
// more, a pass under way is cut short (each of its steps is safe to repeat, and the next
// process starts the loop again). It reports false when ctx ended before the last loop.
func StopLinkLoops(ctx context.Context, h *Handler) bool {
	return h.Loops.End(ctx, loopClusterMesh, loopClusterMeshStartupRetry)
}

// WaitOrphanReleases blocks until every releaseOrphanedReservation goroutine
// spawned by restoreFromStore has run to completion — including the trailing
// persistDeployment write, not just the pdm.Release call.
//
// Exists because that goroutine has observable side effects on the store
// directory after the effect a caller would naturally poll for. Tests that
// assert on the Release and then return would otherwise leave it writing into
// an already-being-torn-down t.TempDir() (#5765).
//
// Exported for the SIGTERM drain in cmd/api (#5767): a Pod killed between
// pdm.Release and persistDeployment leaves an on-disk record still claiming a
// reservation that no longer exists in PDM — the exact #489 subdomain-lock
// symptom this goroutine was written to prevent. Call it AFTER
// http.Server.Shutdown returns, so no new work can arrive while draining.
func (h *Handler) WaitOrphanReleases() { h.restored.Wait() }

// StartRestored starts the work restoreFromStore queued in New; main calls it once every option of h is set.
func StartRestored(h *Handler) { h.restored.Open() }

// releaseOrphanedReservation calls pdm.Release for a deployment whose
// status was rewritten to "failed" because the catalyst-api Pod died
// mid-provisioning (issue #489). Best-effort: any failure is logged
// at warn but does not block other rehydration work. Idempotent — a
// pdm.ErrNotFound response (the reservation already expired or was
// previously released) is treated as success. The dep entry's PDM
// pointers are cleared on success so a follow-up Cancel & Wipe doesn't
// double-release.
//
// Run as a goroutine from restoreFromStore: the rehydration loop must
// not block on PDM. A 30s timeout caps each call.
func (h *Handler) releaseOrphanedReservation(deploymentID, poolDomain, subdomain string) {
	if h.pdm == nil || poolDomain == "" || subdomain == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := h.pdm.Release(ctx, poolDomain, subdomain)
	if err != nil && !errors.Is(err, pdm.ErrNotFound) {
		h.log.Warn("orphan-release: pdm release failed; subdomain may stay locked until TTL",
			"id", deploymentID,
			"poolDomain", poolDomain,
			"subdomain", subdomain,
			"err", err,
		)
		return
	}
	h.log.Info("orphan-release: released PDM allocation for pod-restart-orphaned deployment",
		"id", deploymentID,
		"poolDomain", poolDomain,
		"subdomain", subdomain,
	)
	if val, ok := h.deployments.Load(deploymentID); ok {
		dep := val.(*Deployment)
		dep.mu.Lock()
		dep.pdmPoolDomain = ""
		dep.pdmSubdomain = ""
		dep.pdmReservationToken = ""
		dep.mu.Unlock()
		h.persistDeployment(dep)
	}
}

// shouldResumePhase1 returns true when a rehydrated deployment is a
// candidate for re-attaching the Phase-1 helmwatch goroutine. The
// criteria are:
//   - Result.KubeconfigPath is non-empty AND points at a readable file
//   - Phase 1 has NOT already terminated (Phase1FinishedAt == nil)
//   - Original on-disk status was NOT a Phase-0 in-flight state (those
//     are unrecoverable — fromRecord rewrites them to "failed")
//
// Resume IS triggered for the following original statuses:
//   - "phase1-watching" — the canonical durable-watcher case (issue
//     #830 Bug 3). Phase 0 already committed its tofu state, the
//     Sovereign cluster is healthy, and the new Pod re-attaches the
//     helmwatch informer to continue streaming per-component events.
//   - Terminal states ("ready", "failed", "adopted") with
//     Phase1FinishedAt == nil — contract-violation residual; resume is
//     the safer-default action because the helmwatch is idempotent
//     (it just observes HelmRelease.status — no patches/applies).
//
// Why we resume even when rec.Status is "ready" but Phase1FinishedAt
// is nil: that combination is a contract violation — markPhase1Done
// would have set Phase1FinishedAt before flipping Status to ready. If
// we ever observe it, it's a residual bug or hand-edited record;
// resume is the safer-default action because the helmwatch is
// idempotent (it just observes HelmRelease.status).
func (h *Handler) shouldResumePhase1(dep *Deployment, rec store.Record) bool {
	if dep.Result != nil && dep.Result.Phase1FinishedAt != nil {
		return false
	}
	// Phase-0 in-flight statuses are rewritten to "failed" by
	// fromRecord — those are not resumable (tofu workdir died with
	// the previous Pod, Hetzner resources are orphaned).
	// "phase1-watching" is NOT in this set per issue #830 Bug 3 — the
	// watcher IS resumable, and resuming is the whole point of the
	// durable-watcher fix.
	if isPhase0InFlightStatus(rec.Status) {
		return false
	}
	// #3153: resolve the kubeconfig path with a CONVENTIONAL fallback.
	// Result.KubeconfigPath carries json `omitempty` and can be lost on a
	// rehydrated record when a mothership roll persists the deployment
	// before PutKubeconfig stamped the path — but the kubeconfig FILE itself
	// survives on the PVC at <kubeconfigsDir>/<id>.yaml. Without this
	// fallback the resume is skipped and the operator goes permanently blind
	// to convergence after ANY catalyst-api roll (image bump, OOM, node
	// maintenance). Resuming read-only is harmless; skipping it is the bug.
	//
	// The resolved path is stamped back onto dep.Result.KubeconfigPath so
	// the resumed watch + StreamLogs see it. The stamp lives HERE, not in
	// resolvePrimaryKubeconfigPath: this path runs once at startup
	// (restoreFromStore, before traffic), while the helper is also called
	// from the mesh-reconcile goroutine where a Result write would race the
	// other readers of the Result (#3241 -race regression, from when State()
	// handed out the live pointer). #3241 lifted the resolution into the shared
	// helper so the startup ClusterMesh reconcile path resolves the primary
	// kubeconfig identically.
	path, ok := h.resolvePrimaryKubeconfigPath(dep)
	if ok {
		dep.mu.Lock()
		if dep.Result == nil {
			dep.Result = &provisioner.Result{}
		}
		dep.Result.KubeconfigPath = path
		dep.mu.Unlock()
	}
	return ok
}

// resumePhase1Watch re-attaches a Phase-1 helmwatch goroutine to a
// rehydrated deployment. The fromRecord path constructs the
// Deployment with closed eventsCh + done channels (because the
// previous Pod's runProvisioning goroutine no longer exists); we
// allocate fresh ones here so emitWatchEvent + StreamLogs see a
// live channel pair. A goroutine then runs runPhase1Watch which
// closes them when the watch terminates.
func (h *Handler) resumePhase1Watch(dep *Deployment) {
	dep.mu.Lock()
	dep.eventsCh = make(chan provisioner.Event, 256)
	dep.done = make(chan struct{})
	// The watcher will set phase1Started=true inside runPhase1Watch
	// under the same lock; we leave it false here so the launch is
	// correctly gated.
	dep.phase1Started = false
	// Re-flag the deployment as in-flight so isDone()/StreamLogs
	// behave correctly while the resumed watch runs. Status flips
	// back to "ready"/"failed" inside markPhase1Done when the
	// watch terminates.
	dep.Status = "phase1-watching"
	dep.mu.Unlock()

	h.log.Info("resuming phase 1 watch after pod restart",
		"id", dep.ID,
		"kubeconfigPath", dep.Result.KubeconfigPath,
	)

	// phase1WatchWG (test-only; nil in production) lets a test await this
	// resumed watch, as PutKubeconfig does for the first-launch spawn (#4932):
	// its terminal markPhase1Done → persistDeployment write into the store dir
	// races Go's testing RemoveAll cleanup when the store is a t.TempDir() (the
	// #4934 restore leak). Add(1) runs before the goroutine is queued (the
	// WaitGroup contract) and the same WaitGroup gets the Done. The goroutine
	// starts through h.restored: New() holds it until main has set every option.
	wg := h.phase1WatchWG
	if wg != nil {
		wg.Add(1)
	}
	h.restored.Go(func() {
		if wg != nil {
			defer wg.Done()
		}
		h.runPhase1Watch(dep)
		// runPhase1Watch -> markPhase1Done flips Status terminal,
		// but does NOT close the channels (the original
		// runProvisioning closes them on the first-launch path).
		// On resume we own them, so close here to release any
		// SSE consumers waiting on `event: done`.
		//
		// Wave 5.140 (hw30 #16 fix-forward 2026-05-27): defense for
		// `close of nil channel` panic — a concurrent wipe handler
		// (wipe.go:649) sets dep.eventsCh = nil after close. Snapshot
		// channels under dep.mu, nil-check, defer recover. Pod crashed
		// at 2026-05-27T02:33:34Z in this site during hw30 #16's
		// provisioning, abandoning the active prov mid-apply.
		defer func() { _ = recover() }()
		dep.mu.Lock()
		evCh := dep.eventsCh
		doneCh := dep.done
		dep.mu.Unlock()
		select {
		case <-doneCh:
			// Already closed (defensive).
		default:
			if evCh != nil {
				close(evCh)
			}
			if doneCh != nil {
				close(doneCh)
			}
		}
	})
}

// State returns a JSON-safe snapshot for the GET endpoint.
//
// numEvents surfaces the buffer size so callers polling /deployments/{id}
// can confirm the catalyst-api is recording progress even before they open
// the SSE stream. ProvisionPage uses this in its diagnostic readout.
//
// componentStates + phase1FinishedAt surface the Phase-1 HelmRelease
// watch outcome to the Sovereign Admin shell so its top-level pill
// can render "X of Y components installed" without having to walk
// the full event buffer.
func (d *Deployment) State() map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]any{
		"id":            d.ID,
		"status":        d.Status,
		"startedAt":     d.StartedAt.Format(time.RFC3339),
		"finishedAt":    nil,
		"sovereignFQDN": d.Request.SovereignFQDN,
		"region":        d.Request.Region,
		"numEvents":     len(d.eventsBuf),
		// ownerEmail — the operator who created this deployment (issue #689).
		// Always emitted so the UI can compare against the current session;
		// whoever readableHere() admits reaches this path, so on a Sovereign a
		// viewer reads the address of the person who ordered it (blank on a
		// legacy record).
		"ownerEmail": d.OwnerEmail,
	}
	// C8-001 (2026-05-17 t143): lift the Sovereign-provisioning request
	// fields that the chroot's /sovereign/settings page renders so the
	// page works on a fresh chroot session (where the operator's
	// browser-side wizard-store is empty). The fields are non-secret
	// projections of the wizard submit (control-plane size, pool
	// subdomain, BYO domain) — they live on the deployment record's
	// RedactedRequest already, the gap was only that State() never
	// surfaced them. Founder caught on t136 2026-05-17 — Settings page
	// shows four em-dash placeholders for Capacity / CP size / Pool
	// subdomain / BYO domain on the chroot Sovereign console because
	// the chroot has no localStorage'd wizard store to read from.
	if v := d.Request.ControlPlaneSize; v != "" {
		out["controlPlaneSize"] = v
	}
	// CLD-124 — the cloud of the deployment (ResolveProvider: the top-level
	// field, else the one its regions name) and its installation: the console
	// renders the credential inputs of a wipe from that profile and labels the
	// purge report with it. Absent when the deployment names none, never inferred.
	if v := provisioner.ResolveProvider(&d.Request); v != "" {
		out["provider"] = v
	}
	if v := d.Request.Installation; v != "" {
		out["installation"] = v
	}
	// #4057 — surface the EFFECTIVE default StorageClass so the chroot
	// Settings page renders the operator's choice (or the per-provider CSI
	// default when they accepted it) instead of an em-dash. deriveStorageClass
	// fills the per-provider durable class (hcloud-volumes / evs-ssd) when the
	// stored value is empty, so the page always shows a real durable class
	// (never empty, never local-path).
	out["storageClass"] = provisioner.DeriveStorageClass(d.Request)
	if v := d.Request.SovereignPoolDomain; v != "" {
		out["sovereignPoolDomain"] = v
	}
	if v := d.Request.SovereignSubdomain; v != "" {
		out["sovereignSubdomain"] = v
	}
	if v := d.Request.SovereignDomainMode; v != "" {
		out["sovereignDomainMode"] = v
	}
	// BYO-domain is encoded on RedactedRequest only when domainMode
	// is `byo`; we still emit when present so the chroot Settings page
	// can render it. Pool-mode deployments leave this empty.
	if v := d.Request.SovereignFQDN; v != "" && d.Request.SovereignDomainMode == "byo" {
		out["sovereignByoDomain"] = v
	}
	// Per-region control-plane sizes (multi-region Sovereigns). The
	// Settings page falls back to controlPlaneSize when the array is
	// empty; surface both so future per-region renderings need no
	// API extension.
	if len(d.Request.Regions) > 0 {
		sizes := make([]string, 0, len(d.Request.Regions))
		for _, r := range d.Request.Regions {
			sizes = append(sizes, r.ControlPlaneSize)
		}
		out["regionControlPlaneSizes"] = sizes
	}
	// Org-profile fields (non-secret). Same rationale as the sovereign
	// fields above — the chroot Settings page would render four
	// em-dashes for Name / Billing email / Industry / Headquarters
	// otherwise.
	if v := d.Request.OrgName; v != "" {
		out["orgName"] = v
	}
	if v := d.Request.OrgEmail; v != "" {
		out["orgEmail"] = v
	}
	if !d.FinishedAt.IsZero() {
		out["finishedAt"] = d.FinishedAt.Format(time.RFC3339)
	}
	if d.Error != "" {
		out["error"] = d.Error
	}
	if d.removal != nil {
		out["removal"] = d.removal // who removes it now, and since when
	}
	// #5193 — surface the most recent async wipe purge report so GET
	// /deployments/{id} carries the same detail the old synchronous
	// 200 response returned directly (SweepOrphan totals, S3 buckets
	// purged, PDM-released flag, verifiedZeroOrphans, etc). The wizard
	// polls this endpoint after the wipe's immediate 202 ack.
	if d.lastWipeReport != nil {
		out["lastWipeReport"] = d.lastWipeReport
	}
	out["retryCalls"] = d.retries.List() // null when the record never recorded them: FND-G02 then fails
	if s := d.installation.Get(); s != nil {
		out["installationDelivery"] = s
	}
	if s := d.archive.Get(); s != nil {
		out["archiveDelivery"] = s
	}
	if r := d.Result.Clone(); r != nil {
		out["result"] = r
		// Lift the Phase-1 fields to the top level too — the
		// Sovereign Admin polls /deployments/<id> and reads them
		// without unwrapping result.
		if len(r.ComponentStates) > 0 {
			out["componentStates"] = r.ComponentStates
		}
		if r.Phase1FinishedAt != nil {
			out["phase1FinishedAt"] = r.Phase1FinishedAt.UTC().Format(time.RFC3339)
		}
		// Issue #519 — lift phase1Outcome too so the wizard's
		// `markFailedTerminal` reducer can read it without unwrapping
		// result. The presence of any non-empty value is the durable
		// proof that runPhase1Watch reached its terminal classification,
		// which in turn proves Phase 0 finished — even if the
		// `tofu-output` event was lost in producer-channel overflow.
		if r.Phase1Outcome != "" {
			out["phase1Outcome"] = r.Phase1Outcome
		}
		// G117 #2840 — surface the per-region materialisation breakdown
		// at the top level so the operator-console deployments table can
		// render "1 of 2 regions materialised: region-a (missing:
		// region-b)" without unwrapping Result. Emitted whenever
		// the slice is non-empty (i.e. for every multi-region prov, not
		// just partial-failure rows — operator-console builds the
		// missing-set diff against the declared Regions[]).
		if len(r.MaterializedRegions) > 0 {
			out["materializedRegions"] = r.MaterializedRegions
		}
		// Issue #923 — lift the live Phase-1 substate to the top
		// level so the Sovereign Admin's wizard banner can render
		// "reconnecting…" / "watching…" while Status itself stays
		// "phase1-watching". Empty string is omitted so a UI client
		// that pre-dates the substate field never sees a stray key.
		if r.Phase1Substate != "" {
			out["phase1Substate"] = r.Phase1Substate
		}
		// Issues #764 + #768 — lift the proof that the hand-over fired
		// to the top level: the provision page offers the way into the
		// Sovereign on it. The link itself is not part of the state (its
		// token lives five minutes); GetDeployment mints one per read.
		if r.HandoverFiredAt != nil {
			out["handoverFiredAt"] = r.HandoverFiredAt.UTC().Format(time.RFC3339)
		}
		// #3611 — per-region HelmRelease health, lifted to the top level
		// so the operator-console deployments/jobs view can badge a
		// degraded secondary on a "ready" deployment without unwrapping
		// result. While the Phase-1 watchers are still attached (the
		// pre-handover polling window) we RECOMPUTE the census live off
		// the in-memory informer caches so the counts track convergence;
		// once the watchers are torn down at handover we serve the live
		// one-shot re-derivation (#5600) and, only when even that is
		// unavailable, the frozen snapshot markPhase1Done persisted onto
		// Result.Regions. Every path is surface-only — none changes
		// d.Status.
		regions, secondaryDegraded, censusSource, censusAt := d.regionHealthForStateLocked()
		if len(regions) > 0 {
			out["regions"] = regions
			out["secondaryDegraded"] = secondaryDegraded
			// #5600 — provenance, always. An operator (and a UAT walker)
			// must be able to tell a live number from a Phase-1 relic:
			// the frozen snapshot is what made one Sovereign advertise Degraded
			// on a fully-converged, cut-over Sovereign. When the live
			// re-derivation is unavailable we still serve the snapshot,
			// but we say so instead of presenting it as current.
			if censusSource != "" {
				out["regionCensusSource"] = censusSource
			}
			if !censusAt.IsZero() {
				out["regionCensusAt"] = censusAt.UTC().Format(time.RFC3339)
			}
			if regionCensusIsStale(censusSource, censusAt) {
				out["regionCensusStale"] = true
			}
		}
	}
	// adoptedAt — handover-finalisation flag (issue #317) lifted to the
	// top level so the UI's beforeLoad redirect (issue #319) reads it
	// without walking nested result fields. Nil until #317's handover
	// handler stamps it; once set, the Sovereign is operationally
	// self-sufficient and the mothership console's /sovereign/<id> redirects
	// to console.<sovereign-fqdn>.
	if d.AdoptedAt != nil {
		out["adoptedAt"] = d.AdoptedAt.UTC().Format(time.RFC3339)
	}
	// OpenovaFlow integration (Agent #3, PR #1389/#1390 follow-up). Lit
	// up on every new deployment so the FlowPage canvas can swap from
	// the legacy bridge to the openova-flow-server-driven adapter. The
	// flag is server-driven (not request-driven) so a future
	// blueprint-side flip stays a one-line change here, not a
	// migration of every stored deployment record. Per docs/INVIOLABLE-
	// PRINCIPLES.md #1 (target-state) the canvas is the real consumer
	// from first cut; legacy deployments without bp-openova-flow-server
	// running degrade gracefully (the bridge still renders).
	out["openovaFlowEnabled"] = true
	return out
}

// regionHealthForStateLocked returns the per-region HelmRelease health
// census + the secondaryDegraded roll-up for State() (#3611), together with
// the SOURCE the numbers came from and the instant they were derived
// (#5600). The CALLER MUST hold d.mu.
//
// Source preference, best first:
//
//	(1) live-watchers   — while the Phase-1 watchers are still attached
//	                     (liveWatcher for the primary, secondaryWatchers for
//	                     the rest) the census is recomputed off the in-memory
//	                     informer caches, so a poll during convergence tracks
//	                     the real counts.
//	(2) live-list       — once the watchers are torn down (handover, or a
//	                     record restored from disk), the census published by
//	                     refreshLiveRegionCensus — a one-shot live list of
//	                     every region's bp-* HelmReleases (#5600).
//	(3) phase1-snapshot — the census markPhase1Done stamped onto
//	                     Result.Regions. LAST RESORT. It is written exactly
//	                     once, at Phase-1 termination, and never refreshed, so
//	                     post-cutover it is provably not current — callers
//	                     surface regionCensusStale=true alongside it rather
//	                     than presenting it as live.
//
// All three paths are surface-only — this never touches d.Status.
//
// SnapshotComponents() on each watcher takes only that watcher's own lock,
// never d.mu, so calling it under d.mu is safe.
func (d *Deployment) regionHealthForStateLocked() (regions []provisioner.RegionHealth, secondaryDegraded bool, source string, derivedAt time.Time) {
	primaryAttached := d.liveWatcher != nil
	secondariesAttached := len(d.secondaryWatchers) > 0
	if !primaryAttached && !secondariesAttached {
		// #5600 — prefer the LIVE re-derivation over the frozen Phase-1
		// snapshot. Result.Regions describes the cluster as it was when
		// Phase 1 ended; every HelmRelease the cutover suspended,
		// installed or patched afterwards is invisible to it.
		if len(d.liveRegionCensus) > 0 {
			return d.liveRegionCensus, d.liveRegionCensusDegraded,
				regionCensusSourceLiveList, d.liveRegionCensusAt
		}
		// No live census available (no readable kubeconfig, unreachable
		// apiserver, or the first poll of a freshly-restarted process) —
		// surface the persisted snapshot, labelled as the relic it is.
		if d.Result == nil {
			return nil, false, "", time.Time{}
		}
		var snapAt time.Time
		if d.Result.Phase1FinishedAt != nil {
			snapAt = *d.Result.Phase1FinishedAt
		}
		return slices.Clone(d.Result.Regions), d.Result.SecondaryDegraded,
			regionCensusSourcePhase1Snapshot, snapAt
	}

	// Primary states: prefer the live informer cache; fall back to the
	// persisted terminal map when only secondaries are attached (a state
	// that does not normally occur but keeps the census honest).
	var primaryStates map[string]string
	if primaryAttached {
		primaryStates = make(map[string]string)
		for _, cs := range d.liveWatcher.SnapshotComponents() {
			primaryStates[cs.AppID] = cs.Status
		}
	} else if d.Result != nil {
		primaryStates = d.Result.ComponentStates
	}

	primaryRegion := primaryRegionKey(&d.Request)
	regions, secondaryDegraded = provisioner.ComputeRegionHealth(primaryRegion, primaryStates, snapshotSecondaryStatesLocked(d))
	// Zero derivedAt on purpose: this census IS this instant, so a timestamp
	// would carry no information — and stamping time.Now() would make the
	// payload differ on every poll of a completely unchanged deployment.
	// "live-watchers" already says "as of right now"; callers omit the
	// regionCensusAt key for a zero time.
	return regions, secondaryDegraded, regionCensusSourceWatchers, time.Time{}
}

// regionCensusIsStale reports whether a census from `source` derived at
// `derivedAt` must be advertised to the console as NOT-CURRENT (#5600).
//
// The Phase-1 snapshot is ALWAYS stale — it is written once at Phase-1
// termination and never refreshed, so by the time anything reads it the
// cluster has moved on (once by an entire cutover). A live-list
// census goes stale only after liveRegionCensusStaleAfter, which is several
// refresh TTLs, so one failed refresh does not flap the flag. The watcher
// path is never stale — it IS the informer cache.
func regionCensusIsStale(source string, derivedAt time.Time) bool {
	switch source {
	case regionCensusSourcePhase1Snapshot:
		return true
	case regionCensusSourceLiveList:
		return derivedAt.IsZero() || time.Since(derivedAt) > liveRegionCensusStaleAfter
	default:
		return false
	}
}

func (h *Handler) CreateDeployment(w http.ResponseWriter, r *http.Request) {
	// Both defaults are set before the decode, which assigns only the fields the body has: a body that leaves one out
	// gets true, an explicit false wins (#1968). EnableSharedPostgres is the shared model of ADR-0010 (#3370); false
	// builds a dedicated cluster per application.
	req := provisioner.Request{MarketplaceEnabled: true, EnableSharedPostgres: true}
	// The body is decoded twice: Request leaves out the registrar key and the
	// registry tokens (json:"-"), which a caller may bring himself.
	var body bytes.Buffer
	if err := json.NewDecoder(io.TeeReader(r.Body, &body)).Decode(&req); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var brought parentadmission.Brought
	if err := json.NewDecoder(&body).Decode(&brought); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	brought.Stamp(&req)

	// #748: orgEmail must equal the email of the session; the body is never trusted for it, else a deployment is listed
	// to a stranger and hidden from its creator. The header stands in for the claims where no middleware ran (tests);
	// without either (no auth wired) the check is skipped and OwnerEmail stays empty.
	claims := auth.ClaimsFromContext(r.Context())
	sessionEmail := ""
	if claims != nil {
		sessionEmail = strings.TrimSpace(claims.Email)
	} else {
		sessionEmail = strings.TrimSpace(r.Header.Get("X-User-Email"))
	}
	if sessionEmail != "" {
		if !strings.EqualFold(strings.TrimSpace(req.OrgEmail), sessionEmail) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "orgEmail must match the authenticated session's email",
			})
			return
		}
	}

	// Resolve the provider once, before any server-side stamp: the top-level
	// field, else the one every regions[] entry names (the wizard's shape).
	req.Provider = provisioner.ResolveProvider(&req)
	// The operator's IAM access key, secret key, project id and region are
	// server-only keys of the credentials map: a body map that names one of
	// them is refused here, and the operator's credential files of the
	// provider fill them below, with every other key the body left empty
	// (cloud-credential.<provider>.<key> of flag --cloud-credentials-dir,
	// mounted from OpenBao: CLD-106). So no body can set them or choose the
	// region, and with it the endpoints, the operator's keys are used against.
	// No file = Validate() refuses; a file that cannot be read refuses here.
	if fe := provisioner.RefuseServerOnlyCredentials(&req); fe != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-field", "field": fe.Field, "message": fe.Message})
		return
	}
	// From here on the parent fills what the body left empty from its own
	// credentials: for a sovereign-admin only (package parentadmission).
	if !admitParentCredentials(h, w, r, &req) {
		return
	}

	// Inject Dynadot credentials when the customer chose a pool domain so the
	// OpenTofu module can write DNS records via the dynadot variables.
	// Credentials come from environment variables mounted from the
	// dynadot-api-credentials K8s secret in the openova-system namespace.
	// Key and secret are one pair: a body with only one of them brings none.
	if req.SovereignDomainMode == "pool" && (req.DynadotAPIKey == "" || req.DynadotAPISecret == "") {
		req.DynadotAPIKey = h.dynadotAPIKey
		req.DynadotAPISecret = h.dynadotAPISecret
	}

	// Stamp the GHCR pull token from CATALYST_GHCR_PULL_TOKEN onto the
	// Request BEFORE Validate() so a missing-secret misconfiguration
	// surfaces here as 400 with a clear pointer to docs/SECRET-ROTATION.md
	// rather than 5 minutes into the runProvisioning goroutine. The
	// provisioner.New() inside runProvisioning re-stamps the same env
	// var as a defense-in-depth: if the env was missing here but the
	// Pod was rolled in between, the late stamp picks it up.
	//
	// Request.GHCRPullToken is `json:"-"`; a token the caller brought came
	// through parentadmission.Brought and is kept.
	if tok := os.Getenv("CATALYST_GHCR_PULL_TOKEN"); tok != "" && req.GHCRPullToken == "" {
		req.GHCRPullToken = tok
	}
	// Same fail-fast pattern for the Harbor proxy-cache robot token
	// (issue #557). Empty token here = Validate() rejects the deployment
	// at /api/v1/deployments POST, which is the right time to surface
	// the missing CATALYST_HARBOR_ROBOT_TOKEN env var on the catalyst-
	// api Pod. Falling through to docker.io is forbidden architecturally;
	// the alternative is 5+ min of `tofu apply` followed by a stuck CP
	// at Init:0/6 (caught live during otech24).
	if tok := os.Getenv("CATALYST_HARBOR_ROBOT_TOKEN"); tok != "" && req.HarborRobotToken == "" {
		req.HarborRobotToken = tok
	}

	operator, err := provisioner.OperatorCredentials(req.Provider)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "operator-credentials-unreadable", "message": err.Error()})
		return
	}
	operatorFilled := false // SOV-430: the child lives in the parent's account
	for key, value := range operator {
		if strings.TrimSpace(req.Credential(key)) == "" {
			req.SetCredential(key, value)
			operatorFilled = true // the files hold no blank value
		}
	}
	fillObjectStorageFromAccountKeys(&req)

	// Before the bucket's name, which ends with a part of the id: bucket names are global at a cloud, and two creates
	// of one FQDN would else collide.
	id := newID()

	// The bucket's name is plumbing, never a field of the wizard: catalyst-<fqdn with dashes>-<8 hex of the id> (#371,
	// Fix #111). Validate() checks it against the S3 naming rules.
	if strings.TrimSpace(req.ObjectStorageBucket) == "" && strings.TrimSpace(req.SovereignFQDN) != "" {
		// Resolve via the providers.CloudProvider seam so a non-Hetzner
		// deployment dispatches to its own ObjectStorageNamer impl
		// (Huawei's bucket-prefix on OBS follows the same `catalyst-
		// <fqdn-dashed>-<id-prefix>` shape but the namer lives in
		// providers/huawei). Wave 4 (#2140) wires this off req.Provider
		// so a POST with provider=huawei lands on the Huawei adapter's
		// BucketNameForDeployment. The provider is the body's, else the one
		// its regions name; a request that names none gets no name here and
		// admission refuses it with 400 `provider` below.
		providerName := provisioner.ResolveProvider(&req)
		if cp, perr := providers.Get(providerName); perr == nil {
			if namer, ok := cp.(providers.ObjectStorageNamer); ok {
				req.ObjectStorageBucket = namer.BucketNameForDeployment(req.SovereignFQDN, id)
			}
		}
	}

	// #4706 (founder 2026-07-03: "the fundamental requirement of 2 region
	// mimicking agreement") — the BCP agreement default is MULTI-REGION.
	// A POST with <2 regions and no explicit bcpTopology is rejected at
	// ADMISSION: a single-region prov must be a DELIBERATE act (the payload
	// says bcpTopology="single-region" in so many words — the
	// quota-constrained validation shape). This floor deliberately lives
	// HERE and not in Request.Validate(): Validate doubles as the store's
	// legacy-record rehydration/migration path, where pre-floor
	// single-region records must keep loading.
	if strings.TrimSpace(req.BcpTopology) == "" && len(req.Regions) < 2 {
		http.Error(w,
			fmt.Sprintf("deployment has %d region(s) and no explicit bcpTopology — the BCP agreement default is multi-region (>=2 regions, Pillar 2). Add a second region, or set bcpTopology=%q explicitly for a deliberate single-region validation prov",
				len(req.Regions), provisioner.BcpTopologySingleRegion),
			http.StatusBadRequest)
		return
	}

	if status, err := provisioner.AdmitRequest(&req); err != nil {
		var fe *providers.FieldError
		if errors.As(err, &fe) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-field", "field": fe.Field, "message": fe.Message})
			return
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	// Pre-fire resource preflight gate (#3889). The provisioning
	// goroutine runs INSIDE this mothership catalyst-api process; firing
	// a fresh prov into a disk- or memory-starved mothership node is the
	// "take off with the tank empty" mistake that cascaded a test Sovereign
	// (DiskPressure → pod evictions → dead pdm ghcr token → un-persisted
	// deployment record → orphaned Huawei infra). REFUSE the create with
	// an actionable error instead of starting a prov that dies mid-flight.
	// Fail-open: when the in-cluster client is unavailable (CI / dev) the
	// gate allows the create, matching every other sovereignDeps path.
	if err := h.checkResourcePreflight(r.Context()); err != nil {
		h.log.Warn("deployment create refused by resource preflight", "id", id, "reason", err.Error())
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "mothership-resource-pressure",
			"detail": err.Error(),
		})
		return
	}

	// Mint the cloud-init kubeconfig postback bearer token (issue
	// #183, Option D) BEFORE kicking off the provisioner so
	// writeTfvars renders the plaintext into the Sovereign's
	// cloud-init. The plaintext lives on the provisioner.Request
	// only — never on the Deployment struct, never in the on-disk
	// JSON record. The hash is what we persist; constant-time
	// compared on PUT to verify the inbound bearer.
	bearerToken, bearerHash, err := deploymentbearer.New()
	if err != nil {
		// crypto/rand failure is exceptional — the standard library
		// only fails this when the OS RNG is unavailable. Surface as
		// 500 so the wizard sees a coherent failure instead of a
		// silent crash.
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "bearer-token-generation-failed",
			"detail": err.Error(),
		})
		return
	}
	req.DeploymentID = id
	req.KubeconfigBearerToken = bearerToken

	// Stamp the Catalyst-Zero handover-JWT public JWK so cloud-init can
	// write it to /var/lib/catalyst/handover-jwt-public.jwk on the new
	// Sovereign (issue #605, Phase-8b). When the signer is unavailable
	// (CATALYST_HANDOVER_KEY_PATH unset) we leave the field empty — the
	// OpenTofu module's variables.tf default ("") preserves backwards
	// compatibility, the file gets written empty, and the handover flow
	// is simply not yet wired on that Sovereign.
	if h.handoverSigner != nil {
		if jwk, jerr := h.handoverSigner.PublicJWK(); jerr == nil {
			req.HandoverJWTPublicKey = string(jwk)
		} else {
			h.log.Warn("handover signer present but PublicJWK failed; provisioning without JWK on new Sovereign", "err", jerr)
		}
	}

	// The owner is the email of the session, never the body's (#689, #748). Empty = created without the auth middleware:
	// the ownership check reads that as a record of an old release.
	ownerEmail := sessionEmail

	ownDoc, readErr := provisioner.ReadForCreate(r.Context())
	orgPoolMu.Lock() // SOV-330: held from the check below to the Store of the deployment
	defer orgPoolMu.Unlock()
	decided, refusal := provisioner.DecideCreate(req, ownDoc, readErr, holdersBeside(h, ""), canonicalOrgPoolDomains)
	if refusal != nil { // SOV-330, SOV-810: refused before anything is reserved, both decisions made from the one read above
		writeJSON(w, refusal.Status, map[string]string{"error": refusal.Error, "detail": refusal.Detail})
		return
	}

	if refused := cloudkeyuse.AtCreate(&req, keyHolders(h), provisioner.OperatorCredentials, func(owner string) bool {
		return callerIsSovereignAdmin(r) || sessionEmail != "" && strings.EqualFold(owner, sessionEmail)
	}); refused != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": refused.Error, "detail": refused.Detail})
		return
	}

	dep := &Deployment{
		ID:                   id,
		Status:               "provisioning",
		Request:              provisioner.ForNewDeployment(req),
		StartedAt:            time.Now(),
		eventsCh:             make(chan provisioner.Event, 256),
		done:                 make(chan struct{}),
		kubeconfigBearerHash: bearerHash,
		OwnerEmail:           ownerEmail,
		custody:              store.Custody{CloudAccount: lifecycle.CloudAccount(operatorFilled)}, // SOV-430: written once
	}
	dep.retries.Start()

	// Reserve the pool subdomain via PDM BEFORE we kick off `tofu apply`.
	// PDM holds the name with a TTL — if `tofu apply` fails or this catalyst-
	// api Pod crashes, the TTL expires and the name is freed automatically.
	// On the success path the runProvisioning goroutine calls /commit with
	// the LB IP, which flips the reservation to ACTIVE and writes the
	// Dynadot DNS records.
	//
	// For BYO deployments (the customer owns the DNS zone) we skip PDM
	// entirely — the customer points their own CNAME at the LB IP shown
	// on the success screen.
	if req.SovereignDomainMode == "pool" && pdm.IsManagedDomain(req.SovereignPoolDomain) {
		if h.pdm == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "pool-domain-manager client is not configured (POOL_DOMAIN_MANAGER_URL)",
			})
			return
		}
		reserveCtx, reserveCancel := context.WithTimeout(r.Context(), 10*time.Second)
		reservation, reserveErr := h.pdm.Reserve(reserveCtx, req.SovereignPoolDomain, req.SovereignSubdomain, "catalyst-api/deployment-"+id)
		reserveCancel()
		if reserveErr != nil {
			if errors.Is(reserveErr, pdm.ErrConflict) {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error":  "subdomain-conflict",
					"detail": "this subdomain has been reserved or activated for the chosen pool — pick a different name",
				})
				return
			}
			h.log.Error("pdm reserve failed", "id", id, "err", reserveErr)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "pdm-unavailable",
				"detail": "pool-domain-manager is temporarily unreachable: " + reserveErr.Error(),
			})
			return
		}
		dep.pdmReservationToken = reservation.ReservationToken
		dep.pdmPoolDomain = reservation.PoolDomain
		dep.pdmSubdomain = reservation.Subdomain
	}

	dep.Request.ZoneDelegation = decided.ZoneDelegation                             // SOV-310: decided once, kept by every retry
	dep.Request.OrgNames, dep.Request.MailMode = decided.OrgNames, decided.MailMode // SOV-330, ADR-0044: decided once with the zone (a central one with its served set), kept by every retry
	h.deployments.Store(id, dep)

	// Persist the freshly-created deployment row before kicking off
	// the goroutine. If the catalyst-api Pod is killed in the gap
	// between Store and the first emit, the next Pod's restoreFromStore
	// rehydrates it as "failed: catalyst-api restarted during
	// provisioning" so the wizard's FailureCard renders. Without this
	// initial Save, the row wouldn't exist on disk yet and the wizard
	// would see a 404.
	h.persistDeployment(dep)

	// Capture status before launching the goroutine — runProvisioning races
	// with this read otherwise (the goroutine takes dep.mu before mutating
	// Status, but the response writer here reads it without the lock).
	initialStatus := dep.Status
	h.Provisioning.Go(func() { h.runProvisioning(dep, ownDoc) })

	writeJSON(w, http.StatusCreated, map[string]string{
		"id":        id,
		"status":    initialStatus,
		"streamURL": fmt.Sprintf("/api/v1/deployments/%s/logs", id),
	})
}

// ListDeployments returns the slim state of every deployment owned by the
// authenticated session, optionally filtered by ?owner=<email> (issue #747).
//
// Why a list endpoint:
//
//	The wizard's index route (/sovereign/wizard, /sovereign/) needs to
//	know whether the signed-in operator already has an in-flight
//	deployment so it can auto-redirect to /sovereign/provision/<id>
//	instead of presenting Step 1 of an empty wizard. Without this
//	redirect, an operator who refreshes the tab during a 15-minute
//	provisioning run loses the progress page and lands on the org
//	form — which is the exact bug the founder hit live with otech90
//	on 2026-05-04.
//
// Filtering rules:
//
//  1. ?owner=<email> — restrict to deployments whose OwnerEmail
//     matches (case-insensitive).
//  2. When auth.RequireSession is wired, X-User-Email is always set
//     and we ALSO restrict to that session's email regardless of
//     the ?owner= value, so an operator can't list someone else's
//     deployments by passing a different ?owner=. The server-side
//     check is the security boundary; ?owner= is effectively a
//     hint that mirrors the session.
//  3. When the middleware is bypassed (CI / tests / catalyst-api
//     running without CATALYST_KC_ADDR), the ?owner= filter is the
//     only filter and an empty ?owner= returns every deployment —
//     same passthrough policy as checkOwnership() to keep existing
//     tests working unchanged.
//  4. Issue #4683 — a session that holds the catalyst-owner realm
//     role (or the flattened tier=owner claim) is a sovereign-admin
//     with FLEET-WIDE visibility: the session-email boundary of
//     rule 2 does not apply. Owner-scoping is a marketplace-CUSTOMER
//     concern; the operator console must show every deployment
//     (including legacy rows with empty OwnerEmail) or the page
//     renders empty the moment a prov was fired under a different
//     operator identity — caught live on a test Sovereign (the mothership console
//     /sovereign/deployments rendered empty for the operator). For
//     such a session ?owner= becomes a genuine filter over ANY
//     owner instead of a self-assertion.
//
// Adopted deployments (AdoptedAt != nil) are EXCLUDED from the list —
// post-handover the customer's Sovereign is operationally self-
// sufficient and the Catalyst-Zero record is a minimum-retention
// breadcrumb, not an active session. The wizard-redirect logic only
// cares about live or recently-failed deployments.
//
// The response is a slim shape (id, status, sovereignFQDN, region,
// startedAt, finishedAt, ownerEmail, adoptedAt, error) so a tab full
// of deployments stays cheap to render — the full event buffer is
// fetched per-deployment via /deployments/{id}/events when the
// operator opens the progress page.
func (h *Handler) ListDeployments(w http.ResponseWriter, r *http.Request) {
	ownerFilter := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("owner")))
	// Issue #748 — read the canonical session identity from the context
	// claims first (auth.RequireSession injects them), falling back to
	// X-User-Email so existing tests that build a Handler{} directly
	// continue to exercise the session-bound filter without rewiring.
	claims := auth.ClaimsFromContext(r.Context())
	sessionEmail := ""
	if claims != nil {
		sessionEmail = strings.TrimSpace(strings.ToLower(claims.Email))
	}
	if sessionEmail == "" {
		sessionEmail = strings.TrimSpace(strings.ToLower(r.Header.Get("X-User-Email")))
	}

	// Issue #4683 — sovereign-admin fleet visibility. A catalyst-owner
	// session is not owner-scoped: rule 4 of the filtering table above.
	fleetVisible := deploymentsListFleetVisible(claims)

	// Issue #748 — when a session is present AND a ?owner= query param
	// is also supplied AND ?owner != session.email, return an empty list
	// rather than silently collapsing to session-only rows. Returning
	// rows for a query that asked for a different identity is the kind
	// of subtle UX bug that hides the security boundary; "200 + empty"
	// makes the boundary explicit without leaking existence (we don't
	// emit 403 — the response shape MUST NOT differentiate "exists but
	// not yours" from "doesn't exist", same posture as the issue #689
	// 404-not-403 rule on /deployments/{id}). Does not apply to a
	// fleet-visible session (#4683) — there ?owner= is a real filter.
	if !fleetVisible && sessionEmail != "" && ownerFilter != "" && ownerFilter != sessionEmail {
		writeJSON(w, http.StatusOK, map[string]any{
			"deployments": []any{},
		})
		return
	}

	// Effective owner filter — when the session is set (production behind
	// RequireSession), it always defines the boundary so the ?owner=
	// query is at most a redundant assertion. In tests / CI without the
	// middleware, fall back to whatever the caller passed. A fleet-
	// visible session (#4683) has no session boundary: the ?owner=
	// query alone decides (empty ?owner= → every deployment).
	effectiveOwner := sessionEmail
	if fleetVisible || effectiveOwner == "" {
		effectiveOwner = ownerFilter
	}

	type listEntry struct {
		ID            string  `json:"id"`
		Status        string  `json:"status"`
		SovereignFQDN string  `json:"sovereignFQDN,omitempty"`
		Region        string  `json:"region,omitempty"`
		StartedAt     string  `json:"startedAt,omitempty"`
		FinishedAt    string  `json:"finishedAt,omitempty"`
		OwnerEmail    string  `json:"ownerEmail,omitempty"`
		AdoptedAt     *string `json:"adoptedAt,omitempty"`
		Error         string  `json:"error,omitempty"`
		// SecondaryDegraded (#3611) — surface-only flag so the
		// deployments list can badge a "ready" multi-region prov whose
		// secondary region is significantly behind the primary, instead
		// of a flat green pill. Omitted (false) for single-region and
		// fully-converged provs. The per-region HR breakdown lives on the
		// GET /deployments/{id} response (Result.Regions); the list keeps
		// just the roll-up to stay lightweight.
		SecondaryDegraded bool `json:"secondaryDegraded,omitempty"`
	}

	out := make([]listEntry, 0)
	h.deployments.Range(func(_, val any) bool {
		dep, ok := val.(*Deployment)
		if !ok || dep == nil {
			return true
		}
		dep.mu.Lock()
		entry := listEntry{
			ID:            dep.ID,
			Status:        dep.Status,
			SovereignFQDN: dep.Request.SovereignFQDN,
			Region:        dep.Request.Region,
			OwnerEmail:    dep.OwnerEmail,
			Error:         dep.Error,
		}
		// #3611 — roll-up the per-region census so the list can badge a
		// degraded secondary on a "ready" deployment. Same live-or-
		// persisted source as State(); surface-only.
		_, entry.SecondaryDegraded, _, _ = dep.regionHealthForStateLocked()
		if !dep.StartedAt.IsZero() {
			entry.StartedAt = dep.StartedAt.UTC().Format(time.RFC3339)
		}
		if !dep.FinishedAt.IsZero() {
			entry.FinishedAt = dep.FinishedAt.UTC().Format(time.RFC3339)
		}
		if dep.AdoptedAt != nil {
			s := dep.AdoptedAt.UTC().Format(time.RFC3339)
			entry.AdoptedAt = &s
		}
		owner := strings.TrimSpace(strings.ToLower(dep.OwnerEmail))
		dep.mu.Unlock()

		// #5600 — keep the roll-up honest without paying for it inline.
		// GET /deployments Ranges the whole fleet, so a SYNCHRONOUS live
		// re-derivation here would multiply the per-deployment budget by
		// the fleet size; the kick is TTL-gated and fire-and-forget, and
		// the next list poll serves the refreshed number. GET
		// /deployments/{id} — the single surface the readiness pill reads
		// — refreshes synchronously instead.
		h.kickLiveRegionCensusRefresh(dep)

		// Owner filter — when an effective owner is set, only emit
		// deployments whose OwnerEmail matches case-insensitively.
		// Legacy records with empty OwnerEmail are treated the same way
		// checkOwnership treats them on per-id reads: passthrough when
		// the request has no session, but skipped when the session does
		// not match (so a signed-in operator does not see legacy rows
		// owned by someone else).
		if effectiveOwner != "" {
			if owner == "" {
				// Legacy record — only include it when the caller has
				// no session AND no ?owner= filter, which collapses to
				// "no effective owner". Since effectiveOwner != "" here,
				// we skip the legacy row.
				return true
			}
			if owner != effectiveOwner {
				return true
			}
		}

		// Skip adopted deployments — the customer's Sovereign owns
		// these post-handover, so the wizard redirect should not pull
		// the operator back into the Catalyst-Zero shell.
		if entry.AdoptedAt != nil {
			return true
		}

		out = append(out, entry)
		return true
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"deployments": out,
	})
}

// deploymentsListFleetVisible reports whether the authenticated session
// may list EVERY deployment regardless of OwnerEmail (issue #4683).
//
// True for the sovereign-admin/operator tier only: the catalyst-owner
// realm role (canonical, stamped by Keycloak realm config or the G97
// operator enrichment in auth.RequireSession) OR the flattened
// tier=owner claim. Both signals project the SAME owner tier — the
// dual check absorbs the documented session-shape drift where some
// mint paths carry only one of the two (hw86 2026-06-01: OIDC session
// with empty realm_access.roles; PIN sessions carry tier only).
//
// An Org-scoped customer session (tier=org-admin, #4110) is NEVER
// fleet-visible — checked first so realm-config drift that leaks a
// privileged role onto a customer token cannot widen their view.
//
// nil claims (middleware bypassed: CI / tests / catalyst-api without
// CATALYST_KC_ADDR) → false, preserving the legacy ?owner= passthrough
// semantics unchanged.
func deploymentsListFleetVisible(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(claims.Tier), orgScopedTier) {
		return false
	}
	if claims.HasRealmRole("catalyst-owner") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(claims.Tier), "owner")
}

// GetDeployment returns the current state of a deployment for polling.
func (h *Handler) GetDeployment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	val, ok := h.deployments.Load(id)
	var dep *Deployment
	if ok {
		dep = val.(*Deployment)
	} else if dep = h.chrootEnsureDeployment(id); dep == nil {
		// Match StreamLogs (deployments.go:1247-1254) — on the Sovereign
		// chroot the in-memory store is empty across catalyst-api Pod
		// restarts; chrootEnsureDeployment synthesises from SOVEREIGN_FQDN
		// env + the populated Result/Request fields (PR #1567, D22).
		// Without this fallback the Settings page renders 404 on every
		// post-restart load until some OTHER handler (StreamLogs, jobs
		// list, etc.) primes the store via its own synth call.
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	// Issue #689 — another owner gets 404 (not 403) for a child's record on a
	// parent. A Sovereign's own record every signed-in viewer reads (CTL-613).
	if !readableHere(h, w, r, dep) {
		return
	}
	// #5600 — re-derive the per-region HelmRelease census from LIVE cluster
	// state before serving it. Result.Regions is written exactly once, by
	// markPhase1Done, and never refreshed: post-cutover it describes a cluster
	// that no longer exists, which is how one Sovereign advertised "Degraded /
	// region-b 57/65" while the live secondary had 67 HRs and ZERO
	// un-suspended non-Ready ones. TTL-gated (liveRegionCensusTTL) and
	// budget-bounded, so at most one poll per window pays for it and an
	// unreachable cluster degrades to the labelled fallback instead of
	// hanging the response.
	h.refreshLiveRegionCensusIfStale(r.Context(), dep)
	state := dep.State()
	// #3925 surface D — enrich with `operationInProgress` so the
	// Convergence-Monitor top-bar chip can render OPERATION-IN-PROGRESS
	// distinctly from initial CONVERGING. Computed off the jobs store
	// (cutover / DR-switchover group non-terminal), which lives on the
	// Handler — so it's injected here rather than inside Deployment.State().
	state["operationInProgress"] = h.operationInProgress(dep.ID)
	// D0 (handover-redirect) — this read is the one place that hands out a
	// hand-over link, minted for this read and for the owner only. Without a
	// link the field is absent, and the page says so instead of sending the
	// owner to a refusal.
	if link, ok := h.mintHandoverLink(r, dep); ok {
		state["handoverURL"] = link.URL
		w.Header().Set("Cache-Control", "no-store")
	}
	writeJSON(w, http.StatusOK, state)
}

// mintHandoverLink signs a hand-over link when the caller is the owner of a
// ready deployment whose hand-over has fired. checkOwnership is not enough: it
// says who may read the record. ok is false when no link can be had.
func (h *Handler) mintHandoverLink(r *http.Request, dep *Deployment) (link handoverlink.Link, ok bool) {
	dep.mu.Lock()
	ready := dep.Result != nil && dep.Result.HandoverFiredAt != nil && dep.Status == "ready"
	fqdn, owner := dep.Request.SovereignFQDN, dep.OwnerEmail
	dep.mu.Unlock()
	if !ready || h.handoverSigner == nil || !handoverlink.Entitled(auth.ClaimsFromContext(r.Context()), owner, fqdn, os.Getenv("SOVEREIGN_FQDN")) {
		return link, false
	}
	link, err := handoverlink.Mint(h.handoverSigner, fqdn, dep.ID, owner)
	if err != nil {
		h.log.Warn("handover link: mint failed; none served", "id", dep.ID, "err", err)
	}
	return link, err == nil
}

func (h *Handler) StreamLogs(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// chroot fallback: empty until deployment record settles.
	// On the chroot (SOVEREIGN_FQDN env set), the cutover does NOT
	// import the mother's deployment record into the chroot's
	// in-memory map. The first dashboard load after handover races
	// the synthesis path so without this fallback the wizard's SSE
	// reconnect loop sees a transient 404 (TC-229).
	// chrootEnsureDeployment synthesises a record with pre-closed
	// channels, so the "completed deployment, replay buffer + emit
	// done" branch fires below — empty buffer + done frame is the
	// right shape for a freshly-handed-over Sovereign. Once the
	// chroot lazy-seed populates jobs/events the next reconnect
	// returns the real history. On the mother (no SOVEREIGN_FQDN)
	// chrootEnsureDeployment returns nil and the legacy 404 stands.
	val, ok := h.deployments.Load(id)
	var dep *Deployment
	if ok {
		dep = val.(*Deployment)
	} else if dep = h.chrootEnsureDeployment(id); dep == nil {
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	// Issue #689 — this MUST happen before the SSE headers: once the response
	// is in text/event-stream mode the helper's JSON 404 path can't fire.
	if !readableHere(h, w, r, dep) {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Replay-on-connect: emit every event already in the durable buffer
	// before tailing the live channel. This is what makes navigating to
	// `/sovereign/provision/<completed-id>` render the full history instead
	// of an empty shell — a browser that connects after `event: done`
	// arrived at an already-closed channel previously got nothing.
	for _, ev := range dep.snapshotEvents() {
		writeSSEEvent(w, ev)
	}
	flusher.Flush()

	// If the deployment is already complete, the live channel is closed and
	// the buffer above is the authoritative history. Emit `event: done`
	// with the terminal state and return — the browser won't try to
	// reconnect because the EventSource handler closes on `done`.
	if dep.isDone() {
		fmt.Fprintf(w, "event: done\ndata: %s\n\n", mustJSON(dep.State()))
		flusher.Flush()
		return
	}

	// In-flight: tail the live channel. Any event arriving here also got
	// recorded into the buffer (recordEvent is the single emit path), so
	// the next reconnect after a flake will replay the same history plus
	// whatever arrived in between.
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-dep.eventsCh:
			if !open {
				fmt.Fprintf(w, "event: done\ndata: %s\n\n", mustJSON(dep.State()))
				flusher.Flush()
				return
			}
			// Minted now, not at fire time: the event may have waited.
			if ev.Phase == PhaseHandoverReady {
				if link, ok := h.mintHandoverLink(r, dep); ok {
					ev.Message = handoverlink.LivePayload(ev.Time, link)
				}
			}
			writeSSEEvent(w, ev)
			flusher.Flush()
		}
	}
}

// PhaseHandoverReady — Phase value set on a synthesized provisioner.Event
// when catalyst-api auto-fires the handover JWT mint after the Phase-1
// watch terminates with OutcomeReady (issues #764 + #768). The event is part
// of the durable history, so its Message carries the fact only:
// `{"handoverFiredAt": "..."}` (RFC 3339).
//
// StreamLogs renders this Event as a typed SSE event:
//
//	event: handover-ready
//	data: {"handoverFiredAt": "..."}
//
// To a page that is open while the hand-over fires, the live tail adds
// `handoverURL` and `expiresAt`, minted when the event is written to that page
// (handoverlink.LivePayload). A replay never carries them.
//
// The wizard's useDeploymentEvents hook listens via
// EventSource.addEventListener('handover-ready', ...) so the typed
// channel is independent of the default `message` event reducer.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 the URL is built from the
// Sovereign FQDN persisted on the deployment record + the JWT minted
// by handoverjwt.Signer.MintToken — no hardcoded host.
const PhaseHandoverReady = "handover-ready"

// writeSSEEvent renders a single provisioner.Event onto an SSE stream.
//
// Default rendering is the legacy shape:
//
//	data: <json-of-event>
//
// (no `event:` prefix → the browser dispatches it as the default
// `message` event, which the existing reducer consumes).
//
// The single typed-event branch is `Phase == PhaseHandoverReady`,
// which renders:
//
//	event: handover-ready
//	data: <Event.Message verbatim>
//
// Event.Message for the handover-ready event is already a JSON object
// — see Handler.fireHandover in phase1_watch.go. The wizard's
// addEventListener('handover-ready', ...) parses it directly without
// the Event wrapper.
func writeSSEEvent(w http.ResponseWriter, ev provisioner.Event) {
	if ev.Phase == PhaseHandoverReady {
		// The Message field is the canonical JSON payload —
		// emit it verbatim under the typed event channel. No
		// double-wrapping in the Event struct, so the Sovereign UI's
		// addEventListener handler receives the shape documented on
		// PhaseHandoverReady.
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", PhaseHandoverReady, ev.Message)
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(ev))
}

// GetDeploymentEvents returns the buffered event history + state JSON for
// a one-shot snapshot. ProvisionPage calls this on mount to seed the
// `applyEventToContext` reducer before opening the SSE stream — the SSE
// stream's replay-on-connect serves the same purpose, but a stateless GET
// is easier to test and gives the wizard a fast-path that doesn't need to
// hold an SSE socket open. Both paths read the same `eventsBuf`, so they
// agree by construction.
func (h *Handler) GetDeploymentEvents(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// chroot fallback: empty until deployment record settles.
	// On the chroot (SOVEREIGN_FQDN env set), the cutover does NOT
	// import the mother's deployment record. The first dashboard
	// load races the in-memory synthesis path so without this
	// fallback the wizard sees a transient 404 (TC-229) on
	// /api/v1/deployments/<id>/events. Synthesise a minimal record
	// — snapshotEvents() returns an empty slice on the synthetic
	// record so the wizard renders its empty state and reconnects;
	// once Phase-1 watch starts emitting (chroot lazy-seed path),
	// subsequent reads return the populated buffer. On the mother
	// (no SOVEREIGN_FQDN) chrootEnsureDeployment returns nil and
	// the legacy 404 path is preserved.
	val, ok := h.deployments.Load(id)
	var dep *Deployment
	if ok {
		dep = val.(*Deployment)
	} else if dep = h.chrootEnsureDeployment(id); dep == nil {
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	// Issue #689 — ownership check (404 on mismatch — never leak existence).
	if !readableHere(h, w, r, dep) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":  dep.State(),
		"events": dep.snapshotEvents(),
		"done":   dep.isDone(),
	})
}

func (h *Handler) runProvisioning(dep *Deployment, ownDoc *provisioner.OwnDocResult) { // SOV-810: the first run uses the create's one read; the stored record keeps none
	// Pre-seed the 5 Phase-0 lifecycle Job rows ("provisioner" group)
	// BEFORE prov.Provision starts. This guarantees:
	//
	//   1. Deep-links to /jobs/tofu-init|tofu-plan|tofu-apply|
	//      tofu-output|cluster-bootstrap resolve from the very first
	//      wizard render, not just after the corresponding emit.
	//   2. The JobsTable can never "drop" the Phase-0 rows when
	//      bootstrap-kit children land later (they're durable in
	//      jobs.Store, not derived from the live event stream).
	//
	// The bridge initialiser is the same path emitWatchEvent uses;
	// pre-allocating it here means SeedProvisionerJobs fires once per
	// deployment regardless of whether the first emit beats this
	// goroutine.
	if h.jobs != nil {
		dep.mu.Lock()
		if dep.jobsBridge == nil {
			dep.jobsBridge = jobs.NewBridge(h.jobs, dep.ID)
		}
		bridge := dep.jobsBridge
		dep.mu.Unlock()
		// Stamp the deployment's cloud provider so the Phase-0 lifecycle
		// parent group renders "Provision <Provider>" (e.g. "Provision
		// Huawei") instead of a hardcoded Hetzner label (#3895).
		bridge.SetProvider(firstProvider(dep.Request))
		if seedErr := bridge.SeedProvisionerJobs(); seedErr != nil {
			h.log.Warn("jobs bridge: seed Phase-0 lifecycle jobs failed",
				"id", dep.ID, "err", seedErr)
		}
	}

	// Tee — provisioner.Provision writes events into producer; this
	// goroutine records every event in the durable buffer AND forwards
	// it to the live SSE channel. recordEvent is the single emit path,
	// so the buffer and the live stream cannot diverge. The Phase-1
	// watch (when launched) shares the same emit path via
	// h.emitWatchEvent so per-component events flow through identical
	// plumbing.
	producer := make(chan provisioner.Event, 256)
	teeDone := make(chan struct{})
	go func() {
		defer close(teeDone)
		for ev := range producer {
			h.emitWatchEvent(dep, ev)
		}
	}()

	prov := provisioner.New()
	// Wave 5.137 (hw30 #13 fix-forward 2026-05-27): bump Provision
	// timeout 30m→180m. Wave 5.132/5.133 added a 6-attempt × exponential-
	// backoff retry loop for HCS Common.0021 transient failures
	// (provisioner.go:1220). Worst-case backoff envelope alone is
	// 90s+180s+360s+720s+1440s+2880s = ~95 min, plus ~5 min per attempt
	// for plan+apply = ~125 min. The previous 30m ceiling truncated the
	// loop at attempt 4 — hw30 #13 (76864b8cfcd5961a) failed at
	// 2026-05-27T01:12:31Z with "tofu plan (retry): context deadline
	// exceeded" while waiting between attempts 4 and 5, despite the
	// retry mechanism working correctly. 180m gives the loop full room
	// to exhaust (max ~125 min) plus 55 min Phase-1 Helm-watch + safety
	// margin. CATALYST_PHASE1_WATCH_TIMEOUT is independent (120m,
	// runProvisioning path) and has its own ceiling.
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Minute)
	defer cancel()

	result, err := prov.Provision(ctx, dep.Request.WithOwnDoc(ownDoc), producer)
	close(producer)
	<-teeDone

	// G117 #2840 — partial-region materialisation post-condition.
	//
	// A PartialRegionMaterialisationError: `tofu apply` succeeded but fewer
	// regions came up than were declared; its non-nil Result holds what did
	// land. Nothing is destroyed here (the operator may keep the part that
	// works): the status is "partial-failure", with an event, and the PDM
	// commit and the Phase-1 watch are skipped, since the topology that was
	// promised is not there.
	var partialErr *provisioner.PartialRegionMaterialisationError
	isPartialFailure := errors.As(err, &partialErr)
	if isPartialFailure && result == nil && partialErr.Result != nil {
		// Defensive — partialErr.Result is the source of truth even if
		// the provisioner ever changed the (result, err) wire shape.
		result = partialErr.Result
	}

	// Stamp the Phase-0 lifecycle Jobs into terminal state so the
	// JobsTable's Started/Finished/Duration columns populate without
	// waiting for Phase-1 events. Failure stamps the in-flight phase
	// as Failed (with the error captured as a final LogLine);
	// success rolls every phase to Succeeded.
	now := time.Now().UTC()
	if h.jobs != nil && dep.jobsBridge != nil {
		if err != nil {
			if mErr := dep.jobsBridge.MarkProvisionerFailed(err.Error(), now); mErr != nil {
				h.log.Warn("jobs bridge: mark Phase-0 failed",
					"id", dep.ID, "err", mErr)
			}
		} else {
			if mErr := dep.jobsBridge.MarkProvisionerComplete(now); mErr != nil {
				h.log.Warn("jobs bridge: mark Phase-0 complete",
					"id", dep.ID, "err", mErr)
			}
		}
	}

	// Capture Phase-0 outcome under the lock.
	dep.mu.Lock()
	switch {
	case isPartialFailure:
		// G117 #2840 — operator-actionable terminal state. Renders a
		// "partial-failure" pill in the wizard + operator-console
		// deployments table. The detailed missing/materialised
		// breakdown lives on the Result so the BSS console can build a
		// drill-down view.
		dep.FinishedAt = time.Now()
		dep.Status = "partial-failure"
		dep.Error = err.Error()
		dep.Result = result
		h.log.Error("partial-region materialisation — Pillar 2+3 violated, operator action required",
			"id", dep.ID,
			"sovereignFQDN", result.SovereignFQDN,
			"declaredRegions", partialErr.DeclaredRegions,
			"materializedRegions", partialErr.MaterializedRegions,
			"missingRegions", partialErr.MissingRegions,
		)
	case err != nil:
		dep.FinishedAt = time.Now()
		dep.Status = "failed"
		dep.Error = err.Error()
		h.log.Error("provision failed", "id", dep.ID, "err", err)
	default:
		h.log.Info("phase 0 complete; phase 1 watch starting",
			"id", dep.ID,
			"sovereignFQDN", result.SovereignFQDN,
			"controlPlaneIP", result.ControlPlaneIP,
			"loadBalancerIP", result.LoadBalancerIP,
		)
	}
	dep.mu.Unlock()
	// A failed or partial Phase 0 (G117 #2840) releases the reservation,
	// publishes no DNS and starts no watch: with fewer regions than asked the
	// install would fail or silently downgrade, so the operator decides.
	if err == nil && result != nil {
		applyComplete(h, dep, result)
	} else {
		h.persistDeployment(dep)
		h.releasePDMReservation(dep)
	}

	// Final persist (Phase 1 terminal state; a no-op after a Phase 0
	// failure) runs BEFORE done closes: done says this goroutine finished
	// (isDone), so no write may follow it — CI met one after it, 2026-11-20.
	h.persistDeployment(dep)

	// Close the SSE live channel + done signal AFTER both phases
	// have settled. Existing tests that drive runProvisioning's
	// failure-fast path (no real tofu) still hit close because the
	// Phase-0 error skips the watch.
	//
	// Wave 5.135: if a concurrent Wipe handler has taken ownership
	// (Status == "wiping") it has already replaced dep.eventsCh with
	// a fresh channel and is sending events through it from its own
	// goroutines. Closing the (new) channel here races those sends
	// and panics "send on closed channel" inside the huawei wipe
	// callback (wipe.go:442). The Wipe handler closes its own
	// channel at wipe.go:649 on terminal exit; skip the close here.
	// Wave 5.156 (2026-05-27): also skip when Status=="wiped" — wipe.go
	// flips Status from "wiping" → "wiped" at line 643 BEFORE closing
	// the channel at line 661. If runProvisioning's defer fires after
	// the Status flip but before wipe.go's close, the original Wave 5.135
	// guard (which only checked "wiping") let the close through here,
	// then wipe.go's close panicked "close of closed channel".
	// Witnessed on hw33 zero-touch wipe #2 of 3 (2026-05-27T12:41:59Z).
	dep.mu.Lock()
	skipClose := dep.Status == "wiping" || dep.Status == "wiped"
	dep.mu.Unlock()
	if !skipClose {
		// Defense-in-depth: even with the status guard, a third concurrent
		// path could close between the check and the close. Wrap in a
		// func+recover so a double-close doesn't crash the catalyst-api
		// process.
		func() {
			defer func() { _ = recover() }()
			close(dep.eventsCh)
		}()
	}
	func() {
		defer func() { _ = recover() }()
		close(dep.done)
	}()
}

// applyComplete takes over a successful apply, the first one or a retried
// one (#5381): record, DNS, delegation, then the phase-1 watch, which owns
// the step to ready.
func applyComplete(h *Handler, dep *Deployment, result *provisioner.Result) {
	dep.mu.Lock()
	if old := dep.Result; old != nil {
		// The first region may have reported in while the apply still ran.
		if result.KubeconfigPath == "" {
			result.KubeconfigPath = old.KubeconfigPath
		}
		// A watch that ended before this apply judged an incomplete one:
		// a new watch may start. One that still runs reads the new status.
		if old.Phase1FinishedAt != nil && !dep.regionGateActive {
			dep.phase1Started = false
		}
	}
	dep.Status, dep.Error, dep.Result = "phase1-watching", "", result
	dep.mu.Unlock()
	// On disk before the watch starts, so that a restart resumes it.
	h.persistDeployment(dep)
	// A failed end shut the regions out of the cluster cache (#5285), through
	// which they get the network registry; the next rescan registers them again.
	if h.k8sCache != nil {
		h.k8sCache.UnquarantineDeployment(dep.ID)
	}

	// The load balancer's address is all PDM needs, and the wizard's stream is
	// still open to show each attempt. Parent-zone A records of BYO Sovereigns
	// are best-effort; the delegation (SOV-310) runs in the background.
	h.commitPDMWithRetry(dep, result)
	h.upsertSovereignParentZoneRecordsFromResult(context.Background(), dep, result)
	startDelegation(h, dep, result)
	h.runPhase1Watch(dep)
}

// commitPDMWithRetry promotes the deployment's PDM reservation to
// ACTIVE and triggers the per-Sovereign zone write inside PDM. It runs
// while the wizard SSE stream is still open so each attempt + failure
// surfaces as an event; on final exhaustion the human-readable error
// is appended to dep.Error so the wizard FailureCard renders it.
//
// The retry loop is delegated to pdm.Client.CommitWithRetry (5
// attempts, 1s → 16s backoff). Re-Reserve on 404/410/403 is done
// inline so a TTL-expiry — the actual symptom that broke otech41+ —
// recovers automatically and the persisted deployment row is updated
// to the fresh token (so a Pod restart between re-Reserve and
// re-Commit picks up the new token instead of the stale one).
//
// No-op when the deployment isn't using PDM (BYO domain mode, or
// h.pdm == nil in tests).
func (h *Handler) commitPDMWithRetry(dep *Deployment, result *provisioner.Result) {
	if dep.pdmReservationToken == "" || h.pdm == nil {
		return
	}

	// Up to 5 minutes for the full retry window — 5 attempts at
	// 1s/2s/4s/8s/16s backoff plus per-attempt HTTP timeouts (15s
	// each from Client.HTTP) plus a re-Reserve every other attempt
	// in the worst case = ~3 min ceiling, with a safety margin.
	pdmCtx, pdmCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer pdmCancel()

	emitInfo := func(msg string) {
		h.emitWatchEvent(dep, provisioner.Event{
			Time:    time.Now().UTC().Format(time.RFC3339),
			Phase:   "pdm-commit",
			Level:   "info",
			Message: msg,
		})
	}
	emitErr := func(msg string) {
		h.emitWatchEvent(dep, provisioner.Event{
			Time:    time.Now().UTC().Format(time.RFC3339),
			Phase:   "pdm-commit",
			Level:   "error",
			Message: msg,
		})
	}

	emitInfo(fmt.Sprintf("Publishing DNS records for %s via pool-domain-manager (LB %s)…",
		result.SovereignFQDN, result.LoadBalancerIP))

	commitErr := h.pdm.CommitWithRetry(
		pdmCtx,
		dep.pdmPoolDomain,
		pdm.CommitInput{
			Subdomain:             dep.pdmSubdomain,
			ReservationToken:      dep.pdmReservationToken,
			SovereignFQDN:         result.SovereignFQDN,
			LoadBalancerIP:        result.LoadBalancerIP,
			ConsoleLoadBalancerIP: result.ConsoleLoadBalancerIP, // #4053 — isolated console LB (empty-safe)
		},
		func(ctx context.Context) (*pdm.Reservation, error) {
			emitInfo(fmt.Sprintf("PDM reservation expired during Phase 0 — re-Reserving %s.%s",
				dep.pdmSubdomain, dep.pdmPoolDomain))
			return h.pdm.Reserve(ctx, dep.pdmPoolDomain, dep.pdmSubdomain, "catalyst-api/deployment-"+dep.ID)
		},
		func(newToken string) {
			// Token rotated — persist the new token onto the row so a
			// Pod restart between this re-Reserve and the next
			// Commit attempt doesn't lose it.
			dep.mu.Lock()
			dep.pdmReservationToken = newToken
			dep.mu.Unlock()
			h.persistDeployment(dep)
		},
		pdm.CommitRetryConfig{}, // production defaults
	)
	if commitErr != nil {
		// Final exhaustion — surface to the wizard. The Sovereign is
		// live (cluster, LB, kubeconfig all good) but DNS is stale,
		// so we annotate dep.Error rather than flipping Status to
		// failed (which would imply the cluster itself is broken).
		// The wizard's FailureCard checks dep.Error before rendering
		// "ready" so the operator sees this regardless.
		h.log.Error("pdm commit failed after retry; sovereign is live but DNS records are stale — operator action required",
			"id", dep.ID,
			"poolDomain", dep.pdmPoolDomain,
			"subdomain", dep.pdmSubdomain,
			"err", commitErr,
		)
		emitErr(fmt.Sprintf("DNS publish FAILED after retry: %v. The Sovereign cluster is live (LB %s) but %s will not resolve until an operator runs PDM /commit manually or re-runs the deployment.",
			commitErr, result.LoadBalancerIP, result.SovereignFQDN))
		dep.mu.Lock()
		errMsg := fmt.Sprintf("DNS commit failed: %v — sovereign cluster is live but %s does not resolve. Re-run `curl -X POST $POOL_DOMAIN_MANAGER_URL/api/v1/pool/%s/commit` with a fresh reservation, or re-trigger the deployment.",
			commitErr, result.SovereignFQDN, dep.pdmPoolDomain)
		if dep.Error == "" {
			dep.Error = errMsg
		} else {
			dep.Error = dep.Error + " | " + errMsg
		}
		dep.mu.Unlock()
		h.persistDeployment(dep)
		return
	}

	h.log.Info("pdm commit complete",
		"id", dep.ID,
		"poolDomain", dep.pdmPoolDomain,
		"subdomain", dep.pdmSubdomain,
		"loadBalancerIP", result.LoadBalancerIP,
	)
	emitInfo(fmt.Sprintf("DNS published — %s now resolves to %s.",
		result.SovereignFQDN, result.LoadBalancerIP))
}

// releasePDMReservation releases the PDM reservation on Phase-0
// failure so the reservation TTL doesn't have to expire to free the
// name. Best-effort: a release failure logs a warning but does not
// block the failure-cleanup path. ErrNotFound is silently ignored
// because the row may have been swept already.
func (h *Handler) releasePDMReservation(dep *Deployment) {
	if dep.pdmReservationToken == "" || h.pdm == nil {
		return
	}
	// Refs #3728 — ReleaseWithRetry so a transient PDM failure on the
	// Phase-0-failure cleanup doesn't strand the reservation until its TTL.
	// (A reserved row WOULD expire on its 10m TTL, but if it was already
	// committed to `active` before the failure, only an explicit release
	// frees it — retrying closes that window.)
	pdmCtx, pdmCancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer pdmCancel()
	releaseErr := h.pdm.ReleaseWithRetry(pdmCtx, dep.pdmPoolDomain, dep.pdmSubdomain, pdm.CommitRetryConfig{})
	if releaseErr != nil && !errors.Is(releaseErr, pdm.ErrNotFound) {
		h.log.Error("pdm release failed; reservation will expire on TTL",
			"id", dep.ID,
			"poolDomain", dep.pdmPoolDomain,
			"subdomain", dep.pdmSubdomain,
			"err", releaseErr,
		)
	}
}

// emitWatchEvent — single emit path for Phase 0 + Phase 1 events.
// Records into the durable buffer (which persists every event to
// disk) and forwards onto the live SSE channel. Non-blocking send to
// eventsCh: if no consumer is attached, the buffer (256) absorbs the
// burst; once full we drop on the LIVE side only — the durable
// buffer still has the event so the next /events poll or SSE
// reconnect replays it.
//
// The same call also forwards Phase-1 component events to the per-
// deployment jobs.Bridge, which materialises Jobs / Executions / LogLines
// of /api/v1/deployments/{id}/jobs (issue #205). A bridge write that
// fails is logged at warn and does not stop the SSE feed.
func (h *Handler) emitWatchEvent(dep *Deployment, ev provisioner.Event) {
	recorded := h.recordEventAndPersist(dep, ev)

	// resumePhase1Watch closes dep.eventsCh under dep.mu: holding it here
	// orders the send against that close, and the `done` check prevents a
	// send on the closed channel.
	dep.mu.Lock()
	closed := false
	select {
	case <-dep.done:
		closed = true
	default:
	}
	if !closed {
		select {
		case dep.eventsCh <- recorded:
		default:
		}
	}
	bridge := dep.jobsBridge
	if h.jobs != nil && bridge == nil {
		bridge = jobs.NewBridge(h.jobs, dep.ID)
		dep.jobsBridge = bridge
	}
	provider := firstProvider(dep.Request)
	dep.mu.Unlock()
	// Stamp the provider on the bridge so a lifecycle event that lazily
	// materialises the Phase-0 group still labels it "Provision
	// <Provider>" rather than the Hetzner default (#3895).
	if bridge != nil {
		bridge.SetProvider(provider)
	}

	// Forward Phase-1 component events to the jobs bridge. Phase-0
	// OpenTofu events have no Job analogue and are silently dropped
	// inside the bridge (it filters on Phase=="component" + non-
	// empty Component). The bridge write is best-effort: a failure
	// does NOT abort the SSE feed.
	if bridge == nil {
		return
	}
	if err := bridge.OnProvisionerEvent(recorded); err != nil {
		h.log.Warn("jobs bridge: forward failed",
			"id", dep.ID,
			"phase", recorded.Phase,
			"component", recorded.Component,
			"err", err,
		)
	}
}

// fillObjectStorageFromAccountKeys fills each Object Storage field the body
// left empty from the server-only account keys access_key, secret_key and
// region (#2528), which a cloud whose Object Storage takes the account's own
// keys declares. Keys in the body win; a pack declaring none keeps its fields.
func fillObjectStorageFromAccountKeys(req *provisioner.Request) {
	if req.ObjectStorageAccessKey == "" {
		req.ObjectStorageAccessKey = req.Credential("access_key")
	}
	if req.ObjectStorageSecretKey == "" {
		req.ObjectStorageSecretKey = req.Credential("secret_key")
	}
	if req.ObjectStorageRegion == "" {
		req.ObjectStorageRegion = req.Credential("region")
	}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		fallback, _ := json.Marshal(map[string]string{
			"level": "error",
			"msg":   "failed to encode event: " + err.Error(),
		})
		return string(fallback)
	}
	return string(b)
}
