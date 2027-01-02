package handlers

// outbox_age.go: how long the oldest event has waited in the outbox, for whoever
// runs the installation. The collector reads it, and the alert
// ProvisioningAnswerStandsStill stands on it
// (clusters/_template/sovereign-region/observability/provisioning-outbox.yaml).

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// oldest is what the last look at the store told.
type oldest struct {
	mu     sync.Mutex
	since  time.Time // when the oldest waiting event was recorded; zero: none
	readAt time.Time // when the store told that
}

// waits answers since when something waits; zero: nothing does. While the store
// does not answer nobody knows, and nothing leaves: then the time of the last
// answer counts, or of the first question.
func (o *oldest) waits(ctx context.Context, rows outboxStore) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	since, err := rows.OldestWaiting(ctx)
	if err == nil {
		o.since, o.readAt = since, now
		return since
	}
	slog.Warn("the age of the oldest waiting event cannot be read", "error", err)
	if o.readAt.IsZero() {
		o.readAt = now
	}
	if o.since.IsZero() {
		return o.readAt
	}
	return o.since
}

// Metrics answers GET /metrics in the text format of Prometheus.
func (h *Handler) Metrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), pauseTimeout)
	defer cancel()
	age := time.Duration(0)
	if since := h.oldest.waits(ctx, h.outbox()); !since.IsZero() {
		age = max(0, time.Since(since))
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, `# HELP provisioning_outbox_oldest_waiting_age_seconds How long the oldest event of the provisioning service has waited to leave; 0: none waits.
# TYPE provisioning_outbox_oldest_waiting_age_seconds gauge
provisioning_outbox_oldest_waiting_age_seconds %.3f
`, age.Seconds())
}
