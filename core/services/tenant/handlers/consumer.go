package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// ConsumerHandler reacts to events from other services to keep tenant state
// in sync — e.g., marking a tenant "active" once provisioning completes.
type ConsumerHandler struct {
	Store records
	// failer is the test seam of onTenantFailed. Defaults to Store when nil.
	failer deletionFailer

	// unmarshalErrors is a process-local counter of malformed event payloads.
	// Exposed via MalformedPayloadCount for tests + future /metrics scraping.
	// It is a simple integer so there is no external dependency (counter-only
	// semantics line up with a Prometheus counter when #72 DLQ metric lands).
	unmarshalErrors atomic.Uint64
}

// deletionFailer is the narrow slice of the store onTenantFailed needs.
type deletionFailer interface {
	FailDeletion(ctx context.Context, id, sentence string) (bool, error)
}

func (c *ConsumerHandler) deletionFailer() deletionFailer {
	if c.failer != nil {
		return c.failer
	}
	return c.organizations()
}

// MalformedPayloadCount returns the number of events whose data payload
// failed json.Unmarshal since the process started. Safe for concurrent reads.
func (c *ConsumerHandler) MalformedPayloadCount() uint64 {
	return c.unmarshalErrors.Load()
}

// unmarshalPayload decodes event.Data into out. On failure it bumps the
// malformed-payload counter and logs at ERROR with a truncated payload head so
// operators can spot schema drift without drowning disk. Returns nil (i.e.
// "move on and commit the offset") in all cases: the event envelope itself
// parsed fine — the inner schema drifted, and blocking the partition on a
// poison pill would wedge every future tenant update. Issue #72 tracks DLQ;
// until that lands we log + count + commit, which is strictly better than the
// previous silent drop that wedged the console UI on "Installing…".
func (c *ConsumerHandler) unmarshalPayload(event *events.Event, kind string, out any) bool {
	if err := json.Unmarshal(event.Data, out); err != nil {
		c.unmarshalErrors.Add(1)
		slog.Error("tenant consumer: malformed event payload",
			"type", event.Type,
			"kind", kind,
			"tenant_id", event.TenantID,
			"event_id", event.ID,
			"error", err,
			"payload_head", payloadHead(event.Data, 256),
		)
		return false
	}
	return true
}

// payloadHead returns the first n bytes of raw as a string, with an ellipsis
// if truncated. Keeps log lines bounded for high-volume topics.
func payloadHead(raw []byte, n int) string {
	if len(raw) <= n {
		return string(raw)
	}
	return string(raw[:n]) + "…"
}

// Start subscribes to the given subscriber and dispatches events. The
// subscriber is the one main wired: events.MultiSubscriber on the NATS
// subjects `catalyst.provision.*`.
func (c *ConsumerHandler) Start(ctx context.Context, consumer events.BrokerSubscriber) error {
	slog.Info("starting tenant event consumer")
	return consumer.Subscribe(ctx, func(event *events.Event) error {
		switch event.Type {
		case "provision.completed":
			return c.onProvisionCompleted(ctx, c.organizations().Launches(), event)
		case "provision.failed":
			return c.onProvisionFailed(ctx, c.organizations().Launches(), event)
		case "provision.org_create_failed":
			return onOrgCreateFailed(ctx, c.organizations().Launches(), event)
		case "provision.app_ready":
			return c.onAppReady(ctx, event)
		case "provision.app_removed":
			return c.onAppRemoved(ctx, event)
		case "provision.app_failed":
			return c.onAppFailed(ctx, event)
		case "provision.tenant_removed":
			return c.onTenantRemoved(ctx, event)
		case "provision.tenant_failed":
			return c.onTenantFailed(ctx, event)
		default:
			return nil
		}
	})
}

// The three events that end a launch (completed, failed, org_create_failed) are
// delivered at least once and may come late. Each names the status and the mark
// of the launch it is about as conditions: the first one that fits ends the
// launch, a repeated one and one of an earlier launch change nothing, also when
// they meet: the store lets the changes of one Organization wait for each other.

func (c *ConsumerHandler) onProvisionCompleted(ctx context.Context, s launchStore, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var payload struct {
		LaunchRun string `json:"launch_run"`
	}
	c.unmarshalPayload(event, "provision.completed", &payload)
	// pending_payment too: the first launch has its workflow from billing's
	// order, which can end before the launch is written; and a launch may have
	// been announced although the broker's answer was lost. failed for the same
	// reason: this event says that this very launch runs.
	ended, err := store.LaunchEnded(ctx, s, event.TenantID, payload.LaunchRun, statusActive, "",
		statusProvisioning, statusPendingPayment, statusFailed)
	if err != nil {
		slog.Error("failed to mark tenant active", "tenant_id", event.TenantID, "error", err)
		return err
	}
	slog.Info("a launch is ready", "tenant_id", event.TenantID, "launch_run", payload.LaunchRun, "marked_active", ended)
	return nil
}

// onProvisionFailed: a tenant that failed already keeps its reason. The
// workflow of a refused launch gives up minutes later with a cause that says
// less.
//
// A paid order whose launch has not arrived here stays at pending_payment:
// that is the status billing's settlement launches from. The record keeps the
// reason and that it was given up, which the administrator's list shows and
// lets him launch, and which gives the launch a workflow of its own.
func (c *ConsumerHandler) onProvisionFailed(ctx context.Context, s launchStore, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var payload struct {
		Error     string `json:"error"`
		LaunchRun string `json:"launch_run"`
	}
	// Best-effort parse: a malformed payload is logged and counted by
	// unmarshalPayload and we continue without the detail.
	c.unmarshalPayload(event, "provision.failed", &payload)
	reason := payload.Error
	if reason == "" {
		reason = "provisioning did not finish"
	}
	status, err := store.LaunchGivenUp(ctx, s, event.TenantID, payload.LaunchRun, reason, launchStatuses)
	if err != nil {
		slog.Error("the failed launch was not written down", "tenant_id", event.TenantID, "error", err)
		return err
	}
	slog.Warn("a launch failed", "tenant_id", event.TenantID, "launch_run", payload.LaunchRun,
		"reason", reason, "status", status)
	return nil
}

// onOrgCreateFailed handles a launch that provisioning refused before the
// Organization existed. The tenant waited at provisioning for something that
// never comes; now it says failed and why, the owner gets a mail (notification
// service) and the administrator can launch it again (AdminUpdateStatus).
// Only a tenant that waits for this launch changes.
func onOrgCreateFailed(ctx context.Context, s launchStore, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var payload struct {
		Reason    string `json:"reason"`
		Error     string `json:"error"`
		LaunchRun string `json:"launch_run"`
	}
	if err := json.Unmarshal(event.Data, &payload); err != nil {
		slog.Error("tenant consumer: malformed event payload", "type", event.Type,
			"tenant_id", event.TenantID, "event_id", event.ID, "error", err)
	}
	reason := payload.Reason
	if reason == "" {
		reason = payload.Error
	}
	if reason == "" {
		reason = "provisioning refused the Organization"
	}
	ended, err := store.LaunchEnded(ctx, s, event.TenantID, payload.LaunchRun, statusFailed, reason, statusProvisioning)
	if err != nil {
		return err
	}
	slog.Error("the Organization of an order was not made", "tenant_id", event.TenantID,
		"reason", reason, "marked_failed", ended)
	return nil
}

// appEventPayload is the shape published by provisioning for per-app events.
type appEventPayload struct {
	AppSlug   string   `json:"app_slug"`
	AppID     string   `json:"app_id"`
	DeployIDs []string `json:"deploy_ids"`
	Action    string   `json:"action"`
	Error     string   `json:"error"`
	// AppRequest is the number of the install or uninstall this is the outcome
	// of; 0 from a provisioning service that does not send it yet.
	AppRequest int64 `json:"app_request"`
}

// endAppChange writes the outcome of an install or uninstall for the apps ids
// and returns how many took it. The number of the request decides which outcome
// is the last one; the time of the event only where there is no number. Never
// both for one event.
func (c *ConsumerHandler) endAppChange(ctx context.Context, event *events.Event, request int64, ids []string, became store.AppOutcome,
	apply func(ctx context.Context, tenantID, appID string, at time.Time) (bool, error)) (int, error) {
	if request == 0 {
		return c.applyToApps(ctx, event, ids, apply)
	}
	return c.endAppRequest(ctx, event, request, became, ids)
}

// endAppRequest writes the outcome of a request in one change of the record.
// For an app that somebody has asked something newer for since, it changes
// nothing: events come in any order and more than once.
func (c *ConsumerHandler) endAppRequest(ctx context.Context, event *events.Event, request int64, became store.AppOutcome, ids []string) (int, error) {
	var replaced []string
	_, err := c.organizations().Change(ctx, event.TenantID, store.Change{Edit: func(t *store.Tenant) error {
		replaced = t.AppRequestEnded(request, became, ids...)
		return nil
	}})
	switch {
	case errors.Is(err, store.ErrTenantNotFound):
		logWithoutEffect(event, event.TenantID, "")
		return 0, nil
	case err != nil:
		slog.Error("failed to write the outcome of an app", "type", event.Type, "tenant_id", event.TenantID, "app_ids", ids, "error", err)
		return 0, err
	}
	if len(replaced) > 0 {
		slog.Info("the outcome of a replaced request changes nothing", "type", event.Type,
			"tenant_id", event.TenantID, "app_ids", replaced, "app_request", request)
	}
	return len(ids) - len(replaced), nil
}

// onAppReady clears the "installing" / "uninstalling" state for the app so the
// console flips from "Installing…" to "Installed".
//
// On malformed payload we short-circuit without touching the store — the
// previous implementation swallowed the unmarshal error, then called
// ClearAppState(tenant, "") which is a no-op and left the console stuck on
// "Installing…" forever. Issue #73 fix: log + count + return early so the
// commit still happens (we don't want to re-deliver a poison pill) but the
// error is visible in logs and the /metrics counter.
func (c *ConsumerHandler) onAppReady(ctx context.Context, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var p appEventPayload
	if !c.unmarshalPayload(event, "provision.app_ready", &p) {
		return nil
	}
	ids := appIDs(p)
	if len(ids) == 0 {
		slog.Warn("provision.app_ready had no app ids — payload may be drifted",
			"tenant_id", event.TenantID, "event_id", event.ID)
		return nil
	}
	// Ensure every ready app id is in tenant.Apps — including backing
	// services (postgres/mysql/redis) that come along as dependencies
	// of user-selected apps. Without this the console Deployments tab
	// only shows user-selected apps and hides the backing services the
	// user's apps actually depend on. Observed live on tenant emrah5:
	// mysql + postgres pods running but no database cards in console
	// because tenant.Apps held only [wordpress, formbricks]. Issue #118.
	applied, err := c.endAppChange(ctx, event, p.AppRequest, ids, store.AppReady, c.organizations().ApplyAppReady)
	if applied > 0 {
		slog.Info("app ready", "tenant_id", event.TenantID, "app_id", p.AppID, "deploy_ids", p.DeployIDs)
	}
	return err
}

// onAppRemoved pulls the app from Apps and clears its AppStates entry so the
// console no longer lists it. Same malformed-payload discipline as onAppReady.
func (c *ConsumerHandler) onAppRemoved(ctx context.Context, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var p appEventPayload
	if !c.unmarshalPayload(event, "provision.app_removed", &p) {
		return nil
	}
	ids := appIDs(p)
	if len(ids) == 0 {
		slog.Warn("provision.app_removed had no app ids — payload may be drifted",
			"tenant_id", event.TenantID, "event_id", event.ID)
		return nil
	}
	applied, err := c.endAppChange(ctx, event, p.AppRequest, ids, store.AppRemoved, c.organizations().ApplyAppRemoved)
	if applied > 0 {
		slog.Info("app removed", "tenant_id", event.TenantID, "app_id", p.AppID, "deploy_ids", p.DeployIDs)
	}
	return err
}

// onAppFailed marks the app state as "failed" so the console can surface it.
// Same malformed-payload discipline as onAppReady — a malformed failure event
// is still a failure we need to know about, but we can't mutate state without
// valid IDs, so we log + count and move on.
func (c *ConsumerHandler) onAppFailed(ctx context.Context, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var p appEventPayload
	if !c.unmarshalPayload(event, "provision.app_failed", &p) {
		return nil
	}
	ids := appIDs(p)
	if len(ids) == 0 {
		slog.Warn("provision.app_failed had no app ids — payload may be drifted",
			"tenant_id", event.TenantID, "event_id", event.ID)
		return nil
	}
	applied, err := c.endAppChange(ctx, event, p.AppRequest, ids, store.AppFailed, c.organizations().ApplyAppFailed)
	if applied > 0 {
		slog.Warn("app failed", "tenant_id", event.TenantID, "app_id", p.AppID, "action", p.Action, "error", p.Error)
	}
	return err
}

// applyToApps applies the event to each application it names, one
// update per id, and returns how many took it. An id that already holds the
// outcome of an event of the same or a later time is left as it is. A store
// error is returned so the event is redelivered: the ids that took it the first
// time are then left alone and only the rest is done.
func (c *ConsumerHandler) applyToApps(
	ctx context.Context, event *events.Event, ids []string,
	apply func(ctx context.Context, tenantID, appID string, at time.Time) (bool, error),
) (int, error) {
	applied := 0
	for _, id := range ids {
		if id == "" {
			continue
		}
		ok, err := apply(ctx, event.TenantID, id, event.Timestamp)
		if err != nil {
			slog.Error("failed to apply app event", "type", event.Type,
				"tenant_id", event.TenantID, "app_id", id, "event_id", event.ID, "error", err)
			return applied, err
		}
		if !ok {
			logWithoutEffect(event, event.TenantID, id)
			continue
		}
		applied++
	}
	return applied, nil
}

// logWithoutEffect puts on record an event that changed nothing because the
// Organization is gone or already holds a newer state.
func logWithoutEffect(event *events.Event, tenantID, appID string) {
	slog.Warn("tenant consumer: event left without effect, the state is newer or the Organization is gone",
		"type", event.Type, "event_id", event.ID, "event_time", event.Timestamp,
		"tenant_id", tenantID, "app_id", appID)
}

// onTenantRemoved fires once provisioning has fully torn the tenant down
// (Flux CRs deleted, Git pruned, namespace gone). We now hard-delete the
// tenant record so the console/admin lists stop showing it.
func (c *ConsumerHandler) onTenantRemoved(ctx context.Context, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	// An Organization that an administrator restored in the meantime keeps its
	// record and members.
	removed, err := c.organizations().Remove(ctx, event.TenantID)
	if err != nil {
		slog.Error("failed to hard-delete tenant record", "tenant_id", event.TenantID, "error", err)
		return err
	}
	if !removed {
		logWithoutEffect(event, event.TenantID, "")
		return nil
	}
	slog.Info("tenant record removed", "tenant_id", event.TenantID)
	return nil
}

// onTenantFailed fires when provisioning could not delete the Organization, for
// example because the control plane refused it: the Organization still runs. The
// record stays and says so to its owner, instead of standing as "deleted".
// provision.tenant_failed also reports other failures; only a deletion is read
// here.
func (c *ConsumerHandler) onTenantFailed(ctx context.Context, event *events.Event) error {
	if event.TenantID == "" {
		return nil
	}
	var p struct {
		Action string `json:"action"`
		Error  string `json:"error"`
	}
	if !c.unmarshalPayload(event, "provision.tenant_failed", &p) || p.Action != "delete" {
		return nil
	}
	changed, err := c.deletionFailer().FailDeletion(ctx, event.TenantID, p.Error)
	if err != nil {
		slog.Error("failed to mark the deletion as failed", "tenant_id", event.TenantID, "error", err)
		return err
	}
	slog.Warn("tenant deletion failed", "tenant_id", event.TenantID, "record_changed", changed, "reason", p.Error)
	return nil
}

// appIDs returns the set of IDs to reconcile from a payload. Prefers
// DeployIDs (newly-installed set) and falls back to AppID (single-app action).
func appIDs(p appEventPayload) []string {
	if len(p.DeployIDs) > 0 {
		return p.DeployIDs
	}
	if p.AppID != "" {
		return []string{p.AppID}
	}
	return nil
}
