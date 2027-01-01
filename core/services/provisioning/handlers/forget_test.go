package handlers

// forget_test.go: what forget.go removes and what it leaves, and that the end of
// a Job without a record holds nobody up.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

func hasJob(t *testing.T, h *Handler, key string) bool {
	t.Helper()
	j, err := h.jobs().GetJobByIdempotencyKey(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return j != nil
}

func TestForget_AJobWithAWaitingEventStays(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: func(e *events.Event) bool { return e.TenantID == "org-a" }}
		h, ctx := process(b), context.Background()
		refusal := refusedJobKey("org-d", "wordpress")
		openJobRow(t, h, "org-c", "open")
		for organization, key := range map[string]string{"org-a": "waits", "org-b": "left", "org-d": refusal} {
			if err := endInstall(h, openJobRow(t, h, organization, key)); err != nil {
				t.Fatal(err)
			}
		}
		forget := func(before time.Time, jobs, events int64) {
			t.Helper()
			if j, e, err := h.forgetFinished(ctx, before); err != nil || j != jobs || e != events {
				t.Errorf("removed %d jobs and %d events (%v), want %d and %d", j, e, err, jobs, events)
			}
		}
		forget(time.Now().Add(-keepFinished), 0, 0) // all are young
		later := time.Now().Add(time.Hour)
		forget(later, 1, 2)
		forget(later, 0, 0)
		for key, want := range map[string]bool{"waits": true, "left": false, "open": true, refusal: true} {
			if got := hasJob(t, h, key); got != want {
				t.Errorf("the job %q is there: %v, want %v", key, got, want)
			}
		}

		b.set(nil)
		h.sendWaiting(ctx)
		if ids := b.ids("provision.app_ready"); len(ids) != 3 || !noneWaits(t, h) {
			t.Errorf("%d ends were told, want the one that waited too", len(ids))
		}
		forget(later, 1, 1)
		if hasJob(t, h, "waits") {
			t.Error("the job whose event has left is still there")
		}
	})
}

// The record of a Job is gone while its end waits. The end is told, and the
// answer to the removal of the Organization behind it leaves too.
func TestForget_AJobWithoutARecordHoldsNobody(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all}
		h, ctx := process(b), context.Background()
		if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
			t.Fatal(err)
		}
		if err := h.publishEvent(ctx, "provision.tenant_removed", "org-a", map[string]string{}); err != nil {
			t.Fatal(err)
		}
		if n, err := h.jobs().ForgetJobs(ctx, time.Now().Add(time.Hour), nil); err != nil || n != 1 {
			t.Fatalf("%d records taken away (%v), want 1", n, err)
		}
		b.set(nil)
		h.sendWaiting(ctx)
		if got := b.types(); !slices.Equal(got, []string{"provision.app_ready", "provision.tenant_removed"}) {
			t.Errorf("sent %v, want the end and the later answer", got)
		}
		if !noneWaits(t, h) {
			t.Error("an event still waits")
		}
	})
}

// A running process removes by itself what ended more than 90 days ago.
func TestForget_ARunningProcessForgetsAfterNinetyDays(t *testing.T) {
	jobs := newMemJobs()
	h := &Handler{Jobs: jobs, Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: &broker{}, forgetAfter: time.Millisecond}
	for key, days := range map[string]int{"old": 91, "young": 89} {
		j := day2Fresh(key)
		j.ID, j.Status, j.UpdatedAt = key, "succeeded", time.Now().AddDate(0, 0, -days)
		jobs.put(j)
	}
	runOutbox(t, h)
	eventually(t, "the old job is removed", func() bool { return !hasJob(t, h, "old") })
	if !hasJob(t, h, "young") {
		t.Error("a job of 89 days is removed")
	}
}

// When it cannot be read what waits, nothing is removed.
func TestForget_AnUnreadableOutboxRemovesNothing(t *testing.T) {
	blind := &watchedStore{outboxStore: &memOutbox{}}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: blind, Producer: &broker{}}
	if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
		t.Fatal(err)
	}
	blind.blind.Store(true)
	if _, _, err := h.forgetFinished(context.Background(), time.Now().Add(time.Hour)); err == nil {
		t.Error("no error, want the outbox's")
	}
	if !hasJob(t, h, "k") {
		t.Error("the job is removed although nobody knows whether its event waits")
	}
}

type noForgetting struct{ jobStore }

func (noForgetting) ForgetJobs(context.Context, time.Time, []string) (int64, error) {
	return 1, errors.New("the store does not answer")
}

// Jobs that cannot be removed do not keep the events, and what is gone is told.
func TestForget_EventsGoAlsoWhenJobsStay(t *testing.T) {
	h := &Handler{Jobs: noForgetting{newMemJobs()}, Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: &broker{}}
	if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
		t.Fatal(err)
	}
	if jobs, gone, err := h.forgetFinished(context.Background(), time.Now().Add(time.Hour)); err == nil || jobs != 1 || gone != 1 {
		t.Errorf("removed %d jobs and %d events (%v), want 1 and 1 and the error", jobs, gone, err)
	}
}

var _ outboxStore = (*store.Store)(nil)
