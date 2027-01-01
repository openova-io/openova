package events

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// deliveredMsg is a delivery that remembers how it was answered.
type deliveredMsg struct {
	fakeMsg
	answered *string
}

func (deliveredMsg) Data() []byte {
	return []byte(`{"id":"evt-9","type":"tenant.deleted","tenant_id":"org-a","data":{}}`)
}
func (d deliveredMsg) Ack() error                       { *d.answered = "ack"; return nil }
func (d deliveredMsg) Term() error                      { *d.answered = "term"; return nil }
func (d deliveredMsg) NakWithDelay(time.Duration) error { *d.answered = "nak"; return nil }

// The broker does not say when it stops delivering an event. The last delivery
// does: one ERROR line that names the event. An earlier one has no such line.
func TestLastDelivery_AGivenUpEventLeavesOneErrorLine(t *testing.T) {
	was := slog.Default()
	t.Cleanup(func() { slog.SetDefault(was) })
	refuse := func(*Event) error { return errors.New("refused") }
	for _, c := range []struct {
		delivery uint64
		max      int
		answered string
		lines    int
	}{{1, 3, "nak", 0}, {2, 3, "nak", 0}, {3, 3, "term", 1}, {9, 0, "nak", 0}} {
		var log bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
		var answered string
		m := deliveredMsg{fakeMsg{md: &jetstream.MsgMetadata{NumDelivered: c.delivery}}, &answered}
		handleNATSMsg(context.Background(), m, refuse, "provisioning", "catalyst.tenant.deleted", c.max)
		if answered != c.answered {
			t.Errorf("delivery %d of %d: %s, want %s", c.delivery, c.max, answered, c.answered)
		}
		lines := 0
		for _, line := range strings.Split(log.String(), "\n") {
			if strings.Contains(line, `"level":"ERROR"`) && strings.Contains(line, "evt-9") && strings.Contains(line, "tenant.deleted") && strings.Contains(line, "org-a") {
				lines++
			}
		}
		if lines != c.lines {
			t.Errorf("delivery %d of %d: %d ERROR lines name the event, want %d", c.delivery, c.max, lines, c.lines)
		}
	}
}
