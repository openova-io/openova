// Package dispatch works off the outbox: it hands deliveries to a channel and
// events to the stream (ADR-0044 N4, N8, N16, N18).
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/textproto"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const (
	eventBatch   = 50
	purgeEvery   = time.Hour
	settleEvery  = 250 * time.Millisecond
	storeTimeout = 10 * time.Second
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
	deps   Deps
	set    Settings
	random func(n int64) int64
}

// New returns a dispatcher. A setting that is zero takes its default.
func New(d Deps, s Settings) *Dispatcher {
	if s.Workers <= 0 {
		s.Workers = 8
	}
	if s.Attempt <= 0 {
		s.Attempt = 10 * time.Second
	}
	if s.Lease <= s.Attempt {
		s.Lease = 3 * s.Attempt
	}
	if s.BackoffBase <= 0 {
		s.BackoffBase = time.Second
	}
	if s.BackoffMax < s.BackoffBase {
		s.BackoffMax = max(time.Minute, s.BackoffBase)
	}
	if s.Sweep <= 0 {
		s.Sweep = time.Second
	}
	return &Dispatcher{deps: d, set: s, random: randomBelow}
}

// Run works until ctx ends, then waits for the attempts in flight.
func (d *Dispatcher) Run(ctx context.Context) error {
	deliveries, events := make(chan struct{}, 1), make(chan struct{}, 1)
	var wg sync.WaitGroup
	for _, loop := range []func(){
		func() { d.deliverLoop(ctx, deliveries) },
		func() { d.eventLoop(ctx, events) },
		func() { d.sweepLoop(ctx) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop()
		}()
	}
	// Deliveries and events go on independently: a broker that is down must
	// not hold up a sign-in code.
	due := d.deps.Signals.WorkDue()
	tick := time.NewTicker(d.set.Sweep)
	defer tick.Stop()
	for {
		poke(deliveries)
		poke(events)
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case _, open := <-due:
			if !open {
				due = nil
			}
		case <-tick.C:
		}
	}
}

func poke(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// sweepLoop ends notices whose time is over and deletes what the retention no
// longer keeps.
func (d *Dispatcher) sweepLoop(ctx context.Context) {
	tick := time.NewTicker(d.set.Sweep)
	defer tick.Stop()
	purge := time.NewTicker(purgeEvery)
	defer purge.Stop()
	d.purge(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-purge.C:
			d.purge(ctx)
		case <-tick.C:
			if _, err := d.deps.Store.Expire(ctx); err != nil && ctx.Err() == nil {
				slog.Error("notices past their time not ended", "error", err)
			}
		}
	}
}

func (d *Dispatcher) purge(ctx context.Context) {
	if n, err := d.deps.Store.Purge(ctx); err != nil && ctx.Err() == nil {
		slog.Error("old notices not deleted", "error", err)
	} else if n > 0 {
		slog.Info("old notices deleted", "count", n)
	}
}

// deliverLoop claims only what a free worker can start at once, so a row never
// waits under a lease.
func (d *Dispatcher) deliverLoop(ctx context.Context, wake <-chan struct{}) {
	slots := make(chan struct{}, d.set.Workers)
	var inFlight sync.WaitGroup
	defer inFlight.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		for more := true; more; {
			free := takeSlots(ctx, slots)
			if free == 0 {
				return
			}
			work, err := d.claim(ctx, store.Delivery, free)
			for range free - len(work) {
				<-slots
			}
			if err != nil && ctx.Err() == nil {
				slog.Error("no deliveries claimed", "error", err)
			}
			for _, w := range work {
				inFlight.Add(1)
				go func() {
					defer inFlight.Done()
					defer func() { <-slots }()
					d.deliver(ctx, w)
				}()
			}
			more = len(work) == free
		}
	}
}

// takeSlots waits for one free slot and takes the other free ones with it. It
// returns 0 when ctx ended.
func takeSlots(ctx context.Context, slots chan struct{}) int {
	if ctx.Err() != nil {
		return 0
	}
	select {
	case <-ctx.Done():
		return 0
	case slots <- struct{}{}:
	}
	for n := 1; ; n++ {
		select {
		case slots <- struct{}{}:
		default:
			return n
		}
	}
}

func (d *Dispatcher) claim(ctx context.Context, k store.Kind, limit int) ([]store.Work, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return d.deps.Store.Claim(ctx, k, limit, d.set.Lease)
}

// deliver makes one attempt for one notice. It goes on when the service shuts
// down, and it ends with the lease at the latest.
func (d *Dispatcher) deliver(parent context.Context, w store.Work) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), d.set.Lease)
	defer cancel()
	started := time.Now()
	log := slog.With("notice", w.NoticeID, "type", w.Notice.Request.Notice, "attempt", w.Attempt)

	expires := w.Notice.Request.ExpiresAt
	if expires != nil && !d.deps.Clock.Now().Before(*expires) {
		d.settle(ctx, log, w, store.Outcome{State: notice.Failed, Reason: notice.Expired})
		return
	}
	offers, texts, err := d.typeOf(w.Notice)
	if err != nil {
		// During an update a newer replica may have accepted it; that one, or
		// this one after its own update, knows the notice.
		log.Warn("the catalogue of this replica does not hold the notice")
		d.retry(ctx, log, w, 0)
		return
	}
	channels := offers(d.deps.Channels, w.Notice.Request.To)
	if len(channels) == 0 {
		log.Warn("no channel of this Sovereign carries the notice")
		d.settle(ctx, log, w, store.Outcome{State: notice.Failed, Reason: notice.ChannelUnavailable})
		return
	}
	m, err := d.message(w)
	if err != nil {
		log.Error("the values cannot be opened", "class", class(err))
		d.retry(ctx, log, w, 0)
		return
	}
	m.Texts = texts

	var refused store.Outcome
	for i, c := range channels {
		if i > 0 && time.Since(started)+d.set.Attempt >= d.set.Lease {
			d.retry(ctx, log, w, 0) // the lease is too short for another attempt
			return
		}
		began := time.Now()
		result, err := d.send(ctx, c, m)
		clog := log.With("channel", c.Name(), "milliseconds", time.Since(began).Milliseconds())
		var refusal *channel.Refusal
		var later *channel.Later
		switch {
		case errors.As(err, &refusal):
			clog.Warn("refused", "reason", string(refusal.Reason))
			if refused.State == "" {
				refused = store.Outcome{State: notice.Failed, Channel: c.Name(), Reason: refusal.Reason}
			}
			continue
		case errors.As(err, &later):
			clog.Info("the other side asks to wait", "seconds", int(later.After.Seconds()))
			d.retry(ctx, clog, w, later.After)
		case err != nil:
			clog.Warn("attempt failed", "class", class(err))
			d.retry(ctx, clog, w, 0)
		case result.State == notice.Sent || result.State == notice.Delivered:
			d.settle(ctx, clog, w, store.Outcome{State: result.State, Channel: c.Name(), ProviderRef: result.ProviderRef})
		default: // a channel says a final no with a Refusal only
			clog.Info("still under way on the other side", "state", string(result.State))
			d.retry(ctx, clog, w, 0)
		}
		return
	}
	d.settle(ctx, log, w, refused)
}

// typeOf finds the type of a notice: the version of the product's own type that
// it was accepted with, or the catalogue's, which has no texts of its own.
func (d *Dispatcher) typeOf(n *store.New) (func([]channel.Channel, notice.Recipient) []channel.Channel, channel.Renderer, error) {
	if n.TypeID == "" {
		typ, err := d.deps.Catalogue.Lookup(n.Request.Notice)
		return typ.Offers, nil, err
	}
	own, err := catalogue.NewProduct(n.Caller.Organization(), n.Request.Notice, n.Definition)
	if err != nil {
		return nil, nil, err
	}
	return own.Offers, own, nil
}

// message opens the sealed values; they live only as long as the attempt.
func (d *Dispatcher) message(w store.Work) (channel.Message, error) {
	m := channel.Message{NoticeID: w.NoticeID, CallerID: w.Notice.Caller.ID, Account: w.Notice.Caller.Account,
		CallerName: w.Notice.Caller.DisplayName, Request: w.Notice.Request}
	if w.Notice.Sealed == nil {
		return m, nil
	}
	plain, err := d.deps.Vault.Open(w.NoticeID, *w.Notice.Sealed)
	if err != nil {
		return channel.Message{}, err
	}
	m.Request.Values = nil
	return m, json.Unmarshal(plain, &m.Request.Values)
}

// send renders and sends inside the attempt's time, and never past the expiry.
func (d *Dispatcher) send(ctx context.Context, c channel.Channel, m channel.Message) (channel.Result, error) {
	timeout := d.set.Attempt
	if m.Request.ExpiresAt != nil {
		timeout = min(timeout, m.Request.ExpiresAt.Sub(d.deps.Clock.Now()))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := c.Render(ctx, m)
	if err != nil {
		return channel.Result{}, err
	}
	return c.Send(ctx, m, r)
}

// settle writes the end of a notice. A message that is already out would go out
// again when this is lost, so it is tried until the lease ends.
func (d *Dispatcher) settle(ctx context.Context, log *slog.Logger, w store.Work, o store.Outcome) {
	for {
		err := d.deps.Store.Settle(ctx, w.Lease, o)
		switch {
		case err == nil:
			log.Info("notice settled", "state", string(o.State), "reason", string(o.Reason))
			return
		case errors.Is(err, store.ErrLeaseLost):
			log.Warn("another dispatcher holds the notice now", "state", string(o.State))
			return
		}
		log.Error("the state is not written", "state", string(o.State), "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(settleEvery):
		}
	}
}

// retry gives the row back for a later attempt; a wait of 0 is the backoff.
func (d *Dispatcher) retry(ctx context.Context, log *slog.Logger, w store.Work, wait time.Duration) {
	if wait <= 0 {
		wait = d.backoff(w.Attempt)
	}
	// When this fails the row comes back by itself at the end of the lease.
	if err := d.deps.Store.Retry(ctx, w.Lease, d.deps.Clock.Now().Add(wait)); err != nil {
		log.Warn("the next attempt is not written", "error", err)
	}
}

func (d *Dispatcher) backoff(attempt int) time.Duration {
	return backoff(d.set.BackoffBase, d.set.BackoffMax, attempt, d.random)
}

// eventLoop publishes. The store hands out only the first open event of a
// notice, so after a batch it asks again.
func (d *Dispatcher) eventLoop(ctx context.Context, wake <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		for d.publishBatch(ctx) {
		}
	}
}

// publishBatch says whether there may be more to publish now.
func (d *Dispatcher) publishBatch(ctx context.Context) bool {
	work, err := d.claim(ctx, store.Event, eventBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("no events claimed", "error", err)
		}
		return false
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.set.Lease)
	defer cancel()
	for i, w := range work {
		if time.Since(started)+d.set.Attempt >= d.set.Lease {
			d.giveBack(ctx, work[i:])
			return false
		}
		if err := d.publish(ctx, w); err != nil {
			slog.Warn("events not published", "count", len(work)-i, "class", class(err))
			d.giveBack(ctx, work[i:])
			return false
		}
		if err := d.deps.Store.Published(ctx, w.Lease); err != nil {
			// It goes out again with the same id; the stream drops the second.
			slog.Warn("a published event is not marked", "notice", w.NoticeID, "error", err)
		}
	}
	return len(work) > 0
}

func (d *Dispatcher) publish(ctx context.Context, w store.Work) error {
	ctx, cancel := context.WithTimeout(ctx, d.set.Attempt)
	defer cancel()
	return d.deps.Events.PublishRaw(ctx, w.Subject, w.EventID, w.Payload)
}

func (d *Dispatcher) giveBack(ctx context.Context, work []store.Work) {
	for _, w := range work {
		d.retry(ctx, slog.With("notice", w.NoticeID, "kind", string(w.Kind)), w, 0)
	}
}

// class names an error of an adapter for the log without its text: a mail
// server may quote the message, and with it a code, in its answer.
func class(err error) string {
	var answer *textproto.Error
	switch {
	case errors.As(err, &answer):
		return fmt.Sprintf("answer %d", answer.Code)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return fmt.Sprintf("%T", err)
}
