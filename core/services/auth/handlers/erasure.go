package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
)

// erasureTimeout is one try. It ends before the broker's 30 s, after which the
// same request is delivered again.
const erasureTimeout = 20 * time.Second

// ErasureRequestConsumer is this service's part in the erasure of a person: the
// account goes, its sessions end, and a later sign-in with the same address
// makes a new account with a new id.
type ErasureRequestConsumer struct {
	Store *store.Store
	Ended *endedsessions.Record
	// Afterwards runs after each request that is done; nil runs nothing.
	Afterwards func(ctx context.Context)
}

// Start consumes store.ErasureRequestedSubject until ctx ends.
func (c *ErasureRequestConsumer) Start(ctx context.Context, from events.BrokerSubscriber) error {
	return from.Subscribe(ctx, func(e *events.Event) error { return c.handle(ctx, e) })
}

// handle erases for one request. A request that cannot be read is logged and
// dropped: the next delivery would say the same. A failed erasure is an error:
// the bus delivers the request again, and until then the report names this
// service as missing.
func (c *ErasureRequestConsumer) handle(ctx context.Context, e *events.Event) error {
	var req struct {
		ErasureID     string `json:"erasureId"`
		UserID        string `json:"userId"`
		AddressDigest string `json:"addressDigest"`
	}
	ctx, cancel := context.WithTimeout(ctx, erasureTimeout)
	defer cancel()
	err := store.ErrMalformedErasure
	if json.Unmarshal(e.Data, &req) == nil {
		// By the account's id and not by the address: the address may be that
		// of the person's next account, whose sessions stay.
		err = c.Store.Erase(ctx, req.ErasureID, req.UserID, req.AddressDigest, func(ctx context.Context) error {
			return c.Ended.EndPerson(ctx, req.UserID)
		})
	}
	switch {
	case errors.Is(err, store.ErrMalformedErasure):
		slog.Error("an erasure request is not readable; nothing is erased", "event_id", e.ID)
		return nil
	case err != nil:
		slog.Warn("an erasure is not done; the request comes again", "erasure_id", req.ErasureID, "error", err)
		return err
	}
	slog.Info("an erasure is answered", "erasure_id", req.ErasureID)
	if c.Afterwards != nil {
		c.Afterwards(ctx)
	}
	return nil
}
