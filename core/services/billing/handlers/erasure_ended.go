package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

// endedRecordsInterval is the time between two runs: the keeping time ends on
// a day, not at an hour.
const endedRecordsInterval = 24 * time.Hour

// EndedRecords deletes, once a day, the records an erasure kept and whose
// keeping time is over (BSS-639). Every replica may run it: the store changes
// nothing a second time.
type EndedRecords struct {
	Store interface {
		DeleteEndedRecords(ctx context.Context) ([]store.EndedRecords, error)
	}
	// Interval is endedRecordsInterval when zero.
	Interval time.Duration

	done, failed, records atomic.Int64
}

// Run deletes at once, then once per interval, until ctx is done.
func (e *EndedRecords) Run(ctx context.Context) {
	interval := e.Interval
	if interval <= 0 {
		interval = endedRecordsInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		deleted, err := e.Store.DeleteEndedRecords(ctx)
		var total int64
		for _, d := range deleted {
			total += d.Count
			slog.Info("records deleted after their keeping time", "erasure_id", d.ErasureID, "what", d.What, "count", d.Count)
		}
		e.records.Add(total)
		if err != nil {
			e.failed.Add(1)
			slog.Error("some records past their keeping time could not be deleted; the next run tries again", "deleted", total, "error", err)
		} else {
			e.done.Add(1)
			slog.Info("daily run over the records past their keeping time", "deleted", total)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Metrics serves GET /metrics in the Prometheus text format: the runs of this
// replica by result, and the records they deleted.
func (e *EndedRecords) Metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, `# HELP billing_ended_records_runs_total Daily runs over the records past their keeping time, by result.
# TYPE billing_ended_records_runs_total counter
billing_ended_records_runs_total{result="failed"} %d
billing_ended_records_runs_total{result="ok"} %d
# HELP billing_ended_records_deleted_total Records deleted after their keeping time.
# TYPE billing_ended_records_deleted_total counter
billing_ended_records_deleted_total %d
`, e.failed.Load(), e.done.Load(), e.records.Load())
}
