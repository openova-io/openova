// Package outboxtest gives the consumers' tests the stored examples of the
// events the outbox sends, beside docs/contracts/C3-event-subjects.yaml.
// TestOutboxEnvelopeMatchesC3 holds the relay to the same files, so a consumer
// tested against them is tested against what is sent.
package outboxtest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
)

// Wire is one event as the broker delivers it. It is an
// events.BrokerSubscriber that decodes the event as the live subscriber does
// and hands it over once.
type Wire []byte

var _ events.BrokerSubscriber = Wire(nil)

// Subscribe implements events.BrokerSubscriber.
func (w Wire) Subscribe(_ context.Context, handler func(*events.Event) error) error {
	var e events.Event
	if err := json.Unmarshal(w, &e); err != nil {
		return err
	}
	return handler(&e)
}

// Close implements events.BrokerSubscriber.
func (Wire) Close() {}

// Example is the stored example of subject, in the bytes the relay sends.
func Example(t testing.TB, subject string) Wire {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "docs", "contracts", "C3-examples", subject+".json")) // #nosec G304 -- a stored example of this repository
		if err == nil {
			var out bytes.Buffer
			if err := json.Compact(&out, raw); err != nil {
				t.Fatalf("example of %s: %v", subject, err)
			}
			return out.Bytes()
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatalf("no stored example of %s in this repository", subject)
		}
		dir = up
	}
}

// AsCloudEvent is the event w in the envelope of the other contract: the form
// an Organization subject must never be sent in. A consumer's test asserts that
// it has no effect, which is what makes the positive half of that test able to
// see a wrong envelope.
func AsCloudEvent(t testing.TB, subject string, w Wire) Wire {
	t.Helper()
	var e events.Event
	if err := json.Unmarshal(w, &e); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]any{
		"specversion":     "1.0",
		"id":              e.ID,
		"source":          e.Source,
		"type":            "io.openova." + subject,
		"subject":         e.TenantID,
		"time":            e.Timestamp,
		"datacontenttype": "application/json",
		"data":            e.Data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
