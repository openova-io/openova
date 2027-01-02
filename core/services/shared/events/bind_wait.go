package events

import (
	"context"
	"errors"
	"fmt"

	"github.com/openova-io/openova/core/services/shared/boot"
)

// BindWait is how long a service waits at start for the declared Stream
// instead of exiting while it is briefly unavailable. When a node restarts,
// the JetStream replicas of CATALYST_ORG move and for some seconds the Stream
// answers "stream is offline" (err_code 10118). A service that exits on that
// answer is restarted with back-off and goes over the gate's restart limit
// (FND-G04; on 29 Nov 2026 organizations had 3 restarts, provisioning 2).
// The caller keeps its Pod not Ready while it waits. The zero BindWait tries
// once.
type BindWait = boot.Wait

// DefaultBindWait is the wait of every store a service needs at start.
var DefaultBindWait = boot.DefaultWait

// ConnectNATSWaiting is ConnectNATS for a service that starts while the
// broker may be away: it tries again on the bounded back-off of w. Once it is
// connected, the client reconnects by itself (ConnectNATS).
func ConnectNATSWaiting(ctx context.Context, url string, w BindWait) (*NATSConn, error) {
	return boot.Until(ctx, w, "NATS", func(context.Context) (*NATSConn, error) { return ConnectNATS(url) })
}

// NewMultiSubscriberWaiting is NewMultiSubscriber with retries of the Stream
// bind, on the bounded back-off of w. A configuration error (no NATS, no
// Group, no event types, or a Stream that answers without a declared
// subject) is returned at once, because waiting cannot repair it.
func NewMultiSubscriberWaiting(ctx context.Context, cfg MultiSubscriberConfig, w BindWait) (*MultiSubscriber, error) {
	m, err := newMultiSubscriber(cfg)
	if err != nil {
		return nil, err
	}
	// What waiting cannot repair ends the wait as an answer, not as a failure.
	lacks, err := boot.Until(ctx, w, "stream "+m.stream+" of "+m.group, func(ctx context.Context) (error, error) {
		err := m.bindStream(ctx)
		if errors.Is(err, errStreamLacksSubject) {
			return err, nil
		}
		return nil, err
	})
	if err != nil {
		return nil, fmt.Errorf("events: %s: stream %s not bound after the wait: %w", m.group, m.stream, err)
	}
	if lacks != nil {
		return nil, lacks
	}
	return m, nil
}
