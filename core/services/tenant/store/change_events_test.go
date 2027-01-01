package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox"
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
		// The relay of this release, which an upgrade can be rolled back to.
		if _, err := outbox.NewForOrganization(events.CanonicalSubject(name), "one", []byte("{}")); err != nil {
			t.Errorf("the relay does not know %s: %v", name, err)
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

// This release writes no outbox row: only the package of the tables uses the
// outbox, and no program opens them (TestNoWriteOfTheStoreOutsideItsPackage). The relay
// with these subjects is out one release before the first row, so that an
// upgrade can be rolled back.
func TestOnlyTheTablesUseTheOutbox(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}}{{range .Imports}} {{.}}{{end}}`, "../...")
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	used := false
	for line := range strings.Lines(string(raw)) {
		names := strings.Fields(line)
		for _, name := range names[1:] {
			if !strings.HasSuffix(name, "/core/services/shared/outbox") {
				continue
			}
			if !strings.HasSuffix(names[0], "/core/services/tenant/store") {
				t.Errorf("%s uses the outbox: an event is written with its record, in the package store", names[0])
			}
			used = true
		}
	}
	if !used {
		t.Error("no package uses the outbox: this test looks for the wrong name")
	}
}
