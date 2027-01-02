package handlers

// outbox_pause_test.go: how long a refused event waits for its next try.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// The bound that docs/RUNBOOKS.md names: below the minute in which an event
// leaves after the broker takes events again, and below the two minutes in which
// the broker knows a copy.
func TestPause_GrowsToABoundWithARandomPart(t *testing.T) {
	h := &Handler{}
	if got := h.longestPause(); got != 50*time.Second {
		t.Errorf("the longest pause is %v, want 50 s", got)
	}
	for refusals, least := range map[int]time.Duration{
		0: 5 * time.Second, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		4: 40 * time.Second, 5: 40 * time.Second, 1 << 40: 40 * time.Second,
	} {
		seen := map[time.Duration]bool{}
		for range 200 {
			got := h.pauseAfter(refusals)
			if got < least || got > least+least/4 {
				t.Fatalf("after %d refusals a pause of %v, want %v and up to a quarter more", refusals, got, least)
			}
			seen[got] = true
		}
		if len(seen) < 100 {
			t.Errorf("after %d refusals %d different pauses of 200: they come back together", refusals, len(seen))
		}
	}
}

// triesOf refuses every event and remembers when each came.
type triesOf struct {
	mu sync.Mutex
	at []time.Time
}

func (r *triesOf) refuse(*events.Event) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = append(r.at, time.Now())
	return true
}

func (r *triesOf) all() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.at)
}

func pauseOf(t *testing.T, h *Handler, organization string) store.Pause {
	t.Helper()
	p, err := h.outbox().PauseOf(context.Background(), organization)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		return store.Pause{}
	}
	return *p
}

// The pauses between the tries of one refused event, measured.
func TestPause_TheTriesComeWithGrowingPauses(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		r := &triesOf{}
		h := process(&broker{refuse: r.refuse})
		h.retryAfter = 100 * time.Millisecond
		job := openJobRow(t, h, "org-a", "k")
		runOutbox(t, h)
		if err := endInstall(h, job); err != nil {
			t.Fatal(err)
		}
		eventually(t, "six tries", func() bool { return len(r.all()) >= 6 })
		at := r.all()
		for i, least := range []time.Duration{100, 200, 400, 800, 800} {
			least *= time.Millisecond
			// The store rounds the time of the next try to a millisecond.
			if got := at[i+1].Sub(at[i]); got < least-5*time.Millisecond || got > least+least/4+time.Second {
				t.Errorf("pause %d was %v, want %v and up to a quarter more", i+1, got, least)
			}
		}
	})
}

// A new process goes on where the last one stopped: it does not try before the
// time the last one set, and it counts on.
func TestPause_ARestartKeepsTheTriesAndTheNextTime(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		first := process(&broker{refuse: all})
		first.retryAfter = 300 * time.Millisecond
		if err := endInstall(first, openJobRow(t, first, "org-a", "k")); err != nil {
			t.Fatal(err)
		}
		first.sendWaiting(context.Background())
		first.sendWaiting(context.Background())
		kept := pauseOf(t, first, "org-a")
		if kept.Tries != 3 || time.Until(kept.Until) < time.Second {
			t.Fatalf("kept %+v, want three tries and a pause of 1.2 s", kept)
		}

		r := &triesOf{}
		next := process(&broker{refuse: r.refuse})
		next.retryAfter = first.retryAfter
		runOutbox(t, next)
		eventually(t, "the next process tries", func() bool { return len(r.all()) == 1 })
		if at := r.all()[0]; at.Before(kept.Until) {
			t.Errorf("tried %v before the time that was kept", kept.Until.Sub(at))
		}
		eventually(t, "the refusal is kept", func() bool { return pauseOf(t, next, "org-a").Tries == 4 })
	})
}

// A clock that was wrong has set a time that is far away, or long ago. Neither
// holds the event up.
func TestPause_AClockThatJumpedHoldsNothingUp(t *testing.T) {
	for name, until := range map[string]time.Duration{"ahead": 24 * time.Hour, "behind": -24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
				b := &broker{refuse: all}
				h := process(b)
				if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
					t.Fatal(err)
				}
				p := pauseOf(t, h, "org-a")
				p.Until = time.Now().Add(until)
				if err := h.outbox().KeepPause(context.Background(), p); err != nil {
					t.Fatal(err)
				}
				b.set(nil)
				next := process(b)
				runOutbox(t, next)
				eventually(t, "the event leaves", func() bool { return noneWaits(t, next) })
			})
		})
	}
}

// While the oldest event of an Organization waits for its next try, no later one
// leaves, and then both leave in their order. Another Organization's do not wait.
func TestPause_HoldsTheOrderOfAnOrganization(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all}
		h := process(b)
		h.retryAfter = time.Second
		if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
			t.Fatal(err)
		}
		if err := h.publishEvent(context.Background(), "provision.tenant_removed", "org-a", map[string]string{}); err != nil {
			t.Fatal(err)
		}
		until := pauseOf(t, h, "org-a").Until
		b.set(nil)
		runOutbox(t, h)
		if err := endInstall(h, openJobRow(t, h, "org-b", "b")); err != nil {
			t.Fatal(err)
		}
		if got := b.events(); time.Now().Before(until) && (len(got) != 1 || got[0].TenantID != "org-b") {
			t.Errorf("%v left during the pause, want the event of the other Organization alone", b.types())
		}
		eventually(t, "every event leaves", func() bool { return noneWaits(t, h) })
		if got := b.types()[1:]; !slices.Equal(got, []string{"provision.app_ready", "provision.tenant_removed"}) {
			t.Errorf("left %v, want them in their order", got)
		}
		if time.Now().Before(until) {
			t.Error("the events left before the pause had passed")
		}
		eventually(t, "the pause is removed", func() bool { return pauseOf(t, h, "org-a").Event == "" })
	})
}

// Two processes run beside each other while a new version starts. Their copies
// have one id, no event overtakes another, and each counts on from the other's.
func TestPause_TwoProcessesKeepOneOrderAndOneCount(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all}
		one, two := process(b), process(b)
		one.retryAfter, two.retryAfter = 100*time.Millisecond, 100*time.Millisecond
		if err := endInstall(one, openJobRow(t, one, "org-a", "k")); err != nil {
			t.Fatal(err)
		}
		if err := two.publishEvent(context.Background(), "provision.tenant_removed", "org-a", map[string]string{}); err != nil {
			t.Fatal(err)
		}
		if n := pauseOf(t, one, "org-a").Tries; n != 2 {
			t.Errorf("%d tries are kept after one of each process, want 2", n)
		}
		runOutbox(t, one)
		runOutbox(t, two)
		eventually(t, "both are refused more", func() bool { return pauseOf(t, one, "org-a").Tries >= 4 })
		b.set(nil)
		eventually(t, "every event leaves", func() bool { return noneWaits(t, one) })
		var order []string
		for _, e := range b.events() {
			if !slices.Contains(order, e.ID) {
				order = append(order, e.ID)
			}
		}
		if len(order) != 2 || b.types()[0] != "provision.app_ready" {
			t.Errorf("left %v with %d ids, want two events in their order", b.types(), len(order))
		}
	})
}

type noPauseKept struct{ outboxStore }

func (noPauseKept) KeepPause(context.Context, store.Pause) error { return errEnded }

// A store that does not take the pause: the process keeps to the one it knows,
// and the pauses grow all the same.
func TestPause_GrowsAlsoWhenTheStoreDoesNotTakeIt(t *testing.T) {
	r := &triesOf{}
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: noPauseKept{&memOutbox{}}, Producer: &broker{refuse: r.refuse}, retryAfter: 100 * time.Millisecond}
	job := openJobRow(t, h, "org-a", "k")
	runOutbox(t, h)
	if err := endInstall(h, job); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	h.Wake.look() // another look does not shorten it
	eventually(t, "four tries", func() bool { return len(r.all()) >= 4 })
	at := r.all()
	for i, least := range []time.Duration{100, 200, 400} {
		if got := at[i+1].Sub(at[i]); got < least*time.Millisecond-5*time.Millisecond {
			t.Errorf("pause %d was %v, want at least %d ms", i+1, got, least)
		}
	}
}

// The widest notice wins, whatever the order, and none waits.
func TestWake_KeepsTheWidestNotice(t *testing.T) {
	w := NewWake()
	w.paused()
	w.Notice()
	w.look()
	w.paused()
	if got := <-w; got != everyEvent || len(w) != 0 {
		t.Errorf("held %v and %d more, want the widest alone", got, len(w))
	}
	Wake(nil).Notice()
}

// slowBroker takes the first event and answers too late for the caller.
type slowBroker struct {
	events.BrokerPublisher
	once sync.Once
}

func (s *slowBroker) Publish(ctx context.Context, topic string, e *events.Event) error {
	err := s.BrokerPublisher.Publish(ctx, topic, e)
	s.once.Do(func() { err = errors.Join(err, context.DeadlineExceeded) })
	return err
}

// The broker has taken the event and its answer came too late. The copy after the
// pause has the same id, and the stream holds the event once.
func TestPause_OnABroker_ASlowAnswerMakesNoSecondEvent(t *testing.T) {
	needsBroker(t)
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}, retryAfter: 300 * time.Millisecond}
	_, _, stream := realBroker(t, h)
	h.Producer = &slowBroker{BrokerPublisher: h.Producer}
	if err := endInstall(h, openJobRow(t, h, "org-a", "k")); err != nil {
		t.Fatal(err)
	}
	if noneWaits(t, h) {
		t.Fatal("the event is marked as sent without an answer")
	}
	eventually(t, "the copy is taken", func() bool { return noneWaits(t, h) })
	if n := held(t, stream, "provision.app_ready"); n != 1 {
		t.Errorf("the stream holds the event %d times, want once", n)
	}
}
