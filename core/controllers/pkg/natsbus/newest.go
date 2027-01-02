package natsbus

import (
	"context"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// newestUnusedLimit is how long the server keeps the consumer of Newest when
// the reader ended before it deleted it.
const newestUnusedLimit = 30 * time.Second

// Newest returns the stream sequence and the time of the newest message of one
// subject, or jetstream.ErrMsgNotFound when the stream holds none.
//
// It reads the message through a consumer of its own, made on the one subject
// and deleted again: an account of the bus has the right to such a consumer on
// each subject that it reads. It has none to the server's requests for a single
// message. One of them reaches every subject of the stream, and the answer of
// the other carries the message itself to any subject that the request names
// (docs/contracts/C3-bus-accounts.yaml).
func Newest(ctx context.Context, js jetstream.JetStream, stream, subject string) (uint64, time.Time, error) {
	fail := func(err error) (uint64, time.Time, error) {
		return 0, time.Time{}, fmt.Errorf("natsbus: the newest message of %s on %s: %w", subject, stream, err)
	}
	c, err := js.CreateConsumer(ctx, stream, jetstream.ConsumerConfig{
		FilterSubject:     subject,
		DeliverPolicy:     jetstream.DeliverLastPolicy,
		AckPolicy:         jetstream.AckNonePolicy,
		MemoryStorage:     true,
		InactiveThreshold: newestUnusedLimit,
	})
	if err != nil {
		return fail(err)
	}
	info := c.CachedInfo()
	defer func() { _ = js.DeleteConsumer(context.WithoutCancel(ctx), stream, info.Name) }()
	if info.NumPending == 0 {
		return fail(jetstream.ErrMsgNotFound)
	}
	m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
	if err != nil {
		return fail(err)
	}
	md, err := m.Metadata()
	if err != nil {
		return fail(err)
	}
	return md.Sequence.Stream, md.Timestamp, nil
}
