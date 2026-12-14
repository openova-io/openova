package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

// fakeOutbox is an in-memory event_outbox: rows are due until marked.
type fakeOutbox struct {
	rows     []store.OutboxEvent
	marked   map[string]bool
	failures map[string]string
	listErr  error
	markErr  error
	asked    int
}

func (f *fakeOutbox) ListDueOutbox(_ context.Context, limit int) ([]store.OutboxEvent, error) {
	f.asked = limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	var due []store.OutboxEvent
	for _, r := range f.rows {
		if !f.marked[r.ID] && len(due) < limit {
			due = append(due, r)
		}
	}
	return due, nil
}

func (f *fakeOutbox) MarkOutboxPublished(_ context.Context, id string) error {
	if f.markErr != nil {
		return f.markErr
	}
	if f.marked == nil {
		f.marked = map[string]bool{}
	}
	f.marked[id] = true
	return nil
}

func (f *fakeOutbox) RecordOutboxFailure(_ context.Context, id, reason string) error {
	if f.failures == nil {
		f.failures = map[string]string{}
	}
	f.failures[id] = reason
	return nil
}

// sentMsg is one publish the fake bus acknowledged.
type sentMsg struct {
	subject, msgID string
	body           []byte
}

// fakeBus acknowledges every publish except those whose identifier is in fail.
type fakeBus struct {
	sent []sentMsg
	fail map[string]bool
}

func (b *fakeBus) PublishRaw(_ context.Context, subject, msgID string, body []byte) error {
	if b.fail[msgID] {
		return errors.New("nats: no responders")
	}
	b.sent = append(b.sent, sentMsg{subject, msgID, body})
	return nil
}

func outboxRow(id string, at time.Time, payload string) store.OutboxEvent {
	return store.OutboxEvent{ID: id, Subject: store.WalletCreditedSubject, Payload: json.RawMessage(payload), CreatedAt: at}
}

func sentIDs(b *fakeBus) []string {
	var ids []string
	for _, m := range b.sent {
		ids = append(ids, m.msgID)
	}
	return ids
}

// TestOutboxRelay_PublishesThenMarks: every due row goes out in order as a
// CloudEvent whose id is the row identifier, and is marked only after the ack.
func TestOutboxRelay_PublishesThenMarks(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("GST", 4*3600))
	st := &fakeOutbox{rows: []store.OutboxEvent{
		outboxRow("01A", at, `{"orderIds":["o1"],"amountMicro":5000000,"balanceAfterMicro":5000000,"cause":"voucher"}`),
		outboxRow("01B", at.Add(time.Second), `{"orderIds":[],"amountMicro":1000000,"balanceAfterMicro":1000000,"cause":"voucher"}`),
	}}
	bus := &fakeBus{}
	r := &OutboxRelay{Store: st, Publisher: bus, Source: "billing/t1.omani.works"}

	n, err := r.Sweep(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("Sweep = %d, %v; want 2, nil", n, err)
	}
	if st.asked != DefaultOutboxRelayBatch {
		t.Errorf("batch asked = %d, want %d", st.asked, DefaultOutboxRelayBatch)
	}
	if got := sentIDs(bus); !reflect.DeepEqual(got, []string{"01A", "01B"}) {
		t.Fatalf("published %v, want [01A 01B]", got)
	}
	if !st.marked["01A"] || !st.marked["01B"] {
		t.Fatalf("marked %v, want both rows", st.marked)
	}
	m := bus.sent[0]
	if m.subject != store.WalletCreditedSubject {
		t.Errorf("subject %q, want %q", m.subject, store.WalletCreditedSubject)
	}
	var ce map[string]any
	if err := json.Unmarshal(m.body, &ce); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	want := map[string]any{
		"specversion":     "1.0",
		"id":              "01A",
		"type":            "io.openova.catalyst.wallet.credited.v1",
		"source":          "billing/t1.omani.works",
		"time":            "2026-12-01T06:00:00Z",
		"datacontenttype": "application/json",
		"data": map[string]any{
			"orderIds": []any{"o1"}, "amountMicro": float64(5000000),
			"balanceAfterMicro": float64(5000000), "cause": "voucher",
		},
	}
	if !reflect.DeepEqual(ce, want) {
		t.Fatalf("envelope\n got %v\nwant %v", ce, want)
	}
}

// TestOutboxRelay_CESubjectIsCarried: a row with a CloudEvents subject sends it.
func TestOutboxRelay_CESubjectIsCarried(t *testing.T) {
	row := outboxRow("01S", time.Unix(0, 0), `{}`)
	row.CESubject = "acme"
	bus := &fakeBus{}
	if _, err := (&OutboxRelay{Store: &fakeOutbox{rows: []store.OutboxEvent{row}}, Publisher: bus}).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ce map[string]any
	_ = json.Unmarshal(bus.sent[0].body, &ce)
	if ce["subject"] != "acme" {
		t.Fatalf("subject = %v, want acme", ce["subject"])
	}
}

// TestOutboxRelay_PublishFailureKeepsRowAndOrder: a row the bus refused is
// not marked, its failure is recorded, and no later row overtakes it.
func TestOutboxRelay_PublishFailureKeepsRowAndOrder(t *testing.T) {
	at := time.Now()
	st := &fakeOutbox{rows: []store.OutboxEvent{
		outboxRow("01A", at, `{}`), outboxRow("01B", at, `{}`), outboxRow("01C", at, `{}`),
	}}
	bus := &fakeBus{fail: map[string]bool{"01B": true}}
	r := &OutboxRelay{Store: st, Publisher: bus, Batch: 10}

	n, err := r.Sweep(context.Background())
	if err == nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1 and an error", n, err)
	}
	if st.asked != 10 {
		t.Errorf("batch asked = %d, want the relay's Batch 10", st.asked)
	}
	if got := sentIDs(bus); !reflect.DeepEqual(got, []string{"01A"}) {
		t.Fatalf("published %v, want only 01A (01C must not overtake 01B)", got)
	}
	if st.marked["01B"] || st.marked["01C"] {
		t.Fatalf("marked %v, want only 01A", st.marked)
	}
	// The recorded reason is the bus's own answer, word for word.
	if got := st.failures["01B"]; got != "nats: no responders" {
		t.Fatalf("failure of 01B recorded as %q, want the bus's answer %q (all: %v)", got, "nats: no responders", st.failures)
	}
	if len(st.failures) != 1 {
		t.Fatalf("failures recorded %v, want only 01B", st.failures)
	}

	// The bus answers again: the next pass sends 01B then 01C, in order.
	bus.fail = nil
	if n, err := r.Sweep(context.Background()); err != nil || n != 2 {
		t.Fatalf("second Sweep = %d, %v; want 2, nil", n, err)
	}
	if got := sentIDs(bus); !reflect.DeepEqual(got, []string{"01A", "01B", "01C"}) {
		t.Fatalf("published %v, want 01A 01B 01C", got)
	}
}

// TestOutboxRelay_MarkFailureRepublishesSameID: a row the bus acknowledged
// but that could not be marked is sent again with the same identifier, so the
// bus can drop the repeat.
func TestOutboxRelay_MarkFailureRepublishesSameID(t *testing.T) {
	st := &fakeOutbox{rows: []store.OutboxEvent{outboxRow("01A", time.Now(), `{}`), outboxRow("01B", time.Now(), `{}`)}, markErr: errors.New("conn reset")}
	bus := &fakeBus{}
	r := &OutboxRelay{Store: st, Publisher: bus}

	if n, err := r.Sweep(context.Background()); err == nil || n != 0 {
		t.Fatalf("Sweep = %d, %v; want 0 and an error", n, err)
	}
	st.markErr = nil
	if n, err := r.Sweep(context.Background()); err != nil || n != 2 {
		t.Fatalf("second Sweep = %d, %v; want 2, nil", n, err)
	}
	if got := sentIDs(bus); !reflect.DeepEqual(got, []string{"01A", "01A", "01B"}) {
		t.Fatalf("published %v, want 01A twice with the same id, then 01B", got)
	}
}

// TestOutboxRelay_ListFailurePublishesNothing: a failed read of the outbox
// is an error, never an empty outbox.
func TestOutboxRelay_ListFailurePublishesNothing(t *testing.T) {
	bus := &fakeBus{}
	r := &OutboxRelay{Store: &fakeOutbox{listErr: errors.New("db down")}, Publisher: bus}
	if n, err := r.Sweep(context.Background()); err == nil || n != 0 {
		t.Fatalf("Sweep = %d, %v; want 0 and an error", n, err)
	}
	if len(bus.sent) != 0 {
		t.Fatalf("published %d messages, want none", len(bus.sent))
	}
}

// TestOutboxRelay_NotWired: a relay without a store or a bus, including a
// typed nil pointer in either, reads nothing, sends nothing, never waits, and
// Run returns at once.
func TestOutboxRelay_NotWired(t *testing.T) {
	cases := map[string]func(st *fakeOutbox, bus *fakeBus) *OutboxRelay{
		"no store":     func(_ *fakeOutbox, bus *fakeBus) *OutboxRelay { return &OutboxRelay{Publisher: bus} },
		"no publisher": func(st *fakeOutbox, _ *fakeBus) *OutboxRelay { return &OutboxRelay{Store: st} },
		"typed nil bus": func(st *fakeOutbox, _ *fakeBus) *OutboxRelay {
			return &OutboxRelay{Store: st, Publisher: (*fakeBus)(nil)}
		},
		"typed nil store": func(_ *fakeOutbox, bus *fakeBus) *OutboxRelay {
			return &OutboxRelay{Store: (*fakeOutbox)(nil), Publisher: bus}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			st := &fakeOutbox{rows: []store.OutboxEvent{outboxRow("01A", time.Now(), `{}`)}}
			bus := &fakeBus{}
			r := mk(st, bus)
			waits := 0
			r.Wait = func(context.Context, time.Duration) bool { waits++; return false }
			r.Run(context.Background())
			if waits != 0 {
				t.Errorf("Run waited %d times, want it to return before any pass", waits)
			}
			if n, err := r.Sweep(context.Background()); err == nil || n != 0 {
				t.Errorf("Sweep = %d, %v; want 0 and the not-wired error", n, err)
			}
			if st.asked != 0 || len(bus.sent) != 0 {
				t.Errorf("store asked %d, bus sent %d; want neither touched", st.asked, len(bus.sent))
			}
		})
	}
	var nilRelay *OutboxRelay
	nilRelay.Run(context.Background()) // returns at once
}

// failingPasses is an outbox whose read fails or succeeds by pass: errs[i] is
// the answer of pass i; a pass past the end succeeds.
type failingPasses struct {
	errs   []error
	passes int
}

func (f *failingPasses) ListDueOutbox(context.Context, int) ([]store.OutboxEvent, error) {
	i := f.passes
	f.passes++
	if i < len(f.errs) {
		return nil, f.errs[i]
	}
	return nil, nil
}
func (f *failingPasses) MarkOutboxPublished(context.Context, string) error         { return nil }
func (f *failingPasses) RecordOutboxFailure(context.Context, string, string) error { return nil }

// TestOutboxRelay_RunBacksOffAndResets: after a failed pass Run waits the
// back-off (1 s, then 2 s for a second failure in a row), a pass without
// failure waits the interval and resets the count, so the next failure waits
// 1 s again. The wait is injected: no test waits on time.
func TestOutboxRelay_RunBacksOffAndResets(t *testing.T) {
	down := errors.New("db down")
	st := &failingPasses{errs: []error{down, down, nil, down}}
	var waits []time.Duration
	r := &OutboxRelay{Store: st, Publisher: &fakeBus{}, Interval: 7 * time.Second,
		Wait: func(_ context.Context, d time.Duration) bool {
			waits = append(waits, d)
			return len(waits) < 4
		}}
	r.Run(context.Background())
	want := []time.Duration{time.Second, 2 * time.Second, 7 * time.Second, time.Second}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits %v, want %v (back-off 1 s, 2 s, the interval after a good pass, then 1 s again)", waits, want)
	}
	if st.passes != 4 {
		t.Fatalf("passes %d, want 4", st.passes)
	}
}

// TestOutboxRelay_TimerWait: the default wait reports false at once on an
// ended context and true when its timer fires.
func TestOutboxRelay_TimerWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if timerWait(ctx, time.Hour) {
		t.Fatal("timerWait on an ended context = true, want false")
	}
	if !timerWait(context.Background(), 0) {
		t.Fatal("timerWait(0) = false, want true")
	}
}

// TestOutboxRelayBackoff: 1 s doubling, never above 60 s.
func TestOutboxRelayBackoff(t *testing.T) {
	cases := map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 6: 32 * time.Second,
		7: 60 * time.Second, 40: 60 * time.Second,
	}
	for failures, want := range cases {
		if got := outboxBackoff(failures); got != want {
			t.Errorf("outboxBackoff(%d) = %s, want %s", failures, got, want)
		}
	}
}

// TestOutboxRelay_RunSendsAtOnceAndStops: Run sends a pass before its first
// wait, waits the interval, and returns when the wait reports the context
// ended.
func TestOutboxRelay_RunSendsAtOnceAndStops(t *testing.T) {
	st := &fakeOutbox{rows: []store.OutboxEvent{outboxRow("01A", time.Now(), `{}`)}}
	bus := &fakeBus{}
	var sentBeforeWait []string
	var waits []time.Duration
	r := &OutboxRelay{Store: st, Publisher: bus, Interval: time.Hour,
		Wait: func(_ context.Context, d time.Duration) bool {
			sentBeforeWait = sentIDs(bus)
			waits = append(waits, d)
			return false
		}}
	r.Run(context.Background())
	if !reflect.DeepEqual(sentBeforeWait, []string{"01A"}) {
		t.Fatalf("sent before the first wait %v, want [01A]", sentBeforeWait)
	}
	if !reflect.DeepEqual(waits, []time.Duration{time.Hour}) {
		t.Fatalf("waits %v, want one wait of the interval", waits)
	}
}
