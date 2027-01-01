package handlers

// forget.go: what is finished does not stay for ever. A Job that ended and an
// event that left are removed keepFinished later.

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const (
	// keepFinished is how long a finished Job is shown on the Jobs page, and how
	// long a finished event is known. The broker keeps an event for 14 days and
	// can deliver it again so long; then the finished rows still know it.
	keepFinished = 90 * 24 * time.Hour
	// forgetFirst is after the start of a process: one of an earlier version that
	// still ran beside it has ended, and its last rows are marked (markEarlier).
	forgetFirst   = 2 * time.Minute
	forgetEvery   = 24 * time.Hour
	forgetTimeout = 5 * time.Minute
)

// forgetDaily removes what finished long ago, first after the given time and
// then once a day, until ctx ends.
func (h *Handler) forgetDaily(ctx context.Context, after time.Duration) {
	time.AfterFunc(after, func() {
		if ctx.Err() != nil {
			return
		}
		jobs, events, err := h.forgetFinished(ctx, time.Now().Add(-keepFinished))
		if err != nil {
			slog.Error("finished jobs or events are left; the next run goes on in a day", "jobs", jobs, "events", events, "error", err)
		} else if jobs+events > 0 {
			slog.Info("finished jobs and events removed", "jobs", jobs, "events", events, "older_than", keepFinished)
		}
		h.Wake.Notice() // a row may have its mark only now
		h.forgetDaily(ctx, forgetEvery)
	})
}

// forgetFinished removes the Jobs that ended and the events that were finished
// before the given time. A Job whose event has not left stays: what waits is read
// first, and a Job that ended long ago tells no second end. The numbers count
// beside an error too: what a run has reached is gone.
func (h *Handler) forgetFinished(ctx context.Context, before time.Time) (jobs, events int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, forgetTimeout)
	defer cancel()
	if err := h.outbox().MarkWaiting(ctx); err != nil {
		return 0, 0, err
	}
	h.alone.Store(true)
	organizations, err := h.outbox().OrganizationsWaiting(ctx, "")
	if err != nil {
		return 0, 0, err
	}
	var keep []string
	for _, organization := range organizations {
		rows, err := h.outbox().WaitingOutgoing(ctx, organization)
		if err != nil {
			return 0, 0, err
		}
		for _, row := range rows {
			if row.Job != nil {
				keep = append(keep, row.Job.ID)
			}
		}
	}
	jobs, jobsErr := h.jobs().ForgetJobs(ctx, before, keep)
	events, eventsErr := h.outbox().ForgetOutgoing(ctx, before)
	return jobs, events, errors.Join(jobsErr, eventsErr)
}
