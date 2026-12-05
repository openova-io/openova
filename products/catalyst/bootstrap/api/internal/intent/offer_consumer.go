package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// OfferSubject is the subject by which the billing engine publishes an offer
// (contract C3, docs/contracts/C3-event-subjects.yaml; the producer is
// products/chargeback/internal/offerpub). catalyst-api is its one consumer and
// the one committer of the offer.
const OfferSubject = "catalyst.offer.published.v1"

// OfferDurable is the durable consumer of OfferSubject on the stream
// CATALYST_ORG: its position outlives a restart of catalyst-api.
const OfferDurable = "catalyst-api-offer"

// offerEvent is the data of OfferSubject.
type offerEvent struct {
	Version     int64           `json:"version"`
	ContentHash string          `json:"contentHash"`
	Document    json.RawMessage `json:"document"`
}

// OfferRefused records an offer event that is acknowledged without a commit:
// the event's id and the reason (the audit event of the refusal).
type OfferRefused func(ctx context.Context, eventID, reason string)

// HandleOfferEvent applies one delivery of OfferSubject with ApplyOffer and
// reports whether to acknowledge it. Acknowledged: a commit; a Noop (the
// committed file holds this version or a later one: the same event delivered
// again, or an older version after a newer one); and a refusal no new
// delivery can change (not a CloudEvent of OfferSubject, data that is not the
// event, a contentHash that is not the document's, ErrInvalidOffer), which is
// logged and passed to refused. Every other error, gitwrite.ErrUnavailable
// first, is not acknowledged: the event comes again, so it is acknowledged
// only when its commit is on the branch, and while Git cannot be reached it
// waits on the stream.
func HandleOfferEvent(ctx context.Context, d Deps, body []byte, log *slog.Logger, refused OfferRefused) bool {
	ce, err := natsbus.DecodeCloudEvent(body)
	var ev offerEvent
	if err == nil && ce.Type != "io.openova."+OfferSubject {
		err = fmt.Errorf("type %q is not io.openova.%s", ce.Type, OfferSubject)
	}
	if err == nil {
		err = json.Unmarshal(ce.Data, &ev)
	}
	if err == nil {
		if h, herr := offer.Hash(ev.Document); herr != nil || h != ev.ContentHash {
			err = fmt.Errorf("contentHash %q is not the hash of the document %q (%v)", ev.ContentHash, h, herr)
		}
	}
	if err == nil {
		out, aerr := ApplyOffer(ctx, d, ev.Version, ev.Document)
		if aerr == nil {
			log.Info("commerce: offer applied", "event", ce.ID, "version", ev.Version, "noop", out.Noop, "commit", out.Commit)
			return true
		}
		if !errors.Is(aerr, ErrInvalidOffer) {
			log.Warn("commerce: offer not committed; it is delivered again", "event", ce.ID, "version", ev.Version, "err", aerr)
			return false
		}
		err = aerr
	}
	log.Error("commerce: offer event refused; acknowledged without a commit", "event", ce.ID, "err", err)
	if refused != nil {
		refused(ctx, ce.ID, err.Error())
	}
	return true
}

// ConsumeOffers binds the durable pull consumer OfferDurable of OfferSubject
// on the stream CATALYST_ORG and hands its messages to HandleOfferEvent one at
// a time until ctx ends. A message it does not acknowledge is delivered again
// after retry, for ever (MaxDeliver -1). It returns ctx's error, or the error
// that ended the consumer; the caller starts it again.
func ConsumeOffers(ctx context.Context, js jetstream.JetStream, d Deps, log *slog.Logger, refused OfferRefused, retry time.Duration) error {
	cons, err := js.CreateOrUpdateConsumer(ctx, natsbus.StreamCatalystOrg, jetstream.ConsumerConfig{
		Durable: OfferDurable, FilterSubject: OfferSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: 2 * time.Minute, MaxDeliver: -1, MaxAckPending: 1,
	})
	if err != nil {
		return fmt.Errorf("consumer %s on %s: %w", OfferDurable, natsbus.StreamCatalystOrg, err)
	}
	for ctx.Err() == nil {
		batch, err := cons.Fetch(1, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			return err
		}
		for m := range batch.Messages() {
			if HandleOfferEvent(ctx, d, m.Data(), log, refused) {
				err = m.Ack()
			} else {
				err = m.NakWithDelay(retry)
			}
			if err != nil {
				log.Warn("commerce: answer to the offer event failed; it is delivered again", "err", err)
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return ctx.Err()
}
