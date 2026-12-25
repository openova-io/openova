// Package dispatch works off the outbox: it hands deliveries to a channel and
// events to the stream (ADR-0044 N4, N8, N16, N18).
package dispatch

import (
	"context"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// Publisher puts one event on the stream. PublishRaw of core/services/shared
// has this shape.
type Publisher interface {
	PublishRaw(ctx context.Context, subject, msgID string, body []byte) error
}

// Settings are the dispatcher's times.
type Settings struct {
	Workers     int
	Lease       time.Duration // longer than one attempt's timeout
	Attempt     time.Duration // timeout of one attempt
	BackoffBase time.Duration
	BackoffMax  time.Duration
	Sweep       time.Duration // looks for due rows when no signal came
}

// Deps are the ports the dispatcher needs.
type Deps struct {
	Store     store.Store
	Signals   store.Signals
	Channels  []channel.Channel // the ones this Sovereign offers
	Catalogue catalogue.Catalogue
	Vault     credential.Vault
	Events    Publisher
	Clock     clock.Clock
}

// Dispatcher works off the outbox.
type Dispatcher struct {
	deps Deps
	set  Settings
}

// New returns a dispatcher.
func New(d Deps, s Settings) *Dispatcher { return &Dispatcher{deps: d, set: s} }

// Run works until ctx ends, then waits for the attempts in flight. It is not
// built.
func (*Dispatcher) Run(context.Context) error { return notice.ErrNotBuilt }
