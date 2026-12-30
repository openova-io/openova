package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const (
	testSubject = "catalyst.entitlement.decision.v1"
	testSource  = "chargeback/t99.omani.works"
)

func connect(t *testing.T, url string) *Bus {
	t.Helper()
	b, err := Connect(context.Background(), Config{URL: url, Source: testSource})
	if err != nil {
		t.Fatalf("connect %s: %v", url, err)
	}
	t.Cleanup(b.Close)
	return b
}

// waitFor polls cond every 20 ms for up to d.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after %s: %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPublish_EnvelopeAndMsgID: one event is a CloudEvent with every
// attribute of the envelope, its Nats-Msg-Id is its id, its time is the time
// it was given, and a second publish of the same id is acknowledged and
// dropped by the stream.
func TestPublish_EnvelopeAndMsgID(t *testing.T) {
	srv := startServer(t)
	srv.addStream("CATALYST_TEST", "catalyst.>")
	b := connect(t, srv.url())
	id := store.NewEventID()
	at := time.Date(2026, 12, 4, 9, 0, 4, 0, time.UTC)
	data := json.RawMessage(`{"decisionId":"x","sequence":4,"organization":"acme","decision":"suspend"}`)
	for i := 0; i < 2; i++ {
		if err := b.Publish(context.Background(), testSubject, id, "acme", at, data); err != nil {
			t.Fatalf("publish %d: %v", i+1, err)
		}
	}
	msgs := srv.messages("CATALYST_TEST")
	if len(msgs) != 1 {
		t.Fatalf("the stream holds %d messages after two publishes of one id; want 1", len(msgs))
	}
	if msgs[0].MsgID != id || msgs[0].Subject != testSubject {
		t.Errorf("message: subject %s Nats-Msg-Id %s; want %s and %s", msgs[0].Subject, msgs[0].MsgID, testSubject, id)
	}
	ce, err := Decode(msgs[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	want := CloudEvent{SpecVersion: "1.0", ID: id, Type: "io.openova." + testSubject, Source: testSource, Subject: "acme", Time: at, DataContentType: "application/json", Data: data}
	got, _ := json.Marshal(ce)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("envelope\n got %s\nwant %s", got, exp)
	}
}

// TestBusOff: with no URL nothing is opened, Publish answers ErrDisabled
// and Subscribe returns at once.
func TestBusOff(t *testing.T) {
	b, err := Connect(context.Background(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Enabled() {
		t.Error("a bus without a URL reports itself enabled")
	}
	if err := b.Publish(context.Background(), testSubject, "id", "", time.Time{}, json.RawMessage(`{}`)); !errors.Is(err, ErrDisabled) {
		t.Errorf("Publish on the bus that is off: %v; want ErrDisabled", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- b.Subscribe(context.Background(), testSubject, "chargeback-test", func(context.Context, []Message) []int { return nil })
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Subscribe on the bus that is off: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Subscribe on the bus that is off does not return")
	}
	b.Close()
}

// TestSubscribe_AcksAndNaks: the handler gets the events as messages, the
// indexes it returns are acknowledged, the rest come again after the delay,
// and a message that is no event never reaches it.
func TestSubscribe_AcksAndNaks(t *testing.T) {
	old := nakDelay
	nakDelay = 300 * time.Millisecond
	t.Cleanup(func() { nakDelay = old })
	srv := startServer(t)
	srv.addStream("CATALYST_TEST", "catalyst.>")
	b := connect(t, srv.url())
	srv.publishRaw(testSubject, []byte(`not an event`))
	ids := []string{store.NewEventID(), store.NewEventID(), store.NewEventID()}
	for _, id := range ids {
		if err := b.Publish(context.Background(), testSubject, id, "acme", time.Time{}, json.RawMessage(`{"n":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	seen := map[string]int{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.Subscribe(ctx, testSubject, "chargeback-test", func(_ context.Context, batch []Message) []int {
			mu.Lock()
			defer mu.Unlock()
			var ack []int
			for i, m := range batch {
				seen[m.ID]++
				if m.Source != testSource || m.Subject != "acme" || string(m.Data) != `{"n":1}` {
					t.Errorf("message %+v: not the event that was sent", m)
				}
				// The middle event is refused the first time.
				if m.ID != ids[1] || seen[m.ID] > 1 {
					ack = append(ack, i)
				}
			}
			return ack
		})
	}()
	waitFor(t, 10*time.Second, "the refused event is delivered again", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen[ids[1]] >= 2
	})
	time.Sleep(nakDelay * 2)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if seen[ids[0]] != 1 || seen[ids[2]] != 1 || seen[ids[1]] != 2 || len(seen) != 3 {
		t.Errorf("deliveries %v; want the acknowledged events once, the refused one twice, nothing else", seen)
	}
}
