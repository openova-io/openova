package wayback

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

const (
	perMinute = 5
	auditType = "cutover-way-back"
)

// Route takes the owner's request to take the cutover back. It only records
// the request and wakes the engine; the engine carries it out.
type Route struct {
	log *slog.Logger
	ops func() cutoverreconcile.Ops
	bus func() *audit.Bus
	now func() time.Time
	// released tells whether the release from the parent has a Job.
	released func(context.Context) (bool, error)

	mu   sync.Mutex
	seen []time.Time // the requests admitted in the last minute
}

// New builds the route. ops is asked per request.
func New(log *slog.Logger, ops func() cutoverreconcile.Ops, bus func() *audit.Bus, released func(context.Context) (bool, error)) *Route {
	return &Route{log: log, ops: ops, bus: bus, now: time.Now, released: released}
}

// Post handles POST /api/v1/sovereign/cutover/way-back.
func (rt *Route) Post(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	status, code, detail := rt.ask(r.Context(), claims)
	result := "ok"
	switch {
	case status >= http.StatusInternalServerError:
		result = "error"
	case status >= http.StatusBadRequest:
		result = "denied"
	}
	rt.record(r, claims, result, code)
	body := map[string]string{"result": code, "detail": detail}
	if status >= http.StatusBadRequest {
		body = map[string]string{"error": code, "detail": detail}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (rt *Route) ask(ctx context.Context, claims *auth.Claims) (status int, code, detail string) {
	if claims == nil || strings.TrimSpace(claims.Email) == "" {
		return http.StatusUnauthorized, "unauthenticated", "Sign in again."
	}
	// The tier of a session bound to one Organization is its tier there.
	if !clusterwrite.OwnerTier(claims) || strings.TrimSpace(claims.Org) != "" {
		return http.StatusForbidden, "owner-only", "Only an owner of the Sovereign may take the cutover back."
	}
	if !rt.admit() {
		return http.StatusTooManyRequests, "too-many-tries", "Too many tries in one minute. Wait a minute, then try again."
	}
	o := rt.ops()
	now, err := o.Read(ctx)
	if err != nil {
		rt.log.Error("way back refused: the cutover status is unreadable", "err", err)
		return http.StatusServiceUnavailable, "status-unavailable", "The cutover status could not be read. Nothing was changed."
	}
	// A chart upgrade may set cutoverComplete back; the seal stays.
	sealed, err := o.CutoverSealed(ctx)
	if err != nil {
		rt.log.Error("way back refused: the cutover seal is unreadable", "err", err)
		return http.StatusServiceUnavailable, "seal-unavailable", "It could not be read whether the cutover is complete. Nothing was changed."
	}
	if sealed {
		now["cutoverComplete"] = "true"
	}
	if why := Refusal(now); why != "" {
		return http.StatusConflict, "no-way-back", why
	}
	gone, err := rt.released(ctx)
	if err != nil {
		rt.log.Error("way back refused: the Jobs of the cutover are unreadable", "err", err)
		return http.StatusServiceUnavailable, "jobs-unavailable", "It could not be read whether the release from the parent has started. Nothing was changed."
	}
	if gone {
		return http.StatusConflict, "no-way-back", released
	}
	patch := cutoverreconcile.Cleared() // a halted step must not hold the way back
	patch[RequestKey] = requested
	patch[AtKey] = rt.now().UTC().Format(time.RFC3339)
	if now["failedStep"] == Step { // asked again after an attempt that failed
		patch["failedStep"], patch["lastError"] = "", ""
	}
	if err := o.Record(ctx, patch); err != nil {
		rt.log.Error("way back refused: the cutover status is not writable", "err", err)
		return http.StatusBadGateway, "status-patch-failed", "The request could not be recorded. Nothing was changed."
	}
	// The request stands. An engine that runs already serves it before its next
	// step, and one that does not start now is started by the next request.
	if _, err := o.Fire(ctx); err != nil {
		rt.log.Warn("way back recorded; the cutover engine did not start", "err", err)
		return http.StatusAccepted, "requested", "The request is recorded, but the cutover engine did not start. Ask again in a minute."
	}
	return http.StatusAccepted, "requested", "The cutover is taken back as soon as the running step has ended."
}

func (rt *Route) admit() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	now := rt.now()
	kept := rt.seen[:0]
	for _, t := range rt.seen {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	rt.seen = kept
	if len(kept) >= perMinute {
		return false
	}
	rt.seen = append(rt.seen, now)
	return true
}

func (rt *Route) record(r *http.Request, claims *auth.Claims, result, outcome string) {
	ev := audit.Event{AuditType: auditType, Timestamp: rt.now().UTC(), Actor: "unauthenticated", Result: result, Detail: "outcome=" + outcome}
	if claims != nil {
		ev.Actor, ev.SovereignID, ev.Tier = clusterwrite.Actor(claims, r), claims.DeploymentID, claims.Tier
	}
	rt.log.Info("cutover way back asked", "actor", ev.Actor, "result", result, "outcome", outcome)
	if b := rt.bus(); b != nil {
		b.Publish(r.Context(), ev)
	}
}
