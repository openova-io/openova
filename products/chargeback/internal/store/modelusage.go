package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Model usage: the model gateway meters every call of an Organization's
// agents and publishes one event per call on catalyst.usage.recorded.v1
// (docs/contracts/C3-event-subjects.yaml). The engine books each event into
// the ledger (usage_records) of the Organization's openova-org source, one
// SKU per meter, added to the hour the call happened in.
//
// BOOKED ONCE. The event's (source, id) is the primary key of usage_events,
// and its row is inserted in the SAME transaction that adds its quantities
// to the ledger: INSERT ... ON CONFLICT DO NOTHING RETURNING names the
// events this transaction is the first to store, and only those add
// anything. A redelivery (the acknowledgement was lost) conflicts on the key
// and adds nothing; an event whose first transaction rolled back (a crash
// before the commit) left no row, so its redelivery books it. Two copies of
// the engine serialise on the key: the second waits for the first to commit
// and then conflicts. No lookup is followed by an insert on this path.
//
// NOT KNOWN IS NOT ZERO. An event the engine cannot book is never dropped
// nor booked at zero: its row keeps the raw data and a reason (HoldBadEvent
// and the others below), ListHeldUsageEvents lists it, and RebookModelUsage
// books it once what it lacked arrives. A meter with no SKU yet is held the
// same way while the event's other measures are booked. A booked SKU with no
// price item in the source's book is rated as unpriced until a
// sovereign-admin adds the item; the next rating run prices the booked hours.

// ResourceKindModel is the resource_kind of a model usage row; its
// resource_id is ModelResourceID of the model alias.
const ResourceKindModel = "llm-model"

// The units of the model SKUs: UnitKiloToken of the token SKUs (one
// thousand tokens), UnitRequest of the request count (one call) and
// UnitSecond of the audio seconds (one second of a transcribed recording).
const (
	UnitKiloToken = "1k-token"
	UnitRequest   = "request"
	UnitSecond    = "second"
)

// ModelResourceID is the ledger's resource id of one model alias.
func ModelResourceID(alias string) string { return "model:" + alias }

// The reasons an event, or one measure of it, is held.
const (
	// HoldBadEvent: the data does not read as a usage event (no
	// Organization, no model, no time, a negative or duplicate measure).
	HoldBadEvent = "bad-event"
	// HoldUnknownKind: the resource is not a model.
	HoldUnknownKind = "unknown-kind"
	// HoldInFuture: the call is dated more than ModelUsageClockSkew after
	// the engine's clock.
	HoldInFuture = "in-future"
	// HoldUnknownOrganization: no source of the engine belongs to the
	// Organization yet, or whose record the name's source is waits for the
	// sovereign-admin, or the call was made before this Organization took the
	// name over (DESIGN.md §4.2).
	HoldUnknownOrganization = "unknown-organization"
	// HoldSourceDisabled: the Organization's source is decommissioned.
	HoldSourceDisabled = "source-disabled"
	// HoldUnknownMeter: the meter has no SKU in this engine's mapping.
	HoldUnknownMeter = "unknown-meter"
)

// HoldSentence is the sentence a reader is shown for each reason, with what
// clears it.
var HoldSentence = map[string]string{
	HoldBadEvent:            "The event does not read as a model usage event, so nothing of it is booked; an engine that reads it books it from the kept data.",
	HoldUnknownKind:         "The event is about a resource that is not a model, so nothing of it is booked; an engine that books that kind books it from the kept data.",
	HoldInFuture:            "The event is dated in the future, so nothing of it is booked yet; it is booked into its hour once that time has come.",
	HoldUnknownOrganization: "The Organization has no source in the billing engine yet, so nothing of it is booked; it is booked once the Organization is synchronised, but never when it was made under an earlier Organization of the same name.",
	HoldSourceDisabled:      "The Organization's source is decommissioned, so nothing of it is booked; it is booked if a sovereign-admin enables the source again.",
	HoldUnknownMeter:        "A measure has no SKU in this engine, so that measure is not booked; an engine that maps the meter books it from the kept data.",
}

// ModelUsageClockSkew is how far after the engine's clock an event may be
// dated and still be booked into its hour.
const ModelUsageClockSkew = 5 * time.Minute

// UsageEventRetention is how long a fully booked event's row is kept. The
// row is what makes a redelivery add nothing; the bus redelivers only within
// the stream's age limit (14 days), far inside this. A held event is never
// purged: it is kept until it is booked.
const UsageEventRetention = 62 * 24 * time.Hour

// ModelUsage is one event as the consumer decoded it.
type ModelUsage struct {
	// Source and ID are the event's CloudEvents source and id: together
	// the key that books it once.
	Source, ID, Subject string
	// Data is the event's data as received, kept so an engine that reads
	// more can book what this one held.
	Data         json.RawMessage
	Organization string
	Kind         string // the resource kind ("llm-model")
	Model        string // the model alias
	OccurredAt   time.Time
	Measures     []ModelMeasure
	// Reason and Detail hold the whole event (HoldBadEvent,
	// HoldUnknownKind); empty when the decoder read it.
	Reason, Detail string
	// Mapping is the version of the meter mapping that decoded the event.
	Mapping int
}

// ModelMeasure is one measure of an event with its SKU.
type ModelMeasure struct {
	Meter    string
	Quantity int64 // as measured
	// SKU and Unit are empty when the mapping has no SKU for the meter.
	SKU, Unit string
	// Milli is the quantity in thousandths of Unit (a token count is the
	// thousandths of a thousand tokens, a request count is a thousand times
	// the number of requests), so the booked figure is exact.
	Milli int64
}

// UsageEventLine is one measure of a stored event: booked (with the SKU,
// quantity and hour it was added to) or held (with the reason).
type UsageEventLine struct {
	Meter    string     `json:"meter"`
	Quantity int64      `json:"quantity"`
	State    string     `json:"state"` // booked | held
	SKU      string     `json:"sku,omitempty"`
	Booked   Decimal    `json:"booked_quantity,omitempty"`
	Unit     string     `json:"unit,omitempty"`
	Hour     *time.Time `json:"hour,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

// The states of an event and of a line.
const (
	UsageEventBooked     = "booked"
	UsageEventPartlyHeld = "partly-held"
	UsageEventHeld       = "held"
)

// UsageEvent is one stored event.
type UsageEvent struct {
	Source       string           `json:"source"`
	ID           string           `json:"id"`
	Subject      string           `json:"subject,omitempty"`
	Organization string           `json:"organization,omitempty"`
	ResourceKind string           `json:"resource_kind,omitempty"`
	Model        string           `json:"model,omitempty"`
	OccurredAt   *time.Time       `json:"occurred_at,omitempty"`
	ReceivedAt   time.Time        `json:"received_at"`
	State        string           `json:"state"`
	Reason       string           `json:"reason,omitempty"`
	Detail       string           `json:"detail,omitempty"`
	SourceID     string           `json:"source_id,omitempty"`
	CustomerID   string           `json:"customer_id,omitempty"`
	Lines        []UsageEventLine `json:"measures"`
	BookedAt     *time.Time       `json:"booked_at,omitempty"`
	RecheckedAt  *time.Time       `json:"rechecked_at,omitempty"`
}

// BookResult counts what one call booked.
type BookResult struct {
	Events     int // events this call was the first to store
	Duplicates int // events already stored (redeliveries); nothing added
	Held       int // stored events with a held part
	Rows       int // ledger rows added to (after aggregation)
}

// usageEventsMigrationSQL is the table of received model usage events. The
// primary key is the once-only rule. source_id is SET NULL when the source
// goes, so the row — and with it the rule — outlives a deleted customer.
// lines is the settled view of every measure; mapping the version of the
// meter mapping that settled the row (a newer engine re-reads the rows an
// older one held). The partial index serves the held list and the re-book.
const usageEventsMigrationSQL = `
CREATE TABLE IF NOT EXISTS usage_events (
	source TEXT NOT NULL,
	id TEXT NOT NULL,
	subject TEXT NOT NULL DEFAULT '',
	data TEXT NOT NULL DEFAULT '',
	org_slug TEXT NOT NULL DEFAULT '',
	resource_kind TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	occurred_at TIMESTAMPTZ,
	received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	reason TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	source_id UUID REFERENCES cost_sources(id) ON DELETE SET NULL,
	lines JSONB NOT NULL DEFAULT '[]'::jsonb,
	mapping INT NOT NULL DEFAULT 0,
	booked_at TIMESTAMPTZ,
	rechecked_at TIMESTAMPTZ,
	PRIMARY KEY (source, id)
);
CREATE INDEX IF NOT EXISTS usage_events_held_idx ON usage_events (received_at) WHERE reason <> '';
CREATE INDEX IF NOT EXISTS usage_events_id_idx ON usage_events (id);
CREATE INDEX IF NOT EXISTS usage_events_booked_idx ON usage_events (received_at) WHERE reason = '';
`

// recheckedByTime are the reasons time or later data can clear; the
// re-book pass looks at them every time it runs. The other reasons are
// cleared only by a newer mapping, so a row held by them is looked at once
// per mapping version.
var recheckedByTime = []string{HoldInFuture, HoldUnknownOrganization, HoldSourceDisabled}

// pgText makes a string storable as TEXT: PostgreSQL refuses invalid UTF-8
// and the NUL character, both of which a JSON document can carry. The
// replacement is deterministic, so a redelivered event keeps its key.
func pgText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	return strings.ReplaceAll(s, "\x00", "�")
}

// milli formats thousandths as a decimal with three places.
func milli(m int64) Decimal {
	return Decimal(fmt.Sprintf("%d.%03d", m/1000, m%1000))
}

// modelSource is the source an Organization's model usage is booked to.
type modelSource struct {
	id, customer, status string
	found                bool
	undecided            bool         // whose record it is waits for the sovereign-admin
	since                sql.NullTime // usage before it belongs to an earlier Organization
}

// settled is one event decided: its row and the ledger rows it adds.
type settled struct {
	ev       ModelUsage
	reason   string
	detail   string
	sourceID string
	lines    []UsageEventLine
	add      []modelAdd
}

// modelAdd is one quantity to add to the ledger.
type modelAdd struct {
	customer, source, model, sku, unit string
	hour                               time.Time
	milli                              int64
}

// settler decides events inside one transaction, remembering what it read.
type settler struct {
	q       querier
	now     time.Time
	sources map[string]modelSource
	closed  map[string]bool // customer + date -> a statement past draft covers it
}

func newSettler(q querier, now time.Time) *settler {
	return &settler{q: q, now: now, sources: map[string]modelSource{}, closed: map[string]bool{}}
}

// source finds the Organization's source: its customer's openova-org
// source (the one the Organization sync creates), else — for the
// Sovereign's own Organization, which is no customer — its internal
// platform source, which carries no customer.
func (st *settler) source(ctx context.Context, org string) (modelSource, error) {
	if s, ok := st.sources[org]; ok {
		return s, nil
	}
	var s modelSource
	err := st.q.QueryRowContext(ctx, `SELECT s.id::text, COALESCE(s.customer_id::text, ''), s.status, COALESCE(c.org_candidate_uid, '') <> '', c.org_since
		FROM cost_sources s LEFT JOIN customers c ON c.id = s.customer_id
		WHERE (s.kind = $2 AND c.slug = $1)
		   OR (s.internal AND s.customer_id IS NULL AND s.kind = $3 AND s.project_id = $1)
		ORDER BY (s.kind = $2) DESC, s.created_at, s.id LIMIT 1`, org, SourceKindOrg, SourceKindPlatform).Scan(&s.id, &s.customer, &s.status, &s.undecided, &s.since)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return modelSource{}, mapErr(err)
	default:
		s.found = true
	}
	st.sources[org] = s
	return s, nil
}

// statementClosed reports whether a statement of the customer that is past
// draft covers the day of the hour: usage there is invoiced and is not
// changed.
func (st *settler) statementClosed(ctx context.Context, customer string, hour time.Time) (bool, error) {
	if customer == "" {
		return false, nil
	}
	day := hour.UTC().Format(time.DateOnly)
	key := customer + "|" + day
	if v, ok := st.closed[key]; ok {
		return v, nil
	}
	var closed bool
	if err := st.q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM statements WHERE customer_id = $1 AND status <> 'draft' AND period_start <= $2::date AND period_end >= $2::date)`,
		customer, day).Scan(&closed); err != nil {
		return false, mapErr(err)
	}
	st.closed[key] = closed
	return closed, nil
}

// settle decides one event. prior are the lines of an earlier settlement of
// the same event (the re-book): a measure booked there stays as it is and
// adds nothing again.
func (st *settler) settle(ctx context.Context, ev ModelUsage, prior []UsageEventLine) (settled, error) {
	// A meter name goes into the JSONB lines, and jsonb refuses NUL: cleaned,
	// such a measure is held with its reason instead of failing the batch.
	ev.Measures = slices.Clone(ev.Measures)
	for i := range ev.Measures {
		ev.Measures[i].Meter = pgText(ev.Measures[i].Meter)
	}
	out := settled{ev: ev}
	booked := map[string]UsageEventLine{}
	for _, l := range prior {
		if l.State == UsageEventBooked {
			booked[l.Meter] = l
		}
	}
	hold := func(reason, detail string) settled {
		out.reason, out.detail = reason, detail
		out.lines = out.lines[:0]
		for _, m := range ev.Measures {
			if l, ok := booked[m.Meter]; ok {
				out.lines = append(out.lines, l)
				continue
			}
			out.lines = append(out.lines, UsageEventLine{Meter: m.Meter, Quantity: m.Quantity, State: UsageEventHeld, Reason: reason})
		}
		return out
	}
	if ev.Reason != "" {
		return hold(ev.Reason, ev.Detail), nil
	}
	if ev.OccurredAt.After(st.now.Add(ModelUsageClockSkew)) {
		return hold(HoldInFuture, fmt.Sprintf("the call is dated %s, after the engine's clock (%s)", ev.OccurredAt.UTC().Format(time.RFC3339), st.now.UTC().Format(time.RFC3339))), nil
	}
	src, err := st.source(ctx, ev.Organization)
	if err != nil {
		return settled{}, err
	}
	if !src.found {
		return hold(HoldUnknownOrganization, fmt.Sprintf("no source of the Organization %q", ev.Organization)), nil
	}
	if src.undecided {
		return hold(HoldUnknownOrganization, fmt.Sprintf("whose customer record %q is waits for the sovereign-admin", ev.Organization)), nil
	}
	if src.since.Valid && ev.OccurredAt.Before(src.since.Time) {
		return hold(HoldUnknownOrganization, fmt.Sprintf("the call is from before this Organization %q began", ev.Organization)), nil
	}
	if src.status == StatusDisabled {
		return hold(HoldSourceDisabled, fmt.Sprintf("the source of the Organization %q is disabled", ev.Organization)), nil
	}
	out.sourceID = src.id
	hour := ev.OccurredAt.UTC().Truncate(time.Hour)
	closed, err := st.statementClosed(ctx, src.customer, hour)
	if err != nil {
		return settled{}, err
	}
	if closed {
		// Late usage: the hour it happened in is invoiced already, so it is
		// booked into the hour it arrived in, the open period.
		hour = st.now.UTC().Truncate(time.Hour)
	}
	var unknown []string
	for _, m := range ev.Measures {
		if l, ok := booked[m.Meter]; ok {
			out.lines = append(out.lines, l)
			continue
		}
		if m.SKU == "" {
			unknown = append(unknown, m.Meter)
			out.lines = append(out.lines, UsageEventLine{Meter: m.Meter, Quantity: m.Quantity, State: UsageEventHeld, Reason: HoldUnknownMeter})
			continue
		}
		h := hour
		out.lines = append(out.lines, UsageEventLine{Meter: m.Meter, Quantity: m.Quantity, State: UsageEventBooked, SKU: m.SKU, Booked: milli(m.Milli), Unit: m.Unit, Hour: &h})
		if m.Milli > 0 {
			out.add = append(out.add, modelAdd{customer: src.customer, source: src.id, model: ev.Model, sku: m.SKU, unit: m.Unit, hour: hour, milli: m.Milli})
		}
	}
	if len(unknown) > 0 {
		out.reason = HoldUnknownMeter
		out.detail = "no SKU for the meter " + strings.Join(unknown, ", ")
	}
	return out, nil
}

// modelUsageAddSQL ADDS quantities to the ledger: an hour of a model's SKU
// is the sum of its calls, so a second event of the same hour adds to the
// row the first created (UpsertUsage, which replaces, is the collectors'
// recompute). The arrays arrive sorted by key, so two writers lock rows in
// the same order. Every line is the use of a model, so its meter class is
// MeterClassAIModelUse.
const modelUsageAddSQL = `INSERT INTO usage_records
	(customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end, region, labels, raw_ref,
	 meter_class, collected_at)
SELECT NULLIF(t.customer, '')::uuid, t.source::uuid, t.resource, $1, t.sku, t.quantity::numeric, t.unit,
       t.window_start, t.window_start + interval '1 hour', '', t.labels::jsonb, '', '` + MeterClassAIModelUse + `', now()
  FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::timestamptz[], $9::text[])
       WITH ORDINALITY AS t(customer, source, resource, sku, quantity, unit, window_start, labels, n)
 ORDER BY t.n
ON CONFLICT ` + usageLineKey + ` DO UPDATE SET
	quantity = usage_records.quantity + EXCLUDED.quantity, collected_at = now()`

// addToLedger aggregates the quantities by ledger key and adds them; it
// returns the sources written and the number of rows.
func addToLedger(ctx context.Context, tx *sql.Tx, adds []modelAdd) ([]string, int, error) {
	type key struct {
		source, model, sku string
		hour               time.Time
	}
	sum := map[key]*modelAdd{}
	for i := range adds {
		a := adds[i]
		k := key{a.source, a.model, a.sku, a.hour}
		if prev, ok := sum[k]; ok {
			prev.milli += a.milli
			continue
		}
		sum[k] = &a
	}
	if len(sum) == 0 {
		return nil, 0, nil
	}
	keys := make([]key, 0, len(sum))
	for k := range sum {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(strings.Compare(a.source, b.source), strings.Compare(a.model, b.model), strings.Compare(a.sku, b.sku), a.hour.Compare(b.hour))
	})
	n := len(keys)
	customer, source, resource, sku, quantity, unit, labels := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	hour := make([]time.Time, n)
	seen := map[string]bool{}
	var sources []string
	for i, k := range keys {
		a := sum[k]
		customer[i], source[i], resource[i], sku[i], quantity[i], unit[i], hour[i] = a.customer, a.source, ModelResourceID(a.model), a.sku, string(milli(a.milli)), a.unit, a.hour
		lb, err := json.Marshal(map[string]string{"model": a.model})
		if err != nil {
			return nil, 0, err
		}
		labels[i] = string(lb)
		if !seen[a.source] {
			seen[a.source] = true
			sources = append(sources, a.source)
		}
	}
	if _, err := tx.ExecContext(ctx, modelUsageAddSQL, ResourceKindModel, pq.Array(customer), pq.Array(source), pq.Array(resource), pq.Array(sku),
		pq.Array(quantity), pq.Array(unit), pq.Array(hour), pq.Array(labels)); err != nil {
		return nil, 0, mapErr(err)
	}
	return sources, n, nil
}

// usageEventInsertSQL stores events; ON CONFLICT DO NOTHING RETURNING names
// the ones this statement is the first to store.
const usageEventInsertSQL = `INSERT INTO usage_events
	(source, id, subject, data, org_slug, resource_kind, model, occurred_at, received_at, reason, detail, source_id, lines, mapping, booked_at)
SELECT t.source, t.id, t.subject, t.data, t.org, t.kind, t.model, NULLIF(t.occurred, '')::timestamptz, $1, t.reason, t.detail,
       NULLIF(t.source_id, '')::uuid, t.lines::jsonb, t.mapping, CASE WHEN t.reason = '' THEN $1::timestamptz END
  FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::text[], $13::text[], $14::int[])
       WITH ORDINALITY AS t(source, id, subject, data, org, kind, model, occurred, reason, detail, source_id, lines, mapping, n)
 ORDER BY t.n
ON CONFLICT (source, id) DO NOTHING
RETURNING source, id`

// BookModelUsage books events, each once. Every event of the call is stored
// and settled in ONE transaction with the ledger rows it adds; only the
// events this transaction is the first to store add anything. After the
// commit — never before — the usage hook is told the sources written.
func (s *Store) BookModelUsage(ctx context.Context, events []ModelUsage) (BookResult, error) {
	var res BookResult
	if len(events) == 0 {
		return res, nil
	}
	// One row per key, in key order: a key twice in one call is a
	// redelivery inside the batch, and the order keeps two writers' locks
	// in step.
	byKey := map[[2]string]ModelUsage{}
	for _, ev := range events {
		ev.Source, ev.ID = pgText(ev.Source), pgText(ev.ID)
		k := [2]string{ev.Source, ev.ID}
		if _, dup := byKey[k]; dup {
			res.Duplicates++
			continue
		}
		byKey[k] = ev
	}
	keys := make([][2]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int { return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1])) })
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now()
	st := newSettler(tx, now)
	decided := make([]settled, 0, len(keys))
	n := len(keys)
	src, id, subject, data, org, kind, model, occurred, reason, detail, sourceID, lines := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	mapping := make([]int64, n)
	for i, k := range keys {
		d, err := st.settle(ctx, byKey[k], nil)
		if err != nil {
			return res, err
		}
		decided = append(decided, d)
		lb, err := json.Marshal(d.lines)
		if err != nil {
			return res, err
		}
		ev := d.ev
		src[i], id[i], subject[i], data[i] = ev.Source, ev.ID, pgText(ev.Subject), pgText(string(ev.Data))
		org[i], kind[i], model[i] = pgText(ev.Organization), pgText(ev.Kind), pgText(ev.Model)
		if !ev.OccurredAt.IsZero() {
			occurred[i] = ev.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
		reason[i], detail[i], sourceID[i], lines[i], mapping[i] = d.reason, pgText(d.detail), d.sourceID, string(lb), int64(ev.Mapping)
	}
	rows, err := tx.QueryContext(ctx, usageEventInsertSQL, now, pq.Array(src), pq.Array(id), pq.Array(subject), pq.Array(data), pq.Array(org),
		pq.Array(kind), pq.Array(model), pq.Array(occurred), pq.Array(reason), pq.Array(detail), pq.Array(sourceID), pq.Array(lines), pq.Array(mapping))
	if err != nil {
		return res, mapErr(err)
	}
	first := map[[2]string]bool{}
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			_ = rows.Close()
			return res, mapErr(err)
		}
		first[k] = true
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return res, mapErr(err)
	}
	var adds []modelAdd
	for _, d := range decided {
		if !first[[2]string{d.ev.Source, d.ev.ID}] {
			res.Duplicates++
			continue
		}
		res.Events++
		if d.reason != "" {
			res.Held++
		}
		adds = append(adds, d.add...)
	}
	sources, written, err := addToLedger(ctx, tx, adds)
	if err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Rows = written
	s.UsageWritten(sources...)
	return res, nil
}

// RebookResult counts what one re-book pass did.
type RebookResult struct {
	Checked int // held events looked at
	Booked  int // of them, now fully booked
	Rows    int // ledger rows added to
}

// RebookModelUsage looks again at the held events: the ones held by
// something time or later data clears, and the ones a mapping older than
// mapping held. decode reads the kept data with the current mapping; every
// measure the event did not book yet is settled again, and a measure booked
// before is never added twice. Each batch of at most limit rows is one
// transaction that LOCKS the rows it reads (SKIP LOCKED: a second copy of
// the engine takes the next rows instead of waiting), so two copies never
// book one measure twice. Each row is looked at once per pass.
func (s *Store) RebookModelUsage(ctx context.Context, mapping, limit int, decode func(source, id, subject string, data json.RawMessage) ModelUsage) (RebookResult, error) {
	var res RebookResult
	if limit <= 0 {
		limit = 500
	}
	passStart := s.now()
	for {
		n, err := s.rebookBatch(ctx, mapping, limit, passStart, decode, &res)
		if err != nil {
			return res, err
		}
		if n < limit {
			return res, nil
		}
	}
}

type heldRow struct {
	source, id, subject, data string
	lines                     []UsageEventLine
}

func (s *Store) rebookBatch(ctx context.Context, mapping, limit int, passStart time.Time, decode func(source, id, subject string, data json.RawMessage) ModelUsage, res *RebookResult) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT source, id, subject, data, lines FROM usage_events
		WHERE (reason = ANY($1) OR (reason <> '' AND mapping < $2)) AND (rechecked_at IS NULL OR rechecked_at < $3)
		ORDER BY received_at, source, id LIMIT $4 FOR UPDATE SKIP LOCKED`, pq.Array(recheckedByTime), mapping, passStart, limit)
	if err != nil {
		return 0, mapErr(err)
	}
	var held []heldRow
	for rows.Next() {
		var h heldRow
		var lines []byte
		if err := rows.Scan(&h.source, &h.id, &h.subject, &h.data, &lines); err != nil {
			_ = rows.Close()
			return 0, mapErr(err)
		}
		if err := json.Unmarshal(lines, &h.lines); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("usage event %s %s: lines: %w", h.source, h.id, err)
		}
		held = append(held, h)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return 0, mapErr(err)
	}
	if len(held) == 0 {
		return 0, nil
	}
	now := s.now()
	st := newSettler(tx, now)
	var adds []modelAdd
	booked := 0
	for _, h := range held {
		ev := decode(h.source, h.id, h.subject, json.RawMessage(h.data))
		ev.Source, ev.ID, ev.Subject, ev.Data = h.source, h.id, h.subject, json.RawMessage(h.data)
		d, err := st.settle(ctx, ev, h.lines)
		if err != nil {
			return 0, err
		}
		lb, err := json.Marshal(d.lines)
		if err != nil {
			return 0, err
		}
		var occurred any
		if !ev.OccurredAt.IsZero() {
			occurred = ev.OccurredAt.UTC()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE usage_events SET org_slug = $3, resource_kind = $4, model = $5, occurred_at = $6, reason = $7, detail = $8,
			source_id = COALESCE(NULLIF($9, '')::uuid, source_id), lines = $10::jsonb, mapping = $11, rechecked_at = $12,
			booked_at = CASE WHEN $7 = '' THEN $12 ELSE booked_at END
			WHERE source = $1 AND id = $2`, h.source, h.id, pgText(ev.Organization), pgText(ev.Kind), pgText(ev.Model), occurred, d.reason, pgText(d.detail),
			d.sourceID, string(lb), mapping, now); err != nil {
			return 0, mapErr(err)
		}
		if d.reason == "" {
			booked++
		}
		adds = append(adds, d.add...)
	}
	sources, written, err := addToLedger(ctx, tx, adds)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	res.Checked += len(held)
	res.Booked += booked
	res.Rows += written
	s.UsageWritten(sources...)
	return len(held), nil
}

const usageEventColumns = `e.source, e.id, e.subject, e.org_slug, e.resource_kind, e.model, e.occurred_at, e.received_at, e.reason, e.detail,
	COALESCE(e.source_id::text, ''), COALESCE(cs.customer_id::text, ''), e.lines, e.booked_at, e.rechecked_at`

const usageEventFrom = ` FROM usage_events e LEFT JOIN cost_sources cs ON cs.id = e.source_id`

func utcTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

func scanUsageEvent(r interface{ Scan(...any) error }) (UsageEvent, error) {
	var e UsageEvent
	var occurred, bookedAt, recheckedAt sql.NullTime
	var lines []byte
	if err := r.Scan(&e.Source, &e.ID, &e.Subject, &e.Organization, &e.ResourceKind, &e.Model, &occurred, &e.ReceivedAt, &e.Reason, &e.Detail,
		&e.SourceID, &e.CustomerID, &lines, &bookedAt, &recheckedAt); err != nil {
		return UsageEvent{}, mapErr(err)
	}
	if err := json.Unmarshal(lines, &e.Lines); err != nil {
		return UsageEvent{}, fmt.Errorf("usage event %s %s: lines: %w", e.Source, e.ID, err)
	}
	if e.Lines == nil {
		e.Lines = []UsageEventLine{}
	}
	e.OccurredAt, e.BookedAt, e.RecheckedAt = utcTime(occurred), utcTime(bookedAt), utcTime(recheckedAt)
	e.ReceivedAt = e.ReceivedAt.UTC()
	e.State = UsageEventBooked
	if e.Reason != "" {
		e.State = UsageEventHeld
		for _, l := range e.Lines {
			if l.State == UsageEventBooked {
				e.State = UsageEventPartlyHeld
				break
			}
		}
	}
	return e, nil
}

// GetUsageEvent reads one event by its id and, when given, its source. An
// event the scope may not read is ErrNotFound — also one booked to no
// customer, which only the operator reads. Without a source, an id two
// sources used is ErrConflict.
func (s *Store) GetUsageEvent(ctx context.Context, scope Scope, source, id string) (UsageEvent, error) {
	var set any
	if !scope.Operator {
		set = pq.Array(scope.Set())
	}
	// The scope is applied in the query, before the limit: an id a source
	// outside the scope also used neither hides the event nor conflicts.
	q := `SELECT ` + usageEventColumns + usageEventFrom + ` WHERE e.id = $1 AND ($2 = '' OR e.source = $2)
		AND ($3::text[] IS NULL OR cs.customer_id::text = ANY($3::text[])) ORDER BY e.source LIMIT 2`
	rows, err := s.db.QueryContext(ctx, q, id, source, set)
	if err != nil {
		return UsageEvent{}, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var found []UsageEvent
	for rows.Next() {
		e, err := scanUsageEvent(rows)
		if err != nil {
			return UsageEvent{}, err
		}
		found = append(found, e)
	}
	if err := rows.Err(); err != nil {
		return UsageEvent{}, mapErr(err)
	}
	switch len(found) {
	case 0:
		return UsageEvent{}, ErrNotFound
	case 1:
		return found[0], nil
	default:
		return UsageEvent{}, fmt.Errorf("%w: the id %q is used by more than one source; name the source", ErrConflict, id)
	}
}

// ListHeldUsageEvents lists the events with a held part the scope may
// read, newest first; reason narrows it to one reason.
func (s *Store) ListHeldUsageEvents(ctx context.Context, scope Scope, reason string, limit int) ([]UsageEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var set any
	if !scope.Operator {
		set = pq.Array(scope.Set())
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+usageEventColumns+usageEventFrom+`
		WHERE e.reason <> '' AND ($1 = '' OR e.reason = $1) AND ($2::text[] IS NULL OR cs.customer_id::text = ANY($2::text[]))
		ORDER BY e.received_at DESC, e.source, e.id LIMIT $3`, reason, set, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []UsageEvent{}
	for rows.Next() {
		e, err := scanUsageEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, mapErr(rows.Err())
}

// PurgeUsageEvents deletes the fully booked events received before
// UsageEventRetention ago. A held event stays.
func (s *Store) PurgeUsageEvents(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_events WHERE reason = '' AND received_at < $1`, s.now().Add(-UsageEventRetention))
	if err != nil {
		return 0, mapErr(err)
	}
	return res.RowsAffected()
}
