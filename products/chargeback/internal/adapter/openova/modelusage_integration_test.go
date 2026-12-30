package openova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The cases of booking a model usage event once (BSS-131), one database test
// per case, named for it, on CHARGEBACK_TEST_DATABASE_URL (package testdb)
// under no build tag: skipped without it, failed in CI without it.
//
// A measure of zero is booked (its line says 0.000) and adds no row.

const muSource = "model-gateway/t99.omani.works/r1"

// muClock is the store's clock, moved by the test.
type muClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *muClock) get() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *muClock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.now = t }

type muEnv struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	clock *muClock
}

func newMuEnv(t *testing.T) *muEnv {
	t.Helper()
	st := testdb.Open(t)
	c := &muClock{now: time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)}
	st.SetClock(c.get)
	return &muEnv{t: t, ctx: context.Background(), st: st, clock: c}
}

// org synchronises an Organization the way the engine does and returns its
// customer and its openova-org source.
func (e *muEnv) org(slug string) (store.Customer, store.CostSource) {
	e.t.Helper()
	sync := &OrgSync{Repo: e.st, Metrics: metrics.New()}
	if err := sync.SyncOrganization(e.ctx, orgUnstructured(slug, func(spec map[string]any) { spec["billingMode"] = "chargeback" })); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.st.GetCustomerBySlug(e.ctx, slug)
	if err != nil {
		e.t.Fatal(err)
	}
	srcs, err := e.st.ListSources(e.ctx, store.OperatorScope, c.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, s := range srcs {
		if s.Kind == SourceKindOrg {
			return c, s
		}
	}
	e.t.Fatalf("the Organization %s has no %s source: %+v", slug, SourceKindOrg, srcs)
	return store.Customer{}, store.CostSource{}
}

// muUnmapped is a meter no mapping of this engine has a row for. Every meter
// the gateway sends today has a row, so the cases of a measure held for its
// meter use this one.
const muUnmapped = "llm.tool_calls"

// msg is one event: input and output tokens and one measure of muUnmapped,
// held as unknown-meter while the tokens are booked.
func msg(id, org, at string, in, out int64) bus.Message {
	return bus.Message{ID: id, Source: muSource, Subject: org, Data: modelEvent(func(m map[string]any) {
		m["organization"], m["occurredAt"] = org, at
		m["measures"] = []any{
			map[string]any{"meter": "llm.tokens.input", "quantity": in},
			map[string]any{"meter": "llm.tokens.output", "quantity": out},
			map[string]any{"meter": muUnmapped, "quantity": 1},
		}
	})}
}

// book runs the consumer's handler and fails unless it acknowledged all.
func (e *muEnv) book(batch ...bus.Message) {
	e.t.Helper()
	if ack := ModelUsageHandler(e.st)(e.ctx, batch); len(ack) != len(batch) {
		e.t.Fatalf("acknowledged %v of %d messages", ack, len(batch))
	}
}

// ledger reads the model rows: "<source>|<sku>|<hour>" → quantity.
func (e *muEnv) ledger() map[string]string {
	e.t.Helper()
	rows, err := e.st.DB().QueryContext(e.ctx, `SELECT source_id::text, sku, to_char(window_start AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24'), trim_scale(quantity)::text,
		resource_id, unit, labels->>'model', window_end - window_start = interval '1 hour'
		FROM usage_records WHERE resource_kind = $1`, store.ResourceKindModel)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var src, sku, hour, q, res, unit, model string
		var hourLong bool
		if err := rows.Scan(&src, &sku, &hour, &q, &res, &unit, &model, &hourLong); err != nil {
			e.t.Fatal(err)
		}
		// The unit of the mapping's row; the SKU of muUnmapped that the
		// newer mapping of a test builds counts calls.
		wantUnit := "call"
		for _, row := range modelMeters {
			if strings.HasSuffix(sku, "."+row.suffix) {
				wantUnit = row.unit
			}
		}
		if res != store.ModelResourceID(model) || unit != wantUnit || !hourLong {
			e.t.Fatalf("row %s %s: resource %q, unit %q, model %q, one hour %v", sku, hour, res, unit, model, hourLong)
		}
		out[src+"|"+sku+"|"+hour] = q
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *muEnv) wantLedger(want map[string]string) {
	e.t.Helper()
	if got := e.ledger(); !reflect.DeepEqual(got, want) {
		e.t.Fatalf("ledger =\n%v\nwant\n%v", got, want)
	}
}

func (e *muEnv) event(id string) store.UsageEvent {
	e.t.Helper()
	ev, err := e.st.GetUsageEvent(e.ctx, store.OperatorScope, muSource, id)
	if err != nil {
		e.t.Fatalf("event %s: %v", id, err)
	}
	return ev
}

func (e *muEnv) rebook(mapping int, decode func(source, id, subject string, data json.RawMessage) store.ModelUsage) store.RebookResult {
	e.t.Helper()
	res, err := e.st.RebookModelUsage(e.ctx, mapping, 500, decode)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func TestModelUsageDB_RedeliveredBooksOnce(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	m := msg("01JMU0000000000000000000A1", "acme", "2026-12-02T08:10:00Z", 1500, 0)
	e.book(m)
	res, err := e.st.BookModelUsage(e.ctx, []store.ModelUsage{DecodeModelUsage(m.Source, m.ID, m.Subject, m.Data)})
	if err != nil || res.Events != 0 || res.Duplicates != 1 || res.Rows != 0 {
		t.Fatalf("the second delivery: %+v %v; want one duplicate and nothing added", res, err)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08": "1.5",
	})
	ev := e.event(m.ID)
	if ev.State != store.UsageEventPartlyHeld || ev.Reason != store.HoldUnknownMeter || ev.SourceID != src.ID || len(ev.Lines) != 3 {
		t.Fatalf("event = %+v", ev)
	}
	if l := ev.Lines[1]; l.State != store.UsageEventBooked || string(l.Booked) != "0.000" || l.SKU != "llm.agent-default.output" {
		t.Fatalf("a measure of zero is booked as zero, not held: %+v", l)
	}
}

func TestModelUsageDB_TwiceInOneBatchBooksOnce(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	m := msg("01JMU0000000000000000000B1", "acme", "2026-12-02T08:10:00Z", 2000, 10)
	res, err := e.st.BookModelUsage(e.ctx, []store.ModelUsage{
		DecodeModelUsage(m.Source, m.ID, m.Subject, m.Data), DecodeModelUsage(m.Source, m.ID, m.Subject, m.Data),
	})
	if err != nil || res.Events != 1 || res.Duplicates != 1 {
		t.Fatalf("result %+v %v", res, err)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08":  "2",
		src.ID + "|llm.agent-default.output|2026-12-02T08": "0.01",
	})
}

// failLedger makes every write of the ledger fail inside the transaction
// that also stored the events: a crash between receive and commit.
func (e *muEnv) failLedger() (remove func()) {
	e.t.Helper()
	db := e.st.DB()
	if _, err := db.ExecContext(e.ctx, `CREATE OR REPLACE FUNCTION bss131_crash() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the engine stops before the commit'; END $$;
		CREATE TRIGGER bss131_crash BEFORE INSERT ON usage_records FOR EACH STATEMENT EXECUTE FUNCTION bss131_crash()`); err != nil {
		e.t.Fatal(err)
	}
	remove = func() { // idempotent: the test calls it, and so does the clean-up
		if _, err := db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS bss131_crash ON usage_records; DROP FUNCTION IF EXISTS bss131_crash()`); err != nil {
			e.t.Errorf("remove the trigger: %v", err)
		}
	}
	e.t.Cleanup(remove)
	return remove
}

func TestModelUsageDB_CrashBeforeCommitThenRedelivery(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	var hooked [][]string
	e.st.OnUsageWritten(func(ids []string) { hooked = append(hooked, ids) })
	m := msg("01JMU0000000000000000000C1", "acme", "2026-12-02T08:10:00Z", 700, 300)
	remove := e.failLedger()
	if ack := ModelUsageHandler(e.st)(e.ctx, []bus.Message{m}); len(ack) != 0 {
		t.Fatalf("acknowledged %v of a batch that rolled back", ack)
	}
	var n int
	if err := e.st.DB().QueryRowContext(e.ctx, `SELECT count(*) FROM usage_events`).Scan(&n); err != nil || n != 0 || len(e.ledger()) != 0 || len(hooked) != 0 {
		t.Fatalf("after the rollback: %d events (%v), ledger %v, hook %v; want nothing", n, err, e.ledger(), hooked)
	}
	remove()
	e.book(m) // the bus delivers it again
	e.book(m) // and once more: the acknowledgement of the first was lost
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08":  "0.7",
		src.ID + "|llm.agent-default.output|2026-12-02T08": "0.3",
	})
	if !reflect.DeepEqual(hooked, [][]string{{src.ID}}) {
		t.Fatalf("hook %v, want the source once (the duplicate wrote nothing)", hooked)
	}
}

func TestModelUsageDB_AckLostAfterCommit(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	a := msg("01JMU0000000000000000000D1", "acme", "2026-12-02T08:10:00Z", 1000, 0)
	b := msg("01JMU0000000000000000000D2", "acme", "2026-12-02T08:20:00Z", 250, 0)
	e.book(a)
	// The acknowledgement of a was lost: the bus delivers it again with b.
	res, err := e.st.BookModelUsage(e.ctx, []store.ModelUsage{DecodeModelUsage(b.Source, b.ID, b.Subject, b.Data), DecodeModelUsage(a.Source, a.ID, a.Subject, a.Data)})
	if err != nil || res.Events != 1 || res.Duplicates != 1 {
		t.Fatalf("result %+v %v", res, err)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08": "1.25",
	})
}

func TestModelUsageDB_OutOfOrder(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	// Received 11:40, 10:05, 11:20 and, in a later batch, 09:59: each is
	// booked into the hour of its call, whatever came first.
	e.book(msg("01JMU0000000000000000000E3", "acme", "2026-12-02T08:40:00Z", 300, 3), msg("01JMU0000000000000000000E1", "acme", "2026-12-02T07:05:00Z", 100, 1))
	e.book(msg("01JMU0000000000000000000E2", "acme", "2026-12-02T08:20:00+01:00", 200, 2))
	e.book(msg("01JMU0000000000000000000E0", "acme", "2026-12-02T06:59:59.999Z", 50, 0))
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T06":  "0.05",
		src.ID + "|llm.agent-default.input|2026-12-02T07":  "0.3", // 07:05 and 08:20+01:00
		src.ID + "|llm.agent-default.output|2026-12-02T07": "0.003",
		src.ID + "|llm.agent-default.input|2026-12-02T08":  "0.3",
		src.ID + "|llm.agent-default.output|2026-12-02T08": "0.003",
	})
}

func TestModelUsageDB_TwoEnginesAtOnce(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	var batch []bus.Message
	for i := 0; i < 40; i++ {
		batch = append(batch, msg(fmt.Sprintf("01JMU00000000000000000F%03d", i), "acme", fmt.Sprintf("2026-12-02T0%d:%02d:00Z", 7+i%2, i), 1000, 1))
	}
	var wg sync.WaitGroup
	results := make([]store.BookResult, 2)
	errs := make([]error, 2)
	for k := 0; k < 2; k++ {
		wg.Go(func() {
			events := make([]store.ModelUsage, 0, len(batch))
			for _, m := range batch {
				events = append(events, DecodeModelUsage(m.Source, m.ID, m.Subject, m.Data))
			}
			results[k], errs[k] = e.st.BookModelUsage(e.ctx, events)
		})
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0].Events+results[1].Events != 40 || results[0].Duplicates+results[1].Duplicates != 40 {
		t.Fatalf("two engines: %+v %v", results, errs)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T07":  "20",
		src.ID + "|llm.agent-default.output|2026-12-02T07": "0.02",
		src.ID + "|llm.agent-default.input|2026-12-02T08":  "20",
		src.ID + "|llm.agent-default.output|2026-12-02T08": "0.02",
	})
}

func TestModelUsageDB_TwoRebooksAtOnce(t *testing.T) {
	e := newMuEnv(t)
	var batch []bus.Message
	for i := 0; i < 60; i++ {
		batch = append(batch, msg(fmt.Sprintf("01JMU00000000000000000G%03d", i), "late", "2026-12-02T08:00:00Z", 1000, 0))
	}
	e.book(batch...)
	_, src := e.org("late")
	e.clock.set(e.clock.get().Add(time.Minute))
	var wg sync.WaitGroup
	results := make([]store.RebookResult, 2)
	errs := make([]error, 2)
	for k := 0; k < 2; k++ {
		wg.Go(func() { results[k], errs[k] = e.st.RebookModelUsage(e.ctx, ModelUsageMapping, 7, DecodeModelUsage) })
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0].Checked+results[1].Checked != 60 {
		t.Fatalf("two re-books: %+v %v; want the 60 events looked at once", results, errs)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08": "60",
	})
	// A third pass, later: the muUnmapped measure waits for a mapping, so it
	// is not looked at again and nothing is added.
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 0 {
		t.Fatalf("third pass %+v", res)
	}
}

func TestModelUsageDB_LateAfterIssuedStatement(t *testing.T) {
	e := newMuEnv(t)
	issued, issuedSrc := e.org("acme")
	draft, draftSrc := e.org("bravo")
	for _, s := range []struct {
		customer, status string
	}{{issued.ID, "issued"}, {draft.ID, "draft"}} {
		if _, err := e.st.DB().ExecContext(e.ctx, `INSERT INTO statements (customer_id, period_start, period_end, status, issued_at)
			VALUES ($1, '2026-11-01', '2026-11-30', $2, CASE WHEN $2 = 'issued' THEN now() END)`, s.customer, s.status); err != nil {
			t.Fatal(err)
		}
	}
	// November 30 is invoiced for acme: its late call is booked into the
	// hour it arrived in. bravo's November is a draft: its hour stands.
	e.book(msg("01JMU0000000000000000000H1", "acme", "2026-11-30T23:50:00Z", 400, 0), msg("01JMU0000000000000000000H2", "bravo", "2026-11-30T23:50:00Z", 400, 0),
		msg("01JMU0000000000000000000H3", "acme", "2026-12-01T00:10:00Z", 100, 0))
	e.wantLedger(map[string]string{
		issuedSrc.ID + "|llm.agent-default.input|2026-12-02T09": "0.4",
		issuedSrc.ID + "|llm.agent-default.input|2026-12-01T00": "0.1",
		draftSrc.ID + "|llm.agent-default.input|2026-11-30T23":  "0.4",
	})
	if h := e.event("01JMU0000000000000000000H1").Lines[0].Hour; h == nil || !h.Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("the late event shows the hour %v", h)
	}
}

func TestModelUsageDB_UnknownOrganizationBookedAfterSync(t *testing.T) {
	e := newMuEnv(t)
	m := msg("01JMU0000000000000000000I1", "newco", "2026-12-02T08:10:00Z", 900, 90)
	e.book(m)
	ev := e.event(m.ID)
	if ev.State != store.UsageEventHeld || ev.Reason != store.HoldUnknownOrganization || ev.SourceID != "" || len(e.ledger()) != 0 {
		t.Fatalf("an event of an unknown Organization: %+v, ledger %v", ev, e.ledger())
	}
	for _, l := range ev.Lines {
		if l.State != store.UsageEventHeld || l.Reason != store.HoldUnknownOrganization || string(l.Booked) != "" {
			t.Fatalf("held line %+v", l)
		}
	}
	// Nothing clears it yet: the pass looks and books nothing.
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 1 || res.Rows != 0 {
		t.Fatalf("pass before the sync %+v", res)
	}
	_, src := e.org("newco")
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 1 || res.Rows != 2 {
		t.Fatalf("pass after the sync %+v", res)
	}
	e.clock.set(e.clock.get().Add(time.Hour))
	e.rebook(ModelUsageMapping, DecodeModelUsage)
	e.book(m)
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08":  "0.9",
		src.ID + "|llm.agent-default.output|2026-12-02T08": "0.09",
	})
	if ev := e.event(m.ID); ev.Reason != store.HoldUnknownMeter || ev.SourceID != src.ID || ev.RecheckedAt == nil {
		t.Fatalf("after the re-book %+v", ev)
	}
}

func TestModelUsageDB_DisabledSourceHeldUntilEnabled(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	if _, err := e.st.SetSourceDisabled(e.ctx, src.ID, true); err != nil {
		t.Fatal(err)
	}
	m := msg("01JMU0000000000000000000J1", "acme", "2026-12-02T08:10:00Z", 600, 0)
	e.book(m)
	if ev := e.event(m.ID); ev.Reason != store.HoldSourceDisabled || len(e.ledger()) != 0 {
		t.Fatalf("an event of a disabled source: %+v, ledger %v", ev, e.ledger())
	}
	if _, err := e.st.SetSourceDisabled(e.ctx, src.ID, false); err != nil {
		t.Fatal(err)
	}
	e.clock.set(e.clock.get().Add(time.Hour))
	e.rebook(ModelUsageMapping, DecodeModelUsage)
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08": "0.6",
	})
}

func TestModelUsageDB_UnknownMeterHeldUntilMapped(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	m := msg("01JMU0000000000000000000K1", "acme", "2026-12-02T08:10:00Z", 1000, 2000)
	e.book(m)
	// The same mapping does not look at it again: nothing would change.
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 0 {
		t.Fatalf("the same mapping re-reads %+v", res)
	}
	// A newer engine maps muUnmapped: the call is booked, the tokens booked
	// before are not added again.
	newer := func(source, id, subject string, data json.RawMessage) store.ModelUsage {
		ev := DecodeModelUsage(source, id, subject, data)
		ev.Mapping = ModelUsageMapping + 1
		for i, ms := range ev.Measures {
			if ms.Meter == muUnmapped {
				ev.Measures[i].SKU, ev.Measures[i].Unit, ev.Measures[i].Milli = "llm."+ev.Model+".tool_calls", "call", ms.Quantity*1000
			}
		}
		return ev
	}
	if res := e.rebook(ModelUsageMapping+1, newer); res.Checked != 1 || res.Booked != 1 || res.Rows != 1 {
		t.Fatalf("pass of the newer mapping %+v", res)
	}
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping+1, newer); res.Checked != 0 {
		t.Fatalf("a booked event is looked at again %+v", res)
	}
	got := e.ledger()
	if got[src.ID+"|llm.agent-default.input|2026-12-02T08"] != "1" || got[src.ID+"|llm.agent-default.output|2026-12-02T08"] != "2" || len(got) != 3 {
		t.Fatalf("ledger %v", got)
	}
	ev := e.event(m.ID)
	if ev.State != store.UsageEventBooked || ev.Reason != "" || ev.BookedAt == nil || ev.Lines[2].SKU != "llm.agent-default.tool_calls" {
		t.Fatalf("event %+v", ev)
	}
}

// TestModelUsageDB_RequestsAndAudioSecondsBooked books what the gateway's
// meter sends: the request of every call, and the seconds of a transcribed
// recording, each into its own SKU of the alias in whole units. An event an
// engine of the first mapping held for the request is booked by the re-book
// pass of this one, its tokens not added again.
func TestModelUsageDB_RequestsAndAudioSecondsBooked(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	chat := msg("01JMU0000000000000000000R1", "acme", "2026-12-02T08:10:00Z", 1200, 7)
	chat.Data = json.RawMessage(strings.Replace(string(chat.Data), `"`+muUnmapped+`"`, `"llm.requests"`, 1))
	audio := bus.Message{ID: "01JMU0000000000000000000R2", Source: muSource, Subject: "acme", Data: modelEvent(func(m map[string]any) {
		m["resource"] = map[string]any{"kind": "llm-model", "id": "agent-transcribe"}
		m["occurredAt"] = "2026-12-02T08:20:00Z"
		m["measures"] = []any{
			map[string]any{"meter": "llm.audio.seconds", "quantity": 754},
			map[string]any{"meter": "llm.requests", "quantity": 1},
		}
	})}
	e.book(chat, audio)
	for _, id := range []string{chat.ID, audio.ID} {
		if ev := e.event(id); ev.State != store.UsageEventBooked || ev.Reason != "" {
			t.Fatalf("event %s is not booked whole: %+v", id, ev)
		}
	}
	if l := e.event(audio.ID).Lines[0]; l.SKU != "llm.agent-transcribe.audio_seconds" || l.Unit != store.UnitSecond || string(l.Booked) != "754.000" {
		t.Fatalf("the audio line %+v", l)
	}
	// The first mapping had no row for the request: its engine held it.
	first := func(source, id, subject string, data json.RawMessage) store.ModelUsage {
		ev := DecodeModelUsage(source, id, subject, data)
		ev.Mapping = 1
		for i, ms := range ev.Measures {
			if ms.Meter == "llm.requests" {
				ev.Measures[i].SKU, ev.Measures[i].Unit, ev.Measures[i].Milli = "", "", 0
			}
		}
		return ev
	}
	old := bus.Message{ID: "01JMU0000000000000000000R3", Source: muSource, Subject: "acme", Data: chat.Data}
	if _, err := e.st.BookModelUsage(e.ctx, []store.ModelUsage{first(old.Source, old.ID, old.Subject, old.Data)}); err != nil {
		t.Fatal(err)
	}
	if ev := e.event(old.ID); ev.Reason != store.HoldUnknownMeter {
		t.Fatalf("the first mapping's event %+v", ev)
	}
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 1 || res.Booked != 1 || res.Rows != 1 {
		t.Fatalf("the re-book of the current mapping %+v", res)
	}
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T08":            "2.4",
		src.ID + "|llm.agent-default.output|2026-12-02T08":           "0.014",
		src.ID + "|llm.agent-default.requests|2026-12-02T08":         "2",
		src.ID + "|llm.agent-transcribe.audio_seconds|2026-12-02T08": "754",
		src.ID + "|llm.agent-transcribe.requests|2026-12-02T08":      "1",
	})
}

func TestModelUsageDB_InFutureBookedWhenItsTimeComes(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	// 09:35 is within the 5 minutes the clocks may differ; 10:00 is not.
	e.book(msg("01JMU0000000000000000000L1", "acme", "2026-12-02T09:35:00Z", 100, 0), msg("01JMU0000000000000000000L2", "acme", "2026-12-02T10:00:00Z", 200, 0))
	if ev := e.event("01JMU0000000000000000000L2"); ev.Reason != store.HoldInFuture {
		t.Fatalf("an event dated in the future %+v", ev)
	}
	e.clock.set(time.Date(2026, 12, 2, 9, 50, 0, 0, time.UTC))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Rows != 0 {
		t.Fatalf("booked before its time %+v", res)
	}
	e.clock.set(time.Date(2026, 12, 2, 10, 1, 0, 0, time.UTC))
	e.rebook(ModelUsageMapping, DecodeModelUsage)
	e.wantLedger(map[string]string{
		src.ID + "|llm.agent-default.input|2026-12-02T09": "0.1",
		src.ID + "|llm.agent-default.input|2026-12-02T10": "0.2",
	})
}

func TestModelUsageDB_BadEventsKeptAndHeld(t *testing.T) {
	e := newMuEnv(t)
	e.org("acme")
	bad := bus.Message{ID: "01JMU0000000000000000000M1", Source: muSource, Subject: "acme", Data: json.RawMessage(`{"organization":"acme","measures":"\u0000"}`)}
	vm := bus.Message{ID: "01JMU0000000000000000000M2", Source: muSource, Subject: "acme", Data: modelEvent(func(m map[string]any) {
		m["resource"] = map[string]any{"kind": "vm", "id": "ecs-1"}
	})}
	e.book(bad, vm)
	if len(e.ledger()) != 0 {
		t.Fatalf("a held event added to the ledger %v", e.ledger())
	}
	held, err := e.st.ListHeldUsageEvents(e.ctx, store.OperatorScope, "", 0)
	if err != nil || len(held) != 2 {
		t.Fatalf("held %+v %v", held, err)
	}
	reasons := map[string]string{}
	for _, h := range held {
		reasons[h.ID] = h.Reason
		if h.State != store.UsageEventHeld || h.Detail == "" {
			t.Fatalf("held event %+v", h)
		}
	}
	if reasons[bad.ID] != store.HoldBadEvent || reasons[vm.ID] != store.HoldUnknownKind {
		t.Fatalf("reasons %v", reasons)
	}
	var data string
	if err := e.st.DB().QueryRowContext(e.ctx, `SELECT data FROM usage_events WHERE id = $1`, vm.ID).Scan(&data); err != nil || data != string(vm.Data) {
		t.Fatalf("the data is not kept: %q %v", data, err)
	}
	if only, err := e.st.ListHeldUsageEvents(e.ctx, store.OperatorScope, store.HoldUnknownKind, 0); err != nil || len(only) != 1 || only[0].ID != vm.ID {
		t.Fatalf("held by reason %+v %v", only, err)
	}
	e.clock.set(e.clock.get().Add(time.Hour))
	if res := e.rebook(ModelUsageMapping, DecodeModelUsage); res.Checked != 0 {
		t.Fatalf("the same mapping re-reads them %+v", res)
	}
}

func TestModelUsageDB_NulMeterHeldNotTheBatch(t *testing.T) {
	e := newMuEnv(t)
	_, src := e.org("acme")
	nul := msg("01JMU0000000000000000000N1", "acme", "2026-12-02T09:10:00Z", 100, 0)
	nul.Data = json.RawMessage(strings.Replace(string(nul.Data), `"`+muUnmapped+`"`, `"llm.requests\u0000"`, 1))
	e.book(nul, msg("01JMU0000000000000000000N2", "acme", "2026-12-02T09:20:00Z", 300, 0))
	if ev := e.event("01JMU0000000000000000000N1"); ev.Reason != store.HoldUnknownMeter || len(ev.Lines) != 3 || ev.Lines[2].Meter != "llm.requests�" || ev.Lines[2].State != store.UsageEventHeld {
		t.Fatalf("a meter with NUL %+v", ev)
	}
	e.wantLedger(map[string]string{src.ID + "|llm.agent-default.input|2026-12-02T09": "0.4"})
}

func TestModelUsageDB_HookAfterTheCommit(t *testing.T) {
	e := newMuEnv(t)
	_, a := e.org("acme")
	_, b := e.org("bravo")
	type call struct {
		ids  []string
		rows int
	}
	var calls []call
	e.st.OnUsageWritten(func(ids []string) {
		// Another connection sees the rows: the hook runs after the commit.
		var n int
		if err := e.st.DB().QueryRowContext(e.ctx, `SELECT count(*) FROM usage_records WHERE resource_kind = $1`, store.ResourceKindModel).Scan(&n); err != nil {
			t.Error(err)
		}
		sorted := append([]string{}, ids...)
		sort.Strings(sorted)
		calls = append(calls, call{sorted, n})
	})
	e.book(msg("01JMU0000000000000000000N1", "acme", "2026-12-02T08:10:00Z", 1, 1), msg("01JMU0000000000000000000N2", "bravo", "2026-12-02T08:10:00Z", 1, 1),
		msg("01JMU0000000000000000000N3", "nobody", "2026-12-02T08:10:00Z", 1, 1))
	want := []string{a.ID, b.ID}
	sort.Strings(want)
	if len(calls) != 1 || !reflect.DeepEqual(calls[0].ids, want) || calls[0].rows != 4 {
		t.Fatalf("hook calls %+v, want one with %v and 4 rows visible", calls, want)
	}
	// A batch that writes nothing (a duplicate, a held event) calls nothing.
	e.book(msg("01JMU0000000000000000000N1", "acme", "2026-12-02T08:10:00Z", 1, 1), msg("01JMU0000000000000000000N4", "nobody", "2026-12-02T08:10:00Z", 1, 1))
	if len(calls) != 1 {
		t.Fatalf("hook calls %+v after a batch that wrote nothing", calls)
	}
	// The re-book calls it after its own commit.
	_, n := e.org("nobody")
	e.clock.set(e.clock.get().Add(time.Hour))
	e.rebook(ModelUsageMapping, DecodeModelUsage)
	if len(calls) != 2 || !reflect.DeepEqual(calls[1].ids, []string{n.ID}) || calls[1].rows != 6 {
		t.Fatalf("hook calls %+v after the re-book", calls)
	}
}

func TestModelUsageDB_SovereignOwnOrganization(t *testing.T) {
	e := newMuEnv(t)
	internal, _, err := e.st.EnsureInternalSource(e.ctx, "sovereign-own")
	if err != nil {
		t.Fatal(err)
	}
	m := msg("01JMU0000000000000000000O1", "sovereign-own", "2026-12-02T08:10:00Z", 3000, 0)
	e.book(m)
	e.wantLedger(map[string]string{
		internal.ID + "|llm.agent-default.input|2026-12-02T08": "3",
	})
	var customers int
	if err := e.st.DB().QueryRowContext(e.ctx, `SELECT count(*) FROM usage_records WHERE customer_id IS NOT NULL`).Scan(&customers); err != nil || customers != 0 {
		t.Fatalf("the Sovereign's own usage carries a customer: %d %v", customers, err)
	}
	c, _ := e.org("acme")
	if _, err := e.st.GetUsageEvent(e.ctx, store.CustomerScope(c.ID), muSource, m.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a customer reads the Sovereign's own event: %v", err)
	}
}

func TestModelUsageDB_PurgeKeepsHeldEvents(t *testing.T) {
	e := newMuEnv(t)
	e.org("acme")
	start := e.clock.get()
	e.clock.set(start.Add(-store.UsageEventRetention - time.Hour))
	old := bus.Message{ID: "01JMU0000000000000000000P1", Source: muSource, Subject: "acme", Data: modelEvent(func(m map[string]any) {
		m["occurredAt"] = e.clock.get().Add(-time.Minute).Format(time.RFC3339)
		m["measures"] = []any{map[string]any{"meter": "llm.tokens.input", "quantity": 5}}
	})}
	oldHeld := msg("01JMU0000000000000000000P2", "acme", e.clock.get().Add(-time.Minute).Format(time.RFC3339), 5, 0)
	e.book(old, oldHeld)
	e.clock.set(start)
	recent := bus.Message{ID: "01JMU0000000000000000000P3", Source: muSource, Subject: "acme", Data: modelEvent(func(m map[string]any) {
		m["occurredAt"] = "2026-12-02T08:00:00Z"
		m["measures"] = []any{map[string]any{"meter": "llm.tokens.input", "quantity": 5}}
	})}
	e.book(recent)
	n, err := e.st.PurgeUsageEvents(e.ctx)
	if err != nil || n != 1 {
		t.Fatalf("purged %d %v, want the one old booked event", n, err)
	}
	for _, id := range []string{oldHeld.ID, recent.ID} {
		e.event(id)
	}
	if _, err := e.st.GetUsageEvent(e.ctx, store.OperatorScope, muSource, old.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the old booked event is kept: %v", err)
	}
}

func TestModelUsageDB_ReadScope(t *testing.T) {
	e := newMuEnv(t)
	a, _ := e.org("acme")
	b, _ := e.org("bravo")
	m := msg("01JMU0000000000000000000Q1", "acme", "2026-12-02T08:10:00Z", 1, 0)
	other := msg("01JMU0000000000000000000Q1", "bravo", "2026-12-02T08:10:00Z", 1, 0)
	other.Source = "model-gateway/t99.omani.works/r2"
	again := msg("01JMU0000000000000000000Q1", "acme", "2026-12-02T08:10:00Z", 1, 0)
	again.Source = "model-gateway/t99.omani.works/r0"
	e.book(m, other, again)
	if _, err := e.st.GetUsageEvent(e.ctx, store.OperatorScope, "", m.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("an id of three sources without the source: %v", err)
	}
	if _, err := e.st.GetUsageEvent(e.ctx, store.CustomerScope(a.ID), "", m.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("an id two of acme's sources used, read by acme without the source: %v", err)
	}
	if ev, err := e.st.GetUsageEvent(e.ctx, store.CustomerScope(a.ID), muSource, m.ID); err != nil || ev.Organization != "acme" || ev.CustomerID != a.ID || ev.Source != muSource {
		t.Fatalf("acme reads %+v %v", ev, err)
	}
	// bravo's is the third by source, behind two of acme's: the scope
	// applies before the limit, so the id names its one event to bravo.
	if ev, err := e.st.GetUsageEvent(e.ctx, store.CustomerScope(b.ID), "", m.ID); err != nil || ev.Organization != "bravo" || ev.CustomerID != b.ID {
		t.Fatalf("bravo reads %+v %v", ev, err)
	}
	if _, err := e.st.GetUsageEvent(e.ctx, store.CustomerScope(b.ID), muSource, m.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bravo reads acme's event: %v", err)
	}
	if _, err := e.st.GetUsageEvent(e.ctx, store.Scope{}, muSource, m.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an empty scope reads an event: %v", err)
	}
	for _, c := range []struct {
		scope store.Scope
		want  int
	}{{store.OperatorScope, 3}, {store.CustomerScope(a.ID), 2}, {store.CustomerScope(b.ID), 1}, {store.CustomersScope([]string{a.ID, b.ID}), 3}, {store.Scope{}, 0}} {
		held, err := e.st.ListHeldUsageEvents(e.ctx, c.scope, "", 0)
		if err != nil || len(held) != c.want {
			t.Fatalf("scope %+v lists %d held events (%v), want %d", c.scope, len(held), err, c.want)
		}
	}
}
