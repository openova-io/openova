package handlers

// outbox_wake_test.go: what sends a waiting row again. Only a refusal is followed
// by a try of its own, and not before outboxRetry has passed: each test that
// waits for "nothing" would see the row leave if one came earlier. The pauses
// themselves are in outbox_pause_test.go.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// runOutbox starts RunOutbox and gives the stop that waits for its end. A Wake
// that the handler has stays: a try set before (tryAgainLater) reads it on its
// own timer.
func runOutbox(t *testing.T, h *Handler) {
	t.Helper()
	if h.Wake == nil {
		h.Wake = NewWake()
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { h.RunOutbox(ctx); close(stopped) }()
	t.Cleanup(func() { cancel(); <-stopped })
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

// refusing refuses every event and counts its tries.
func refusing(tries *atomic.Int64) func(*events.Event) bool {
	return func(*events.Event) bool { tries.Add(1); return true }
}

func noneWaits(t *testing.T, h *Handler) bool {
	t.Helper()
	left, err := h.outbox().OrganizationsWaiting(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return len(left) == 0
}

// The end of a background wait has no received event that comes again. The
// notice that the broker is back sends it, once, and nothing sends it before.
func TestOutbox_ANoticeSendsWhatTheBrokerRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		var tries atomic.Int64
		b := &broker{refuse: refusing(&tries)}
		h := process(b)
		if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
			t.Fatal(err)
		}
		runOutbox(t, h)
		eventually(t, "the look at the start is refused too", func() bool { return tries.Load() == 2 })
		b.set(nil)
		time.Sleep(300 * time.Millisecond)
		if got := b.types(); len(got) != 0 {
			t.Fatalf("%v left without a notice", got)
		}
		h.Wake.Notice()
		eventually(t, "the event is marked as sent", func() bool { return noneWaits(t, h) })
		h.Wake.Notice()
		time.Sleep(100 * time.Millisecond)
		if got := b.types(); !slices.Equal(got, []string{"provision.app_ready"}) {
			t.Errorf("sent %v, want the end of the install once", got)
		}
	})
}

// The broker refuses while its connection stays, so nobody gives a notice. The
// refused events of each Organization leave all the same, and so does one of an
// Organization that was not refused.
func TestOutbox_RefusedEventsLeaveWithoutANotice(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		var tries atomic.Int64
		b := &broker{refuse: refusing(&tries)}
		h := process(b)
		for _, organization := range []string{"org-a", "org-b"} {
			if err := endInstall(h, openJobRow(t, h, organization, organization)); err != nil {
				t.Fatal(err)
			}
		}
		runOutbox(t, h)
		eventually(t, "the look at the start is refused too", func() bool { return tries.Load() == 4 })
		b.set(nil)
		if err := endInstall(h, openJobRow(t, h, "org-c", "c")); err != nil {
			t.Fatal(err)
		}
		eventually(t, "no event waits", func() bool { return noneWaits(t, h) })
		if n := len(b.events()); n != 3 {
			t.Errorf("%d events left, want 3", n)
		}
	})
}

// An event that is refused for ever, among others that leave, does not keep
// RunOutbox busy.
func TestOutbox_AnEventRefusedForEverIsNotTriedWithoutPause(t *testing.T) {
	var tries atomic.Int64
	b := &broker{refuse: func(e *events.Event) bool {
		if e.TenantID != "org-a" {
			return false
		}
		tries.Add(1)
		return true
	}}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: b}
	runOutbox(t, h)
	for _, organization := range []string{"org-a", "org-b", "org-c"} {
		if err := endInstall(h, openJobRow(t, h, organization, organization)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	// One at its own record, one at the start, and one for each event that left.
	if n := tries.Load(); n > 4 {
		t.Errorf("the refused event was tried %d times in 300 ms, want at most 4", n)
	}
}

// The broker refuses everything, and one event of org-a for ever. It takes events
// again while its connection stays, so nobody gives a notice and no other event
// leaves. The events of org-b and org-c leave in their order all the same, and
// nothing of org-a overtakes the refused one.
func comesBackInSilence(t *testing.T, h *Handler, b *broker, within time.Duration) {
	t.Helper()
	ctx := context.Background()
	runOutbox(t, h)
	for _, organization := range []string{"org-a", "org-b", "org-c"} {
		if err := endInstall(h, openJobRow(t, h, organization, organization)); err != nil {
			t.Fatal(err)
		}
		if err := h.publishEvent(ctx, "provision.tenant_removed", organization, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	b.set(func(e *events.Event) bool { return e.TenantID == "org-a" && e.Type == "provision.app_ready" })
	back := time.Now()
	for len(b.events()) < 4 {
		if time.Since(back) > within {
			t.Fatalf("%v left within %v, want both events of two Organizations", b.types(), within)
		}
		time.Sleep(5 * time.Millisecond)
	}
	sent := map[string][]string{}
	for _, e := range b.events() {
		sent[e.TenantID] = append(sent[e.TenantID], e.Type)
	}
	want := []string{"provision.app_ready", "provision.tenant_removed"}
	if !slices.Equal(sent["org-b"], want) || !slices.Equal(sent["org-c"], want) || len(sent["org-a"]) != 0 {
		t.Errorf("sent %v, want %v for org-b and org-c and nothing for org-a", sent, want)
	}
}

func TestOutbox_ABrokerThatComesBackInSilenceGetsTheOthersEvents(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all}
		h := process(b)
		h.retryAfter = 200 * time.Millisecond
		comesBackInSilence(t, h, b, 20*time.Second)
		b.set(nil)
		eventually(t, "the event that was refused longest leaves too", func() bool { return noneWaits(t, h) })
		if n := len(b.events()); n != 6 {
			t.Errorf("%d events left, want 6", n)
		}
	})
}

// The same with the pause of a real process.
func TestOutbox_TheOthersEventsLeaveWithinOneMinute(t *testing.T) {
	t.Parallel()
	b := &broker{refuse: all}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: b}
	comesBackInSilence(t, h, b, time.Minute)
}

// A store that does not answer for a while gives no notice either: the unread
// outbox is read later, and an end that was not kept is kept.
func TestOutbox_AStoreThatComesBackInSilenceIsReadAgain(t *testing.T) {
	jobs, provisions, rows := newMemJobs(), newMemProvisions(), &memOutbox{}
	first := &Handler{Jobs: jobs, Provisions: provisions, Outbox: rows, Producer: &broker{refuse: all}}
	if err := endInstall(first, openJobRow(t, first, "org-a", "a")); err != nil {
		t.Fatal(err)
	}
	b := &broker{}
	away := &awayStore{outboxStore: rows}
	h := &Handler{Jobs: jobs, Provisions: provisions, Outbox: away, Producer: b, retryAfter: 100 * time.Millisecond}
	s := watched(t, h, true)
	eventually(t, "the outbox was read more than once", func() bool { return s.looks.Load() > 2 })
	s.blind.Store(false)
	eventually(t, "the event left behind leaves", func() bool { return len(b.ids("provision.app_ready")) == 1 })

	p := openProvision(t, h, "org-b", "order-1", "")
	away.away.Store(true)
	h.completeProvision(context.Background(), p.ID, "org-b", "bravo")
	time.Sleep(300 * time.Millisecond) // the one more try that persist asks for is over
	away.away.Store(false)
	eventually(t, "the end is told", func() bool { return len(b.ids("provision.completed")) == 1 })
}

// One look follows a refusal, however many events are refused, and none follows
// it when nothing waits any more.
func TestOutbox_ARefusalAsksForOneLook(t *testing.T) {
	b := &broker{refuse: all}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: b, retryAfter: 400 * time.Millisecond}
	s := watched(t, h, false)
	for i := range 20 {
		name := fmt.Sprintf("org-%d", i)
		if err := endInstall(h, openJobRow(t, h, name, name)); err != nil {
			t.Fatal(err)
		}
	}
	b.set(nil)
	eventually(t, "all have left", func() bool { return len(b.events()) == 20 })
	time.Sleep(time.Second)
	// The one at the start, the one after the pause, and the one that the first
	// event asks for when it leaves.
	if n := s.looks.Load(); n > 3 {
		t.Errorf("%d looks at the outbox for 20 refusals, want at most 3", n)
	}
}

// awayStore is an outbox whose store takes no row while it is away.
type awayStore struct {
	outboxStore
	away atomic.Bool
}

func (s *awayStore) AddOutgoing(ctx context.Context, o *store.Outgoing) error {
	if s.away.Load() {
		return errors.New("the store does not answer")
	}
	return s.outboxStore.AddOutgoing(ctx, o)
}

// An end the store refuses holds nobody up and is not lost: it is kept at the
// notice that the store is back, or when the store takes the row of another.
func TestOutbox_AnEndTheStoreRefusesIsKeptLater(t *testing.T) {
	for name, back := range map[string]func(*testing.T, *Handler){
		"at a notice": func(_ *testing.T, h *Handler) { h.Wake.Notice() },
		"after another row": func(t *testing.T, h *Handler) {
			if err := endInstall(h, openJobRow(t, h, "org-z", "z")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
				b := &broker{}
				h := process(b)
				away := &awayStore{outboxStore: h.Outbox}
				h.Outbox = away
				runOutbox(t, h)
				p, q := openProvision(t, h, "org-a", "order-1", ""), openProvision(t, h, "org-b", "order-2", "")
				away.away.Store(true)
				h.completeProvision(context.Background(), p.ID, "org-a", "acme")
				h.failProvision(context.Background(), q.ID, "org-b", 0, "timed out")
				time.Sleep(200 * time.Millisecond) // the one more try that persist asks for is over
				if got := b.types(); len(got) != 0 {
					t.Fatalf("sent %v, which is not kept", got)
				}
				away.away.Store(false)
				back(t, h)
				eventually(t, "both ends are told", func() bool {
					return len(b.ids("provision.completed")) == 1 && len(b.ids("provision.failed")) == 1
				})
				if one, two := provisionStatus(t, h, p.ID), provisionStatus(t, h, q.ID); one != "completed" || two != "failed" {
					t.Errorf("the provisions are %s and %s, want completed and failed", one, two)
				}
			})
		})
	}
}

// watchedStore counts the looks at the whole outbox, and fails them while it is
// blind. It refuses the next row when it is told to.
type watchedStore struct {
	outboxStore
	looks         atomic.Int64
	blind, refuse atomic.Bool
}

func (s *watchedStore) OrganizationsWaiting(ctx context.Context, cause string) ([]string, error) {
	if cause == "" {
		s.looks.Add(1)
		if s.blind.Load() {
			return nil, errors.New("the store does not answer")
		}
	}
	return s.outboxStore.OrganizationsWaiting(ctx, cause)
}

func (s *watchedStore) AddOutgoing(ctx context.Context, o *store.Outgoing) error {
	if s.refuse.CompareAndSwap(true, false) {
		return errors.New("the store does not answer")
	}
	return s.outboxStore.AddOutgoing(ctx, o)
}

// watched runs the outbox of h until its look at the start is over.
func watched(t *testing.T, h *Handler, blind bool) *watchedStore {
	t.Helper()
	s := &watchedStore{outboxStore: h.Outbox}
	s.blind.Store(blind)
	h.Outbox = s
	runOutbox(t, h)
	eventually(t, "the look at the start", func() bool { return s.looks.Load() == 1 })
	return s
}

// While nothing is refused, an event that leaves asks for no look.
func TestOutbox_NothingRefusedAsksForNoLook(t *testing.T) {
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: &broker{}}
	s := watched(t, h, false)
	for _, organization := range []string{"org-a", "org-b", "org-c"} {
		if err := endInstall(h, openJobRow(t, h, organization, organization)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := s.looks.Load(); n != 1 {
		t.Errorf("%d looks at the outbox, want the one at the start", n)
	}
}

// A process starts and cannot read what an earlier one left. The next event it
// sends brings that along.
func TestOutbox_AnUnreadableOutboxIsReadAfterTheNextEvent(t *testing.T) {
	jobs, provisions, rows := newMemJobs(), newMemProvisions(), &memOutbox{}
	first := &Handler{Jobs: jobs, Provisions: provisions, Outbox: rows, Producer: &broker{refuse: all}}
	if err := endInstall(first, openJobRow(t, first, "org-a", "a")); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Jobs: jobs, Provisions: provisions, Outbox: rows, Producer: &broker{}}
	s := watched(t, h, true)
	eventually(t, "the failed look is remembered", h.held.Load)
	s.blind.Store(false)
	if err := endInstall(h, openJobRow(t, h, "org-b", "b")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no event waits", func() bool { return noneWaits(t, h) })
}

// A store that refuses one row and answers at once again gives no notice of its
// own: the end asks for the second try itself.
func TestOutbox_AnEndRefusedOnceIsKeptWithoutANotice(t *testing.T) {
	b := &broker{}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, Producer: b}
	p := openProvision(t, h, "org-a", "order-1", "")
	s := watched(t, h, false)
	s.refuse.Store(true)
	h.completeProvision(context.Background(), p.ID, "org-a", "acme")
	eventually(t, "the end is told", func() bool { return len(b.ids("provision.completed")) == 1 })
}

// Sixty events are handled at once while the broker refuses every other one,
// and each comes again until it is acknowledged. RunOutbox looks at the same
// rows all the while. Each answer leaves once.
func TestOutbox_SixtyHandlersSendEachAnswerOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		var n atomic.Int64
		b := &broker{refuse: func(*events.Event) bool {
			time.Sleep(time.Millisecond) // long enough for a second sender to take the same row
			return n.Add(1)%2 == 0
		}}
		h := process(b)
		runOutbox(t, h)
		const received = 60
		var handlers sync.WaitGroup
		for i := range received {
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				event := &events.Event{ID: fmt.Sprintf("evt-%d", i), Type: "tenant.deleted"}
				organization := fmt.Sprintf("org-%d", i%7)
				for range 1000 {
					err := h.consume(context.Background(), event, func(ctx context.Context, _ *events.Event) error {
						return h.publishEvent(ctx, "provision.tenant_removed", organization, map[string]string{"n": event.ID})
					})
					if err == nil {
						return
					}
					if !errors.Is(err, errBroker) {
						t.Errorf("%s: %v", event.ID, err)
						return
					}
					h.Wake.Notice()
				}
				t.Errorf("%s was never acknowledged", event.ID)
			}()
		}
		handlers.Wait()
		if !noneWaits(t, h) {
			t.Error("every event is acknowledged and an answer still waits")
		}
		times := map[string]int{}
		for _, id := range b.ids("provision.tenant_removed") {
			times[id]++
		}
		if len(times) != received {
			t.Errorf("%d answers left, want %d", len(times), received)
		}
		for id, k := range times {
			if k != 1 {
				t.Errorf("the answer %s left %d times", id, k)
			}
		}
	})
}
