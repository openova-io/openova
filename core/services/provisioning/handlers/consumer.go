package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// tenantSlugRE mirrors the DNS-subdomain safe range we allow on the marketplace
// side. Empty / mismatched values are rejected BEFORE we touch the generator,
// so we can never produce paths like `.../tenants//namespace.yaml` that GitHub
// rejects with HTTP 422 "tree.path contains a malformed path component".
// Issue #105.
var tenantSlugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// validTenantSlug is true iff s is a safe, non-empty tenant slug. Used at
// every event-consumer boundary (order.placed, tenant.app_install_requested,
// tenant.app_uninstall_requested, tenant.deleted) to refuse malformed inputs
// before any git / k8s side effect.
func validTenantSlug(s string) bool {
	return tenantSlugRE.MatchString(s)
}

type orderPlacedData struct {
	TenantID  string   `json:"tenant_id"`
	OrderID   string   `json:"order_id"`
	PlanID    string   `json:"plan_id"`
	Apps      []string `json:"apps"`
	Subdomain string   `json:"subdomain"`
	// ID is the order's number in an event that billing wrote before it also
	// wrote order_id. Such an event can wait in the stream for days (orderID).
	ID string `json:"id"`
	// AppConfigs carries per-app configSchema values the customer
	// chose on the marketplace AppDetail surface (TBD-V18-D / PR #2038
	// — persisted on Tenant.AppConfigs by PR #2043). The billing
	// dispatcher enriches the order.placed payload by reading
	// Tenant.AppConfigs from the tenant service before publish
	// (TBD-V27 #2042). Keys are app SLUGs (e.g. "postgres"), values
	// are field-typed primitives keyed by ConfigField.Key
	// (e.g. {"replicas": 3, "disk_gb": 20, "backups_enabled": true}).
	// Nil/empty when the cart shipped no configSchema-bearing app or
	// the lookup failed — provisioning treats absence as "use
	// generator defaults" without erroring. Unknown keys (not in the
	// app's configSchema) are dropped with a warn log so a stale
	// frontend can't tunnel arbitrary YAML into the rendered manifest.
	AppConfigs map[string]map[string]any `json:"app_configs,omitempty"`
	// Change is set on an order for an Organization that already runs
	// (BSS-620): its plan and applications change by tenant.order_applied and
	// tenant.app_{install,uninstall}_requested, never by a provision.
	Change json.RawMessage `json:"change,omitempty"`
}

// orderID is the order's number. By it a second delivery of the event, and the
// customer's own start of the same order, are recognised.
func (d orderPlacedData) orderID() string {
	return cmp.Or(strings.TrimSpace(d.OrderID), strings.TrimSpace(d.ID))
}

const topicProvisionEvents = "org.provision.events"

// staleProvisionTimeout (#3898) is how long an in-flight provision row may go
// without an updated_at refresh before the dedup collision path treats it as
// abandoned and reaps it. The workflow refreshes updated_at on every step, and
// its longest step waits three times in a row: for the vCluster (10 minutes),
// its DNS (150 seconds) and its kubeconfig (5 minutes), 17.5 minutes together.
// 30 minutes leaves 12.5 minutes of margin: a healthy provision is never
// reaped, but a row stranded by a Pod crash/roll is recovered well before a
// human would notice the tenant wedged out of the funnel.
const staleProvisionTimeout = 30 * time.Minute

// StartConsumer listens for tenant + order events and routes them to the
// per-event handlers. The subscriber argument is whatever transport the
// service was wired with — a NATS-backed MultiSubscriber (subjects
// `catalyst.tenant.created` / `catalyst.tenant.deleted` /
// `catalyst.tenant.order_applied` /
// `catalyst.tenant.app_{install,uninstall}_requested` /
// `catalyst.billing.order.placed`). It satisfies events.BrokerSubscriber,
// as the test fakes do, so the dispatch loop below is transport-agnostic.
func (h *Handler) StartConsumer(ctx context.Context, consumer events.BrokerSubscriber) error {
	slog.Info("starting provisioning event consumer")
	return consumer.Subscribe(ctx, func(event *events.Event) error {
		return h.consume(ctx, event, h.dispatch)
	})
}

// dispatch hands a received event to its handler.
func (h *Handler) dispatch(ctx context.Context, event *events.Event) error {
	switch event.Type {
	case "order.placed":
		return h.handleOrderPlaced(ctx, event)
	case "tenant.created":
		// TBD-C16 (#1722): voucher-accept → Organization CR.
		// organization-controller fans out vCluster + Keycloak
		// group + Gitea org + UserAccess from the CR. Closes the
		// D29 zero-touch convergence gap that left orgs in a
		// stuck "tenant row exists, no controller artefacts" state.
		return h.handleTenantCreated(ctx, event)
	case "tenant.app_install_requested":
		return h.handleAppInstallRequested(ctx, event)
	case "tenant.app_uninstall_requested":
		return h.handleAppUninstallRequested(ctx, event)
	case "tenant.order_applied":
		return h.handleOrderApplied(ctx, event)
	case "tenant.deleted":
		return h.handleTenantDeleted(ctx, event)
	default:
		slog.Debug("ignoring event", "type", event.Type)
	}
	return nil
}

// day-2 events share a small shape; keeping them in one struct.
//
// IdempotencyKey is the per-click key the tenant service generates. The same
// key arrives via BOTH transports (HTTP and event bus) so provisioning dedups
// and runs the work once. See issue #71.
type appChangeData struct {
	TenantID       string            `json:"tenant_id"`
	TenantSlug     string            `json:"tenant_slug"`
	PlanID         string            `json:"plan_id"`
	AppSlug        string            `json:"app_slug"`
	AppID          string            `json:"app_id"`
	IdempotencyKey string            `json:"idempotency_key"`
	DeployIDs      []string          `json:"deploy_ids"`
	DeploySlugs    []string          `json:"deploy_slugs"`
	DepChoices     map[string]string `json:"dep_choices"`
	Apps           []string          `json:"apps"` // final tenant.Apps IDs after the change
	// ParentDomain is the Org's chosen (already tenant-service-resolved) pool
	// zone (#4999). The per-Org apps generator renders app hosts under THIS zone
	// (via applyTenantChangePerOrg's scoped generator clone) so they match the
	// per-Org console's zone (console==apps invariant under the honored TLD).
	// Empty → the apps fall back to the Sovereign's primary apps pool, unchanged.
	ParentDomain string `json:"parent_domain"`
	// AppRequest is the tenant service's number of this request. Every outcome
	// carries it back (day2Outcome), so that the record of the Organization
	// tells the outcome of the last request from one that was replaced.
	AppRequest int64 `json:"app_request"`
}

func (h *Handler) handleAppInstallRequested(ctx context.Context, event *events.Event) error {
	var data appChangeData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		slog.Error("failed to unmarshal app_install_requested data", "error", err)
		return err
	}
	if !validTenantSlug(data.TenantSlug) {
		slog.Error("app_install_requested rejected — invalid tenant_slug",
			"tenant_id", data.TenantID, "tenant_slug", data.TenantSlug)
		return nil // #105 — don't attempt git commit on blank/bad slug.
	}
	slog.Info("day-2 install requested",
		"tenant_id", data.TenantID,
		"tenant_slug", data.TenantSlug,
		"app_slug", data.AppSlug,
		"deploy_slugs", data.DeploySlugs,
	)
	data.IdempotencyKey = day2Key(data.IdempotencyKey, event.ID)
	return h.runInstallJob(ctx, data)
}

// day2Key is the key of a day-2 change's Job: the producer's key, else the
// event's own id, which every redelivery of the event carries.
func day2Key(key, eventID string) string {
	if key = strings.TrimSpace(key); key != "" {
		return key
	}
	return "event:" + eventID
}

// runDay2Job runs the first step of a day-2 change — catalyst-api commits it
// (changeApplications) — on the Job openJob takes for fresh; tail starts the
// wait of a committed change. The answer decides the event:
//
//	committed             the step completes, tail runs: nil (ack)
//	transient answer      the Job stays open, its step pending with the answer:
//	                      the error naks the event, which comes again with backoff
//	transient, and the    the Job ends failed, saying it waited Day2GiveUpAfter
//	Job is Day2GiveUpAfter and naming the last answer; provision.app_failed: nil
//	old or more
//	refusal               the Job ends failed with the refusal;
//	                      provision.app_failed: nil
//	a later request       the Job ends failed (stillWanted); the products no
//	replaced this one     later request is for hear provision.app_failed: nil
//	the Job is completed  a duplicate: nil, nothing runs
//	the Job is held       error: the event comes again
//
// A failure that the store does not keep leaves the Job open too, and one that
// the broker does not take waits in the outbox: in both cases the event comes
// again (consume), so the Organization's record always hears how the change
// ended.
//
// failed is the payload of provision.app_failed; "error" is added.
func (h *Handler) runDay2Job(ctx context.Context, data appChangeData, op string, fresh *store.Job, failed map[string]any, tail func(*store.Job)) error {
	job, drop, err := h.openJob(ctx, fresh)
	if err != nil {
		slog.Warn("day-2 change: the Job is not taken — the event comes again", "op", op, "tenant", data.TenantSlug, "app", data.AppSlug, "error", err)
		return err
	}
	if drop {
		slog.Info("day-2 change: duplicate of a completed Job dropped", "op", op, "tenant", data.TenantSlug, "app", data.AppSlug,
			"idempotency_key", data.IdempotencyKey, "job_id", job.ID, "status", job.Status)
		return nil
	}
	err = h.changeApplications(ctx, data, op)
	if err == nil {
		h.markJobStep(ctx, job, 0, "completed", "ok")
		tail(job)
		return nil
	}
	reason := err.Error()
	var replaced *replacedRequest
	if errors.As(err, &replaced) {
		slog.Info("day-2 change: replaced by a later request, not carried out", "op", op, "tenant", data.TenantSlug,
			"app", data.AppSlug, "job_id", job.ID, "app_request", data.AppRequest, "reason", reason)
		if len(replaced.left) == 0 { // the later request says what became of them
			h.markJobStep(ctx, job, 0, "failed", reason)
			h.finalizeJob(ctx, job, "failed", reason)
			return nil
		}
		failed["app_slug"] = replaced.left[0]
	}
	if transientChange(err) {
		if time.Since(job.CreatedAt) < Day2GiveUpAfter {
			h.markJobStep(ctx, job, 0, "pending", "waiting for catalyst-api, asked again: "+reason)
			slog.Warn("day-2 change: catalyst-api gave a transient answer — the Job stays open", "op", op, "tenant", data.TenantSlug,
				"app", data.AppSlug, "job_id", job.ID, "error", reason)
			return err
		}
		reason = fmt.Sprintf("catalyst-api did not commit the change in the %v after it was asked for; its last answer: %s", Day2GiveUpAfter, reason)
	}
	setJobStep(job, 0, "failed", reason)
	endJob(job, "failed", reason)
	failed["error"] = reason
	if err := h.publishEvent(ctx, "provision.app_failed", data.TenantID, failed, endOfJob(job)); err != nil {
		h.markJobStep(ctx, job, 0, "pending", reason) // open for the event that comes again
		return fmt.Errorf("the failure of the %s of %s is not kept: %w", op, data.AppSlug, err)
	}
	return nil
}

// runInstallJob is the shared implementation used by both the event consumer
// and the HTTP `/provisioning/apps/install` path (runDay2Job): step 0, the
// change committed by catalyst-api, runs synchronously so the consumer ack
// is durable; steps 1-2 (pod-ready wait and terminal event) run in a
// goroutine, so the consumer never blocks on a 10-minute wait (issue #99).
// catalyst-api commits nothing for an Application that is already there, so
// a second attempt of the same change is no second install.
//
// Preemption (issue #99): the async waiter registers its cancel func in
// h.day2Cancels under the tenant slug. handleTenantDeleted calls
// CancelAllFor(slug, id) once the Organization is deleted so in-flight waits for a doomed
// tenant stop immediately instead of polling a terminating namespace.
func (h *Handler) runInstallJob(ctx context.Context, data appChangeData) error {
	return h.runDay2Job(ctx, data, "install", h.newInstallJob(ctx, data), day2Outcome(data, "install"),
		func(job *store.Job) { h.launchDay2Tail(data, job) })
}

// day2Outcome is what every outcome of a day-2 change says.
func day2Outcome(data appChangeData, op string) map[string]any {
	out := map[string]any{
		"app_slug":    data.AppSlug,
		"app_id":      data.AppID,
		"action":      op,
		"app_request": data.AppRequest,
	}
	if op == "install" {
		out["deploy_ids"] = data.DeployIDs
	}
	return out
}

// launchDay2Tail forks the async tail of a change that catalyst-api has
// committed (steps 1-2: the wait and the terminal event). Detached from the
// caller ctx so the consumer ack can happen immediately; registered in
// day2Cancels so handleTenantDeleted can preempt.
//
// A tail that panics ends like any other: the panic is logged and the change
// gets its outcome, so no app stays "installing" for ever.
func (h *Handler) launchDay2Tail(data appChangeData, job *store.Job) {
	waitCtx, cancel := h.day2Cancels.Register(context.Background(), data.TenantSlug, data.TenantID, job.ID)
	uninstall := job.Kind == "uninstall"
	go func() {
		// The end may not have been kept, or not have left.
		defer h.resumeLater(context.Background())
		defer cancel()
		defer h.day2Cancels.Unregister(data.TenantSlug, job.ID)
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			slog.Error("day-2 change: the wait panicked", "tenant", data.TenantSlug, "app", data.AppSlug,
				"job_id", job.ID, "panic", r, "stack", string(debug.Stack()))
			if uninstall {
				h.endUninstall(waitCtx, data, job, "still reconciling")
				return
			}
			h.failInstall(waitCtx, data, job, data.AppSlug, "the wait for the app broke off")
		}()
		if uninstall {
			h.waitAndFinalizeUninstall(waitCtx, data, job)
			return
		}
		h.waitAndFinalizeInstall(waitCtx, data, job)
	}()
}

// day2ResumeAfter is when a wait that left its Job running is taken over: the
// lease has passed, with room for a process that a rollout still lets run
// beside the new one.
const day2ResumeAfter = day2AttemptLease + 5*time.Minute

// ResumeDay2Jobs takes over the committed changes whose tail is gone with an
// earlier process: at the start those whose lease has passed, and once more
// when the lease of every other one has. A tail writes to its Job at least
// every 10 minutes (one product's wait), so a Job that did not move for
// day2AttemptLease has none. A tail of this process that leaves its Job running
// sets its own timer (launchDay2Tail); nothing reads the Jobs in a loop. Of
// two processes one takes a Job (TakeAbandonedJob). It is only waited for and
// announced: catalyst-api is not asked again. Should the first wait still run
// after all, both report with the same request number, and the Organization's
// record keeps the outcome that comes first.
func (h *Handler) ResumeDay2Jobs(ctx context.Context) {
	h.resumeLater(ctx)
	h.resumeAbandonedJobs(ctx)
}

// resumeLater looks for abandoned Jobs once, when the lease of a Job that
// moved just now has passed. The end of a wait that has not left yet, or that
// the store has not kept, gets a notice then, and another look later for as long
// as it waits: no received event brings it again, and a broker that refuses
// while its connection stays gives no notice.
func (h *Handler) resumeLater(ctx context.Context) {
	after := h.after
	if after == nil {
		after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	}
	after(day2ResumeAfter, func() {
		set := h.resumeAbandonedJobs(ctx)
		if ctx.Err() != nil || !h.held.Load() && !h.unkept.waits() {
			return
		}
		h.Wake.Notice()
		if !set {
			h.resumeLater(ctx)
		}
	})
}

// resumeAbandonedJobs takes over every abandoned Job. It answers whether it set
// a later look itself, because the Jobs cannot be read now.
func (h *Handler) resumeAbandonedJobs(ctx context.Context) bool {
	for ctx.Err() == nil {
		job, err := h.jobs().TakeAbandonedJob(ctx, time.Now().UTC().Add(-day2AttemptLease))
		if err != nil {
			slog.Error("day-2 change: the abandoned Jobs cannot be read", "error", err)
			h.resumeLater(ctx)
			return true
		}
		if job == nil {
			return false
		}
		slog.Warn("day-2 change: an abandoned wait is taken over", "tenant", job.TenantSlug, "app", job.AppSlug, "job_id", job.ID)
		h.launchDay2Tail(appChangeData{
			TenantID: job.TenantID, TenantSlug: job.TenantSlug, AppSlug: job.AppSlug, AppID: job.AppID,
			DeployIDs: job.DeployIDs, DeploySlugs: job.DeploySlugs, AppRequest: job.AppRequest,
		}, job)
	}
	return false
}

// cancelDay2 ends the Job of a wait that the deletion of its Organization
// stopped. Nothing is announced: the record goes away. The writes outlive the
// cancelled ctx.
func (h *Handler) cancelDay2(ctx context.Context, job *store.Job) {
	const reason = "canceled: tenant deletion preempted wait"
	ctx = context.WithoutCancel(ctx)
	h.markJobStep(ctx, job, 1, "failed", reason)
	h.finalizeJob(ctx, job, "failed", reason)
}

// tellEnd tells the end of a committed change: the end of the Job and its event
// are kept as one row of the outbox, which writes the one and sends the other
// (outbox.go). A row the store refuses leaves the Job running, and the end is
// kept at the next notice (persist); when this process is gone by then,
// resumeLater repeats the tail. The first end that is kept stays the end.
// publish names its event type itself, where the guard of the event subjects
// reads it.
func (h *Handler) tellEnd(job *store.Job, publish func() error) {
	h.persist(job.Kind+" "+job.ID, publish)
}

// failInstall ends the Job because slug, a product of the install, did not
// come up, and tells it (tellEnd).
func (h *Handler) failInstall(ctx context.Context, data appChangeData, job *store.Job, slug, reason string) {
	failed := day2Outcome(data, "install")
	failed["app_slug"], failed["error"] = slug, reason
	setJobStep(job, 1, "failed", reason)
	endJob(job, "failed", reason)
	h.tellEnd(job, func() error {
		return h.publishEvent(ctx, "provision.app_failed", data.TenantID, failed, endOfJob(job))
	})
}

// waitAndFinalizeInstall runs the async tail of an install job: wait for each
// deployed pod to become Ready, then publish provision.app_ready (or
// provision.app_failed on pod-timeout). Respects waitCtx cancellation —
// when a tenant.deleted preempt fires, we log + mark the job failed without
// publishing provision.app_failed (the tenant is being torn down, a failure
// notification would be noise).
func (h *Handler) waitAndFinalizeInstall(ctx context.Context, data appChangeData, job *store.Job) {
	h.markJobStep(ctx, job, 1, "running", "")
	// #4290: org-controller-owned `<slug>` host namespace (single boundary).
	hostNS := data.TenantSlug
	// Each Application runs natively on the host namespace as the workload of
	// its release (orgAppPodMatches). The products waited for are the ones
	// step 0 asked catalyst-api for.
	waitSlugs, err := day2Products(data, "install")
	if err != nil {
		h.failInstall(ctx, data, job, data.AppSlug, err.Error())
		return
	}
	ready := h.ready
	if ready == nil {
		ready = h.waitForVclusterApp
	}
	for _, slug := range waitSlugs {
		if err := ready(ctx, hostNS, slug, appReadyTimeout, func(sentence string) {
			h.markJobStep(ctx, job, 1, "running", sentence)
		}); err != nil {
			if ctx.Err() != nil {
				slog.Warn("day-2 install: wait canceled — tenant delete preempted",
					"tenant", data.TenantSlug, "app", slug, "job_id", job.ID)
				h.cancelDay2(ctx, job)
				return
			}
			slog.Error("day-2 install: pod not ready", "tenant", data.TenantSlug, "app", slug, "error", err)
			h.failInstall(ctx, data, job, slug, err.Error())
			return
		}
		// The Job moves with every product: this wait is not abandoned.
		if err := h.jobs().UpdateJobStep(ctx, job.ID, 1, job.Steps[1]); err != nil {
			slog.Error("update job step", "job_id", job.ID, "idx", 1, "error", err)
		}
	}
	setJobStep(job, 1, "completed", "ok")
	setJobStep(job, 2, "completed", "ok")
	endJob(job, "succeeded", "")
	h.tellEnd(job, func() error {
		return h.publishEvent(ctx, "provision.app_ready", data.TenantID, day2Outcome(data, "install"), endOfJob(job))
	})

	slog.Info("day-2 install completed (async)", "tenant", data.TenantSlug, "app", data.AppSlug)
}

func (h *Handler) handleAppUninstallRequested(ctx context.Context, event *events.Event) error {
	var data appChangeData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		slog.Error("failed to unmarshal app_uninstall_requested data", "error", err)
		return err
	}
	if !validTenantSlug(data.TenantSlug) {
		slog.Error("app_uninstall_requested rejected — invalid tenant_slug",
			"tenant_id", data.TenantID, "tenant_slug", data.TenantSlug)
		return nil // #105
	}
	slog.Info("day-2 uninstall requested",
		"tenant_id", data.TenantID,
		"tenant_slug", data.TenantSlug,
		"app_slug", data.AppSlug,
	)
	data.IdempotencyKey = day2Key(data.IdempotencyKey, event.ID)
	return h.runUninstallJob(ctx, data)
}

// runUninstallJob is the shared implementation used by both the event
// consumer and the HTTP `/provisioning/apps/uninstall` path. Same split as
// runInstallJob after issue #99: step 0 (catalyst-api removes the
// Application) runs synchronously so consumer ACK is durable, step 1
// (Flux-gone wait) and step 2 (terminal event publish) run in a cancellable
// goroutine registered with day2Cancels.
//
// Same Job rules as runInstallJob (runDay2Job).
func (h *Handler) runUninstallJob(ctx context.Context, data appChangeData) error {
	purged, retained := h.computePurgeRetention(ctx, data)
	return h.runDay2Job(ctx, data, "uninstall", h.newUninstallJob(ctx, data, purged, retained), day2Outcome(data, "uninstall"),
		func(job *store.Job) { h.launchDay2Tail(data, job) })
}

// waitAndFinalizeUninstall runs the async tail of an uninstall job: wait for
// Flux to remove the pod from the tenant vcluster, then publish
// provision.app_removed. Slow-prune is not a failure — we log and still
// publish removed, matching prior behavior. Preempt (ctx.Err()) short-circuits
// without publishing anything.
func (h *Handler) waitAndFinalizeUninstall(ctx context.Context, data appChangeData, job *store.Job) {
	h.markJobStep(ctx, job, 1, "running", "")
	// #4290: org-controller-owned `<slug>` host namespace (single boundary).
	hostNS := data.TenantSlug
	// The uninstall wait uses the install wait's matcher (orgAppPodMatches),
	// so "gone" means the workload of the product's Application is no longer
	// in the host namespace — never a first-poll false positive on a shape
	// the matcher could not see (the #4293 MINOR-4 defect).
	if err := h.waitForVclusterAppGone(ctx, hostNS, data.AppSlug, 5*time.Minute); err != nil {
		if ctx.Err() != nil {
			slog.Warn("day-2 uninstall: wait canceled — tenant delete preempted",
				"tenant", data.TenantSlug, "app", data.AppSlug, "job_id", job.ID)
			h.cancelDay2(ctx, job)
			return
		}
		slog.Warn("day-2 uninstall: pod still present after wait — Flux will continue reconciling",
			"tenant", data.TenantSlug, "app", data.AppSlug, "error", err)
		// Don't fail the job — Flux will continue reconciling and pods go away
		// shortly after. The UI already reflects "removed" once this step
		// completes; users don't need to block on a slow prune.
		h.endUninstall(ctx, data, job, "still reconciling")
		return
	}
	h.endUninstall(ctx, data, job, "ok")
}

// endUninstall ends the Job of a removal and tells it (tellEnd).
func (h *Handler) endUninstall(ctx context.Context, data appChangeData, job *store.Job, waited string) {
	setJobStep(job, 1, "completed", waited)
	setJobStep(job, 2, "completed", "ok")
	endJob(job, "succeeded", "")
	h.tellEnd(job, func() error {
		return h.publishEvent(ctx, "provision.app_removed", data.TenantID, day2Outcome(data, "uninstall"), endOfJob(job))
	})
	slog.Info("day-2 uninstall completed (async)", "tenant", data.TenantSlug, "app", data.AppSlug)
}

// computePurgeRetention classifies the to-be-uninstalled app's backing
// services into (purged, retained). A backing service is RETAINED if any
// other app that remains installed also depends on it. Otherwise its data
// goes away with this uninstall. Uses the catalog to walk dependencies.
//
// data.Apps is the post-uninstall final tenant.Apps list (canonical IDs —
// the target's ID was filtered out by the tenant service before emitting).
//
// #89: keyed by ID throughout. Returned slices hold dep slugs (the stable
// label for the purge-preview UI + retention events). We read the
// target's dependencies from the same response, so there's no second
// catalog round-trip.
func (h *Handler) computePurgeRetention(ctx context.Context, data appChangeData) (purged, retained []string) {
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		return nil, nil
	}
	byID := make(map[string]catalogAppResp, len(apps))
	var target *catalogAppResp
	for i := range apps {
		byID[apps[i].ID] = apps[i]
		if apps[i].ID == data.AppID {
			target = &apps[i]
		}
	}
	if target == nil || len(target.Dependencies) == 0 {
		return nil, nil
	}

	// Count post-uninstall dependency references per dep slug. We walk
	// Dependencies (slugs) here because the set we return is compared
	// against target.Dependencies (also slugs); staying in one namespace
	// keeps the comparison cheap.
	depCount := map[string]int{}
	for _, appID := range data.Apps {
		a, ok := byID[appID]
		if !ok {
			continue
		}
		for _, d := range a.Dependencies {
			depCount[d]++
		}
	}
	for _, dep := range target.Dependencies {
		if depCount[dep] > 0 {
			retained = append(retained, dep)
		} else {
			purged = append(purged, dep)
		}
	}
	return purged, retained
}

// waitForVclusterAppGone is the inverse of waitForVclusterApp — it waits
// until no pod matching the app slug exists in the host namespace.
//
// It uses orgAppPodMatches, the install wait's matcher. #4293 MINOR-4 was this
// wait hardcoding a different literal than the install side and reporting
// "gone" on the first poll for a pod it simply could not see.
func (h *Handler) waitForVclusterAppGone(ctx context.Context, namespace, appSlug string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		body, err := h.k8sGet(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace))
		if err == nil {
			var podList struct {
				Items []struct {
					Metadata struct {
						Name   string            `json:"name"`
						Labels map[string]string `json:"labels"`
					} `json:"metadata"`
				} `json:"items"`
			}
			found := false
			if jerr := json.Unmarshal(body, &podList); jerr == nil {
				for _, pod := range podList.Items {
					if orgAppPodMatches(pod.Metadata.Name, pod.Metadata.Labels, appSlug) {
						found = true
						break
					}
				}
			}
			if !found {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return fmt.Errorf("app %s still present in %s after %s", appSlug, namespace, timeout)
}

type tenantDeletedData struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	// TenantID is set by the Organization controller alone, whose id is the
	// slug: the label openova.io/tenant-id of the Organization that is gone.
	// Empty: that Organization carried no such label; the tenant service sends
	// the report again with the id of the record it finds for the slug.
	TenantID string `json:"tenant_id,omitempty"`
}

// organizationController is the source of the tenant.deleted events that
// report a deletion the control plane has done. Every other source orders one.
const organizationController = "organization-controller"

// deletionFailedSentence is what the customer reads when the deletion of an
// Organization is refused (the console shows it). The reason stays in the log.
const deletionFailedSentence = "This Organization could not be deleted and is still running. Contact the administrator."

// handleTenantDeleted handles the two meanings of tenant.deleted.
//
// From the Organization controller it is a REPORT: the Organization is gone.
// Nothing is left to order, so catalyst-api is not called and nothing is
// reported removed; the in-flight day-2 waits of that Organization's own
// record (the slug, and the id its label carried) are canceled. A report
// without that id touches nothing: the name may be a newer Organization's.
//
// From the tenant service it is an ORDER: remove what the deleted tenant owns,
// then report it removed:
//
//  0. Refuse an id and a slug that are not one Organization (namesItsOwn).
//  1. Delete the Organization through catalyst-api's internal route
//     (deleteOrganization), the path that owns it: its file and its
//     Environments' files go in one commit, and the Organization controller
//     removes the `<slug>` namespace, the vCluster and the Applications.
//     The call carries the record's id; catalyst-api removes nothing when the
//     Organization of that slug has another id.
//  2. When catalyst-api answered done, absent, or that another record made the
//     Organization of the name (nothing of this one stands), preempt the
//     in-flight day-2 waits of the tenant (issue #99).
//  3. Only then, emit
//     provision.tenant_removed: the tenant service hard-deletes the record on
//     that event, never before.
//
// A transient answer (transientChange: catalyst-api down, old, 5xx) returns
// the error, so the event is not acknowledged and comes again with backoff,
// until Day2GiveUpAfter has passed since the deletion was asked for. A final
// refusal, or the bound reached, keeps the record: failDeletion counts it and
// tells the tenant service, so that the customer reads that the Organization
// still runs. No tenant_removed is emitted for an Organization that is still
// there.
//
// The event also comes again while the broker refuses tenant_removed or
// tenant_failed. Then the order is answered already and is not carried out a
// second time (answered).
//
// Only the tenant service's event orders a deletion: its id is the
// Organization's record, which catalyst-api compares. The controller's report
// carries the slug as id and comes again, so taken as an order, late or
// repeated, it would delete a newer Organization of the same name.
func (h *Handler) handleTenantDeleted(ctx context.Context, event *events.Event) error {
	var data tenantDeletedData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		slog.Error("failed to unmarshal tenant.deleted data", "error", err)
		return err
	}
	if !validTenantSlug(data.Slug) {
		slog.Warn("tenant.deleted rejected — missing or malformed slug",
			"tenant_id", data.ID, "slug", data.Slug)
		return nil // #105
	}
	if event.Source == organizationController {
		n := h.day2Cancels.CancelAllFor(data.Slug, data.TenantID)
		slog.Info("tenant.deleted received — the Organization is gone; its in-flight day-2 jobs are canceled",
			"tenant_id", data.TenantID, "slug", data.Slug, "canceled", n)
		return nil
	}
	for _, answer := range []string{"provision.tenant_removed", "provision.tenant_failed"} {
		if done, err := h.answered(ctx, answer); err != nil || done {
			return err
		}
	}
	own, err := h.namesItsOwn(ctx, data)
	if err != nil {
		return err
	}
	if !own {
		slog.Error("tenant.deleted refused: the launches of this Organization have another slug; nothing is removed",
			"tenant_id", data.ID, "slug", data.Slug)
		return nil
	}
	slog.Info("tenant.deleted received — tearing down", "tenant_id", data.ID, "slug", data.Slug)

	if h.OrganizationAPI == nil {
		slog.Error("teardown: tenant not removed: the catalyst-api client is not configured", "slug", data.Slug)
		return errors.New("tenant.deleted: the catalyst-api client is not configured")
	}
	err = h.OrganizationAPI.deleteOrganization(ctx, data.Slug, data.ID)
	if ofAnotherRecord(err) {
		slog.Warn("teardown: another record made the Organization of the name; it stays, and this record goes",
			"tenant_id", data.ID, "slug", data.Slug)
		err = nil
	}
	if err != nil {
		if transientChange(err) && time.Since(event.Timestamp) < Day2GiveUpAfter {
			slog.Warn("teardown: catalyst-api did not delete the Organization yet; the event comes again", "slug", data.Slug, "error", err)
			return err
		}
		reason := fmt.Sprintf("catalyst-api refused the deletion: %v", err)
		if transientChange(err) {
			reason = fmt.Sprintf("catalyst-api did not delete the Organization in the %s after it was asked for; its last answer: %v", Day2GiveUpAfter, err)
		}
		slog.Error("teardown: tenant not removed, its record stays", "slug", data.Slug, "reason", reason)
		return h.failDeletion(ctx, data)
	}

	// Preempt the in-flight day-2 waits for this tenant (issue #99). A wait
	// polling a terminating namespace would just burn 10 min returning its
	// own "not ready" error; canceling lets those goroutines exit right away
	// and marks their jobs as canceled rather than silently timed-out. Only
	// after the deletion: a refused deletion leaves the Organization's work
	// alone.
	if n := h.day2Cancels.CancelAllFor(data.Slug, data.ID); n > 0 {
		slog.Info("teardown: preempted in-flight day-2 jobs",
			"slug", data.Slug, "canceled", n)
	}

	slog.Info("teardown: tenant removed", "slug", data.Slug)
	return h.publishEvent(ctx, "provision.tenant_removed", data.ID, map[string]string{
		"id":   data.ID,
		"slug": data.Slug,
	})
}

// namesItsOwn: the id and the slug of a deletion belong to one Organization. The
// provision records of the id say so; an id without one says nothing against it.
func (h *Handler) namesItsOwn(ctx context.Context, data tenantDeletedData) (bool, error) {
	launches, err := h.provisions().ListProvisionsByTenant(ctx, data.ID)
	if err != nil {
		return false, fmt.Errorf("tenant.deleted: read the launches of the Organization: %w", err)
	}
	return len(launches) == 0 || slices.ContainsFunc(launches, func(p store.Provision) bool {
		return p.Subdomain == data.Slug
	}), nil
}

// failDeletion reports that the deletion ordered for data was not done:
// provision.tenant_failed with the action "delete" and the sentence for the
// customer, never the reason. An event that cannot be kept is returned, so the
// order comes again and the customer is told then.
func (h *Handler) failDeletion(ctx context.Context, data tenantDeletedData) error {
	if err := h.publishEvent(ctx, "provision.tenant_failed", data.ID, map[string]string{
		"tenant_id": data.ID,
		"slug":      data.Slug,
		"action":    "delete",
		"error":     deletionFailedSentence,
	}); err != nil {
		return fmt.Errorf("tenant.deleted: the failed deletion is not reported yet: %w", err)
	}
	h.failedDeletions.Add(1)
	return nil
}

// FailedDeletionCount is the number of ordered deletions of an Organization
// that were refused or given up since this process started.
func (h *Handler) FailedDeletionCount() uint64 {
	return h.failedDeletions.Load()
}

func (h *Handler) handleOrderPlaced(ctx context.Context, event *events.Event) error {
	var data orderPlacedData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		slog.Error("failed to unmarshal order.placed data", "error", err)
		return err
	}
	// Reject empty or malformed subdomain at the boundary. Without this guard,
	// an empty slug produces git paths like `.../tenants//namespace.yaml` and
	// GitHub's tree API rejects the whole commit with
	//   "tree.path contains a malformed path component" (HTTP 422).
	// Seen in production 2026-04-20, provision_id e13cbbd2. Issue #105.
	if !validTenantSlug(data.Subdomain) {
		slog.Error("order.placed rejected — invalid subdomain",
			"tenant_id", data.TenantID, "subdomain", data.Subdomain,
			"expected", "[a-z][a-z0-9-]{2,30}")
		// Acked once this is out; redelivery won't help a bad payload.
		return h.publishEvent(ctx, "provision.tenant_failed", data.TenantID, map[string]string{
			"tenant_id": data.TenantID,
			"error":     "invalid subdomain: must match [a-z][a-z0-9-]{2,30}",
		})
	}
	orderID := data.orderID()
	slog.Info("received order.placed event",
		"tenant_id", data.TenantID,
		"order_id", orderID,
		"plan_id", data.PlanID,
		"apps", data.Apps,
		"app_configs_keys", appConfigsKeys(data.AppConfigs),
	)
	if changesOrganization(data.Change) {
		slog.Info("order.placed is for an Organization that runs; nothing is provisioned", "tenant_id", data.TenantID, "order_id", orderID)
		return nil
	}
	launched, err := h.launchedWithoutNumber(ctx, data.TenantID, event.Timestamp)
	if err != nil || launched {
		return err
	}
	_, err = h.startProvisioning(ctx, data.TenantID, orderID, data.PlanID, data.Apps, data.Subdomain, "")
	return err
}

// launchedWithoutNumber says whether the order that was placed at placed already
// had its launch from an earlier version of this service, which did not read the
// order's number from the event and left it out of the row. A ready row without
// a number that began after the order was placed is that launch: no row without
// a number is written for a numbered order any more. An older one is another
// order's, and a failed one may have been abandoned (endedLaunch).
func (h *Handler) launchedWithoutNumber(ctx context.Context, tenantID string, placed time.Time) (bool, error) {
	if placed.IsZero() {
		return false, nil
	}
	rows, err := h.provisions().ListProvisionsByTenant(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for i := range rows {
		p := &rows[i]
		if p.OrderID == "" && p.LaunchRun == "" && p.Status == "completed" && !p.CreatedAt.Before(placed) {
			slog.Info("order.placed: the order has its launch already; nothing is provisioned", "tenant_id", tenantID, "provision_id", p.ID)
			return true, nil
		}
	}
	return false, nil
}

// appConfigsKeys returns the sorted list of app slugs present in the
// AppConfigs map. Used solely for structured logging on the order.placed
// path so operators can see which apps shipped customer-chosen values
// without dumping the full (potentially large) map at INFO level.
func appConfigsKeys(m map[string]map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// startProvisioning creates the provision record and kicks off the workflow
// goroutine. Steps are laid out up front so the UI knows what to render. run is
// the mark of a launch again and empty for the first launch; a launch that was
// refused, replaced or already started gets no workflow (decidedLaunch).
func (h *Handler) startProvisioning(ctx context.Context, tenantID, orderID, planID string, apps []string, subdomain, run string) (*store.Provision, error) {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	unstarted := h.takeUnstarted(rows, orderID, run)
	if p := decidedLaunch(rows, orderID, run); p != nil && unstarted == nil {
		slog.Info("no workflow started: the launch is already decided",
			"tenant_id", tenantID, "order_id", orderID, "provision_id", p.ID, "refused", p.Refused)
		return p, nil
	}

	appNames := h.resolveAppNames(ctx)
	appSlugs := h.resolveAppSlugs(ctx, apps)

	// Dependencies come from the catalog (admin-editable). Dedup across apps
	// (many apps share mysql/postgres), order deterministically for the UI.
	depsByApp := h.resolveAppDependencies(ctx, appSlugs)
	depSet := make(map[string]bool)
	for _, ds := range depsByApp {
		for _, d := range ds {
			depSet[d] = true
		}
	}
	depSlugs := make([]string, 0, len(depSet))
	for d := range depSet {
		depSlugs = append(depSlugs, d)
	}
	sort.Strings(depSlugs)

	steps := buildProvisionSteps(depSlugs, apps, appNames)

	provision := &store.Provision{
		TenantID:  tenantID,
		OrderID:   orderID,
		PlanID:    planID,
		Apps:      apps,
		Subdomain: subdomain,
		Status:    "provisioning",
		Steps:     steps,
		Progress:  0,
		LaunchRun: run,
	}

	// #3744 — dedup the provision-create entrypoint. A credit-covered
	// marketplace checkout fires this path twice (NATS order.placed event +
	// POST /provisioning/start) by design; without a guard both inserts fork a
	// workflow and the two near-simultaneous Gitea commits race on the shared
	// org-tenants branch ("cannot lock ref"), marking the tenant failed even
	// though the Org CR + winning commit land. dedupProvisionCreate is backed by
	// the unique key of the launch (store.LaunchKeyOf), so the second trigger
	// collides and we return the already-running provision without forking a
	// duplicate workflow — mirroring CreateJobIfAbsent's #71 dedup for day-2
	// Jobs. The decision is extracted into a pure helper so the exact
	// double-fire → single-provision semantics are unit-testable without Mongo.
	// The helper also folds in the #3898 stale-in-flight reap so a crashed/rolled
	// provisioning Pod can't permanently wedge a tenant out of the #3376 funnel.
	//
	// A row that an earlier delivery left without a workflow is taken up as it is.
	result := dedupDecision{provision: unstarted, fork: true}
	if unstarted == nil {
		result, err = dedupProvisionCreate(ctx, h.provisions(), provision, tenantID)
	}
	if err != nil {
		slog.Error("provision-create dedup failed", "tenant_id", tenantID, "error", err)
		return nil, err
	}
	if !result.fork {
		// A concurrent trigger already owns the in-flight provision (or a prior
		// one just terminated). Return the existing record WITHOUT forking a
		// second workflow — this is the load-bearing guard that stops the
		// self-race that marked stranger redeems failed.
		if run != "" && (result.provision == provision || result.provision.LaunchRun != run) {
			// The row in the way is an earlier launch's: the event comes again
			// and takes its place, or this launch would have no workflow at all.
			return nil, fmt.Errorf("tenant %s: an earlier launch still holds the provision", tenantID)
		}
		slog.Info("duplicate provision dispatch — not forking a second workflow",
			"tenant_id", tenantID, "provision_id", result.provision.ID)
		return result.provision, nil
	}
	provision = result.provision
	if yielded, err := h.yieldToDecided(ctx, provision); err != nil || yielded {
		return provision, err
	}

	if err := h.publishEvent(ctx, "provision.started", tenantID, map[string]string{
		"provision_id": provision.ID,
		"plan_id":      planID,
	}, named("started|"+provision.ID)); err != nil {
		h.unstarted.Store(provision.ID, true)
		return nil, err
	}

	go h.runProvisioningWorkflow(provision.ID, tenantID, subdomain, depSlugs, appSlugs, len(provision.Steps))

	return provision, nil
}

// provisionDedupStore is the narrow store surface dedupProvisionCreate needs.
// *store.Store satisfies it in production; tests inject a fake that simulates
// the store's collision without a live Mongo. Keeping the surface
// to exactly the two dedup methods means the test can model the double-fire
// race deterministically.
type provisionDedupStore interface {
	CreateProvisionIfAbsent(ctx context.Context, p *store.Provision) error
	GetInFlightProvisionByTenant(ctx context.Context, tenantID string) (*store.Provision, error)
	// ReapStaleInFlightProvision (#3898) clears an abandoned in-flight row whose
	// owning workflow goroutine died with its Pod, and gives its launch key back,
	// so a legitimate re-provision can proceed.
	ReapStaleInFlightProvision(ctx context.Context, tenantID string, staleAfter time.Duration) (int, error)
}

// dedupDecision is the outcome of the #3744 provision-create dedup. When fork is
// true the caller owns a freshly-inserted provision and MUST start exactly one
// workflow; when fork is false the provision field is the already-running (or
// just-terminated) record and the caller MUST NOT fork — returning it is the
// no-op that defeats the self-race.
type dedupDecision struct {
	provision *store.Provision
	fork      bool
}

// dedupProvisionCreate runs the #3744 create-once guard. It attempts the
// insert; on an ErrProvisionExists collision (the second of the two
// credit-covered checkout triggers) it surfaces the in-flight provision so the
// loser returns it instead of forking a duplicate workflow → duplicate Gitea
// commit → ref-lock race → failed tenant.
//
// Outcomes:
//   - insert wins  → {provision, fork:true}   (start one workflow)
//   - collision, stale row reaped + re-insert wins → {provision, fork:true}
//     (#3898 — the prior owning Pod died; this re-provision legitimately forks)
//   - collision, in-flight row found → {existing, fork:false}
//   - collision, row already terminal → {provision, fork:false} (benign: the
//     prior workflow owns the outcome; another launch of the tenant succeeds
//     later, because an ended row only collides with its own launch)
func dedupProvisionCreate(ctx context.Context, st provisionDedupStore, provision *store.Provision, tenantID string) (dedupDecision, error) {
	if err := st.CreateProvisionIfAbsent(ctx, provision); err != nil {
		if errors.Is(err, store.ErrProvisionExists) {
			// #3898 — before surfacing the in-flight row, reap it if it is
			// stale. A provisioning Pod crash/roll abandons the detached
			// runProvisioningWorkflow goroutine, stranding the row at
			// "provisioning" forever; the in-flight check then wedges this
			// tenant out of the funnel because every re-provision short-circuits
			// on the dead row. A live workflow refreshes updated_at on every
			// step, so only a genuinely abandoned row (no progress for
			// staleProvisionTimeout) is reaped. If one was, retry the insert so
			// the legitimate re-provision forks a fresh workflow.
			if reaped, reapErr := st.ReapStaleInFlightProvision(ctx, tenantID, staleProvisionTimeout); reapErr != nil {
				slog.Warn("duplicate provision dispatch: stale-provision reap failed — surfacing existing row",
					"tenant_id", tenantID, "error", reapErr)
			} else if reaped > 0 {
				slog.Info("duplicate provision dispatch: reaped stale in-flight provision — re-forking workflow",
					"tenant_id", tenantID, "reaped", reaped)
				if reErr := st.CreateProvisionIfAbsent(ctx, provision); reErr != nil {
					if !errors.Is(reErr, store.ErrProvisionExists) {
						return dedupDecision{}, reErr
					}
					// Another writer won the post-reap insert race; fall through
					// to surface whatever in-flight row now exists.
					slog.Info("duplicate provision dispatch: lost the post-reap insert race — surfacing the winner",
						"tenant_id", tenantID)
				} else {
					// Won the insert post-reap — fork as a fresh provision.
					return dedupDecision{provision: provision, fork: true}, nil
				}
			}
			existing, getErr := st.GetInFlightProvisionByTenant(ctx, tenantID)
			if getErr != nil {
				return dedupDecision{}, getErr
			}
			if existing != nil {
				return dedupDecision{provision: existing, fork: false}, nil
			}
			// Lost the in-flight row between the collision and the lookup (it
			// just reached a terminal state). Treat as benign: return the
			// provision we built without forking — the prior workflow owns the
			// outcome. Another launch of the tenant will succeed.
			return dedupDecision{provision: provision, fork: false}, nil
		}
		return dedupDecision{}, err
	}
	return dedupDecision{provision: provision, fork: true}, nil
}

// runProvisioningWorkflow follows an order on the host cluster and records it
// as the provision's steps. It writes nothing: catalyst-api committed the
// Organization and its Applications when it accepted the order, and the
// Organization controller and Flux apply them. Each step waits for what those
// writers produce in the Organization's `<slug>` namespace.
func (h *Handler) runProvisioningWorkflow(provisionID, tenantID, subdomain string, depSlugs, appSlugs []string, totalSteps int) {
	ctx := context.Background()

	prov, err := h.provisions().GetProvision(ctx, provisionID)
	if err != nil || prov == nil {
		slog.Error("failed to load provision for workflow", "provision_id", provisionID, "error", err)
		return
	}

	// The per-Organization host namespace is the org-controller-owned `<slug>`
	// (#4290, the single boundary); every wait below targets it. Every
	// Organization on every plan gets a dedicated vCluster (#4292).
	hostNS := subdomain
	stepIdx := 0

	// --- Steps: Generate manifests, Commit to Git ---
	// This service writes no Git. catalyst-api committed the Organization and
	// its Applications when it accepted the order (tenant.created); these two
	// timeline steps only record that.
	h.markStep(ctx, provisionID, stepIdx, prov.Steps[stepIdx].Name, "running")
	h.completeStepWithMessage(ctx, provisionID, tenantID, stepIdx, prov.Steps[stepIdx].Name, totalSteps,
		"the Organization's Applications are written by catalyst-api")
	stepIdx++
	h.markStep(ctx, provisionID, stepIdx, prov.Steps[stepIdx].Name, "running")
	h.completeStepWithMessage(ctx, provisionID, tenantID, stepIdx, prov.Steps[stepIdx].Name, totalSteps,
		"committed by catalyst-api when it accepted the order")
	stepIdx++

	// --- Step: Wait for vCluster HelmRelease Ready ---
	// Runs for every Organization (#4292): the org-controller renders the
	// `vcluster` HelmRelease for every plan, so the HR wait, the syncer DNS
	// kick and the kubeconfig wait always have something to
	// wait on. (The former per-plan gate completed this step immediately for
	// s/free/"" because those Orgs had no vcluster; that arm no longer exists.)
	vcStepIdx := stepIdx
	h.markStep(ctx, provisionID, vcStepIdx, prov.Steps[vcStepIdx].Name, "running")
	if err := h.waitForHelmRelease(ctx, hostNS, "vcluster", 10*time.Minute); err != nil {
		h.failStep(ctx, provisionID, tenantID, vcStepIdx, prov.Steps[vcStepIdx].Name, err.Error())
		h.failProvision(ctx, provisionID, tenantID, vcStepIdx, fmt.Sprintf("vcluster not ready: %s", err))
		return
	}
	// HelmRelease Ready only guarantees vcluster-0 is up; the syncer's initial
	// DNS reconciliation is racy and sometimes leaves kube-dns-x-kube-system-x-
	// vcluster absent from the host NS. Without that service, app pods inside
	// the vcluster can't resolve DNS and stay Pending for their full 10-min
	// wait. Issue #103. Observed on tenant e2e90689b today — gitea + vaultwarden
	// timed out as a side effect. Gate the next step on DNS being synced (the
	// service no longer restarts vcluster-0, CTL-205) before letting app installs
	// dispatch.
	if err := h.waitForVclusterDNS(ctx, hostNS); err != nil {
		slog.Warn("vcluster DNS did not sync — proceeding anyway",
			"ns", hostNS, "error", err)
		// Don't fail provisioning: apps might still come up if DNS syncs late,
		// and a hard fail here would strand the tenant. We've done what we can.
	}
	// Wait until the vCluster kubeconfig is held in `<slug>` and in
	// flux-system, where the per-Org app HelmReleases and the apps-sync
	// Kustomization (issue #97) resolve their kubeConfig.secretRef. The
	// Organization's boundary tree produces both (the vCluster writes the
	// source, bp-reflector copies it); the funnel only reads them.
	if err := h.waitForVClusterKubeconfig(ctx, subdomain); err != nil {
		slog.Error("vcluster kubeconfig not ready", "tenant", subdomain, "error", err)
		h.failStep(ctx, provisionID, tenantID, vcStepIdx, prov.Steps[vcStepIdx].Name, err.Error())
		h.failProvision(ctx, provisionID, tenantID, vcStepIdx,
			fmt.Sprintf("vcluster kubeconfig not ready: %s", err))
		return
	}
	h.completeStep(ctx, provisionID, tenantID, vcStepIdx, prov.Steps[vcStepIdx].Name, totalSteps)
	stepIdx++

	// --- Steps: dependencies ---
	// A dependency (postgres, mysql, redis) is no workload of its own on this
	// Sovereign: each Application's chart brings the database it needs, and
	// the Application's wait below is Ready only once that database is.
	for i := range depSlugs {
		idx := stepIdx + i
		h.markStep(ctx, provisionID, idx, prov.Steps[idx].Name, "running")
		h.completeStepWithMessage(ctx, provisionID, tenantID, idx, prov.Steps[idx].Name, totalSteps,
			"provided by the Application's own chart")
	}
	stepIdx += len(depSlugs)

	// --- Steps: Parallel app deploys ---
	// All apps start their wait at the same time. Each goroutine updates its
	// own step index; the main waits for the group. A product without an
	// Application on this Sovereign (applicationOfProduct) has nothing to wait
	// for: catalyst-api installs nothing for it, and the step says so.
	var wg sync.WaitGroup
	var failed atomic.Bool
	appStartIdx := stepIdx
	for i, appSlug := range appSlugs {
		idx := appStartIdx + i
		stepName := prov.Steps[idx].Name
		h.markStep(ctx, provisionID, idx, stepName, "running")
		if sentence := leftOutSentence(appSlug, stepName); sentence != "" {
			h.completeStepAs(ctx, provisionID, tenantID, idx, totalSteps,
				store.ProvisionStep{Name: stepName, Message: sentence, LeftOut: true})
			continue
		}
		wg.Add(1)
		go func(appSlug, stepName string, stepIdx int) {
			defer wg.Done()
			refused, err := h.waitForOrderedApp(ctx, tenantID, hostNS, appSlug, appReadyTimeout, func(sentence string) {
				h.markStepWithMessage(ctx, provisionID, stepIdx, stepName, "running", sentence)
			})
			if err != nil {
				failed.Store(true)
				h.failStep(ctx, provisionID, tenantID, stepIdx, stepName, err.Error())
				return
			}
			if refused != "" { // this app's part ends here, the order goes on
				h.writeFailedStep(ctx, provisionID, stepIdx, store.ProvisionStep{Name: stepName, Message: refused, LeftOut: true})
				return
			}
			h.completeStep(ctx, provisionID, tenantID, stepIdx, stepName, totalSteps)
		}(appSlug, stepName, idx)
	}
	wg.Wait()
	stepIdx += len(appSlugs)

	if failed.Load() {
		h.failProvision(ctx, provisionID, tenantID, appStartIdx, "one or more apps failed to become ready")
		return
	}

	// --- Step: TLS ---
	// Each Application's chart requests the certificate of its own host; the
	// Organization has no certificate of the funnel's to wait for.
	tlsStepIdx := stepIdx
	h.markStep(ctx, provisionID, tlsStepIdx, prov.Steps[tlsStepIdx].Name, "running")
	h.completeStepWithMessage(ctx, provisionID, tenantID, tlsStepIdx, prov.Steps[tlsStepIdx].Name, totalSteps,
		"each Application requests the certificate of its own host")
	stepIdx++

	// --- Step: Final health check ---
	healthStepIdx := stepIdx
	h.markStep(ctx, provisionID, healthStepIdx, prov.Steps[healthStepIdx].Name, "running")
	if err := h.waitForAnyPod(ctx, hostNS, 2*time.Minute); err != nil {
		h.failStep(ctx, provisionID, tenantID, healthStepIdx, prov.Steps[healthStepIdx].Name, err.Error())
		h.failProvision(ctx, provisionID, tenantID, healthStepIdx, "no running pods after provisioning")
		return
	}
	h.completeStep(ctx, provisionID, tenantID, healthStepIdx, prov.Steps[healthStepIdx].Name, totalSteps)

	h.completeProvision(ctx, provisionID, tenantID, subdomain)
}

// --- step tracking helpers ---

func (h *Handler) markStep(ctx context.Context, provisionID string, idx int, name, status string) {
	h.markStepWithMessage(ctx, provisionID, idx, name, status, "")
}

func (h *Handler) markStepWithMessage(ctx context.Context, provisionID string, idx int, name, status, message string) {
	step := store.ProvisionStep{
		Name:      name,
		Status:    status,
		Message:   message,
		StartedAt: time.Now().UTC(),
	}
	if err := h.provisions().UpdateStep(ctx, provisionID, idx, step); err != nil {
		slog.Error("failed to update step", "step", idx, "status", status, "error", err)
	}
}

func (h *Handler) completeStep(ctx context.Context, provisionID, tenantID string, idx int, name string, totalSteps int) {
	h.completeStepWithMessage(ctx, provisionID, tenantID, idx, name, totalSteps, "ok")
}

func (h *Handler) completeStepWithMessage(ctx context.Context, provisionID, tenantID string, idx int, name string, totalSteps int, message string) {
	h.completeStepAs(ctx, provisionID, tenantID, idx, totalSteps, store.ProvisionStep{Name: name, Message: message})
}

// completeStepAs writes step as completed now and rolls the progress up.
func (h *Handler) completeStepAs(ctx context.Context, provisionID, tenantID string, idx, totalSteps int, step store.ProvisionStep) {
	name := step.Name
	step.Status, step.DoneAt = "completed", time.Now().UTC()
	if err := h.provisions().UpdateStep(ctx, provisionID, idx, step); err != nil {
		slog.Error("failed to complete step", "step", idx, "error", err)
	}

	// Compute progress as completed-steps / total, so parallel completions
	// roll up correctly.
	p, err := h.provisions().GetProvision(ctx, provisionID)
	if err == nil && p != nil {
		completed := 0
		for _, s := range p.Steps {
			if s.Status == "completed" {
				completed++
			}
		}
		progress := (completed * 100) / totalSteps
		h.updateProgress(ctx, provisionID, progress)

		// A step that is not kept is only logged: the row holds the progress too.
		if err := h.publishEvent(ctx, "provision.step", tenantID, map[string]string{
			"provision_id": provisionID,
			"step_index":   fmt.Sprintf("%d", idx),
			"step_name":    name,
			"progress":     fmt.Sprintf("%d", progress),
		}); err != nil {
			slog.Error("a step is not announced", "provision_id", provisionID, "step", name, "error", err)
		}

		slog.Info("provisioning step completed",
			"provision_id", provisionID,
			"step", name,
			"progress", progress,
		)
	}
}

// failStep marks a single step as failed without failing the whole provision.
// Used by sibling parallel workers so the UI sees which app broke.
func (h *Handler) failStep(ctx context.Context, provisionID, tenantID string, idx int, name, message string) {
	h.writeFailedStep(ctx, provisionID, idx, store.ProvisionStep{Name: name, Message: message})
}

// writeFailedStep writes step as failed now.
func (h *Handler) writeFailedStep(ctx context.Context, provisionID string, idx int, step store.ProvisionStep) {
	message := step.Message
	step.Status, step.DoneAt = "failed", time.Now().UTC()
	// #5646 — every caller here passes a RAW Go error (`err.Error()`), and
	// this field is printed verbatim to a paying customer by
	// ProvisioningTimeline.svelte. Those errors are assembled at runtime out
	// of Kubernetes object names (`tenant-<slug>-kubeconfig`), so without
	// this boundary the banned term reaches the funnel from an OBJECT NAME
	// rather than from any string literal — the #5435 class, which no source
	// grep can see. The unabridged error still goes to the log line below.
	step.Message = customerFacingMessage(message)
	if err := h.provisions().UpdateStep(ctx, provisionID, idx, step); err != nil {
		slog.Error("failed to mark step as failed", "step", idx, "error", err)
	}
	slog.Error("provisioning step failed", "provision_id", provisionID, "step", step.Name, "error", message)
}

// failProvision marks a provision and its current step as failed and publishes
// provision.failed so downstream services can react. When the launch was refused
// or replaced its owner already has the reason, and a second one would replace
// the true cause with a timeout: then nothing is said (writeEnd).
func (h *Handler) failProvision(ctx context.Context, provisionID, tenantID string, stepIndex int, message string) {
	slog.Error("provisioning failed", "provision_id", provisionID, "step", stepIndex, "error", message)
	h.persist("provision "+provisionID, func() error {
		p, err := h.provisions().GetProvision(ctx, provisionID)
		if err != nil {
			return err
		}
		if p == nil {
			slog.Error("the failed provision has no record", "provision_id", provisionID)
			return nil
		}
		markProvisionFailed(p, stepIndex, message)
		return h.publishEvent(ctx, "provision.failed", tenantID, endOfLaunch(p, map[string]string{"error": message}), endOf(p))
	})
}

// completedStepProgress returns the percent of steps that are in the terminal
// "completed" state. Because a failing (or still-running) provision always has
// at least one non-completed step, the result is guaranteed < 100 — which is
// exactly the property #5646's failProvision relies on to enforce the
// progress == 100 ⟺ status == "completed" invariant. Empty step list → 0.
func completedStepProgress(steps []store.ProvisionStep) int {
	if len(steps) == 0 {
		return 0
	}
	completed := 0
	for _, s := range steps {
		if s.Status == "completed" {
			completed++
		}
	}
	return (completed * 100) / len(steps)
}

func (h *Handler) updateProgress(ctx context.Context, provisionID string, progress int) {
	if err := h.provisions().SetProgress(ctx, provisionID, progress); err != nil {
		slog.Error("failed to record the progress", "provision_id", provisionID, "error", err)
	}
}

// publishEvent keeps the event in the outbox and sends it as soon as the broker
// takes it (outbox.go). An error means that it was not kept: the caller must not
// go on as if it were said. tells names what the event tells, when that is not
// the answer to the received event being handled.
func (h *Handler) publishEvent(ctx context.Context, eventType, tenantID string, data any, tells ...ending) error {
	event, err := events.NewEvent(eventType, "provisioning", tenantID, data)
	if err != nil {
		return fmt.Errorf("create %s: %w", eventType, err)
	}
	return h.record(ctx, event, tells)
}

// buildProvisionSteps returns the provisioning timeline exactly as the funnel
// draws it, for the given dependency slugs and application ids.
//
// Extracted from startProvisioning for ONE reason (#5769): the #5646 guard
// asserting no banned term reaches a customer's screen had no producer to call,
// so it transcribed this list into the test file. A transcript cannot detect a
// change to the thing it transcribes — putting "Creating tenant" back into the
// producer left that guard green. The guard now calls this function, so the
// names it checks are the names that ship.
//
// Pure: no receiver, no I/O, no clock. The caller resolves depSlugs/appNames
// from the catalog first, which is the part that needs a cluster.
func buildProvisionSteps(depSlugs, apps []string, appNames map[string]string) []store.ProvisionStep {
	steps := []store.ProvisionStep{
		{Name: "Creating Organization", Status: "pending"},
		{Name: "Committing manifests to Git", Status: "pending"},
		{Name: "Provisioning vCluster", Status: "pending"},
	}
	for _, dep := range depSlugs {
		steps = append(steps, store.ProvisionStep{
			Name:   fmt.Sprintf("Installing %s (dependency)", dep),
			Status: "pending",
		})
	}
	for _, appID := range apps {
		steps = append(steps, store.ProvisionStep{
			Name:   deployStepPrefix + appDisplayName(appNames, appID),
			Status: "pending",
		})
	}
	return append(steps,
		store.ProvisionStep{Name: "Configuring TLS certificates", Status: "pending"},
		store.ProvisionStep{Name: "Running health checks", Status: "pending"},
	)
}

// markProvisionFailed applies the terminal failed state to p: paints the step
// red with customer-safe copy, sets the run status, and recomputes progress.
//
// Extracted from failProvision for #5646. The progress recompute below was
// previously inline and therefore unguarded — deleting the single line
// `p.Progress = completedStepProgress(p.Steps)` left the whole package green,
// because the only test on this behaviour exercised completedStepProgress (the
// helper) and nothing asserted the failure path CALLS it. Same shape as #5767's
// drain: the helper was tested, the wiring was not.
//
// Pure: mutates p, no store, no publish, no receiver — so a test can assert the
// invariant directly instead of standing up a fake Mongo and event bus.
//
// The invariant the funnel UI relies on: progress == 100 ⟺ status == completed.
func markProvisionFailed(p *store.Provision, stepIndex int, message string) {
	if stepIndex < len(p.Steps) && p.Steps[stepIndex].Status != "failed" {
		p.Steps[stepIndex].Status = "failed"
		// #5646 — same customer-facing field as failStep. Several callers wrap a
		// raw error into this message (`vcluster not ready: %s`,
		// `vcluster kubeconfig not ready: %s`), so it carries the same
		// runtime-object-name exposure and gets the same boundary.
		p.Steps[stepIndex].Message = customerFacingMessage(message)
		p.Steps[stepIndex].DoneAt = time.Now().UTC()
	}

	p.Status = "failed"
	// A concurrent pod-truth reconcile (or an earlier step-completion roll-up)
	// can have left Progress at 100 just before this failure lands; without
	// recomputing it the customer sees a FULL progress bar sitting above
	// "Provisioning didn't finish". Recompute from the steps that ACTUALLY
	// completed — the failed / still-pending steps are excluded, so on a failed
	// run this is always < 100.
	p.Progress = completedStepProgress(p.Steps)
}
