package platform

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

// DecisionStore records an entitlement decision (store.Store implements it).
type DecisionStore interface {
	// RecordDecision assigns the next sequence for orgSlug and inserts the
	// decision. When publish is true it also inserts the event_outbox row
	// of catalyst.entitlement.decision.v1, in the same transaction. It
	// returns the decision id and the sequence; a call that repeats the
	// Organization's newest decision returns that one again.
	RecordDecision(ctx context.Context, orgSlug, decision, reason string, until *time.Time, publish bool) (id string, sequence int64, err error)
}

// The four decisions; each is also the last element of its route on the
// sovereign-admin API.
const (
	actionSuspend       = "suspend"
	actionResume        = "resume"
	actionOverageStop   = "overage-stop"
	actionOverageResume = "overage-resume"
)

// Events implements Client and OverageClient by recording each decision and
// its event in one transaction (RecordDecision with publish true): the relay
// of internal/bus publishes it, and catalyst-api commits it to the
// Organization. It makes no call to the platform.
type Events struct {
	Store DecisionStore
}

func (e *Events) SuspendOrganization(ctx context.Context, slug, reason string) error {
	_, _, err := e.Store.RecordDecision(ctx, slug, actionSuspend, reason, nil, true)
	return err
}

func (e *Events) ResumeOrganization(ctx context.Context, slug string) error {
	_, _, err := e.Store.RecordDecision(ctx, slug, actionResume, "", nil, true)
	return err
}

func (e *Events) StopOverage(ctx context.Context, slug string, until time.Time, reason string) error {
	_, _, err := e.Store.RecordDecision(ctx, slug, actionOverageStop, reason, &until, true)
	return err
}

func (e *Events) ResumeOverage(ctx context.Context, slug string) error {
	_, _, err := e.Store.RecordDecision(ctx, slug, actionOverageResume, "", nil, true)
	return err
}

// Name is what the audit entry records as the enforcement target.
func (e *Events) Name() string { return "events" }

// The values of ENFORCEMENT_TRANSPORT.
const (
	TransportHTTP   = "http"
	TransportEvents = "events"
	TransportNone   = "none"
)

// Wiring is what Choose decides from.
type Wiring struct {
	// Transport is ENFORCEMENT_TRANSPORT: http (the default), events or none.
	Transport string
	// BusOn is the condition of the bus: the adapter on and NATS_URL set.
	BusOn bool
	// HTTP is the client of the sovereign-admin API, nil when
	// PLATFORM_API_URL is unset.
	HTTP *HTTP
	// Decisions records the decisions.
	Decisions DecisionStore
}

// Choose returns the client enforcement runs through, and one sentence for
// the log that says why:
//
//   - http: the HTTP client, which records each decision unpublished and
//     sends its id and sequence; without PLATFORM_API_URL the Nop, as before;
//   - events: Events while the bus is on; with the bus off the Nop, because
//     a decision written for a bus that never comes would wait for ever;
//   - none, and any other value: the Nop (config refuses any other value).
func Choose(w Wiring) (Client, string) {
	switch strings.TrimSpace(w.Transport) {
	case TransportHTTP:
		if w.HTTP == nil {
			return Nop{}, "platform enforcement off: PLATFORM_API_URL unset; suspensions are recorded here only"
		}
		w.HTTP.Decisions = w.Decisions
		return w.HTTP, "platform enforcement over HTTP: each decision is recorded with its id and sequence and sent to the sovereign-admin API"
	case TransportEvents:
		if !w.BusOn || w.Decisions == nil {
			return Nop{}, "platform enforcement off: ENFORCEMENT_TRANSPORT=events needs the bus (the adapter on and NATS_URL set)"
		}
		return &Events{Store: w.Decisions}, "platform enforcement over events: each decision is recorded and published on the bus"
	case TransportNone:
		return Nop{}, "platform enforcement off: ENFORCEMENT_TRANSPORT=none"
	}
	slog.Warn("platform enforcement: unknown transport", "transport", w.Transport)
	return Nop{}, "platform enforcement off: ENFORCEMENT_TRANSPORT " + w.Transport + " is not http, events or none"
}
