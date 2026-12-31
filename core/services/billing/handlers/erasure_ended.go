package handlers

import (
	"context"
	"log/slog"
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
		DeleteEndedRecords(ctx context.Context, now time.Time) ([]store.EndedRecords, error)
	}
	// Interval is endedRecordsInterval when zero.
	Interval time.Duration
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
		deleted, err := e.Store.DeleteEndedRecords(ctx, time.Now())
		var total int64
		for _, d := range deleted {
			total += d.Count
			slog.Info("records deleted after their keeping time", "erasure_id", d.ErasureID, "what", d.What, "count", d.Count)
		}
		if err != nil {
			slog.Error("some records past their keeping time could not be deleted; the next run tries again", "deleted", total, "error", err)
		} else {
			slog.Info("daily run over the records past their keeping time", "deleted", total)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
