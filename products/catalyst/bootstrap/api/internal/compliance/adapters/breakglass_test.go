package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// The break-glass uses (CMP-152), from the messages the console's own write
// publishes: clusterwrite.BreakGlass on an audit.Bus whose publisher wraps
// each event as natspub.AuditPublisher does (a CloudEvent whose id is the
// event's).

// stream records the messages of the audit subject.
type stream struct {
	mu   sync.Mutex
	msgs [][]byte
}

func (s *stream) Publish(_ context.Context, ev audit.Event) error {
	ce, err := natsbus.NewCloudEvent(BreakGlassSubject, "catalyst-api/test", "", ev)
	if err != nil {
		return err
	}
	ce.ID = ev.ID
	body, err := json.Marshal(ce)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.msgs = append(s.msgs, body)
	s.mu.Unlock()
	return nil
}

// write makes one write through the console's break-glass on cluster and
// returns the intent and the result it publishes.
func (s *stream) write(t *testing.T, bus *audit.Bus, cluster string) (intent, result []byte) {
	t.Helper()
	before := len(s.msgs)
	rec := httptest.NewRecorder()
	finish, ok := clusterwrite.BreakGlass(rec, httptest.NewRequest(http.MethodPut, "/", nil), bus, clusterwrite.Write{
		Cluster: cluster, Verb: "scale", Resource: "deployments", Namespace: "shop", Name: "web", Reason: "the web tier is down",
	})
	if !ok {
		t.Fatalf("the break-glass write was refused: %d %s", rec.Code, rec.Body.String())
	}
	finish(context.Background(), nil)
	if len(s.msgs) != before+2 {
		t.Fatalf("the write published %d messages, want its intent and its result", len(s.msgs)-before)
	}
	return s.msgs[before], s.msgs[before+1]
}

func newStream() (*stream, *audit.Bus) {
	s := &stream{}
	return s, audit.NewBus(audit.BusConfig{Publisher: s})
}

// readAll takes the bodies as one reading of the stream whose last message
// is the newest of the subject, with pending messages after it.
func readAll(bg *BreakGlass, since time.Time, pending uint64, bodies ...[]byte) {
	n := uint64(len(bodies))
	bg.begin(n, since)
	for seq := uint64(1); seq <= n; seq++ {
		bg.take(bodies[seq-1], seq, pending+n-seq, nil)
	}
}

// answer is the answer of the source: the reason, or the uses by cluster.
func answer(bg *BreakGlass) string {
	if r := bg.Unknown(); r != "" {
		return "not known: " + r
	}
	uses, _ := bg.Uses()
	return fmt.Sprint(uses)
}

// sent records the changes the source reports: "every" for nil.
type sent struct {
	mu  sync.Mutex
	got []string
}

func (s *sent) add(clusters []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clusters == nil {
		s.got = append(s.got, "every")
		return
	}
	s.got = append(s.got, fmt.Sprint(clusters))
}

func (s *sent) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

func TestBreakGlassAnIntentAndItsResultAreOneUse(t *testing.T) {
	s, bus := newStream()
	intent, result := s.write(t, bus, "c2")
	op, _ := clusterwrite.Operation(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), bus, clusterwrite.Op{Cluster: "c2", Name: "restart", Target: "shop/web"})
	op(context.Background(), nil) // an operation is no break-glass write
	bus.Publish(context.Background(), audit.Event{AuditType: "rbac-grant-created", SovereignID: "c2"})
	bg := NewBreakGlass(nil)
	readAll(bg, time.Time{}, 0, s.msgs...)
	if got := answer(bg); got != "map[c2:1]" || len(s.msgs) != 5 || intent == nil || result == nil {
		t.Fatalf("an intent with its result, an operation and another event: %s of %d messages; want one use in c2", got, len(s.msgs))
	}
}

func TestBreakGlassAResultWithoutItsIntentCountsNothing(t *testing.T) {
	s, bus := newStream()
	_, result := s.write(t, bus, "c2")
	bg := NewBreakGlass(nil)
	readAll(bg, time.Time{}, 0, result)
	if uses, _ := bg.Uses(); bg.Unknown() != "" || uses == nil || uses["c2"] != 0 || len(uses) != 0 {
		t.Fatalf("a result alone: %s; want known and no use", answer(bg))
	}
}

func TestBreakGlassTheSameIdTwiceCountsOnce(t *testing.T) {
	s, bus := newStream()
	intent, result := s.write(t, bus, "c1")
	var seen sent
	bg := NewBreakGlass(seen.add)
	readAll(bg, time.Time{}, 0, intent, result, intent) // the intent published again
	bg.take(intent, 4, 0, nil)                          // and once more, live
	if got := answer(bg); got != "map[c1:1]" || !reflect.DeepEqual(seen.take(), []string{"every"}) {
		t.Fatalf("one intent read three times: %s; want one use and only the change of the reading", got)
	}
}

func TestBreakGlassARestartRebuildsTheSameCount(t *testing.T) {
	s, bus := newStream()
	for _, c := range []string{"c1", "c1", "c2", ""} {
		s.write(t, bus, c)
	}
	since := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	before := NewBreakGlass(nil)
	readAll(before, since, 0, s.msgs[:4]...)
	before.take(s.msgs[4], 5, 3, nil) // the rest arrive live
	before.take(s.msgs[5], 6, 2, nil)
	before.take(s.msgs[6], 7, 1, nil)
	before.take(s.msgs[7], 8, 0, nil)
	after := NewBreakGlass(nil) // the API started again: the count is rebuilt from the stream
	readAll(after, since, 0, s.msgs...)
	uses, from := after.Uses()
	if want := "map[:1 c1:2 c2:1]"; answer(before) != want || answer(after) != want || !from.Equal(since) {
		t.Fatalf("before the restart %s, after it %s from %s; want %s from %s", answer(before), answer(after), from, want, since)
	}
	if uses[""] != 1 {
		t.Fatalf("the intent that names no cluster: %v; want it under the region not known", uses)
	}
}

func TestBreakGlassTwoConsumersCountEachUseOnce(t *testing.T) {
	s, bus := newStream()
	for range 50 {
		s.write(t, bus, "c1")
	}
	bg := NewBreakGlass(nil)
	readAll(bg, time.Time{}, 0, s.msgs[0], s.msgs[1])
	var wg sync.WaitGroup
	for range 2 { // two consumers deliver the same messages to the live reading
		wg.Add(1)
		go func() {
			defer wg.Done()
			seq := uint64(0)
			for _, m := range s.msgs {
				seq++
				bg.take(m, seq, 0, nil)
			}
		}()
	}
	wg.Wait()
	if got := answer(bg); got != "map[c1:50]" {
		t.Fatalf("two consumers of 100 messages: %s; want 50 uses", got)
	}
	readAll(bg, time.Time{}, 0, s.msgs...) // a reading after a reconnect replaces the last one, never adds to it
	if got := answer(bg); got != "map[c1:50]" {
		t.Fatalf("a second reading of the same stream: %s; want 50 uses", got)
	}
}

func TestBreakGlassIsNotKnownUntilItKnows(t *testing.T) {
	s, bus := newStream()
	intent, _ := s.write(t, bus, "c1")
	cloud := func(data string) []byte {
		b, _ := json.Marshal(natsbus.CloudEvent{SpecVersion: "1.0", ID: "01HZZ", Type: "io.openova." + BreakGlassSubject, Source: "x", Data: json.RawMessage(data)})
		return b
	}
	since := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		run  func(bg *BreakGlass)
		want string
	}{
		{"never read", func(*BreakGlass) {}, "not known: " + BreakGlassNotRead},
		{"being read", func(bg *BreakGlass) { bg.begin(2, since); bg.take(intent, 1, 1, nil) }, "not known: " + BreakGlassReplaying},
		{"read", func(bg *BreakGlass) { readAll(bg, since, 0, intent) }, "map[c1:1]"},
		{"behind the stream", func(bg *BreakGlass) { readAll(bg, since, 3, intent) }, "not known: The reading has not reached the last 3 audit events of the stream yet"},
		{"caught up", func(bg *BreakGlass) { readAll(bg, since, 1, intent); bg.take(intent, 2, 0, nil) }, "map[c1:1]"},
		{"disconnected", func(bg *BreakGlass) { readAll(bg, since, 0, intent); bg.disconnected() }, "not known: The stream of the audit events is not connected since 2026-11-22T10:00:00Z"},
		{"lost", func(bg *BreakGlass) { readAll(bg, since, 0, intent); bg.lost(errors.New("next: nats: timeout")) }, "not known: The audit events are not read: next: nats: timeout"},
		{"lost after a disconnect", func(bg *BreakGlass) { bg.disconnected(); bg.lost(errors.New("x")) }, "not known: The stream of the audit events is not connected since 2026-11-22T10:00:00Z"},
		{"read again after a disconnect", func(bg *BreakGlass) { bg.disconnected(); readAll(bg, since, 0, intent) }, "map[c1:1]"},
		{"disconnected while being read", func(bg *BreakGlass) { bg.begin(1, since); bg.disconnected(); bg.take(intent, 1, 0, nil) }, "not known: The stream of the audit events is not connected since 2026-11-22T10:00:00Z"},
		{"a message that is no CloudEvent", func(bg *BreakGlass) { readAll(bg, since, 0, intent, []byte("{")) }, "not known: 1 audit events could not be read, so a use may be missing; the first: natsbus: decode CloudEvent: unexpected end of JSON input"},
		{"an audit event that does not decode", func(bg *BreakGlass) { readAll(bg, since, 0, cloud(`"x"`), cloud(`[]`)) }, "not known: 2 audit events could not be read, so a use may be missing; the first: audit event 01HZZ: json: cannot unmarshal string into Go value of type audit.Event"},
		{"a break-glass event of no phase", func(bg *BreakGlass) { readAll(bg, since, 0, cloud(`{"auditType":"break-glass","id":"01HZY"}`)) }, `not known: 1 audit events could not be read, so a use may be missing; the first: break-glass event 01HZY: phase "" is neither intent nor result`},
		{"a break-glass intent with no id", func(bg *BreakGlass) {
			b, _ := json.Marshal(natsbus.CloudEvent{SpecVersion: "1.0", Data: json.RawMessage(`{"auditType":"break-glass","phase":"intent","sovereignId":"c1"}`)})
			readAll(bg, since, 0, b)
		}, "not known: 1 audit events could not be read, so a use may be missing; the first: break-glass intent: no id"},
		{"an unreadable message live", func(bg *BreakGlass) { readAll(bg, since, 0, intent); bg.take([]byte("{"), 2, 0, nil) }, "not known: 1 audit events could not be read, so a use may be missing; the first: natsbus: decode CloudEvent: unexpected end of JSON input"},
	}
	for _, c := range cases {
		bg := NewBreakGlass(nil)
		bg.Now = func() time.Time { return since.Add(time.Hour) }
		c.run(bg)
		if got := answer(bg); got != c.want {
			t.Errorf("%s: %q; want %q", c.name, got, c.want)
		}
	}
	bg := NewBreakGlass(nil) // not known keeps the last count: it is not shown, never lost
	readAll(bg, since, 0, intent)
	bg.disconnected()
	if uses, from := bg.Uses(); uses["c1"] != 1 || !from.Equal(since) {
		t.Fatalf("not known after a reading: %v from %s; want the last reading kept", uses, from)
	}
}

func TestBreakGlassSendsAChangeOnEveryChangeOfTheAnswer(t *testing.T) {
	s, bus := newStream()
	i1, r1 := s.write(t, bus, "c1")
	i2, _ := s.write(t, bus, "c2")
	i3, _ := s.write(t, bus, "")
	i4, _ := s.write(t, bus, "c2")
	var seen sent
	bg := NewBreakGlass(seen.add)
	steps := []struct {
		name string
		do   func()
		want []string
	}{
		{"a reading begins", func() { bg.begin(1, time.Time{}) }, nil},
		{"the reading completes", func() { bg.take(i1, 1, 0, nil) }, []string{"every"}},
		{"its result", func() { bg.take(r1, 2, 0, nil) }, nil},
		{"the same intent again", func() { bg.take(i1, 3, 0, nil) }, nil},
		{"a use in c2", func() { bg.take(i2, 4, 0, nil) }, []string{"[c2]"}},
		{"a use of no region", func() { bg.take(i3, 5, 0, nil) }, []string{"every"}},
		{"behind the stream", func() { bg.take(r1, 6, 2, nil) }, []string{"every"}},
		{"a use while behind", func() { bg.take(i4, 7, 1, nil) }, nil},
		{"caught up", func() { bg.take(r1, 8, 0, nil) }, []string{"every"}},
		{"disconnected", func() { bg.disconnected() }, []string{"every"}},
		{"disconnected again", func() { bg.disconnected() }, nil},
		{"lost while disconnected", func() { bg.lost(errors.New("x")) }, nil},
		{"read again", func() { readAll(bg, time.Time{}, 0, i1, i2) }, []string{"every"}},
		{"lost", func() { bg.lost(errors.New("x")) }, []string{"every"}},
	}
	for _, st := range steps {
		st.do()
		if got := seen.take(); !reflect.DeepEqual(got, st.want) {
			t.Fatalf("%s: changes %v; want %v (answer %s)", st.name, got, st.want, answer(bg))
		}
	}
}

func TestBreakGlassCountsFromTheFirstMessageTheStreamHolds(t *testing.T) {
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	first, created := now.Add(-100*time.Hour), now.Add(-400*time.Hour)
	info := func(msgs uint64, age time.Duration, created time.Time) *jetstream.StreamInfo {
		return &jetstream.StreamInfo{Created: created, Config: jetstream.StreamConfig{MaxAge: age}, State: jetstream.StreamState{Msgs: msgs, FirstTime: first}}
	}
	for _, c := range []struct {
		name string
		info *jetstream.StreamInfo
		want time.Time
	}{
		{"a stream with messages", info(3, 336*time.Hour, created), first},
		{"an empty stream older than its age limit", info(0, 336*time.Hour, created), now.Add(-336 * time.Hour)},
		{"an empty stream younger than its age limit", info(0, 336*time.Hour, now.Add(-time.Hour)), now.Add(-time.Hour)},
		{"an empty stream with no age limit", info(0, 0, created), created},
	} {
		if got := countedSince(c.info, now); !got.Equal(c.want) {
			t.Errorf("%s: %s; want %s", c.name, got, c.want)
		}
	}
}

func TestBreakGlassReadsAgainAfterAnAttemptEnds(t *testing.T) {
	var waits []time.Duration
	attempts := 0
	run, end := context.WithCancel(context.Background())
	defer end()
	bg := NewBreakGlass(nil)
	bg.read = func(context.Context, string, compliance.WarnFunc) error {
		attempts++
		return errors.New("connect: dial tcp 127.0.0.1:4222: connect: connection refused")
	}
	bg.sleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		if len(waits) == 3 {
			end()
		}
		return len(waits) < 3
	}
	bg.Run(run, "nats://x", nil)
	if want := "not known: The audit events are not read: connect: dial tcp 127.0.0.1:4222: connect: connection refused"; answer(bg) != want || attempts != 3 || !reflect.DeepEqual(waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
		t.Fatalf("%d attempts that failed, waits %v: %s; want %s and waits of 1, 2 and 4 s", attempts, waits, answer(bg), want)
	}
}
