package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// How an event leaves this service. Delivery is at-least-once, and nothing is
// done with before the broker has accepted what it owes:
//
//   - A handler that only reacts (it asks catalyst-api, or refuses the input,
//     and writes nothing of its own) answers with `reply` and returns its
//     error. The incoming event is then not acknowledged, the broker delivers
//     it again after a delay, and the handler answers again.
//   - A state change of a Job or a Provision has no incoming event to fall back
//     on: the event was acknowledged long ago, or its second delivery is
//     dropped because the record is already final. There the outgoing event is
//     stored in the record's own document, in the write that changes the
//     state (store.Outgoing), and `announce` sends it until the broker
//     accepts it. What a process leaves behind, the next one sends when it
//     starts (SendLeftovers).
//
// Only `provision.step` is sent once and may be lost (publishStep).

const (
	publishTimeout = 3 * time.Second
	recordTimeout  = 10 * time.Second
	resendFirst    = 5 * time.Second
	resendLast     = 5 * time.Minute
)

// provisionStore is the part of the store the provisioning of an order uses.
type provisionStore interface {
	provisionDedupStore
	GetProvision(ctx context.Context, id string) (*store.Provision, error)
	UpdateProvision(ctx context.Context, id string, p *store.Provision) error
	EndProvision(ctx context.Context, id string, p *store.Provision, out store.Outgoing) error
	UpdateStep(ctx context.Context, provisionID string, stepIndex int, step store.ProvisionStep) error
	ClearOutgoing(ctx context.Context, p store.Pending) error
	ListOutgoing(ctx context.Context) ([]store.Pending, error)
}

func (h *Handler) provisions() provisionStore {
	if h.Provisions != nil {
		return h.Provisions
	}
	return h.Store
}

// publish sends one event and says whether the broker accepted it. It does not
// use the caller's deadline or cancellation: the wait of a cancelled day-2 Job
// still has its outcome to announce.
func (h *Handler) publish(ctx context.Context, event *events.Event) error {
	if h.Producer == nil {
		return fmt.Errorf("publish %s: no broker is configured", event.Type)
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	if err := h.Producer.Publish(pubCtx, topicProvisionEvents, event); err != nil {
		return fmt.Errorf("publish %s: %w", event.Type, err)
	}
	return nil
}

// reply publishes the answer to the incoming event `cause`. The handler returns
// the error, so the incoming event comes again instead of being acknowledged
// with its answer lost.
//
// The answer's id follows from the incoming event and the answer's type. When
// the broker stored the answer and only its confirmation was lost, the second
// one carries the same id and the broker drops it.
//
// Here and below, buildErr is the error of the events.NewEvent that built the
// event: the call stands at the caller, where its literal type can be found.
func (h *Handler) reply(ctx context.Context, cause string, event *events.Event, buildErr error) error {
	if buildErr != nil {
		return fmt.Errorf("build the answer to %s: %w", cause, buildErr)
	}
	if cause != "" {
		event.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(cause+"/"+event.Type)).String()
	}
	return h.publish(ctx, event)
}

// publishStep sends `provision.step` once. It is the one event that may be
// lost: it moves a progress bar, no service acts on it, the Provision already
// holds the step, and a late one would move the bar backwards.
func (h *Handler) publishStep(ctx context.Context, tenantID string, data any) {
	event, err := events.NewEvent("provision.step", "provisioning", tenantID, data)
	if err == nil {
		err = h.publish(ctx, event)
	}
	if err != nil {
		slog.Warn("a progress event was not sent; the provision's record holds the step", "tenant_id", tenantID, "error", err)
	}
}

// errRecordGone ends an announcement whose record no longer exists.
var errRecordGone = errors.New("the record does not exist")

// announcement is an event on its way out, with the record that holds it.
type announcement struct {
	event   *events.Event
	pending store.Pending
	// record writes the state change together with the event. nil: written.
	record func(ctx context.Context) error
	sent   bool
}

// newAnnouncement ties an event to the record recordID, whose state change it
// announces.
func newAnnouncement(recordID string, slot store.Slot, event *events.Event, buildErr error) (*announcement, error) {
	if buildErr != nil {
		return nil, fmt.Errorf("build the event of %s: %w", recordID, buildErr)
	}
	body, err := json.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", event.Type, err)
	}
	return &announcement{event: event, pending: store.Pending{
		RecordID: recordID, Slot: slot, Event: store.Outgoing{ID: event.ID, Body: body},
	}}, nil
}

// attempt takes the announcement as far as it goes: record it, send it, clear
// it. A later attempt goes on where this one stopped.
func (h *Handler) attempt(ctx context.Context, a *announcement) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if a.record != nil {
		if err := a.record(ctx); err != nil {
			return err
		}
		a.record = nil
	}
	if !a.sent {
		if err := h.publish(ctx, a.event); err != nil {
			return err
		}
		a.sent = true
	}
	if a.pending.Slot == store.JobOutgoing {
		return h.jobs().ClearOutgoing(ctx, a.pending)
	}
	return h.provisions().ClearOutgoing(ctx, a.pending)
}

// announce makes one attempt now. When it fails, a goroutine goes on until the
// broker has accepted the event, and every failure is an ERROR line.
func (h *Handler) announce(ctx context.Context, a *announcement) {
	err := h.attempt(ctx, a)
	if err == nil || h.givenUp(a, err) {
		return
	}
	go func() {
		wait := resendFirst
		for n := 1; ; n++ {
			slog.Error("an outgoing event is not delivered yet; it is sent again",
				"type", a.event.Type, "event_id", a.event.ID, "tenant_id", a.event.TenantID, "record", a.pending.RecordID,
				"recorded", a.record == nil, "accepted", a.sent, "attempts", n, "next_in", wait.String(), "error", err)
			<-time.After(wait)
			if err = h.attempt(ctx, a); err == nil {
				slog.Info("an outgoing event is delivered after all",
					"type", a.event.Type, "event_id", a.event.ID, "record", a.pending.RecordID, "attempts", n+1)
				return
			}
			if h.givenUp(a, err) {
				return
			}
			wait = min(2*wait, resendLast)
		}
	}()
}

func (h *Handler) givenUp(a *announcement, err error) bool {
	if !errors.Is(err, errRecordGone) {
		return false
	}
	slog.Error("an outgoing event is not sent: its record does not exist",
		"type", a.event.Type, "event_id", a.event.ID, "tenant_id", a.event.TenantID, "record", a.pending.RecordID)
	return true
}

// SendLeftovers sends, once, the events that an earlier process of this
// service stored and did not get out. main calls it at the start.
func (h *Handler) SendLeftovers(ctx context.Context) {
	wait := resendFirst
	pending, err := h.provisions().ListOutgoing(ctx)
	for err != nil {
		slog.Error("the outgoing events of the last run cannot be read; asked again", "next_in", wait.String(), "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, resendLast)
		pending, err = h.provisions().ListOutgoing(ctx)
	}
	for _, p := range pending {
		var event events.Event
		if err := json.Unmarshal(p.Event.Body, &event); err != nil {
			slog.Error("a stored outgoing event cannot be read; it stays in its record",
				"event_id", p.Event.ID, "record", p.RecordID, "slot", p.Slot, "error", err)
			continue
		}
		slog.Info("sending an event the last run did not get out", "type", event.Type, "event_id", event.ID, "record", p.RecordID)
		h.announce(ctx, &announcement{event: &event, pending: p})
	}
}

// endJob closes the Job and returns the announcement of its end. The Job and
// the event are written together, by the first attempt that reaches the store.
func (h *Handler) endJob(job *store.Job, status, message string, event *events.Event, buildErr error) (*announcement, error) {
	a, err := newAnnouncement(job.ID, store.JobOutgoing, event, buildErr)
	if err != nil {
		return nil, err
	}
	closeJob(job, status, message)
	a.record = func(ctx context.Context) error {
		return h.jobs().EndJob(ctx, job.ID, job, a.pending.Event)
	}
	return a, nil
}

// finishJob ends a Job from its detached wait, where no incoming event is left
// to come again.
func (h *Handler) finishJob(ctx context.Context, job *store.Job, status, message string, event *events.Event, buildErr error) {
	a, err := h.endJob(job, status, message, event, buildErr)
	if err != nil {
		slog.Error("the end of a Job cannot be announced", "job_id", job.ID, "error", err)
		h.finalizeJob(ctx, job, status, message)
		return
	}
	h.announce(ctx, a)
}

// finishProvision reads the Provision, lets end change it and writes it with
// the event that announces the end.
func (h *Handler) finishProvision(ctx context.Context, provisionID string, event *events.Event, buildErr error, end func(*store.Provision)) {
	a, err := newAnnouncement(provisionID, store.ProvisionOutgoingEnd, event, buildErr)
	if err != nil {
		slog.Error("the end of a provision cannot be announced", "provision_id", provisionID, "error", err)
		return
	}
	a.record = func(ctx context.Context) error {
		p, err := h.provisions().GetProvision(ctx, provisionID)
		if err != nil {
			return err
		}
		if p == nil {
			return errRecordGone
		}
		end(p)
		return h.provisions().EndProvision(ctx, provisionID, p, a.pending.Event)
	}
	h.announce(ctx, a)
}
