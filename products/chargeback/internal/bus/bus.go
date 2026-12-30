// Package bus is the billing engine's client of the platform's bus, NATS
// JetStream. The engine imports nothing from the platform's Go modules, so
// this package carries its own copy of the envelope of contract C3
// (docs/contracts/C3-event-subjects.yaml): CloudEvents 1.0 in structured JSON
// mode, the id a ULID sent as the header Nats-Msg-Id. Only this package and
// cmd/chargeback import the NATS library (guard engine_nats_importers of
// scripts/check-bss-ratchets.py).
//
// The engine sends an event through the outbox (store.EnqueueEvent and the
// Relay of relay.go), never by calling Publish from a request: a request
// writes a row and returns, whether the bus is up or not.
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	specVersion = "1.0"         // the only specversion written and read
	typePrefix  = "io.openova." // the type attribute is this followed by the NATS subject
	contentType = "application/json"
	// maxBatch is the largest batch Subscribe hands its handler.
	maxBatch = 200
)

// nakDelay is how long a message Subscribe's handler did not acknowledge
// waits before it is delivered again (a variable for the tests only).
var nakDelay = 30 * time.Second

// ErrDisabled is what Publish answers when the bus is off (Config.URL empty).
var ErrDisabled = errors.New("bus: disabled, NATS_URL is empty")

// Config is the engine's bus settings.
type Config struct {
	URL       string // NATS_URL; "" disables the bus: Publish returns ErrDisabled, Subscribe is a no-op
	CredsFile string // NATS_CREDS_FILE; optional
	Source    string // CloudEvents source, "chargeback/<sovereign-fqdn>"
}

// CloudEvent is the envelope of every event the engine sends and reads.
type CloudEvent struct {
	SpecVersion     string          `json:"specversion"`       // always "1.0"
	ID              string          `json:"id"`                // ULID, also the Nats-Msg-Id
	Type            string          `json:"type"`              // "io.openova." + NATS subject
	Source          string          `json:"source"`            // who sent it
	Subject         string          `json:"subject,omitempty"` // Organization slug, or absent
	Time            time.Time       `json:"time"`
	DataContentType string          `json:"datacontenttype"` // always "application/json"
	Data            json.RawMessage `json:"data"`
}

// Message is one event Subscribe hands its handler.
type Message struct {
	ID, Source, Subject string
	Time                time.Time
	Data                json.RawMessage
}

// Bus is a connection to NATS, or nothing when the bus is off.
type Bus struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	source string
}

// Connect returns the bus of cfg. With cfg.URL empty it opens nothing and
// returns a Bus whose Publish answers ErrDisabled. Otherwise it returns at
// once, also when no server answers yet: the connection retries for ever in
// the background, and a publish while it is down fails at once (no buffer)
// so the relay keeps the row and tries again.
func Connect(ctx context.Context, cfg Config) (*Bus, error) {
	if cfg.URL == "" {
		return &Bus{}, nil
	}
	if cfg.Source == "" {
		return nil, errors.New("bus: a CloudEvents source is needed")
	}
	opts := []nats.Option{
		nats.Name("chargeback"),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.ReconnectBufSize(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				slog.Warn("bus: disconnected", "error", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) { slog.Info("bus: connected", "server", nc.ConnectedUrlRedacted()) }),
	}
	if cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(cfg.CredsFile))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("bus: connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("bus: JetStream: %w", err)
	}
	return &Bus{nc: nc, js: js, source: cfg.Source}, nil
}

// Enabled reports whether the bus is on.
func (b *Bus) Enabled() bool { return b != nil && b.js != nil }

// Close closes the connection; a Bus that is off has nothing to close.
func (b *Bus) Close() {
	if b != nil && b.nc != nil {
		b.nc.Close()
	}
}

// Publish sends one CloudEvent on natsSubject with Nats-Msg-Id = id and
// returns after the JetStream acknowledgement. at is the time of the event
// (the outbox row's created_at), so a second publish of the same row sends
// the same envelope; a zero at is now. A repeat the stream drops as a
// duplicate is acknowledged too, and is success.
func (b *Bus) Publish(ctx context.Context, natsSubject, id, ceSubject string, at time.Time, data json.RawMessage) error {
	if !b.Enabled() {
		return ErrDisabled
	}
	if id == "" || natsSubject == "" {
		return errors.New("bus: an event needs an id and a subject")
	}
	if !json.Valid(data) {
		return fmt.Errorf("bus: the data of event %s is not JSON", id)
	}
	if at.IsZero() {
		at = time.Now()
	}
	body, err := json.Marshal(CloudEvent{
		SpecVersion:     specVersion,
		ID:              id,
		Type:            typePrefix + natsSubject,
		Source:          b.source,
		Subject:         ceSubject,
		Time:            at.UTC(),
		DataContentType: contentType,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("bus: encode event %s: %w", id, err)
	}
	if _, err := b.js.Publish(ctx, natsSubject, body, jetstream.WithMsgID(id)); err != nil {
		return fmt.Errorf("bus: publish %s on %s: %w", id, natsSubject, err)
	}
	return nil
}

// Decode reads a message body; it refuses a body that is not a CloudEvent
// of specversion 1.0 with an id.
func Decode(body []byte) (CloudEvent, error) {
	var ce CloudEvent
	if err := json.Unmarshal(body, &ce); err != nil {
		return CloudEvent{}, fmt.Errorf("bus: decode event: %w", err)
	}
	if ce.SpecVersion != specVersion {
		return CloudEvent{}, fmt.Errorf("bus: event specversion is %q, want %q", ce.SpecVersion, specVersion)
	}
	if ce.ID == "" {
		return CloudEvent{}, errors.New("bus: event has no id")
	}
	return ce, nil
}

// Subscribe creates or binds the durable pull consumer and calls h with
// batches of at most 200 messages. h returns the indexes to acknowledge; the
// rest are negatively acknowledged with a 30-second delay. A message that is
// not a CloudEvent is terminated (it can never be read) and never reaches h.
// Subscribe blocks until ctx is done; while the stream or the server is not
// there it tries again with the relay's backoff. With the bus off it returns
// nil at once.
func (b *Bus) Subscribe(ctx context.Context, natsSubject, durable string, h func(ctx context.Context, batch []Message) (ack []int)) error {
	if !b.Enabled() {
		return nil
	}
	wait := minBackoff
	for ctx.Err() == nil {
		err := b.consume(ctx, natsSubject, durable, h)
		if ctx.Err() != nil {
			break
		}
		slog.Warn("bus: consumer", "subject", natsSubject, "durable", durable, "error", err, "retry_in", wait)
		if !sleep(ctx, wait) {
			break
		}
		wait = nextBackoff(wait)
	}
	return nil
}

// consume binds the consumer and reads batches until an error or ctx ends.
func (b *Bus) consume(ctx context.Context, natsSubject, durable string, h func(context.Context, []Message) []int) error {
	stream, err := b.js.StreamNameBySubject(ctx, natsSubject)
	if err != nil {
		return fmt.Errorf("find the stream of %s: %w", natsSubject, err)
	}
	cons, err := b.js.CreateOrUpdateConsumer(ctx, stream, jetstream.ConsumerConfig{
		Durable:       durable,
		FilterSubject: natsSubject,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("consumer %s on %s: %w", durable, stream, err)
	}
	for ctx.Err() == nil {
		batch, err := cons.Fetch(maxBatch, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return err
		}
		var msgs []Message
		var raw []jetstream.Msg
		for m := range batch.Messages() {
			ce, err := Decode(m.Data())
			if err != nil {
				slog.Warn("bus: message is not an event; terminated", "subject", m.Subject(), "error", err)
				_ = m.Term()
				continue
			}
			msgs = append(msgs, Message{ID: ce.ID, Source: ce.Source, Subject: ce.Subject, Time: ce.Time, Data: ce.Data})
			raw = append(raw, m)
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if len(msgs) == 0 {
			continue
		}
		acked := make([]bool, len(msgs))
		for _, i := range h(ctx, msgs) {
			if i >= 0 && i < len(acked) {
				acked[i] = true
			}
		}
		for i, m := range raw {
			if acked[i] {
				_ = m.Ack()
			} else {
				_ = m.NakWithDelay(nakDelay)
			}
		}
	}
	return ctx.Err()
}
