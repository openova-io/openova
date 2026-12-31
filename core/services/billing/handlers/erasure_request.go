package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// ErasureRequestConsumer erases the person of each requested erasure from
// billing's own rows (BSS-622). Billing answers as every other service does:
// through its outbox, on store.ErasureAnsweredSubject.
type ErasureRequestConsumer struct {
	Store *store.Store
}

// Start consumes store.ErasureRequestedSubject until ctx ends.
func (c *ErasureRequestConsumer) Start(ctx context.Context, consumer events.BrokerSubscriber) error {
	return consumer.Subscribe(ctx, func(event *events.Event) error { return c.handle(ctx, event) })
}

// handle erases for one request. A repeated delivery sends the same answer
// again. A request that names no recorded erasure is logged and dropped; a
// failed erasure is an error, so the bus delivers the request again and
// billing stands in the report as missing until it is done.
func (c *ErasureRequestConsumer) handle(ctx context.Context, event *events.Event) error {
	var req store.ErasureRequested
	if err := json.Unmarshal(event.Data, &req); err != nil {
		slog.Error("erasure request dropped: malformed", "event_id", event.ID, "error", err)
		return nil
	}
	err := c.Store.EraseCustomer(ctx, req.ErasureID)
	if errors.Is(err, store.ErrErasureUnknown) {
		slog.Error("erasure request dropped: unknown erasure", "event_id", event.ID, "erasure_id", req.ErasureID)
		return nil
	}
	if err == nil {
		slog.Info("customer erased from billing's rows", "erasure_id", req.ErasureID)
	}
	return err
}
