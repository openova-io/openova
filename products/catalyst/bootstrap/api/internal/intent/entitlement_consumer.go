package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// EntitlementSubject is the subject by which the billing engine publishes a
// decision about an Organization (contract C3, docs/contracts/C3-event-subjects.yaml;
// payload docs/contracts/C3-entitlement-decision-v1.schema.json; the producer
// is products/chargeback/internal/store, RecordDecision, through its outbox).
// catalyst-api commits each decision with ApplyEntitlementDecision, the
// committer of the suspend and overage routes too.
const EntitlementSubject = "catalyst.entitlement.decision.v1"

// EntitlementDurable is the durable consumer of EntitlementSubject on the
// stream CATALYST_ORG: its position outlives a restart of catalyst-api.
const EntitlementDurable = "catalyst-api-entitlement"

// entitlementEvent is the data of EntitlementSubject.
type entitlementEvent struct {
	DecisionID   string `json:"decisionId"`
	Sequence     int64  `json:"sequence"`
	Organization string `json:"organization"`
	Decision     string `json:"decision"`
	Reason       string `json:"reason"`
	Until        string `json:"until"`
}

// EntitlementRefused records a decision event that is acknowledged without a
// commit: the event's id and the reason (the audit event of the refusal).
type EntitlementRefused func(ctx context.Context, eventID, reason string)

// entitlementDecision reads one delivery of EntitlementSubject as a Decision:
// a CloudEvent of the subject's type whose id and subject are the data's
// decisionId and organization, with an until in RFC 3339 when it has one.
// The actor is the event's source, the commit is the robot's, Via event.
func entitlementDecision(ce natsbus.CloudEvent) (Decision, error) {
	if ce.Type != "io.openova."+EntitlementSubject {
		return Decision{}, fmt.Errorf("type %q is not io.openova.%s", ce.Type, EntitlementSubject)
	}
	var ev entitlementEvent
	if err := json.Unmarshal(ce.Data, &ev); err != nil {
		return Decision{}, fmt.Errorf("data: %w", err)
	}
	if ce.ID != ev.DecisionID || ce.Subject != ev.Organization {
		return Decision{}, fmt.Errorf("id %q and subject %q are not the decisionId %q and organization %q", ce.ID, ce.Subject, ev.DecisionID, ev.Organization)
	}
	dec := Decision{DecisionID: ev.DecisionID, Sequence: ev.Sequence, Organization: ev.Organization, Decision: ev.Decision,
		Reason: ev.Reason, Actor: ce.Source, Via: gitwrite.ViaEvent}
	if u := strings.TrimSpace(ev.Until); u != "" {
		t, err := time.Parse(time.RFC3339, u)
		if err != nil {
			return Decision{}, fmt.Errorf("until %q is not an RFC 3339 instant", ev.Until)
		}
		dec.Until = &t
	}
	return dec, nil
}

// HandleEntitlementEvent applies one delivery of EntitlementSubject with
// ApplyEntitlementDecision and reports whether to acknowledge it. deps gives
// the dependencies of the Organization routes. Acknowledged: a commit; a Noop
// (the Organization's file carries this sequence or a later one: the same
// decision delivered again, or an older one after a newer one); and a refusal
// no new delivery can change (not a CloudEvent of EntitlementSubject, data
// that is not the decision, ErrDecision, no file and no live Organization),
// which is logged and passed to refused. Every other error is not
// acknowledged: the Organizations not adopted yet, gitwrite.ErrUnavailable,
// a conflict past the retries. The event comes again, so a decision is
// acknowledged only when its commit is on the branch.
func HandleEntitlementEvent(ctx context.Context, deps func(context.Context) (Deps, error), body []byte, log *slog.Logger, refused EntitlementRefused) bool {
	ce, err := natsbus.DecodeCloudEvent(body)
	var dec Decision
	if err == nil {
		dec, err = entitlementDecision(ce)
	}
	if err == nil {
		d, derr := OrganizationsReady(ctx, deps)
		if derr != nil {
			log.Warn("entitlement: decision not committed; the Organizations are not ready, it is delivered again", "event", ce.ID, "err", derr)
			return false
		}
		out, aerr := ApplyEntitlementDecision(ctx, d, dec)
		if aerr == nil {
			log.Info("entitlement: decision applied", "event", ce.ID, "organization", dec.Organization, "decision", dec.Decision,
				"sequence", dec.Sequence, "noop", out.Noop, "commit", out.Commit)
			return true
		}
		if !errors.Is(aerr, ErrDecision) && !errors.Is(aerr, gitwrite.ErrNotFound) {
			log.Warn("entitlement: decision not committed; it is delivered again", "event", ce.ID, "organization", dec.Organization, "err", aerr)
			return false
		}
		err = aerr
	}
	log.Error("entitlement: decision event refused; acknowledged without a commit", "event", ce.ID, "err", err)
	if refused != nil {
		refused(ctx, ce.ID, err.Error())
	}
	return true
}

// ConsumeEntitlementDecisions binds the durable pull consumer
// EntitlementDurable of EntitlementSubject on the stream CATALYST_ORG and
// hands its messages to HandleEntitlementEvent one at a time, in the order
// of the stream, until ctx ends. A message it does not acknowledge is
// delivered again after retry, for ever (MaxDeliver -1), and holds back the
// ones after it. It returns ctx's error, or the error that ended the
// consumer; the caller starts it again.
func ConsumeEntitlementDecisions(ctx context.Context, js jetstream.JetStream, deps func(context.Context) (Deps, error), log *slog.Logger, refused EntitlementRefused, retry time.Duration) error {
	cons, err := js.CreateOrUpdateConsumer(ctx, natsbus.StreamCatalystOrg, jetstream.ConsumerConfig{
		Durable: EntitlementDurable, FilterSubject: EntitlementSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: 2 * time.Minute, MaxDeliver: -1, MaxAckPending: 1,
	})
	if err != nil {
		return fmt.Errorf("consumer %s on %s: %w", EntitlementDurable, natsbus.StreamCatalystOrg, err)
	}
	for ctx.Err() == nil {
		batch, err := cons.Fetch(1, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			return err
		}
		for m := range batch.Messages() {
			if HandleEntitlementEvent(ctx, deps, m.Data(), log, refused) {
				err = m.Ack()
			} else {
				err = m.NakWithDelay(retry)
			}
			if err != nil {
				log.Warn("entitlement: answer to the decision event failed; it is delivered again", "err", err)
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return ctx.Err()
}
