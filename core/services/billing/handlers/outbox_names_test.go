package handlers

import "github.com/openova-io/openova/core/services/shared/outbox"

// The names under which this package's tests know the shared relay's parts.
const DefaultOutboxRelayBatch = outbox.DefaultBatch

var (
	timerWait     = outbox.TimerWait
	outboxBackoff = outbox.Backoff
)
