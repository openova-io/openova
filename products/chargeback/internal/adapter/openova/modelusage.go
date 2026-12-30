package openova

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The model usage consumer. The model gateway's meter publishes one event
// per call on ModelUsageSubject (docs/contracts/C3-event-subjects.yaml,
// payload core/services/model-meter/meter/event.go); the engine reads it
// through the durable consumer ModelUsageDurable, so a restarted engine
// resumes at its last acknowledged event and two copies of the engine share
// the events instead of each reading all of them. The store books each
// event once by its source and id (store.BookModelUsage); this file is the
// reading of the event and the mapping of its meters to SKUs.
const (
	ModelUsageSubject = "catalyst.usage.recorded.v1"
	ModelUsageDurable = "chargeback-usage"
)

// ModelUsageMapping is the version of modelMeters. Raise it with every row
// added: the re-book pass then reads again, once, every event an older
// mapping held for a meter it did not know. Version 2 added the request
// count and the audio seconds.
const ModelUsageMapping = 2

// modelMeters maps a meter to the SKU suffix (llm.<alias>.<suffix>), its
// unit, and the thousandths of the unit one measured quantity is. A meter
// absent here is held as store.HoldUnknownMeter, never booked at zero. A
// token is a thousandth of the 1k-token unit; a request and a second of a
// transcribed recording are each one whole unit. Every SKU is priced by the
// items of the source's book, like a platform meter.
var modelMeters = map[string]struct {
	suffix, unit string
	milliPer     int64
}{
	"llm.tokens.input":       {"input", store.UnitKiloToken, 1},
	"llm.tokens.cache_read":  {"cached", store.UnitKiloToken, 1},
	"llm.tokens.cache_write": {"cache_write", store.UnitKiloToken, 1},
	"llm.tokens.output":      {"output", store.UnitKiloToken, 1},
	"llm.requests":           {"requests", store.UnitRequest, 1000},
	"llm.audio.seconds":      {"audio_seconds", store.UnitSecond, 1000},
}

// modelSKU is the SKU of a meter of an alias, "" when the meter has none.
func modelSKU(alias, meter string) (sku, unit string, milliPer int64) {
	m, ok := modelMeters[meter]
	if !ok {
		return "", "", 0
	}
	return "llm." + alias + "." + m.suffix, m.unit, m.milliPer
}

var (
	// modelOrgPattern is the contract's pattern of the Organization.
	modelOrgPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,31}$`)
	// modelAliasPattern keeps an alias usable inside a SKU.
	modelAliasPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
)

// maxModelMilli bounds what one measure books, in thousandths of its unit:
// far above any call, and low enough that no hour of the ledger can overflow
// its column. A meter of whole units (a request, a second) therefore takes
// at most a thousandth of the quantity a token meter takes; a meter with no
// SKU is bounded as if its quantity were thousandths.
const maxModelMilli = 1_000_000_000_000

type modelUsageData struct {
	Organization string `json:"organization"`
	Resource     struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"resource"`
	OccurredAt string `json:"occurredAt"`
	Measures   []struct {
		Meter    string `json:"meter"`
		Quantity int64  `json:"quantity"`
	} `json:"measures"`
}

// DecodeModelUsage reads one event with the current mapping. An event it
// cannot read is returned with a Reason (store.HoldBadEvent or
// store.HoldUnknownKind) and as much as it could read, so it is kept, held,
// and shown with the sentence of what is wrong.
func DecodeModelUsage(source, id, subject string, data json.RawMessage) store.ModelUsage {
	ev := store.ModelUsage{Source: source, ID: id, Subject: subject, Data: data, Mapping: ModelUsageMapping}
	bad := func(format string, args ...any) store.ModelUsage {
		ev.Reason, ev.Detail = store.HoldBadEvent, fmt.Sprintf(format, args...)
		return ev
	}
	var d modelUsageData
	if err := json.Unmarshal(data, &d); err != nil {
		return bad("the data is not a usage event: %v", err)
	}
	ev.Organization, ev.Kind, ev.Model = d.Organization, d.Resource.Kind, d.Resource.ID
	if t, err := time.Parse(time.RFC3339Nano, d.OccurredAt); err == nil {
		ev.OccurredAt = t.UTC()
	}
	seen := map[string]bool{}
	var dup, negative, tooLarge []string
	for _, m := range d.Measures {
		sku, unit, per := "", "", int64(0)
		if modelAliasPattern.MatchString(d.Resource.ID) {
			sku, unit, per = modelSKU(d.Resource.ID, m.Meter)
		}
		limit := maxModelMilli / max(per, 1)
		measure := store.ModelMeasure{Meter: m.Meter, Quantity: m.Quantity, SKU: sku, Unit: unit}
		switch {
		case seen[m.Meter]:
			dup = append(dup, m.Meter)
		case m.Quantity < 0:
			negative = append(negative, m.Meter)
		case m.Quantity > limit:
			tooLarge = append(tooLarge, fmt.Sprintf("%s has a quantity above %d", m.Meter, limit))
		default:
			measure.Milli = m.Quantity * per
		}
		ev.Measures = append(ev.Measures, measure)
		seen[m.Meter] = true
	}
	switch {
	case d.Resource.Kind != store.ResourceKindModel:
		ev.Reason, ev.Detail = store.HoldUnknownKind, fmt.Sprintf("the resource kind is %q, not %q", d.Resource.Kind, store.ResourceKindModel)
		return ev
	case !modelOrgPattern.MatchString(d.Organization):
		return bad("the organization %q is not an Organization slug", d.Organization)
	case subject != "" && subject != d.Organization:
		return bad("the event's subject %q is not its organization %q", subject, d.Organization)
	case !modelAliasPattern.MatchString(d.Resource.ID):
		return bad("the model %q is not an alias", d.Resource.ID)
	case ev.OccurredAt.IsZero():
		return bad("the time %q is not an RFC 3339 time", d.OccurredAt)
	case len(d.Measures) == 0:
		return bad("the event has no measure")
	case len(dup) > 0:
		return bad("the meter %s is measured twice", strings.Join(dup, ", "))
	case len(negative) > 0:
		return bad("the meter %s has a negative quantity", strings.Join(negative, ", "))
	case len(tooLarge) > 0:
		return bad("the meter %s", strings.Join(tooLarge, "; the meter "))
	}
	return ev
}

// ModelUsageBooker is the store's side of the consumer.
type ModelUsageBooker interface {
	BookModelUsage(ctx context.Context, events []store.ModelUsage) (store.BookResult, error)
	RebookModelUsage(ctx context.Context, mapping, limit int, decode func(source, id, subject string, data json.RawMessage) store.ModelUsage) (store.RebookResult, error)
}

// ModelUsageHandler is the handler of bus.Subscribe: it books a batch in one
// call and acknowledges every message when the booking committed, none when
// it did not — the bus then redelivers them and the store's key keeps the
// ones a lost acknowledgement redelivers from booking twice. A held event is
// booked as held and acknowledged: it waits in the store, not on the bus.
func ModelUsageHandler(st ModelUsageBooker) func(ctx context.Context, batch []bus.Message) []int {
	return func(ctx context.Context, batch []bus.Message) []int {
		events := make([]store.ModelUsage, 0, len(batch))
		for _, m := range batch {
			events = append(events, DecodeModelUsage(m.Source, m.ID, m.Subject, m.Data))
		}
		res, err := st.BookModelUsage(ctx, events)
		if err != nil {
			slog.Warn("model usage: the batch is not booked; the bus delivers it again", "events", len(batch), "error", err)
			return nil
		}
		if res.Held > 0 {
			slog.Info("model usage: events held", "held", res.Held, "events", res.Events)
		}
		ack := make([]int, len(batch))
		for i := range batch {
			ack[i] = i
		}
		return ack
	}
}

// RebookModelUsage runs the store's re-book pass with the current mapping.
func RebookModelUsage(ctx context.Context, st ModelUsageBooker) {
	res, err := st.RebookModelUsage(ctx, ModelUsageMapping, 500, DecodeModelUsage)
	if err != nil {
		slog.Warn("model usage: re-book", "error", err)
		return
	}
	if res.Checked > 0 {
		slog.Info("model usage: re-book", "checked", res.Checked, "booked", res.Booked, "ledger_rows", res.Rows)
	}
}
