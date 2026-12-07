package suite

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check BSS-G09, Model usage is booked and rated (BSS-131). The run's
// metered call on conformance-echo (ModelUsageProbe) published one usage
// event on catalyst.usage.recorded.v1; the meter's entry gives its id,
// source, time and measures. The check reads the billing engine through a
// port forward to chargeback/chargeback in the first region, as the first
// address of the engine's OPERATOR_EMAILS (X-Forwarded-Email):
//  1. the meter published the event, with an id, a source and its measures;
//  2. GET /api/v1/me names the caller with the scope sovereign;
//  3. GET /api/v1/usage-events/{id}?source= answers the event within
//     modelUsageWait, for the call's Organization, model and time, with one
//     line per measure at its quantity (nothing dropped). Each token measure
//     is booked on llm.<alias>.<kind> in 1k-token at quantity/1000, in the
//     call's hour (late usage goes to the open hour only when the call's hour
//     is invoiced, and the run's call is minutes old); any other line is
//     booked or held with a reason, and a held part carries its sentence. A
//     held token measure fails with the engine's sentence of what clears it;
//  4. GET /api/v1/customers/{customer}/usage for that hour, by resource,
//     holds each booked SKU on model:<alias> at no less than the booked
//     quantity (other calls add to the row; a measure of 0 adds no row);
//  5. the event's unpriced_skus is exactly the booked SKUs its source's
//     price book has no item for (all of them without a book): a booked SKU
//     is rated or shown as unpriced, never as zero.
//
// The check creates nothing: the call is real usage of Organization
// conformance. The forward is stopped by a deferred call registered before
// it opens, so also when a later step fails.
const modelUsageID = "BSS-G09"

// modelUsageWait is the longest wait for the engine to store the event: it
// fetches from the stream every second.
const modelUsageWait = 2 * time.Minute

// modelUsageKinds maps a token measure of the meter to the SKU kind the
// engine books it on, llm.<alias>.<kind>.
var modelUsageKinds = map[string]string{
	"llm.tokens.input":       "input",
	"llm.tokens.cache_read":  "cached",
	"llm.tokens.cache_write": "cache_write",
	"llm.tokens.output":      "output",
}

type modelUsageCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	// event is the meter's entry of the run's metered call.
	event func(ctx context.Context, cc *CheckContext) (modelcontract.Entry, error)
	http  *http.Client
	wait  time.Duration
	every time.Duration
}

func init() {
	RegisterCheck(modelUsageCheck{kubectl: kube.Region.Run, forward: portForward, event: modelUsageEvent,
		http: &http.Client{Timeout: 30 * time.Second}, wait: modelUsageWait, every: 2 * time.Second})
}

func (modelUsageCheck) ID() string { return modelUsageID }

// modelUsageEvent is the meter's entry of the call ModelUsageProbe made in
// the run cc.
func modelUsageEvent(ctx context.Context, cc *CheckContext) (modelcontract.Entry, error) {
	if _, _, _, err := ModelUsageProbe(withModelRun(ctx, cc)); err != nil {
		return modelcontract.Entry{}, err
	}
	modelProbeMu.Lock()
	defer modelProbeMu.Unlock()
	return modelProbes[cc].entry, nil
}

func (c modelUsageCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var call modelcontract.Entry
	if !checkStep(rec, modelUsageID, 1, "the meter published the usage event of the run's metered call", func(ev Evidence) error {
		var err error
		call, err = c.event(ctx, cc)
		if err != nil {
			return err
		}
		e := call.Event
		ev["request_id"], ev["organization"], ev["alias"] = call.RequestID, call.Organization, call.Alias
		ev["event_id"], ev["event_source"], ev["measures"] = e.ID, e.Source, e.Data.Measures
		if !call.Published || e.ID == "" || e.Source == "" || len(e.Data.Measures) == 0 || e.Data.OccurredAt.IsZero() {
			return fmt.Errorf("the meter's entry of request %s has published %v, event id %q, source %q, %d measures and time %v; want a published event with all four",
				call.RequestID, call.Published, e.ID, e.Source, len(e.Data.Measures), e.Data.OccurredAt)
		}
		return nil
	}) {
		return nil
	}
	var eng *engine.Client
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, modelUsageID, 2, "the engine is reached as a sovereign-admin", func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "-n", "chargeback", "get", "deploy", "chargeback", "-o", `jsonpath={.spec.template.spec.containers[0].env[?(@.name=="OPERATOR_EMAILS")].value}`)
		email := strings.TrimSpace(strings.Split(string(out), ",")[0])
		if err != nil || email == "" {
			return fmt.Errorf("OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin (%v)", err)
		}
		addr, end, err := c.forward(ctx, region, "chargeback", "chargeback", 8080)
		if err != nil {
			return err
		}
		stop, eng = end, &engine.Client{Base: "http://" + addr, Email: email, HTTP: c.http}
		me, err := eng.Me(ctx)
		if err != nil {
			return err
		}
		if ev["scopes"] = me.Scopes; !slices.Contains(me.Scopes, "sovereign") {
			return fmt.Errorf("GET /api/v1/me as %s: scopes %v; want sovereign", email, me.Scopes)
		}
		return nil
	}) {
		return nil
	}
	var stored engine.UsageEvent
	if !checkStep(rec, modelUsageID, 3, "the engine stored the event once and booked each token measure in the hour of the call", func(ev Evidence) error {
		var err error
		stored, err = c.stored(ctx, eng, call.Event.ID, call.Event.Source)
		ev["state"], ev["reason"], ev["reason_text"], ev["lines"] = stored.State, stored.Reason, stored.ReasonText, stored.Lines
		if err != nil {
			return err
		}
		return modelUsageBooked(call, stored)
	}) {
		return nil
	}
	if !checkStep(rec, modelUsageID, 4, "the ledger holds each booked quantity on the model's resource", func(ev Evidence) error {
		if stored.CustomerID == "" {
			return fmt.Errorf("the event is booked on source %q with no customer: the ledger of a customer cannot hold it", stored.SourceID)
		}
		hour := call.Event.Data.OccurredAt.UTC().Truncate(time.Hour)
		rows, err := eng.CustomerUsage(ctx, stored.CustomerID, hour, hour.Add(time.Hour))
		ev["customer"], ev["hour"], ev["rows"] = stored.CustomerID, hour, rows
		if err != nil {
			return err
		}
		return modelUsageLedger(call.Alias, stored, rows)
	}) {
		return nil
	}
	checkStep(rec, modelUsageID, 5, "each booked SKU is priced by the source's book or listed as unpriced, never as zero", func(ev Evidence) error {
		src, err := eng.Source(ctx, stored.SourceID)
		if err != nil {
			return err
		}
		var priced []string
		if src.PriceBookID != nil && *src.PriceBookID != "" {
			if priced, err = eng.PricedSKUs(ctx, *src.PriceBookID); err != nil {
				return err
			}
			ev["price_book"] = *src.PriceBookID
		}
		ev["unpriced"] = stored.Unpriced
		return modelUsageRated(stored, priced)
	})
	return nil
}

// stored waits until the engine answers the event, at most c.wait.
func (c modelUsageCheck) stored(ctx context.Context, eng *engine.Client, id, source string) (engine.UsageEvent, error) {
	var got engine.UsageEvent
	_, err := poll(ctx, c.wait, c.every, func() (bool, string, error) {
		e, err := eng.UsageEvent(ctx, id, source)
		var se *engine.StatusError
		switch {
		case errors.As(err, &se) && se.Status == http.StatusNotFound:
			return false, fmt.Sprintf("the engine has not stored event %s of source %s: it is not reading the stream, or it dropped the event", id, source), nil
		case err != nil:
			return false, "", err
		}
		got = e
		return true, "", nil
	})
	return got, err
}

// modelUsageBooked judges the stored event against the meter's: the same
// call, every measure kept, each token measure booked in the hour of the
// call, every other measure booked or held with its reason.
func modelUsageBooked(call modelcontract.Entry, e engine.UsageEvent) error {
	d := call.Event.Data
	at := d.OccurredAt.UTC()
	switch {
	case e.ID != call.Event.ID || e.Source != call.Event.Source:
		return fmt.Errorf("the engine answered event %s of source %s for event %s of source %s", e.ID, e.Source, call.Event.ID, call.Event.Source)
	case e.Organization != d.Organization || e.Model != call.Alias:
		return fmt.Errorf("the engine stored the event for Organization %q and model %q; the call was of Organization %q and model %q", e.Organization, e.Model, d.Organization, call.Alias)
	case e.OccurredAt == nil || !e.OccurredAt.Equal(at):
		return fmt.Errorf("the engine stored the event at %v; the call was at %v", e.OccurredAt, at)
	case len(e.Lines) != len(d.Measures):
		return fmt.Errorf("the engine stored %d measures of the %d the event carries: a measure was dropped", len(e.Lines), len(d.Measures))
	}
	if e.State != "booked" && e.ReasonText == "" {
		return fmt.Errorf("the engine holds a part of the event (state %s, reason %q) and gives no sentence of why", e.State, e.Reason)
	}
	for i, m := range d.Measures {
		l := e.Lines[i]
		if l.Meter != m.Meter || l.Quantity != m.Quantity {
			return fmt.Errorf("measure %d: the engine stored %s %d; the event carries %s %d", i+1, l.Meter, l.Quantity, m.Meter, m.Quantity)
		}
		kind, token := modelUsageKinds[m.Meter]
		if !token {
			if l.State == "held" && l.Reason == "" {
				return fmt.Errorf("measure %s is held with no reason", m.Meter)
			}
			if l.State != "held" && l.State != "booked" {
				return fmt.Errorf("measure %s has state %q; want booked or held", m.Meter, l.State)
			}
			continue
		}
		if l.State != "booked" {
			return fmt.Errorf("the engine holds measure %s %d (%s): %s", m.Meter, m.Quantity, nonEmpty(l.Reason, e.Reason), nonEmpty(e.ReasonText, "no sentence"))
		}
		sku := "llm." + call.Alias + "." + kind
		want := new(big.Rat).SetFrac64(m.Quantity, 1000)
		got, ok := new(big.Rat).SetString(l.Booked.String())
		switch {
		case l.SKU != sku || l.Unit != "1k-token":
			return fmt.Errorf("measure %s is booked on SKU %q in unit %q; want %s in 1k-token", m.Meter, l.SKU, l.Unit, sku)
		case !ok || got.Cmp(want) != 0:
			return fmt.Errorf("measure %s %d is booked as %q thousand tokens; want %s", m.Meter, m.Quantity, l.Booked, want.FloatString(3))
		case l.Hour == nil || !l.Hour.Equal(at.Truncate(time.Hour)):
			return fmt.Errorf("measure %s is booked in the hour %v; the call was at %v", m.Meter, l.Hour, at)
		}
	}
	return nil
}

// modelUsageLedger finds each booked line of e in the customer's usage rows
// of its hour, on the model's resource, at no less than its quantity.
func modelUsageLedger(alias string, e engine.UsageEvent, rows []engine.UsageRow) error {
	resource := "model:" + alias
	for _, l := range e.Lines {
		if l.State != "booked" || l.SKU == "" {
			continue
		}
		booked, _ := new(big.Rat).SetString(l.Booked.String())
		if booked != nil && booked.Sign() == 0 {
			continue // a measure of 0 is booked and adds no row
		}
		found := false
		for _, r := range rows {
			if r.Key != resource || r.SKU != l.SKU {
				continue
			}
			found = true
			q, ok := new(big.Rat).SetString(r.Quantity.String())
			if !ok || booked == nil || q.Cmp(booked) < 0 {
				return fmt.Errorf("the ledger holds %s of %s on %s in the hour, less than the %s booked for the event", r.Quantity, l.SKU, resource, l.Booked)
			}
		}
		if !found {
			return fmt.Errorf("the ledger of customer %s holds no row of %s on %s in the hour of the event", e.CustomerID, l.SKU, resource)
		}
	}
	return nil
}

// modelUsageRated compares the event's unpriced list with the booked SKUs
// that are not among skus, the SKUs the source's book has an item for.
func modelUsageRated(e engine.UsageEvent, skus []string) error {
	priced := map[string]bool{}
	for _, sku := range skus {
		priced[sku] = true
	}
	want := []string{}
	for _, l := range e.Lines {
		if l.State == "booked" && l.SKU != "" && !priced[l.SKU] {
			want = append(want, l.SKU)
		}
	}
	if e.Unpriced == nil {
		return errors.New("the event carries no list unpriced_skus: the engine does not say which booked SKUs its book leaves unpriced")
	}
	got := slices.Sorted(slices.Values(*e.Unpriced))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("the event lists %v as unpriced; the book of its source leaves %v unpriced", got, want)
	}
	return nil
}
