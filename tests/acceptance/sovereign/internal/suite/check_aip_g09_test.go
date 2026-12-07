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
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// orgWorld is the world of check BSS-G09 (usageWorld) with what check AIP-G09
// reads besides: the event by its id alone, and the event's customer.
type orgWorld struct {
	*usageWorld
	twoSources bool   // a second source stored an event with the same id
	customer   string // GET /api/v1/customers/cust-1, JSON
}

func newOrgWorld() *orgWorld {
	return &orgWorld{usageWorld: newUsageWorld(),
		customer: `{"id":"cust-1","slug":"conformance","name":"Conformance","kind":"organization","org_slug":"conformance","status":"active"}`}
}

// engine answers as the billing engine does: GET /api/v1/usage-events/{id}
// without a source answers 409 when two sources stored the id, and with the
// source the one event of that source.
func (o *orgWorld) engine(rw http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.Path
	if route != "GET /api/v1/usage-events/"+muEventID && route != "GET /api/v1/customers/cust-1" {
		o.usageWorld.engine(rw, r)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if route == "GET /api/v1/customers/cust-1" {
		_, _ = io.WriteString(rw, o.customer)
		return
	}
	source := r.URL.Query().Get("source")
	switch {
	case source != "" && source != muSource:
		rw.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(rw, `{"error":"not found"}`)
	case source == "" && o.twoSources:
		rw.WriteHeader(http.StatusConflict)
		_, _ = fmt.Fprintf(rw, `{"error":"conflict: the id %q is used by more than one source; name the source"}`, muEventID)
	case o.failEvent:
		rw.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(rw, `{"error":"the database is gone"}`)
	case o.never || o.missing > 0:
		o.missing--
		rw.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(rw, `{"error":"not found"}`)
	default:
		_ = json.NewEncoder(rw).Encode(o.stored)
	}
}

func (o *orgWorld) run(t *testing.T) CheckResult {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(o.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if line := strings.Join(args, " "); strings.Contains(line, "-n chargeback get deploy chargeback") && strings.Contains(line, "OPERATOR_EMAILS") {
			return []byte(o.emails), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() { o.stops++ }, nil
	}
	event := func(_ context.Context, cc *CheckContext) (modelcontract.Entry, error) {
		var e modelcontract.Entry
		if cc == nil || len(cc.Regions) != 1 {
			return e, errors.New("the event of another run")
		}
		if o.callErr != nil {
			return e, o.callErr
		}
		return e, json.Unmarshal([]byte(o.call), &e)
	}
	c := aipG09Check{kubectl: kubectl, forward: forward, event: event, http: http.DefaultClient, wait: 300 * time.Millisecond, every: 10 * time.Millisecond}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(aipG09ID, StateRequired, "cloud")}}, []Check{c}, cc, true)
	return r.run.Checks[0]
}

func TestAIPG09Check(t *testing.T) {
	for _, c := range []struct {
		name  string
		mut   func(o *orgWorld)
		want  string // "" is PASS
		stops int    // the forward was stopped this many times
	}{
		{"the event lands once under the Organization's customer", func(*orgWorld) {}, "", 1},
		{"the engine stores the event after a while", func(o *orgWorld) { o.missing = 3 }, "", 1},
		{"the meter's call failed", func(o *orgWorld) { o.callErr = errors.New("the gateway answered 502") }, "the gateway answered 502", 0},
		{"the meter did not publish", func(o *orgWorld) { o.call = strings.Replace(o.call, `"published":true`, `"published":false`, 1) }, "published false", 0},
		{"the entry has no event id", func(o *orgWorld) { o.call = strings.Replace(o.call, muEventID, "", 1) }, `event id ""`, 0},
		{"the entry has no source", func(o *orgWorld) { o.call = strings.Replace(o.call, muSource, "", 1) }, `source ""`, 0},
		{"the entry has no measure", func(o *orgWorld) {
			o.call = o.call[:strings.Index(o.call, `"measures"`)] + `"measures":[]}}}`
		}, "0 measures", 0},
		{"the entry has no time", func(o *orgWorld) { o.call = strings.Replace(o.call, `"occurredAt":"2026-12-02T09:41:07Z",`, "", 1) }, "want a published event", 0},
		{"the meter's entry names the header's Organization", func(o *orgWorld) {
			o.call = strings.Replace(o.call, `"requestId":"req-1","organization":"conformance"`, `"requestId":"req-1","organization":"someone-else"`, 1)
		}, `names Organization "someone-else" and its event "conformance"; the token's Organization is conformance`, 0},
		{"the event names the header's Organization", func(o *orgWorld) {
			o.call = strings.Replace(o.call, `"data":{"organization":"conformance"`, `"data":{"organization":"someone-else"`, 1)
		}, `names Organization "conformance" and its event "someone-else"`, 0},
		{"meter and engine agree on an Organization that is not the token's", func(o *orgWorld) {
			o.call = strings.ReplaceAll(o.call, `"conformance"`, `"someone-else"`)
			o.stored.Organization = "someone-else"
			o.customer = strings.ReplaceAll(o.customer, `"conformance"`, `"someone-else"`)
		}, "the token's Organization is conformance", 0},
		{"no OPERATOR_EMAILS", func(o *orgWorld) { o.emails = "" }, "names no sovereign-admin", 0},
		{"the address is no sovereign-admin", func(o *orgWorld) { o.scopes = `"customer:c1"` }, "scopes [customer:c1]; want sovereign", 1},
		{"the engine never stores the event", func(o *orgWorld) { o.never = true }, "has not stored event " + muEventID, 1},
		{"the event read fails", func(o *orgWorld) { o.failEvent = true }, "answered 500", 1},
		{"two sources stored the event", func(o *orgWorld) { o.twoSources = true }, "stored event " + muEventID + " under more than one source", 1},
		{"the engine stored the event for another Organization", func(o *orgWorld) { o.stored.Organization = "someone-else" }, `Organization "someone-else"`, 1},
		{"the engine stored the event of another source", func(o *orgWorld) { o.stored.Source = "model-gateway/t99.omani.works/region-b" }, "of source model-gateway/t99.omani.works/region-b", 1},
		{"a measure dropped", func(o *orgWorld) { o.stored.Lines = o.stored.Lines[:2] }, "stored 2 measures of the 3", 1},
		{"a measure stored twice", func(o *orgWorld) { o.stored.Lines = append(o.stored.Lines, o.stored.Lines[0]) }, "stored 4 measures of the 3", 1},
		{"a quantity changed", func(o *orgWorld) { o.stored.Lines[0].Quantity = 3000 }, "the event carries llm.tokens.input 1500", 1},
		{"the event is held: the Organization has no source", func(o *orgWorld) {
			o.stored.State, o.stored.Reason, o.stored.SourceID, o.stored.CustomerID = "held", "unknown-organization", "", ""
			o.stored.ReasonText = "The Organization has no source in the billing engine yet, so nothing of it is booked; it is booked once the Organization is synchronised."
			for i := range o.stored.Lines {
				o.stored.Lines[i] = engine.UsageLine{Meter: o.stored.Lines[i].Meter, Quantity: o.stored.Lines[i].Quantity, State: "held", Reason: "unknown-organization"}
			}
		}, "(unknown-organization): The Organization has no source in the billing engine yet", 1},
		{"no customer", func(o *orgWorld) { o.stored.CustomerID = "" }, `on source "src-1" with no customer`, 1},
		{"the customer cannot be read", func(o *orgWorld) { o.stored.CustomerID = "cust-2" }, "GET /api/v1/customers/cust-2 answered 404", 1},
		{"the engine answers another customer", func(o *orgWorld) { o.customer = strings.Replace(o.customer, `"id":"cust-1"`, `"id":"cust-9"`, 1) }, `answered customer "cust-9"`, 1},
		{"the customer of another Organization", func(o *orgWorld) {
			o.customer = strings.Replace(o.customer, `"org_slug":"conformance"`, `"org_slug":"acme"`, 1)
		}, `booked under customer cust-1 of Organization "acme"`, 1},
		{"a customer that only shares the Organization's name", func(o *orgWorld) {
			o.customer = strings.Replace(o.customer, `,"org_slug":"conformance"`, "", 1)
		}, `customer cust-1 (slug "conformance"), which belongs to no Organization`, 1},
		{"the ledger has no row of a booked SKU", func(o *orgWorld) {
			o.rows = `[{"key":"model:conformance-echo","sku":"llm.conformance-echo.input","unit":"1k-token","quantity":3}]`
		}, "holds no row of llm.conformance-echo.output on model:conformance-echo", 1},
		{"the ledger books it on another resource", func(o *orgWorld) {
			o.rows = strings.ReplaceAll(o.rows, `"key":"model:conformance-echo"`, `"key":"conformance-echo"`)
		}, "holds no row of llm.conformance-echo.input", 1},
		{"the ledger holds less than booked", func(o *orgWorld) {
			o.rows = strings.Replace(o.rows, `"quantity":0.020000`, `"quantity":0.019`, 1)
		}, "less than the 0.020 booked", 1},
	} {
		o := newOrgWorld()
		c.mut(o)
		got := o.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if o.stops != c.stops {
			t.Errorf("%s: the forward was stopped %d times; want %d", c.name, o.stops, c.stops)
		}
	}
}

// TestAIPG09Owner is every combination of the three inputs of the owner rule:
// whether the engine answered the customer asked for, the customer's
// org_slug (none, another Organization, the event's) and its slug. Only the
// asked customer with the event's Organization as org_slug passes; the slug
// is not judged (a customer that only shares the name has no org_slug).
func TestAIPG09Owner(t *testing.T) {
	ev := engine.UsageEvent{Organization: "conformance", CustomerID: "cust-1"}
	str := func(s string) *string { return &s }
	for _, id := range []string{"cust-1", "cust-9"} {
		for _, org := range []*string{nil, str("acme"), str("conformance")} {
			for _, slug := range []string{"conformance", "acme"} {
				err := aipG09Owner(ev, aipG09Customer{ID: id, Slug: slug, OrgSlug: org})
				want := id == "cust-1" && org != nil && *org == "conformance"
				if (err == nil) != want {
					t.Errorf("customer %s, org_slug %v, slug %s: %v; want pass %v", id, org, slug, err, want)
				}
			}
		}
	}
}

func TestAIPG09CheckIsRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() != aipG09ID {
			continue
		}
		g, ok := c.(aipG09Check)
		if !ok || g.kubectl == nil || g.forward == nil || g.event == nil || g.http == nil || g.wait != modelUsageWait || g.every <= 0 {
			t.Errorf("%s is registered as %#v; want an aipG09Check wired to the cluster, the probe and the engine", aipG09ID, c)
		}
		return
	}
	t.Errorf("%s is not registered", aipG09ID)
}
