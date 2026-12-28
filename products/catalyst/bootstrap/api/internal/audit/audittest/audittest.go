// Package audittest proves for a place of the API that records a change with
// audit.Bus.Publish that its record is never lost. Only test files import it.
package audittest

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natspub"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

// program is the audit part of the API as main.go wires it: the publisher,
// the Bus with its folder, and the sender.
type program struct {
	bus *audit.Bus
	pub *natspub.AuditPublisher
	end func()
}

func start(t *testing.T, url, dir string) *program {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pub, err := natspub.NewAuditPublisher(url, "catalyst-api/sov.example/region-a", log)
	if err != nil {
		t.Fatal(err)
	}
	bus := natspub.NewAuditBus(pub, 0, dir, log)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		bus.RunSender(ctx)
	}()
	return &program{bus: bus, pub: pub, end: func() {
		cancel()
		<-ended
		pub.Close()
	}}
}

// OutlivesStopAndRestart runs change on the Bus of a first program. change
// stops the message system with stop and then makes the change, which must
// record one event that match accepts. The first program ends, a second one
// starts while the message system is still stopped, and then the message
// system returns. The record must be listed all the time, and in the end the
// stream must hold it once and a third program must list it once.
func OutlivesStopAndRestart(t *testing.T, change func(bus *audit.Bus, stop func()), match func(audit.Event) bool) {
	t.Helper()
	nats, dir := natstest.StartServer(t, true), t.TempDir()

	first := start(t, nats.URL, dir)
	change(first.bus, nats.Stop)
	made := matching(first.bus.List("", nil, 100), match)
	first.end()
	if len(made) != 1 {
		t.Fatalf("the change recorded %d such events, want 1: %+v", len(made), made)
	}
	if first.bus.Waiting() == 0 {
		t.Error("nothing waits although the message system is stopped")
	}

	second := start(t, nats.URL, dir)
	defer second.end()
	if got := matching(second.bus.List("", nil, 100), match); len(got) != 1 || got[0].ID != made[0].ID {
		t.Errorf("after the restart the listing holds %+v, want the event %s", got, made[0].ID)
	}
	nats.Start(t)
	for deadline := time.Now().Add(time.Minute); second.bus.Waiting() > 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d records still wait although the message system is back", second.bus.Waiting())
		}
	}

	stored, err := second.pub.Replay(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if got := matching(stored, match); len(got) != 1 || got[0].ID != made[0].ID {
		t.Errorf("the stream holds %+v, want the event %s once", got, made[0].ID)
	}
	third := start(t, nats.URL, dir)
	defer third.end()
	if got := matching(third.bus.List("", nil, 100), match); len(got) != 1 || got[0].ID != made[0].ID {
		t.Errorf("the reader sees %+v, want the event %s once", got, made[0].ID)
	}
}

func matching(events []audit.Event, match func(audit.Event) bool) []audit.Event {
	var out []audit.Event
	for _, ev := range events {
		if match(ev) {
			out = append(out, ev)
		}
	}
	return out
}
