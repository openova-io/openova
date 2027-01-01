package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// ListJobs handles GET /provisioning/jobs?tenant_id=X&limit=N. Returns the
// tenant's day-2 install/uninstall jobs newest-first so the console Jobs page
// can render them alongside the initial tenant provision. Only a member of the
// Organization, of any role, reads them.
func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request) {
	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" {
		respond.Error(w, http.StatusBadRequest, "tenant_id is required")
		return
	}
	if _, refusal := h.callerRole(r, tenantID); refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	jobs, err := h.jobs().ListJobsByTenant(r.Context(), tenantID, limit)
	if err != nil {
		slog.Error("list jobs", "tenant_id", tenantID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to list jobs")
		return
	}
	respond.OK(w, jobs)
}

// jobStore is the part of the store the day-2 Jobs use.
type jobStore interface {
	CreateJobIfAbsent(ctx context.Context, j *store.Job) error
	GetJobByIdempotencyKey(ctx context.Context, key string) (*store.Job, error)
	ClaimJob(ctx context.Context, id string, seen time.Time) (bool, error)
	UpdateJob(ctx context.Context, id string, j *store.Job) error
	UpdateJobStep(ctx context.Context, jobID string, stepIndex int, step store.JobStep) error
	ListJobsByTenant(ctx context.Context, tenantID string, limit int) ([]store.Job, error)
	TakeAbandonedJob(ctx context.Context, before time.Time) (*store.Job, error)
	JobsBesideAppRequest(ctx context.Context, tenantID string, request int64) ([]store.Job, error)
	ForgetJobs(ctx context.Context, before time.Time, keep []string) (int64, error)
}

func (h *Handler) jobs() jobStore {
	if h.Jobs != nil {
		return h.Jobs
	}
	return h.Store
}

// day2AttemptLease is how long a running attempt holds its Job: a delivery
// that finds the first step running and the Job moved within the lease naks
// (the attempt is still asking catalyst-api); after it, the attempt is taken
// to have died with its process and the Job is claimed again.
const day2AttemptLease = 20 * time.Minute

// jobCompleted: the change of j is done — the Job ended (succeeded or
// failed), or its first step completed (catalyst-api committed the change and
// the wait runs). Only a completed Job drops a redelivery as a duplicate.
func jobCompleted(j *store.Job) bool {
	return j.Status == "succeeded" || j.Status == "failed" || len(j.Steps) == 0 || j.Steps[0].Status == "completed"
}

// openJob takes the Job of one day-2 change (keyed by its IdempotencyKey, one
// per click, carried by both transports, issue #71) for one attempt of its
// first step. fresh is created with that step running when no Job has the
// key. drop: the Job is completed and this dispatch is a duplicate. An error
// leaves the change to a later delivery: the Job could not be read, or
// another attempt holds it.
func (h *Handler) openJob(ctx context.Context, fresh *store.Job) (job *store.Job, drop bool, err error) {
	now := time.Now().UTC()
	fresh.Status = "running"
	fresh.Steps[0].Status, fresh.Steps[0].StartedAt = "running", now
	err = h.jobs().CreateJobIfAbsent(ctx, fresh)
	if err == nil {
		return fresh, false, nil
	}
	if !errors.Is(err, store.ErrJobExists) {
		return nil, false, err
	}
	job, err = h.jobs().GetJobByIdempotencyKey(ctx, fresh.IdempotencyKey)
	switch {
	case err != nil:
		return nil, false, err
	case job == nil:
		return nil, false, fmt.Errorf("the Job of %s cannot be read", fresh.IdempotencyKey)
	case jobCompleted(job):
		return job, true, nil
	case attemptRuns(job, now):
		return nil, false, fmt.Errorf("%s %s in %s: another attempt is asking catalyst-api; asked again later", job.Kind, job.AppSlug, job.TenantSlug)
	}
	claimed, err := h.jobs().ClaimJob(ctx, job.ID, job.UpdatedAt)
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		return nil, false, fmt.Errorf("%s %s in %s: another delivery took the Job first; asked again later", job.Kind, job.AppSlug, job.TenantSlug)
	}
	job.Status = "running"
	job.Steps[0].Status, job.Steps[0].StartedAt = "running", now
	return job, false, nil
}

// newInstallJob is a new install Job with the three steps the UI renders:
// the change committed, the pods ready, the install complete. openJob stores
// it.
func (h *Handler) newInstallJob(ctx context.Context, data appChangeData) *store.Job {
	appName := h.resolveSingleAppName(ctx, data.AppID, data.AppSlug)
	return &store.Job{
		TenantID:       data.TenantID,
		TenantSlug:     data.TenantSlug,
		Kind:           "install",
		AppSlug:        data.AppSlug,
		AppID:          data.AppID,
		AppName:        appName,
		IdempotencyKey: data.IdempotencyKey,
		DeployIDs:      data.DeployIDs,
		DeploySlugs:    data.DeploySlugs,
		AppRequest:     data.AppRequest,
		Status:         "pending",
		Steps: []store.JobStep{
			{Name: "Committing manifests to Git", Status: "pending"},
			{Name: fmt.Sprintf("Waiting for %s to be ready", appName), Status: "pending"},
			{Name: "Installation complete", Status: "pending"},
		},
	}
}

// newUninstallJob mirrors newInstallJob for the uninstall path. purged and
// retained list which backing-service slugs will / will not be dropped.
func (h *Handler) newUninstallJob(ctx context.Context, data appChangeData, purged, retained []string) *store.Job {
	appName := h.resolveSingleAppName(ctx, data.AppID, data.AppSlug)
	return &store.Job{
		TenantID:         data.TenantID,
		TenantSlug:       data.TenantSlug,
		Kind:             "uninstall",
		AppSlug:          data.AppSlug,
		AppID:            data.AppID,
		AppName:          appName,
		IdempotencyKey:   data.IdempotencyKey,
		AppRequest:       data.AppRequest,
		Status:           "pending",
		PurgedServices:   purged,
		RetainedServices: retained,
		Steps: []store.JobStep{
			{Name: "Removing manifests from Git", Status: "pending"},
			{Name: "Waiting for Flux to prune workloads", Status: "pending"},
			{Name: "Uninstall complete", Status: "pending"},
		},
	}
}

// markJobStep updates one step of a Job and bumps Status / Progress. When
// terminal is true the whole job's top-level Status is set to the same value
// (succeeded / failed).
func (h *Handler) markJobStep(ctx context.Context, job *store.Job, idx int, status, message string) {
	if !setJobStep(job, idx, status, message) {
		return
	}
	if err := h.jobs().UpdateJobStep(ctx, job.ID, idx, job.Steps[idx]); err != nil {
		slog.Error("update job step", "job_id", job.ID, "idx", idx, "error", err)
	}
}

// setJobStep is the change markJobStep makes, on the caller's record only. The
// steps of a Job's end are set this way: they are stored with the end.
func setJobStep(job *store.Job, idx int, status, message string) bool {
	if job == nil || job.ID == "" || idx < 0 || idx >= len(job.Steps) {
		return false
	}
	step := store.JobStep{
		Name:    job.Steps[idx].Name,
		Status:  status,
		Message: message,
	}
	if status == "running" {
		step.StartedAt = time.Now().UTC()
	} else if status == "completed" || status == "failed" {
		// Preserve started_at if already set.
		if !job.Steps[idx].StartedAt.IsZero() {
			step.StartedAt = job.Steps[idx].StartedAt
		}
		step.DoneAt = time.Now().UTC()
	}
	job.Steps[idx] = step
	return true
}

// finalizeJob stores the end of a Job that nobody is told about (endJob). An end
// that an event tells is stored with the event (endOfJob).
func (h *Handler) finalizeJob(ctx context.Context, job *store.Job, status, message string) {
	if job == nil || job.ID == "" {
		return
	}
	endJob(job, status, message)
	if err := h.jobs().UpdateJob(ctx, job.ID, job); err != nil {
		slog.Error("update job", "job_id", job.ID, "error", err)
	}
}

// endJob sets the job-level Status and Progress on the caller's record. Pass
// "succeeded" or "failed". The caller is responsible for setting all steps
// before calling this.
func endJob(job *store.Job, status, message string) {
	job.Status = status
	job.Progress = 100
	if status == "failed" {
		// Reflect the failure on the last running step if any.
		for i := range job.Steps {
			if job.Steps[i].Status == "running" || job.Steps[i].Status == "pending" {
				job.Steps[i].Status = "failed"
				if message != "" {
					job.Steps[i].Message = message
				}
				if job.Steps[i].StartedAt.IsZero() {
					job.Steps[i].StartedAt = time.Now().UTC()
				}
				job.Steps[i].DoneAt = time.Now().UTC()
				break
			}
		}
	}
}

// resolveSingleAppName returns a display name for an app, falling back to the
// slug when the catalog is unreachable.
func (h *Handler) resolveSingleAppName(ctx context.Context, appID, appSlug string) string {
	if names := h.resolveAppNames(ctx); names != nil {
		if n, ok := names[appID]; ok && n != "" {
			return n
		}
	}
	if appSlug != "" {
		return appSlug
	}
	return appID
}
