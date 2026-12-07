package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check AIP-G09, A usage record lands with its Organization (AIP-285,
// docs/adr/0030-model-plane.md). The run's metered call (ModelUsageProbe on
// conformance-echo) is made with an agent token of Organization conformance
// and names Organization someone-else in a header. The check follows the
// call's usage event into the billing engine, which it reads as check BSS-G09
// does (engine.Client.UsageEvent), through a port forward to
// chargeback/chargeback in the first region, as the first address of the
// engine's OPERATOR_EMAILS (X-Forwarded-Email):
//  1. the meter published the call's event for the token's Organization, with
//     an id, a source, a time and its measures;
//  2. GET /api/v1/me names the caller with the scope sovereign;
//  3. read by its id alone, GET /api/v1/usage-events/{id} answers ONE event
//     within modelUsageWait (an id that two sources booked answers 409), of
//     the meter's source, for the call's Organization, model and time, with
//     each measure once at its quantity and each token measure booked in the
//     hour of the call (the judge of BSS-G09, modelUsageBooked);
//  4. the event is booked under a customer, and GET /api/v1/customers/{id}
//     answers that customer with org_slug equal to the Organization: it is the
//     Organization's customer, not one that only shares a name;
//  5. GET /api/v1/customers/{customer}/usage for the call's hour, by resource,
//     holds each booked SKU on model:<alias> at no less than the booked
//     quantity (modelUsageLedger of BSS-G09).
//
// The ledger sums every call of an hour, so step 5 shows that the quantities
// are under the customer, not that they are there only once: "once" is shown
// at the event, which is stored once over every source with one line per
// measure; the engine adds an event's quantities to the ledger in the
// transaction that first stores it, and never again.
//
// The check creates nothing: the call is real usage of Organization
// conformance. The forward is stopped by a deferred call registered before it
// opens, so also when a later step fails.
const aipG09ID = "AIP-G09"

// aipG09Check has the fields of check BSS-G09, which reads the same call.
type aipG09Check modelUsageCheck

func init() {
	RegisterCheck(aipG09Check{kubectl: kube.Region.Run, forward: portForward, event: modelUsageEvent,
		http: &http.Client{Timeout: 30 * time.Second}, wait: modelUsageWait, every: 2 * time.Second})
}

func (aipG09Check) ID() string { return aipG09ID }

// aipG09Customer is what the check reads of the event's customer.
type aipG09Customer struct {
	ID      string  `json:"id"`
	Slug    string  `json:"slug"`
	OrgSlug *string `json:"org_slug"`
}

func (c aipG09Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var call modelcontract.Entry
	if !checkStep(rec, aipG09ID, 1, "the meter published the event of the run's metered call for the token's Organization "+aipG07Org, func(ev Evidence) error {
		var err error
		if call, err = c.event(ctx, cc); err != nil {
			return err
		}
		e := call.Event
		ev["request_id"], ev["organization"], ev["event_organization"], ev["alias"] = call.RequestID, call.Organization, e.Data.Organization, call.Alias
		ev["event_id"], ev["event_source"], ev["measures"] = e.ID, e.Source, e.Data.Measures
		switch {
		case !call.Published || e.ID == "" || e.Source == "" || len(e.Data.Measures) == 0 || e.Data.OccurredAt.IsZero():
			return fmt.Errorf("the meter's entry of request %s has published %v, event id %q, source %q, %d measures and time %v; want a published event with all four",
				call.RequestID, call.Published, e.ID, e.Source, len(e.Data.Measures), e.Data.OccurredAt)
		case call.Organization != aipG07Org || e.Data.Organization != aipG07Org:
			return fmt.Errorf("the meter's entry of request %s names Organization %q and its event %q; the token's Organization is %s",
				call.RequestID, call.Organization, e.Data.Organization, aipG07Org)
		}
		return nil
	}) {
		return nil
	}
	var eng *engine.Client
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, aipG09ID, 2, "the engine is reached as a sovereign-admin", func(ev Evidence) error {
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
	if !checkStep(rec, aipG09ID, 3, "the engine stored the event once, for the call's Organization, with each measure once at its quantity", func(ev Evidence) error {
		var err error
		stored, err = modelUsageCheck(c).stored(ctx, eng, call.Event.ID, "")
		ev["organization"], ev["source"], ev["state"], ev["reason"], ev["lines"] = stored.Organization, stored.Source, stored.State, stored.Reason, stored.Lines
		var se *engine.StatusError
		if errors.As(err, &se) && se.Status == http.StatusConflict {
			return fmt.Errorf("the engine stored event %s under more than one source, so its usage is booked more than once: %v", call.Event.ID, err)
		}
		if err != nil {
			return err
		}
		return modelUsageBooked(call, stored)
	}) {
		return nil
	}
	if !checkStep(rec, aipG09ID, 4, "the event is booked under the customer of the Organization "+aipG07Org, func(ev Evidence) error {
		ev["customer"], ev["source_id"] = stored.CustomerID, stored.SourceID
		if stored.CustomerID == "" {
			return fmt.Errorf("the engine booked the event of Organization %s on source %q with no customer", stored.Organization, stored.SourceID)
		}
		var cust aipG09Customer
		if err := eng.Do(ctx, http.MethodGet, "/api/v1/customers/"+url.PathEscape(stored.CustomerID), nil, &cust); err != nil {
			return err
		}
		ev["customer_slug"], ev["customer_org_slug"] = cust.Slug, cust.OrgSlug
		return aipG09Owner(stored, cust)
	}) {
		return nil
	}
	checkStep(rec, aipG09ID, 5, "the customer's ledger holds each booked quantity on the model's resource", func(ev Evidence) error {
		hour := call.Event.Data.OccurredAt.UTC().Truncate(time.Hour)
		rows, err := eng.CustomerUsage(ctx, stored.CustomerID, hour, hour.Add(time.Hour))
		ev["hour"], ev["rows"] = hour, rows
		if err != nil {
			return err
		}
		return modelUsageLedger(call.Alias, stored, rows)
	})
	return nil
}

// aipG09Owner judges that cust, the customer the engine answered for the
// event's customer id, is the customer of the event's Organization.
func aipG09Owner(e engine.UsageEvent, cust aipG09Customer) error {
	switch {
	case cust.ID != e.CustomerID:
		return fmt.Errorf("GET /api/v1/customers/%s answered customer %q", e.CustomerID, cust.ID)
	case cust.OrgSlug == nil:
		return fmt.Errorf("the event of Organization %s is booked under customer %s (slug %q), which belongs to no Organization", e.Organization, cust.ID, cust.Slug)
	case *cust.OrgSlug != e.Organization:
		return fmt.Errorf("the event of Organization %s is booked under customer %s of Organization %q", e.Organization, cust.ID, *cust.OrgSlug)
	}
	return nil
}
