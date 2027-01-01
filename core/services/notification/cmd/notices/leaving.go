package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

const (
	// leavingTimeout is one try. It ends before the broker's 30 s, after which
	// another replica gets the same event.
	leavingTimeout = 20 * time.Second
	// leavingFor is how long a failing try is repeated: the age at which the
	// Stream drops the event itself.
	leavingFor = 14 * 24 * time.Hour
	// organizations is the source of the events about the Organization itself.
	organizations = "organization-controller"
)

// counters forgets the counters of callers that are gone.
type counters interface {
	Forget(ctx context.Context, callerIDs, channels []string) error
}

// leaving removes what an Organization or a person leaves behind here. Both
// arrive as events, at least once, and may end the same any number of times.
type leaving struct {
	products *product.Postgres
	notices  *store.Postgres
	counters counters
	channels []string
}

func newLeaving(database *sql.DB, c clock.Clock, source string, count counters, channels []channel.Channel) *leaving {
	l := &leaving{
		products: product.NewPostgres(database, c),
		notices:  store.NewPostgres(database, c).WithSource(source),
		counters: count,
	}
	for _, c := range channels {
		l.channels = append(l.channels, c.Name())
	}
	return l
}

// organizationDeleted handles catalyst.tenant.deleted. The tenant service sends
// the same type when an order is deleted, and an order can have the name of an
// Organization that is not its own. So only the event of the controller that
// removes the Organization counts; it names the Organization by its slug alone.
// An event that cannot be read is reported and done: the next delivery would
// say the same.
func (l *leaving) organizationDeleted(e *events.Event) error {
	var data struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), leavingTimeout)
	defer cancel()
	err := product.ErrNoOrganization
	if json.Unmarshal(e.Data, &data) == nil {
		if e.Source != organizations || data.ID != data.Slug {
			slog.Info("a deletion is not the Organization's own; nothing is removed", "event", e.ID, "source", e.Source, "organization", data.Slug)
			return nil
		}
		err = l.products.DeleteOrganization(ctx, data.Slug, e.Timestamp, func(ctx context.Context, callers []string) error {
			return l.counters.Forget(ctx, callers, l.channels)
		})
	}
	switch {
	case errors.Is(err, product.ErrNoOrganization):
		slog.Error("a deleted Organization is not readable; nothing is removed", "event", e.ID, "source", e.Source)
		return nil
	case err != nil:
		slog.Warn("the notices of a deleted Organization are not all removed; the event comes again", "organization", data.Slug, "error", err)
		return err
	}
	slog.Info("the notices, types, names and sender domains of a deleted Organization are removed", "organization", data.Slug)
	return nil
}

// erasureRequested handles catalyst.erasure.requested.v1.
func (l *leaving) erasureRequested(e *events.Event) error {
	var data struct {
		ErasureID     string   `json:"erasureId"`
		AddressDigest string   `json:"addressDigest"`
		PhoneDigests  []string `json:"phoneDigests"`
		NameDigests   []string `json:"nameDigests"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), leavingTimeout)
	defer cancel()
	err := store.ErrMalformedErasure
	if json.Unmarshal(e.Data, &data) == nil {
		err = l.notices.Erase(ctx, data.ErasureID, store.Person{Address: data.AddressDigest, Phones: data.PhoneDigests, Names: data.NameDigests})
	}
	switch {
	case errors.Is(err, store.ErrMalformedErasure):
		slog.Error("an erasure request is not readable; nothing is erased", "event", e.ID, "source", e.Source)
		return nil
	case err != nil:
		slog.Warn("an erasure is not done; the request comes again", "erasure", data.ErasureID, "error", err)
		return err
	}
	slog.Info("an erasure is answered", "erasure", data.ErasureID)
	return nil
}

// follow takes both events until ctx ends. A broker that is down, or a Stream
// that is not there yet, stops nothing else: it is tried again.
func (l *leaving) follow(ctx context.Context, b *broker) {
	deleted := events.MultiSubscriberConfig{
		Group:        "notices-tenant-events",
		EventTypes:   []string{"tenant.deleted"},
		RedeliverFor: leavingFor,
	}
	requested := events.MultiSubscriberConfig{
		Group:        "notices-erasure-requests",
		EventTypes:   []string{"catalyst.erasure.requested.v1"},
		RedeliverFor: leavingFor,
	}
	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		consume(ctx, b, deleted, l.organizationDeleted)
	}()
	go func() {
		defer both.Done()
		consume(ctx, b, requested, l.erasureRequested)
	}()
	both.Wait()
}

func consume(ctx context.Context, b *broker, c events.MultiSubscriberConfig, handle func(*events.Event) error) {
	repeat(ctx, probeFirst, "events are not consumed: "+c.Group, func() error {
		conn, err := b.connected(ctx)
		if err != nil {
			return err
		}
		c.NATS = conn
		from, err := events.NewMultiSubscriber(c)
		if err != nil {
			return err
		}
		defer from.Close()
		return from.Subscribe(ctx, handle)
	})
}
