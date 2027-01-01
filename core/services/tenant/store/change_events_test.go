package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
)

// taken is a broker that takes every event.
type taken struct{ types []string }

func (b *taken) Publish(_ context.Context, _ string, e *events.Event) error {
	b.types = append(b.types, e.Type)
	return nil
}
func (b *taken) Close() {}

// A type of event is registered as a subject before a change may have it: the
// relay refuses a subject it does not know, and holds up the rows behind it.
func TestEveryEventOfAChangeIsARegisteredSubject(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/contracts/C3-event-subjects.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(changeEvents) == 0 {
		t.Fatal("a change has no events")
	}
	for name := range changeEvents {
		if !strings.Contains(string(raw), "{subject: "+events.CanonicalSubject(name)+",") {
			t.Errorf("%s is not registered in C3 as %s", name, events.CanonicalSubject(name))
		}
	}
}

// A type that is new in this release does not leave the service.
func TestAChangeHandsOverOnlyKnownEvents(t *testing.T) {
	broker := &taken{}
	out := (&Store{}).Organizations(broker).Events()

	for name := range changeEvents {
		if err := out.Publish(context.Background(), "org.tenant.events", &events.Event{Type: name}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(broker.types) != len(changeEvents) {
		t.Errorf("the broker got %v", broker.types)
	}

	broker.types = nil
	for _, e := range []*events.Event{nil, {}, {Type: "tenant.changed"}} {
		if err := out.Publish(context.Background(), "org.tenant.events", e); !errors.Is(err, ErrUnknownEvent) {
			t.Errorf("%v: err = %v, want ErrUnknownEvent", e, err)
		}
	}
	if len(broker.types) != 0 {
		t.Errorf("the broker got %v, which nothing registered", broker.types)
	}
}

// This release writes no outbox row. The relay with these subjects is out one
// release before the first row, so that an upgrade can be rolled back.
func TestNothingWritesTheOutboxYet(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "../...")
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	deps := strings.Fields(string(raw))
	if len(deps) < 10 {
		t.Fatalf("go list named only %d packages", len(deps))
	}
	for _, dep := range deps {
		if strings.HasSuffix(dep, "/core/services/shared/outbox") {
			t.Errorf("the service uses %s: its relay has to be out one release before", dep)
		}
	}
}
