package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/auth/handlers"
	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

const (
	// erasuresFor is how long a failing erasure is delivered again: the age at
	// which the Stream drops the request itself.
	erasuresFor = 14 * 24 * time.Hour

	connectFirst = time.Second
	connectMax   = time.Minute
)

// bus connects at its first use, so that a bus that is down stops no sign-in:
// the requests wait on it, and the answers in the outbox.
type bus struct {
	url  string
	mu   sync.Mutex
	conn *events.NATSConn
}

func (b *bus) connected(ctx context.Context) (*events.NATSConn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		return b.conn, nil
	}
	conn, err := events.ConnectNATS(b.url)
	if err != nil {
		return nil, err
	}
	if err := conn.EnsureCatalystOrgStream(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	b.conn = conn
	return conn, nil
}

// PublishRaw implements outbox.Publisher.
func (b *bus) PublishRaw(ctx context.Context, subject, msgID string, body []byte) error {
	conn, err := b.connected(ctx)
	if err != nil {
		return err
	}
	return conn.PublishRaw(ctx, subject, msgID, body)
}

// Close ends the connection, if there is one.
func (b *bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
}

// takePartInErasures consumes the requested erasures and sends the answers
// until ctx ends.
func takePartInErasures(ctx context.Context, b *bus, source string, s *store.Store, c *handlers.ErasureRequestConsumer) {
	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		(&outbox.Relay{Store: s.Outbox(), Publisher: b, Source: source}).Run(ctx)
	}()
	go func() {
		defer both.Done()
		for pause := connectFirst; ctx.Err() == nil; pause = min(2*pause, connectMax) {
			if err := consumeErasures(ctx, b, c); err == nil || ctx.Err() != nil {
				return
			} else {
				slog.Warn("erasure requests are not consumed", "error", err, "again", pause.String())
			}
			outbox.TimerWait(ctx, pause)
		}
	}()
	both.Wait()
}

func consumeErasures(ctx context.Context, b *bus, c *handlers.ErasureRequestConsumer) error {
	conn, err := b.connected(ctx)
	if err != nil {
		return err
	}
	from, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{
		NATS:         conn,
		Group:        "auth-erasure-requests",
		EventTypes:   []string{store.ErasureRequestedSubject},
		RedeliverFor: erasuresFor,
	})
	if err != nil {
		return err
	}
	defer from.Close()
	return c.Start(ctx, from)
}
