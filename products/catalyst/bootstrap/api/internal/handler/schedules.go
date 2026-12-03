// Package handler — schedules.go: ad-hoc CronJob schedules from the
// sovereign-admin console (epic #6703 P4b, "New schedule").
//
// REST surface:
//
//	POST   /api/v1/sovereigns/{id}/schedules                — create an ad-hoc schedule
//	PATCH  /api/v1/sovereigns/{id}/schedules/{ns}/{name}    — change schedule / timeZone / suspend
//	DELETE /api/v1/sovereigns/{id}/schedules/{ns}/{name}    — delete an ad-hoc schedule
//
// # What an ad-hoc schedule IS
//
// A real batch/v1 CronJob, nothing synthetic (GLOSSARY: real engine names
// throughout). It is CLONED from an existing CronJob's jobTemplate — the
// operator picks the work (a Blueprint's cron, e.g. openbao-snapshot-save)
// and gives it a second cadence ("also at 12:00 on
// weekdays"). The console never authors a pod spec: the template, its
// images, service account and secrets are the source's, verbatim, so the
// clone can only ever do what the source already does.
//
// # Where it is written (CTL-224)
//
// Nothing here writes to the cluster. Create, update and delete commit the
// CronJob's file, clusters/<fqdn>/intent/schedules/<namespace>/<name>.yaml
// of the fleet repository, and the Kustomization sovereign-intent applies
// it in the writer region (package intent, schedules.go). The file carries
// `app.kubernetes.io/managed-by: flux` (true: Flux applies it; the label
// the Kyverno `flux-managed` policy admits a CronJob on), the source's
// release attribution labels (catalyst.openova.io/{blueprint,component},
// …) and two origin labels that mark it as the console's own:
//
//	catalyst.openova.io/schedule-origin: console
//	catalyst.openova.io/schedule-source: <source CronJob name>
//
// Only a CronJob carrying schedule-origin=console may be edited or deleted
// here. A chart-declared CronJob is owned by its Blueprint and changes in
// Git (the HelmRelease values), never from this surface — the edit/delete
// handlers answer 409 not-console-schedule for it.
//
// # Lifecycle
//
// The file holds no ownerReference (a UID is the cluster's, not Git's):
// deleting the file deletes the schedule.
package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// ── Contract constants ──────────────────────────────────────────────

const (
	// scheduleOriginLabel marks a CronJob the console created; only these
	// are editable/deletable through this surface.
	scheduleOriginLabel   = intent.ScheduleOriginLabel
	scheduleOriginConsole = intent.ScheduleOriginConsole
	// scheduleSourceLabel names the CronJob whose jobTemplate was cloned.
	scheduleSourceLabel = "catalyst.openova.io/schedule-source"
	// scheduleCreatedByAnnotation / scheduleSourceAnnotation — audit.
	scheduleCreatedByAnnotation = "catalyst.openova.io/schedule-created-by"
	scheduleSourceAnnotation    = "catalyst.openova.io/schedule-source"

	// maxCronJobNameLen — the apiserver's own limit for a CronJob name
	// (52), so the controller's "<name>-<10-digit minute>" child Job
	// names fit the 63-char label limit.
	maxCronJobNameLen = 52
)

// scheduleAttributionLabels are the source CronJob's metadata labels that
// are copied onto a clone: release attribution (what Blueprint/Helm
// release the work belongs to) — true of the clone too. Ownership markers
// (`app.kubernetes.io/managed-by`, the `meta.helm.sh/*` annotations, the
// `kustomize.toolkit.fluxcd.io/*` labels Flux sets on what it applies) are
// NOT copied: the clone is neither Helm's nor the source's Kustomization's.
var scheduleAttributionLabels = []string{
	"helm.toolkit.fluxcd.io/name",
	"helm.toolkit.fluxcd.io/namespace",
	"catalyst.openova.io/blueprint",
	"catalyst.openova.io/component",
	"app.kubernetes.io/name",
	"app.kubernetes.io/instance",
	"app.kubernetes.io/part-of",
}

// scheduleSpecFieldsToCopy are the source CronJob spec fields a clone
// inherits besides jobTemplate. schedule / timeZone / suspend are the
// clone's own.
var scheduleSpecFieldsToCopy = []string{
	"concurrencyPolicy",
	"startingDeadlineSeconds",
	"successfulJobsHistoryLimit",
	"failedJobsHistoryLimit",
}

// ── Wire shapes ─────────────────────────────────────────────────────

// scheduleCreateRequest is the body of POST /schedules.
type scheduleCreateRequest struct {
	// SourceNamespace / SourceName — the CronJob whose jobTemplate is
	// cloned. The clone lands in the SAME namespace (the template's
	// service account, secrets and config live there).
	SourceNamespace string `json:"sourceNamespace"`
	SourceName      string `json:"sourceName"`
	// Name — the new CronJob's name (DNS-1123 label, ≤52 chars).
	Name string `json:"name"`
	// Schedule — standard 5-field cron or a @macro.
	Schedule string `json:"schedule"`
	// TimeZone — optional IANA zone for the schedule (batch/v1 timeZone).
	TimeZone string `json:"timeZone,omitempty"`
	// Suspend — create suspended (defaults to false).
	Suspend *bool `json:"suspend,omitempty"`
}

// scheduleUpdateRequest is the body of PATCH /schedules/{ns}/{name}. Every
// field is optional; absent fields are left as they are. TimeZone "" with
// ClearTimeZone=true removes the zone.
type scheduleUpdateRequest struct {
	Schedule      *string `json:"schedule,omitempty"`
	TimeZone      *string `json:"timeZone,omitempty"`
	Suspend       *bool   `json:"suspend,omitempty"`
	ClearTimeZone bool    `json:"clearTimeZone,omitempty"`
}

// scheduleResponse is the wire shape every handler here returns.
type scheduleResponse struct {
	Namespace       string `json:"namespace"`
	Name            string `json:"name"`
	Schedule        string `json:"schedule"`
	TimeZone        string `json:"timeZone,omitempty"`
	Suspend         bool   `json:"suspend"`
	Origin          string `json:"origin"`
	SourceNamespace string `json:"sourceNamespace,omitempty"`
	SourceName      string `json:"sourceName,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	UID             string `json:"uid,omitempty"`
}

// ── Validation ──────────────────────────────────────────────────────

var dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validateScheduleName enforces the apiserver's CronJob name rules so the
// operator gets a 400 with a readable reason instead of an apiserver
// Invalid they cannot act on.
func validateScheduleName(name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if len(name) > maxCronJobNameLen {
		return fmt.Errorf("name %q is longer than %d characters (a CronJob name must leave room for its child Job suffix)", name, maxCronJobNameLen)
	}
	if !dns1123Label.MatchString(name) {
		return fmt.Errorf("name %q must be a DNS-1123 label: lowercase letters, digits and '-', starting and ending alphanumeric", name)
	}
	return nil
}

var cronMacros = map[string]struct{}{
	"@yearly": {}, "@annually": {}, "@monthly": {}, "@weekly": {},
	"@daily": {}, "@midnight": {}, "@hourly": {},
}

var cronMonthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}
var cronDowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// validateCronSchedule checks a 5-field cron expression (or a supported
// @macro) the way the CronJob controller's parser will, so a typo is a 400
// here rather than an opaque apiserver Invalid. Grammar per field: `*`,
// a value, a range `a-b`, each optionally `/step`, comma-joined; month
// and day-of-week also accept their three-letter names. `@reboot` has no
// wall-clock schedule and is refused.
func validateCronSchedule(expr string) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return fmt.Errorf("schedule is required")
	}
	if strings.HasPrefix(expr, "@") {
		if _, ok := cronMacros[strings.ToLower(expr)]; ok {
			return nil
		}
		return fmt.Errorf("unsupported schedule macro %q", expr)
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return fmt.Errorf("schedule %q must have 5 fields (minute hour day-of-month month day-of-week), got %d", expr, len(fields))
	}
	specs := []struct {
		label    string
		min, max int
		names    map[string]int
	}{
		{"minute", 0, 59, nil},
		{"hour", 0, 23, nil},
		{"day-of-month", 1, 31, nil},
		{"month", 1, 12, cronMonthNames},
		{"day-of-week", 0, 7, cronDowNames},
	}
	for i, f := range fields {
		if err := validateCronField(f, specs[i].min, specs[i].max, specs[i].names); err != nil {
			return fmt.Errorf("schedule %q: %s field: %w", expr, specs[i].label, err)
		}
	}
	return nil
}

func validateCronField(raw string, min, max int, names map[string]int) error {
	atoi := func(s string) (int, error) {
		if names != nil {
			if v, ok := names[strings.ToLower(s)]; ok {
				return v, nil
			}
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number", s)
		}
		return n, nil
	}
	for _, item := range strings.Split(raw, ",") {
		if item == "" {
			return fmt.Errorf("empty list item in %q", raw)
		}
		rangePart := item
		if slash := strings.IndexByte(item, '/'); slash >= 0 {
			rangePart = item[:slash]
			step, err := strconv.Atoi(item[slash+1:])
			if err != nil || step <= 0 {
				return fmt.Errorf("bad step in %q", item)
			}
		}
		if rangePart == "*" || rangePart == "?" {
			continue
		}
		lo, hi := rangePart, rangePart
		if dash := strings.IndexByte(rangePart, '-'); dash >= 0 {
			lo, hi = rangePart[:dash], rangePart[dash+1:]
		}
		a, err := atoi(lo)
		if err != nil {
			return err
		}
		b, err := atoi(hi)
		if err != nil {
			return err
		}
		if a < min || a > max || b < min || b > max {
			return fmt.Errorf("%q is outside %d-%d", item, min, max)
		}
		if a > b {
			return fmt.Errorf("inverted range %q", item)
		}
	}
	return nil
}

// validateTimeZone accepts "" (controller clock) or an IANA zone name.
func validateTimeZone(tz string) error {
	if tz == "" {
		return nil
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("timeZone %q is not a known IANA zone", tz)
	}
	return nil
}

// ── Handlers ────────────────────────────────────────────────────────

// HandleScheduleCreate — POST /api/v1/sovereigns/{id}/schedules
func (h *Handler) HandleScheduleCreate(w http.ResponseWriter, r *http.Request) {
	clusterID := strings.TrimSpace(chi.URLParam(r, "id"))
	if clusterID == "" {
		writeBadRequest(w, "missing-cluster", "id path parameter is required")
		return
	}
	clusterID = h.resolveChrootClusterID(clusterID)
	if !h.requireResourceMutationAuth(w, r) {
		return
	}
	var body scheduleCreateRequest
	if !decodeMutationBody(w, r, &body) {
		return
	}
	body.SourceNamespace = strings.TrimSpace(body.SourceNamespace)
	body.SourceName = strings.TrimSpace(body.SourceName)
	body.Name = strings.TrimSpace(body.Name)
	body.Schedule = strings.TrimSpace(body.Schedule)
	body.TimeZone = strings.TrimSpace(body.TimeZone)
	if body.SourceNamespace == "" || body.SourceName == "" {
		writeBadRequest(w, "missing-source", "sourceNamespace and sourceName are required — an ad-hoc schedule clones an existing CronJob's jobTemplate")
		return
	}
	if err := validateScheduleName(body.Name); err != nil {
		writeBadRequest(w, "invalid-name", err.Error())
		return
	}
	if body.Name == body.SourceName {
		writeBadRequest(w, "invalid-name", "the new schedule needs a name different from its source CronJob")
		return
	}
	if err := validateCronSchedule(body.Schedule); err != nil {
		writeBadRequest(w, "invalid-schedule", err.Error())
		return
	}
	if err := validateTimeZone(body.TimeZone); err != nil {
		writeBadRequest(w, "invalid-timezone", err.Error())
		return
	}

	d, err := intent.SchedulesReady(r.Context(), h.scheduleIntent, clusterID)
	if err != nil {
		writeScheduleRefusal(w, err)
		return
	}
	source := d.Cache.Get(d.ClusterID, "cronjob", body.SourceNamespace, body.SourceName)
	if source == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "source-not-found", "detail": fmt.Sprintf("CronJob %s/%s not found", body.SourceNamespace, body.SourceName)})
		return
	}

	clone, err := buildScheduleClone(source, body, clusterwrite.Actor(auth.ClaimsFromContext(r.Context()), r))
	if err != nil {
		writeBadRequest(w, "invalid-source", err.Error())
		return
	}
	out, err := intent.CreateSchedule(r.Context(), d, clone, intentAuthor(r.Context()), gitwrite.ViaAPI)
	if err != nil {
		writeScheduleRefusal(w, err)
		return
	}
	answerSchedule(w, d, out, http.StatusCreated, nil)
}

// SetScheduleIntent wires the schedule routes to Git (CTL-224).
func (h *Handler) SetScheduleIntent(f func(context.Context) (intent.Deps, error)) {
	h.scheduleIntent = f
}

// answerSchedule answers a committed change: status with the CronJob as the
// cluster holds it once applied (gone, the body of a delete), else 202.
func answerSchedule(w http.ResponseWriter, d intent.Deps, out intent.Outcome, status int, gone map[string]any) {
	var body any
	if cj := intent.Object(d, out); cj != nil && gone == nil {
		body = scheduleResponseFrom(cj)
	} else if out.State == "" && gone != nil {
		body = gone
	}
	intent.Answer(w, out, intent.OfferRepo, status, body)
}

// writeScheduleRefusal answers a refused change with the codes the routes
// answered before they moved to Git, and convention 4.5 otherwise.
func writeScheduleRefusal(w http.ResponseWriter, err error) {
	status, code := http.StatusConflict, ""
	switch {
	case errors.Is(err, intent.ErrScheduleExists):
		code = "schedule-exists"
	case errors.Is(err, intent.ErrNotConsoleSchedule):
		code = "not-console-schedule"
	case errors.Is(err, intent.ErrOtherCluster):
		code = "not-intent-cluster"
	case errors.Is(err, gitwrite.ErrNotFound):
		status, code = http.StatusNotFound, "schedule-not-found"
	default:
		intent.WriteRefusal(w, err)
		return
	}
	writeJSON(w, status, map[string]string{"error": code, "detail": err.Error()})
}

// buildScheduleClone assembles the ad-hoc CronJob from the source and the
// request. Pure — unit-tested without a client.
func buildScheduleClone(source *unstructured.Unstructured, req scheduleCreateRequest, createdBy string) (*unstructured.Unstructured, error) {
	jobTemplate, found, err := unstructured.NestedMap(source.Object, "spec", "jobTemplate")
	if err != nil || !found {
		return nil, fmt.Errorf("source CronJob %s/%s has no spec.jobTemplate", source.GetNamespace(), source.GetName())
	}
	spec := map[string]any{
		"schedule":    req.Schedule,
		"jobTemplate": jobTemplate,
		"suspend":     req.Suspend != nil && *req.Suspend,
	}
	if req.TimeZone != "" {
		spec["timeZone"] = req.TimeZone
	}
	for _, f := range scheduleSpecFieldsToCopy {
		if v, ok, _ := unstructured.NestedFieldCopy(source.Object, "spec", f); ok {
			spec[f] = v
		}
	}

	labels := map[string]any{}
	srcLabels := source.GetLabels()
	for _, k := range scheduleAttributionLabels {
		if v, ok := srcLabels[k]; ok && v != "" {
			labels[k] = v
		}
	}
	labels[scheduleOriginLabel] = scheduleOriginConsole
	labels[scheduleSourceLabel] = source.GetName()

	annotations := map[string]any{
		scheduleSourceAnnotation: source.GetNamespace() + "/" + source.GetName(),
	}
	if createdBy != "" {
		annotations[scheduleCreatedByAnnotation] = createdBy
	}

	metadata := map[string]any{
		"name":        req.Name,
		"namespace":   source.GetNamespace(),
		"labels":      labels,
		"annotations": annotations,
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "CronJob",
		"metadata":   metadata,
		"spec":       spec,
	}}, nil
}

// HandleScheduleUpdate — PATCH /api/v1/sovereigns/{id}/schedules/{ns}/{name}
func (h *Handler) HandleScheduleUpdate(w http.ResponseWriter, r *http.Request) {
	clusterID, ns, name := strings.TrimSpace(chi.URLParam(r, "id")), strings.TrimSpace(chi.URLParam(r, "ns")), strings.TrimSpace(chi.URLParam(r, "name"))
	if clusterID == "" || ns == "" || name == "" {
		writeBadRequest(w, "missing-path-params", "id, ns and name are required")
		return
	}
	if !h.requireResourceMutationAuth(w, r) {
		return
	}
	var body scheduleUpdateRequest
	if !decodeMutationBody(w, r, &body) {
		return
	}
	if body.Schedule == nil && body.TimeZone == nil && body.Suspend == nil && !body.ClearTimeZone {
		writeBadRequest(w, "empty-update", "nothing to change: give schedule, timeZone, suspend or clearTimeZone")
		return
	}
	var sched, tz string
	if body.Schedule != nil {
		sched = strings.TrimSpace(*body.Schedule)
		if err := validateCronSchedule(sched); err != nil {
			writeBadRequest(w, "invalid-schedule", err.Error())
			return
		}
	}
	if body.TimeZone != nil && !body.ClearTimeZone {
		tz = strings.TrimSpace(*body.TimeZone)
		if err := validateTimeZone(tz); err != nil {
			writeBadRequest(w, "invalid-timezone", err.Error())
			return
		}
	}
	d, err := intent.SchedulesReady(r.Context(), h.scheduleIntent, h.resolveChrootClusterID(clusterID))
	if err == nil {
		var out intent.Outcome
		out, err = intent.UpdateSchedule(r.Context(), d, ns, name, func(cj *unstructured.Unstructured) error {
			if body.Schedule != nil {
				_ = unstructured.SetNestedField(cj.Object, sched, "spec", "schedule")
			}
			if tz == "" && (body.ClearTimeZone || body.TimeZone != nil) {
				unstructured.RemoveNestedField(cj.Object, "spec", "timeZone")
			} else if tz != "" {
				_ = unstructured.SetNestedField(cj.Object, tz, "spec", "timeZone")
			}
			if body.Suspend != nil {
				_ = unstructured.SetNestedField(cj.Object, *body.Suspend, "spec", "suspend")
			}
			return nil
		}, intentAuthor(r.Context()), gitwrite.ViaAPI)
		if err == nil {
			answerSchedule(w, d, out, http.StatusOK, nil)
			return
		}
	}
	writeScheduleRefusal(w, err)
}

// HandleScheduleDelete — DELETE /api/v1/sovereigns/{id}/schedules/{ns}/{name}
// The Kustomization prunes the CronJob with background propagation, so its
// child Jobs are reaped with it rather than orphaned.
func (h *Handler) HandleScheduleDelete(w http.ResponseWriter, r *http.Request) {
	clusterID, ns, name := strings.TrimSpace(chi.URLParam(r, "id")), strings.TrimSpace(chi.URLParam(r, "ns")), strings.TrimSpace(chi.URLParam(r, "name"))
	if clusterID == "" || ns == "" || name == "" {
		writeBadRequest(w, "missing-path-params", "id, ns and name are required")
		return
	}
	if !h.requireResourceMutationAuth(w, r) {
		return
	}
	d, err := intent.SchedulesReady(r.Context(), h.scheduleIntent, h.resolveChrootClusterID(clusterID))
	if err == nil {
		gone := map[string]any{"deleted": true, "namespace": ns, "name": name}
		if cur := d.Cache.Get(d.ClusterID, "cronjob", ns, name); cur != nil {
			gone["schedule"] = scheduleResponseFrom(cur).Schedule
		}
		var out intent.Outcome
		if out, err = intent.DeleteSchedule(r.Context(), d, ns, name, intentAuthor(r.Context()), gitwrite.ViaAPI); err == nil {
			answerSchedule(w, d, out, http.StatusOK, gone)
			return
		}
	}
	writeScheduleRefusal(w, err)
}

// scheduleResponseFrom projects a CronJob onto the wire shape.
func scheduleResponseFrom(cj *unstructured.Unstructured) scheduleResponse {
	out := scheduleResponse{
		Namespace:       cj.GetNamespace(),
		Name:            cj.GetName(),
		ResourceVersion: cj.GetResourceVersion(),
		UID:             string(cj.GetUID()),
		Origin:          "chart",
	}
	out.Schedule, _, _ = unstructured.NestedString(cj.Object, "spec", "schedule")
	out.TimeZone, _, _ = unstructured.NestedString(cj.Object, "spec", "timeZone")
	out.Suspend, _, _ = unstructured.NestedBool(cj.Object, "spec", "suspend")
	if intent.ConsoleSchedule(cj) {
		out.Origin = scheduleOriginConsole
		out.SourceName = cj.GetLabels()[scheduleSourceLabel]
		if src := cj.GetAnnotations()[scheduleSourceAnnotation]; src != "" {
			if i := strings.IndexByte(src, '/'); i > 0 {
				out.SourceNamespace = src[:i]
				out.SourceName = src[i+1:]
			}
		}
	}
	return out
}
