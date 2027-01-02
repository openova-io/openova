package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// erasuresFor is how long a failing erasure is delivered again: the age at
// which the stream drops the request itself.
const erasuresFor = 14 * 24 * time.Hour

// takePartInErasures consumes the requested erasures of persons until ctx ends
// (handlers.ErasureRequestConsumer). The service is Ready without it: a request
// waits on the stream, and the report of the erasure names who has not answered.
func takePartInErasures(ctx context.Context, conn *events.NATSConn, c *handlers.ErasureRequestConsumer) {
	from, err := events.NewMultiSubscriberWaiting(ctx, events.MultiSubscriberConfig{
		NATS:         conn,
		Group:        "tenant-erasure-requests",
		EventTypes:   []string{handlers.ErasureRequestedSubject},
		RedeliverFor: erasuresFor,
	}, events.DefaultBindWait)
	if err == nil {
		defer from.Close()
		err = c.Start(ctx, from)
	}
	if err != nil {
		slog.Error("erasure requests are not consumed until the next start", "error", err)
	}
}

// eventSource is the source of this service's CloudEvents: its name, with the
// name of the Sovereign where it is known.
func eventSource(sovereignFQDN string) string {
	if sovereignFQDN == "" {
		return "tenant"
	}
	return "tenant/" + sovereignFQDN
}
