package openova

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// modelEvent is the data the model gateway's meter publishes for one call.
func modelEvent(mut func(m map[string]any)) json.RawMessage {
	m := map[string]any{
		"organization": "acme",
		"resource":     map[string]any{"kind": "llm-model", "id": "agent-default"},
		"occurredAt":   "2026-12-01T10:15:00.123Z",
		"measures": []any{
			map[string]any{"meter": "llm.tokens.input", "quantity": 1200},
			map[string]any{"meter": "llm.tokens.cache_read", "quantity": 300},
			map[string]any{"meter": "llm.tokens.cache_write", "quantity": 50},
			map[string]any{"meter": "llm.tokens.output", "quantity": 7},
			map[string]any{"meter": "llm.requests", "quantity": 1},
		},
	}
	if mut != nil {
		mut(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

func TestDecodeModelUsage_ReadsTheContractEvent(t *testing.T) {
	ev := DecodeModelUsage("model-gateway/t1.omani.works/r1", "01JDEV0000000000000000000A", "acme", modelEvent(nil))
	if ev.Reason != "" {
		t.Fatalf("a contract event is held: %s %s", ev.Reason, ev.Detail)
	}
	if ev.Organization != "acme" || ev.Kind != store.ResourceKindModel || ev.Model != "agent-default" || ev.Mapping != ModelUsageMapping {
		t.Fatalf("event = %+v", ev)
	}
	if want := time.Date(2026, 12, 1, 10, 15, 0, 123e6, time.UTC); !ev.OccurredAt.Equal(want) {
		t.Fatalf("occurred = %s, want %s", ev.OccurredAt, want)
	}
	want := []store.ModelMeasure{
		{Meter: "llm.tokens.input", Quantity: 1200, SKU: "llm.agent-default.input", Unit: "1k-token", Milli: 1200},
		{Meter: "llm.tokens.cache_read", Quantity: 300, SKU: "llm.agent-default.cached", Unit: "1k-token", Milli: 300},
		{Meter: "llm.tokens.cache_write", Quantity: 50, SKU: "llm.agent-default.cache_write", Unit: "1k-token", Milli: 50},
		{Meter: "llm.tokens.output", Quantity: 7, SKU: "llm.agent-default.output", Unit: "1k-token", Milli: 7},
		// One request is one whole unit: a thousand thousandths.
		{Meter: "llm.requests", Quantity: 1, SKU: "llm.agent-default.requests", Unit: "request", Milli: 1000},
	}
	if !reflect.DeepEqual(ev.Measures, want) {
		t.Fatalf("measures =\n%+v\nwant\n%+v", ev.Measures, want)
	}
}

// TestDecodeModelUsage_ReadsAnAudioEvent reads the event of a transcription:
// the meter sends the whole seconds of the recording and the request.
func TestDecodeModelUsage_ReadsAnAudioEvent(t *testing.T) {
	ev := DecodeModelUsage("model-gateway/t1.omani.works/r1", "01JDEV0000000000000000000B", "acme", modelEvent(func(m map[string]any) {
		m["resource"] = map[string]any{"kind": "llm-model", "id": "agent-transcribe"}
		m["measures"] = []any{
			map[string]any{"meter": "llm.audio.seconds", "quantity": 754},
			map[string]any{"meter": "llm.requests", "quantity": 1},
		}
	}))
	if ev.Reason != "" {
		t.Fatalf("an audio event is held: %s %s", ev.Reason, ev.Detail)
	}
	want := []store.ModelMeasure{
		{Meter: "llm.audio.seconds", Quantity: 754, SKU: "llm.agent-transcribe.audio_seconds", Unit: "second", Milli: 754_000},
		{Meter: "llm.requests", Quantity: 1, SKU: "llm.agent-transcribe.requests", Unit: "request", Milli: 1000},
	}
	if !reflect.DeepEqual(ev.Measures, want) {
		t.Fatalf("measures =\n%+v\nwant\n%+v", ev.Measures, want)
	}
}

// TestModelMeters_TheMapping pins the meters this engine books, the SKU each
// becomes, its unit and the thousandths of the unit one measured quantity
// is; a row added here raises ModelUsageMapping.
func TestModelMeters_TheMapping(t *testing.T) {
	type row struct {
		sku, unit string
		per       int64
	}
	got := map[string]row{}
	for meter := range modelMeters {
		sku, unit, per := modelSKU("agent-fast", meter)
		got[meter] = row{sku, unit, per}
	}
	want := map[string]row{
		"llm.tokens.input":       {"llm.agent-fast.input", "1k-token", 1},
		"llm.tokens.cache_read":  {"llm.agent-fast.cached", "1k-token", 1},
		"llm.tokens.cache_write": {"llm.agent-fast.cache_write", "1k-token", 1},
		"llm.tokens.output":      {"llm.agent-fast.output", "1k-token", 1},
		"llm.requests":           {"llm.agent-fast.requests", "request", 1000},
		"llm.audio.seconds":      {"llm.agent-fast.audio_seconds", "second", 1000},
	}
	if !reflect.DeepEqual(got, want) || ModelUsageMapping != 2 {
		t.Fatalf("mapping %d = %v, want 2 %v", ModelUsageMapping, got, want)
	}
	for _, meter := range []string{"llm.tool_calls", "llm.tokens.unknown"} {
		if sku, _, _ := modelSKU("agent-fast", meter); sku != "" {
			t.Fatalf("%s maps to %q; a meter without a row has no SKU", meter, sku)
		}
	}
}

func TestDecodeModelUsage_HeldEvents(t *testing.T) {
	measure := func(meter string, q any) map[string]any { return map[string]any{"meter": meter, "quantity": q} }
	cases := []struct {
		name, subject string
		data          json.RawMessage
		reason, in    string
	}{
		{"not json", "acme", json.RawMessage(`{"organization":`), store.HoldBadEvent, "not a usage event"},
		{"a quantity that is not a whole number", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.tokens.input", 1.5)}
		}), store.HoldBadEvent, "not a usage event"},
		{"a resource that is not a model", "acme", modelEvent(func(m map[string]any) {
			m["resource"] = map[string]any{"kind": "vm", "id": "agent-default"}
		}), store.HoldUnknownKind, `"vm"`},
		{"no organization", "", modelEvent(func(m map[string]any) { m["organization"] = "" }), store.HoldBadEvent, "not an Organization slug"},
		{"an organization out of the pattern", "Acme", modelEvent(func(m map[string]any) { m["organization"] = "Acme" }), store.HoldBadEvent, "not an Organization slug"},
		{"a subject that is not the organization", "other", modelEvent(nil), store.HoldBadEvent, "subject"},
		{"no model", "acme", modelEvent(func(m map[string]any) {
			m["resource"] = map[string]any{"kind": "llm-model", "id": ""}
		}), store.HoldBadEvent, "not an alias"},
		{"a model that cannot be a SKU", "acme", modelEvent(func(m map[string]any) {
			m["resource"] = map[string]any{"kind": "llm-model", "id": "Agent Default"}
		}), store.HoldBadEvent, "not an alias"},
		{"no time", "acme", modelEvent(func(m map[string]any) { delete(m, "occurredAt") }), store.HoldBadEvent, "not an RFC 3339 time"},
		{"a time that is not RFC 3339", "acme", modelEvent(func(m map[string]any) { m["occurredAt"] = "yesterday" }), store.HoldBadEvent, "not an RFC 3339 time"},
		{"no measure", "acme", modelEvent(func(m map[string]any) { m["measures"] = []any{} }), store.HoldBadEvent, "no measure"},
		{"a meter twice", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.tokens.input", 1), measure("llm.tokens.input", 2)}
		}), store.HoldBadEvent, "measured twice"},
		{"a negative quantity", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.tokens.output", -1)}
		}), store.HoldBadEvent, "negative"},
		{"a quantity no call has", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.tokens.output", maxModelMilli+1)}
		}), store.HoldBadEvent, "llm.tokens.output has a quantity above 1000000000000"},
		// A request is a thousand thousandths, so its bound is a thousandth
		// of the token bound: the booked figure is bounded, not the count.
		{"a request count no hour holds", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.requests", maxModelMilli/1000+1)}
		}), store.HoldBadEvent, "llm.requests has a quantity above 1000000000"},
		{"audio seconds no recording has", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.audio.seconds", maxModelMilli/1000+1), measure("llm.requests", 1)}
		}), store.HoldBadEvent, "llm.audio.seconds has a quantity above 1000000000"},
		{"a meter with no SKU", "acme", modelEvent(func(m map[string]any) {
			m["measures"] = []any{measure("llm.tool_calls", maxModelMilli+1)}
		}), store.HoldBadEvent, "llm.tool_calls has a quantity above 1000000000000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := DecodeModelUsage("src", "id-1", c.subject, c.data)
			if ev.Reason != c.reason || !strings.Contains(ev.Detail, c.in) {
				t.Fatalf("reason %q detail %q, want %q containing %q", ev.Reason, ev.Detail, c.reason, c.in)
			}
			// Held, never dropped: the data is kept to book it later.
			if string(ev.Data) != string(c.data) || ev.Source != "src" || ev.ID != "id-1" || ev.Mapping != ModelUsageMapping {
				t.Fatalf("the held event lost what it carried: %+v", ev)
			}
			if store.HoldSentence[ev.Reason] == "" {
				t.Fatalf("reason %q has no sentence", ev.Reason)
			}
		})
	}
	// The edges that read: a quantity of exactly the bound, no subject.
	ev := DecodeModelUsage("src", "id-2", "", modelEvent(func(m map[string]any) {
		m["measures"] = []any{
			measure("llm.tokens.output", maxModelMilli), measure("llm.tokens.input", 0),
			measure("llm.requests", maxModelMilli/1000), measure("llm.audio.seconds", maxModelMilli/1000),
		}
	}))
	if ev.Reason != "" || ev.Measures[0].Milli != maxModelMilli || ev.Measures[1].Milli != 0 ||
		ev.Measures[2].Milli != maxModelMilli || ev.Measures[3].Milli != maxModelMilli {
		t.Fatalf("the bound itself or a zero is held: %+v", ev)
	}
}

type fakeBooker struct {
	got    [][]store.ModelUsage
	err    error
	mapped int
}

func (f *fakeBooker) BookModelUsage(_ context.Context, events []store.ModelUsage) (store.BookResult, error) {
	f.got = append(f.got, events)
	return store.BookResult{Events: len(events)}, f.err
}

func (f *fakeBooker) RebookModelUsage(_ context.Context, mapping, _ int, decode func(source, id, subject string, data json.RawMessage) store.ModelUsage) (store.RebookResult, error) {
	f.mapped = mapping
	if reflect.ValueOf(decode).Pointer() != reflect.ValueOf(DecodeModelUsage).Pointer() {
		f.mapped = -1 // the re-book decodes with another decoder than the consumer's, a wrapper too: the test fails on the mapping
	}
	return store.RebookResult{}, f.err
}

func TestModelUsageHandler_AcksOnlyABookedBatch(t *testing.T) {
	batch := []bus.Message{
		{ID: "01A", Source: "model-gateway/x/r1", Subject: "acme", Data: modelEvent(nil)},
		{ID: "01B", Source: "model-gateway/x/r1", Subject: "acme", Data: json.RawMessage(`[]`)},
	}
	f := &fakeBooker{}
	ack := ModelUsageHandler(f)(context.Background(), batch)
	if !reflect.DeepEqual(ack, []int{0, 1}) {
		t.Fatalf("acks %v, want every message of a booked batch (the held one too: it waits in the store)", ack)
	}
	if len(f.got) != 1 || len(f.got[0]) != 2 || f.got[0][0].ID != "01A" || f.got[0][0].Reason != "" || f.got[0][1].Reason != store.HoldBadEvent {
		t.Fatalf("booked %+v", f.got)
	}
	f.err = errors.New("the database is down")
	if ack := ModelUsageHandler(f)(context.Background(), batch); len(ack) != 0 {
		t.Fatalf("acks %v of a batch that did not commit; the bus must deliver it again", ack)
	}
}

func TestRebookModelUsage_UsesTheCurrentMapping(t *testing.T) {
	f := &fakeBooker{}
	RebookModelUsage(context.Background(), f)
	if f.mapped != ModelUsageMapping {
		t.Fatalf("re-book with mapping %d, want %d", f.mapped, ModelUsageMapping)
	}
}
