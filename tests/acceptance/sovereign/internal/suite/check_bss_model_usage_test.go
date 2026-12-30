package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

const (
	muEventID = "01JEVENT00000000000000000A"
	muSource  = "model-gateway/t99.omani.works/region-a"
)

var muAt = time.Date(2026, 12, 2, 9, 41, 7, 0, time.UTC)

// usageWorld is the run's metered call as the meter saw it and the engine
// that booked it.
type usageWorld struct {
	mu        sync.Mutex
	call      string // the meter's entry, JSON
	callErr   error
	emails    string // OPERATOR_EMAILS of deploy/chargeback
	scopes    string
	stored    engine.UsageEvent
	missing   int // GETs of the event that answer 404 first
	never     bool
	failEvent bool // the event read answers 500
	book      *string
	items     string // the items of the book, as the engine answers them
	rows      string // the customer's usage rows of the hour, by resource
	stops     int
}

func newUsageWorld() *usageWorld {
	hour := muAt.Truncate(time.Hour)
	line := func(meter string, q int64, sku, booked string) engine.UsageLine {
		return engine.UsageLine{Meter: meter, Quantity: q, State: "booked", SKU: sku, Booked: json.Number(booked), Unit: "1k-token", Hour: &hour}
	}
	unpriced := []string{"llm.conformance-echo.output"}
	book := "book-1"
	return &usageWorld{
		call: `{"requestId":"req-1","organization":"conformance","alias":"conformance-echo","published":true,"event":{"id":"` + muEventID +
			`","source":"` + muSource + `","subject":"conformance","data":{"organization":"conformance","resource":{"id":"conformance-echo"},"occurredAt":"2026-12-02T09:41:07Z",` +
			`"measures":[{"meter":"llm.tokens.input","quantity":1500},{"meter":"llm.tokens.output","quantity":20},{"meter":"llm.requests","quantity":1}]}}}`,
		emails: "owner@sov.test,other@sov.test",
		scopes: `"sovereign"`,
		stored: engine.UsageEvent{Source: muSource, ID: muEventID, Organization: "conformance", Model: "conformance-echo", OccurredAt: &muAt,
			State: "partly-held", Reason: "unknown-meter", ReasonText: "The engine has no SKU for this meter yet; a newer mapping books it.",
			SourceID: "src-1", CustomerID: "cust-1", Unpriced: &unpriced,
			Lines: []engine.UsageLine{
				line("llm.tokens.input", 1500, "llm.conformance-echo.input", "1.500"),
				line("llm.tokens.output", 20, "llm.conformance-echo.output", "0.020"),
				{Meter: "llm.requests", Quantity: 1, State: "held", Reason: "unknown-meter"},
			}},
		book:  &book,
		items: `[{"sku":"llm.conformance-echo.input","unit":"1k-token","unit_price":0.002}]`,
		// Other calls of the hour add to the rows.
		rows: `[{"key":"model:conformance-echo","sku":"llm.conformance-echo.input","unit":"1k-token","quantity":3.000000},` +
			`{"key":"model:conformance-echo","sku":"llm.conformance-echo.output","unit":"1k-token","quantity":0.020000},` +
			`{"key":"model:other","sku":"llm.other.input","unit":"1k-token","quantity":9}]`,
	}
}

func (w *usageWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	hour := muAt.Truncate(time.Hour)
	q := r.URL.Query()
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/me":
		_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s]}`, w.scopes)
	case "GET /api/v1/usage-events/" + muEventID:
		switch {
		case q.Get("source") != muSource:
			rw.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(rw, `{"error":"name the source"}`)
		case w.failEvent:
			rw.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(rw, `{"error":"the database is gone"}`)
		case w.never || w.missing > 0:
			w.missing--
			rw.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rw, `{"error":"not found"}`)
		default:
			_ = json.NewEncoder(rw).Encode(w.stored)
		}
	case "GET /api/v1/sources/src-1":
		b, _ := json.Marshal(w.book)
		_, _ = fmt.Fprintf(rw, `{"id":"src-1","kind":"openova-org","price_book_id":%s,"collecting":true}`, b)
	case "GET /api/v1/pricebooks/book-1":
		_, _ = fmt.Fprintf(rw, `{"id":"book-1","name":"models","annual_divisor":8760,"items":%s}`, w.items)
	case "GET /api/v1/customers/cust-1/usage":
		if q.Get("from") != hour.Format(time.RFC3339) || q.Get("to") != hour.Add(time.Hour).Format(time.RFC3339) || q.Get("group_by") != "resource" {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(rw, `{"error":"want the hour of the call by resource, got %s"}`, r.URL.RawQuery)
			return
		}
		_, _ = fmt.Fprintf(rw, `{"group_by":"resource","rows":%s}`, w.rows)
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

func (w *usageWorld) run(t *testing.T) CheckResult {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if line := strings.Join(args, " "); strings.Contains(line, "-n chargeback get deploy chargeback") && strings.Contains(line, "OPERATOR_EMAILS") {
			return []byte(w.emails), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() { w.stops++ }, nil
	}
	event := func(_ context.Context, cc *CheckContext) (modelcontract.Entry, error) {
		var e modelcontract.Entry
		if cc == nil || len(cc.Regions) != 1 {
			return e, errors.New("the event of another run")
		}
		if w.callErr != nil {
			return e, w.callErr
		}
		return e, json.Unmarshal([]byte(w.call), &e)
	}
	c := modelUsageCheck{kubectl: kubectl, forward: forward, event: event, http: http.DefaultClient, wait: 300 * time.Millisecond, every: 10 * time.Millisecond}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(modelUsageID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0]
}

func TestModelUsageCheck(t *testing.T) {
	other := muAt.Add(time.Hour)
	for _, c := range []struct {
		name  string
		mut   func(w *usageWorld)
		want  string // "" is PASS
		stops int    // the forward was stopped this many times
	}{
		{"the event is booked, rated and in the ledger", func(*usageWorld) {}, "", 1},
		{"the engine stores the event after a while", func(w *usageWorld) { w.missing = 3 }, "", 1},
		{"the meter's call failed", func(w *usageWorld) { w.callErr = errors.New("the gateway answered 502") }, "the gateway answered 502", 0},
		{"the meter did not publish", func(w *usageWorld) { w.call = strings.Replace(w.call, `"published":true`, `"published":false`, 1) }, "published false", 0},
		{"the entry has no event id", func(w *usageWorld) { w.call = strings.Replace(w.call, muEventID, "", 1) }, `event id ""`, 0},
		{"the entry has no source", func(w *usageWorld) { w.call = strings.Replace(w.call, muSource, "", 1) }, `source ""`, 0},
		{"the entry has no measure", func(w *usageWorld) {
			w.call = w.call[:strings.Index(w.call, `"measures"`)] + `"measures":[]}}}`
		}, "0 measures", 0},
		{"the entry has no time", func(w *usageWorld) { w.call = strings.Replace(w.call, `"occurredAt":"2026-12-02T09:41:07Z",`, "", 1) }, "want a published event", 0},
		{"no OPERATOR_EMAILS", func(w *usageWorld) { w.emails = "" }, "names no sovereign-admin", 0},
		{"the address is no sovereign-admin", func(w *usageWorld) { w.scopes = `"customer:c1"` }, "scopes [customer:c1]; want sovereign", 1},
		{"the engine never stores the event", func(w *usageWorld) { w.never = true }, "has not stored event " + muEventID, 1},
		{"the event read fails", func(w *usageWorld) { w.failEvent = true }, "answered 500", 1},
		{"the event of another Organization", func(w *usageWorld) { w.stored.Organization = "someone-else" }, `Organization "someone-else"`, 1},
		{"the event of another model", func(w *usageWorld) { w.stored.Model = "agent-default" }, `model "agent-default"`, 1},
		{"the event of another id", func(w *usageWorld) { w.stored.ID = "01JOTHER" }, "for event " + muEventID, 1},
		{"the event at another time", func(w *usageWorld) { w.stored.OccurredAt = &other }, "the call was at", 1},
		{"the event stored with no time", func(w *usageWorld) { w.stored.OccurredAt = nil }, "the call was at", 1},
		{"a measure dropped", func(w *usageWorld) { w.stored.Lines = w.stored.Lines[:2] }, "a measure was dropped", 1},
		{"a quantity changed", func(w *usageWorld) { w.stored.Lines[1].Quantity = 21 }, "the event carries llm.tokens.output 20", 1},
		{"measures out of order", func(w *usageWorld) {
			w.stored.Lines[0], w.stored.Lines[1] = w.stored.Lines[1], w.stored.Lines[0]
		}, "measure 1", 1},
		{"a token measure held", func(w *usageWorld) {
			w.stored.Lines[0] = engine.UsageLine{Meter: "llm.tokens.input", Quantity: 1500, State: "held", Reason: "unknown-meter"}
		}, "holds measure llm.tokens.input 1500 (unknown-meter): The engine has no SKU", 1},
		{"the whole event held", func(w *usageWorld) {
			w.stored.State, w.stored.Reason, w.stored.ReasonText = "held", "unknown-organization", "The engine knows no Organization of this name yet; the Organization sync books it."
			for i := range w.stored.Lines {
				w.stored.Lines[i] = engine.UsageLine{Meter: w.stored.Lines[i].Meter, Quantity: w.stored.Lines[i].Quantity, State: "held"}
			}
		}, "(unknown-organization): The engine knows no Organization of this name yet", 1},
		{"a held part with no sentence", func(w *usageWorld) { w.stored.ReasonText = "" }, "gives no sentence of why", 1},
		{"a held line with no reason", func(w *usageWorld) { w.stored.Lines[2].Reason = "" }, "llm.requests is held with no reason", 1},
		{"a line of no state", func(w *usageWorld) { w.stored.Lines[2].State = "zero" }, `has state "zero"`, 1},
		{"a token measure on another SKU", func(w *usageWorld) { w.stored.Lines[1].SKU = "llm.conformance-echo.input" }, "want llm.conformance-echo.output in 1k-token", 1},
		{"a token measure in another unit", func(w *usageWorld) { w.stored.Lines[0].Unit = "token" }, `in unit "token"`, 1},
		{"a token measure booked in tokens", func(w *usageWorld) { w.stored.Lines[0].Booked = "1500" }, "want 1.500", 1},
		{"a token measure booked at zero", func(w *usageWorld) { w.stored.Lines[1].Booked = "0" }, "want 0.020", 1},
		{"a token measure booked with no quantity", func(w *usageWorld) { w.stored.Lines[1].Booked = "" }, "want 0.020", 1},
		{"a token measure in another hour", func(w *usageWorld) {
			h := muAt.Truncate(time.Hour).Add(-time.Hour)
			w.stored.Lines[0].Hour = &h
		}, "booked in the hour", 1},
		{"a token measure in no hour", func(w *usageWorld) { w.stored.Lines[0].Hour = nil }, "booked in the hour", 1},
		{"a measure of 0 is booked and has no ledger row", func(w *usageWorld) {
			w.call = strings.Replace(w.call, `{"meter":"llm.requests"`, `{"meter":"llm.tokens.cache_read","quantity":0},{"meter":"llm.requests"`, 1)
			h := muAt.Truncate(time.Hour)
			zero := engine.UsageLine{Meter: "llm.tokens.cache_read", State: "booked", SKU: "llm.conformance-echo.cached", Booked: "0", Unit: "1k-token", Hour: &h}
			w.stored.Lines = append(w.stored.Lines[:2], zero, w.stored.Lines[2])
			w.stored.Unpriced = &[]string{"llm.conformance-echo.output", "llm.conformance-echo.cached"}
		}, "", 1},
		{"no customer", func(w *usageWorld) { w.stored.CustomerID = "" }, "with no customer", 1},
		{"the ledger has no row of a booked SKU", func(w *usageWorld) {
			w.rows = `[{"key":"model:conformance-echo","sku":"llm.conformance-echo.input","unit":"1k-token","quantity":3}]`
		}, "holds no row of llm.conformance-echo.output on model:conformance-echo", 1},
		{"the ledger books it on another resource", func(w *usageWorld) {
			w.rows = strings.ReplaceAll(w.rows, `"key":"model:conformance-echo"`, `"key":"conformance-echo"`)
		}, "holds no row of llm.conformance-echo.input", 1},
		{"the ledger holds less than booked", func(w *usageWorld) {
			w.rows = strings.Replace(w.rows, `"quantity":0.020000`, `"quantity":0.019`, 1)
		}, "less than the 0.020 booked", 1},
		{"the event carries no unpriced list", func(w *usageWorld) { w.stored.Unpriced = nil }, "carries no list unpriced_skus", 1},
		{"an unpriced SKU reads as priced", func(w *usageWorld) { w.stored.Unpriced = &[]string{} }, "the book of its source leaves [llm.conformance-echo.output] unpriced", 1},
		{"a priced SKU reads as unpriced", func(w *usageWorld) {
			w.items = `[{"sku":"llm.conformance-echo.input","unit_price":0.002},{"sku":"llm.conformance-echo.output","unit_price":0.008}]`
		}, "leaves [] unpriced", 1},
		{"no book: every booked SKU is unpriced", func(w *usageWorld) {
			w.book = nil
			w.stored.Unpriced = &[]string{"llm.conformance-echo.output", "llm.conformance-echo.input"}
		}, "", 1},
		{"no book, and a booked SKU reads as priced", func(w *usageWorld) { w.book = nil }, "leaves [llm.conformance-echo.input llm.conformance-echo.output] unpriced", 1},
	} {
		w := newUsageWorld()
		c.mut(w)
		got := w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if w.stops != c.stops {
			t.Errorf("%s: the forward was stopped %d times; want %d", c.name, w.stops, c.stops)
		}
	}
}
