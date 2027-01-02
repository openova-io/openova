package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/openova-io/openova/core/services/shared/events"
)

// Events takes the events of a change. Today it is the broker itself; on a
// store with transactions it becomes the outbox beside the record, and a relay
// brings its rows to the broker.
type Events = events.BrokerPublisher

// changeEvents are the types of event a change of an Organization can have.
//
// The relay refuses a subject it does not know, and the refused row holds up
// every row behind it. A type is therefore registered as a subject
// (docs/contracts/C3-event-subjects.yaml) and known to the relay one release
// before a change hands it over; an upgrade can then be rolled back. A type
// that is not in this list is refused before it leaves the service.
var changeEvents = map[string]bool{
	"tenant.created":                 true,
	"tenant.deleted":                 true,
	"tenant.app_install_requested":   true,
	"tenant.app_uninstall_requested": true,
	"tenant.order_applied":           true,
}

// ErrUnknownEvent says that a change handed over a type of event that is not
// one of an Organization's.
var ErrUnknownEvent = errors.New("store: not an event of an organization's change")

// knownEvents lets only the events of changeEvents through.
type knownEvents struct{ Events }

// Publish hands the event on.
func (k knownEvents) Publish(ctx context.Context, topic string, e *events.Event) error {
	if e == nil || !changeEvents[e.Type] {
		return fmt.Errorf("%w: %s", ErrUnknownEvent, typeOf(e))
	}
	return k.Events.Publish(ctx, topic, e)
}

func typeOf(e *events.Event) string {
	if e == nil {
		return "no event"
	}
	return e.Type
}
