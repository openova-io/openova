package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

const (
	// RedeliverFor is how long the broker brings an event again that this
	// service could not even store: as long as the stream keeps an event.
	RedeliverFor = 14 * 24 * time.Hour

	// keepIncoming is how long the id of a done event is kept. The stream keeps
	// an event for 14 days (RedeliverFor), so nothing can be delivered again
	// after that; the id outlives it by more than as much again.
	keepIncoming = 30 * 24 * time.Hour
)

// handleOnce is the idempotent consumer of an event whose effect must not
// happen twice (tenant.created, tenant.deleted, order.placed). The event is
// stored under its own id before the effect, and marked done together with the
// answer the effect owes, in one write. A second delivery of a done event sends
// the stored answer and does nothing else.
//
// The effect can still run twice when the process ends between the effect and
// that write, so each effect names the Organization by its own id and finds its
// own work done; it never acts on a slug alone.
//
// An effect that returns an error leaves the event open. For Day2GiveUpAfter
// the broker brings it again; after that it is acknowledged and resumeOpen goes
// on with it from the store. An open event ends only when its effect does.
func (h *Handler) handleOnce(ctx context.Context, event *events.Event, org string, effect func(context.Context) (*events.Event, error)) error {
	body, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("store %s: %w", event.Type, err)
	}
	id := event.ID
	if id == "" { // an event without an id is the same event when it says the same
		id = derivedID(event.Type, string(event.Data))
	}
	if org == "" {
		org = id
	}
	defer h.outbox.handling.lock(org)()

	in, err := h.outboxStore().TakeIncoming(ctx, store.Incoming{ID: id, Org: org, Type: event.Type, Event: body})
	if err != nil {
		slog.Error("an event cannot be stored; it comes again", "type", event.Type, "event_id", id, "tenant_id", org, "error", err)
		return err
	}
	if in.Done {
		slog.Info("the event is done; only its answer is sent if it still waits", "type", event.Type, "event_id", id, "tenant_id", org)
		h.send(ctx, org)
		return nil
	}

	answer, err := effect(ctx)
	if err == nil {
		err = h.endIncoming(ctx, id, org, answer)
	}
	if err == nil {
		h.send(ctx, org)
		return nil
	}
	if age := time.Since(in.ReceivedAt); age >= Day2GiveUpAfter {
		slog.Error("an event is still not done; this service goes on with it from its own store",
			"type", event.Type, "event_id", id, "tenant_id", org, "received_at", in.ReceivedAt, "error", err)
		return fmt.Errorf("%w: %w", errResumed, err)
	}
	return err
}

// errResumed marks the error of an event that resumeOpen goes on with: the
// consumer acknowledges it (StartConsumer).
var errResumed = errors.New("the event stays open in the store")

func (h *Handler) endIncoming(ctx context.Context, id, org string, answer *events.Event) error {
	if answer == nil {
		ctx, cancel := detached(ctx, recordTimeout)
		defer cancel()
		return h.outboxStore().EndIncoming(ctx, id, nil)
	}
	answer.ID = derivedID(id, answer.Type)
	a, err := newAnnouncement(org, answer, nil, func(ctx context.Context, out store.Outgoing) error {
		return h.outboxStore().EndIncoming(ctx, id, &out)
	})
	if err != nil {
		return err
	}
	return h.record(ctx, a)
}

// resumeOpen handles again the events that are open for longer than
// Day2GiveUpAfter, and forgets those done long ago. It returns an error when
// one is still open.
func (h *Handler) resumeOpen(ctx context.Context) error {
	now := time.Now()
	open, err := h.outboxStore().OpenIncoming(ctx, now.Add(-Day2GiveUpAfter))
	if err != nil {
		slog.Error("the open events cannot be read; asked again", "error", err)
		return err
	}
	var failed error
	for _, in := range open {
		var event events.Event
		if err := json.Unmarshal(in.Event, &event); err != nil {
			slog.Error("a stored event cannot be read; it stays open", "type", in.Type, "event_id", in.ID, "tenant_id", in.Org, "error", err)
			continue
		}
		if err := h.handle(ctx, &event); err != nil {
			failed = err
		}
	}
	if err := h.outboxStore().ForgetIncoming(ctx, now.Add(-keepIncoming)); err != nil {
		slog.Warn("the ids of events done long ago are not removed yet", "error", err)
	}
	return failed
}
