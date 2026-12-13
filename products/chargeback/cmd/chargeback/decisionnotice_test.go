package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/notify"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// fakeSender records the requests and answers per recipient.
type fakeSender struct {
	reqs []notify.Request
	res  map[string]notify.Result
	errs map[string]error
}

func (f *fakeSender) Send(_ context.Context, req notify.Request) (notify.Result, error) {
	f.reqs = append(f.reqs, req)
	return f.res[req.To], f.errs[req.To]
}

var lateSuspend = store.Decision{ID: "dec-1", CustomerID: "cust-1", OrgSlug: "sohar", Sequence: 1765620000000,
	Decision: store.DecisionSuspend, CreatedAt: time.Date(2026, 12, 13, 9, 40, 0, 0, time.FixedZone("GST", 4*3600))}

// The notice of a decision not applied goes to every operator as the event
// entitlement.decision_not_applied, scoped to no customer, with what the
// template renders.
func TestDecisionNoticeTellsEveryOperator(t *testing.T) {
	s := &fakeSender{res: map[string]notify.Result{"a@ops.example": {Sent: true}, "b@ops.example": {Suppressed: true}}}
	if err := decisionNotice(s, []string{"a@ops.example", "b@ops.example"})(context.Background(), lateSuspend, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(s.reqs) != 2 || s.reqs[0].To != "a@ops.example" || s.reqs[1].To != "b@ops.example" {
		t.Fatalf("requests = %+v, want one per operator", s.reqs)
	}
	req := s.reqs[0]
	if req.Event != notify.EventDecisionNotApplied || req.CustomerID != nil {
		t.Fatalf("event %q customer %v, want %q with no customer", req.Event, req.CustomerID, notify.EventDecisionNotApplied)
	}
	want := map[string]any{"organization": "sohar", "decision": "suspend", "decision_id": "dec-1",
		"sequence": int64(1765620000000), "created": "2026-12-13T05:40:00Z", "minutes": 15}
	for k, v := range want {
		if req.Payload[k] != v {
			t.Fatalf("payload[%s] = %#v, want %#v", k, req.Payload[k], v)
		}
	}
	if _, err := notify.Render(notify.EventDecisionNotApplied, notify.DefaultLocale, req.Payload); err != nil {
		t.Fatalf("the payload does not render: %v", err)
	}
}

// One operator reached is enough; none reached is an error, so the sweep
// gives the claim back and tries again.
func TestDecisionNoticeFailsWhenNobodyIsTold(t *testing.T) {
	down := errors.New("smtp down")
	partly := &fakeSender{res: map[string]notify.Result{"b@ops.example": {Sent: true}}, errs: map[string]error{"a@ops.example": down}}
	if err := decisionNotice(partly, []string{"a@ops.example", "b@ops.example"})(context.Background(), lateSuspend, 15*time.Minute); err != nil {
		t.Fatalf("one operator reached: %v, want nil", err)
	}
	none := &fakeSender{errs: map[string]error{"a@ops.example": down}}
	if err := decisionNotice(none, []string{"a@ops.example"})(context.Background(), lateSuspend, 15*time.Minute); !errors.Is(err, down) {
		t.Fatalf("nobody reached: %v, want the send error", err)
	}
	unsent := &fakeSender{}
	if err := decisionNotice(unsent, []string{"a@ops.example"})(context.Background(), lateSuspend, 15*time.Minute); err == nil {
		t.Fatal("a send that neither sent nor suppressed must be an error")
	}
	// No address at all tells nobody either: an error, so the claim is
	// released and the decision is not counted as sent.
	quiet := &fakeSender{}
	if err := decisionNotice(quiet, nil)(context.Background(), lateSuspend, 15*time.Minute); err == nil || len(quiet.reqs) != 0 {
		t.Fatalf("no operators: err %v, %d sends; want an error and none", err, len(quiet.reqs))
	}
}

// The adapter's Organization sync keeps the decision outcomes in the store
// and tells the operators through the notice above.
func TestDecisionNoticeWiredIntoTheOrgSync(t *testing.T) {
	st := &store.Store{}
	s := &fakeSender{res: map[string]notify.Result{"a@ops.example": {Sent: true}}}
	o := newOrgSync(nil, st, metrics.New(), nil, s, []string{"a@ops.example"})
	if o.Decisions != openova.DecisionTracker(st) || o.Repo != openova.Repository(st) {
		t.Fatalf("decisions %v repo %v, want the store", o.Decisions, o.Repo)
	}
	if o.OverheadSink != nil {
		t.Fatalf("overhead sink = %v, want none without a collector", o.OverheadSink)
	}
	if o.NotApplied == nil {
		t.Fatal("NotApplied is not wired: nobody would be told")
	}
	if err := o.NotApplied(context.Background(), lateSuspend, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(s.reqs) != 1 || s.reqs[0].To != "a@ops.example" || s.reqs[0].Event != notify.EventDecisionNotApplied {
		t.Fatalf("requests = %+v, want the notice to a@ops.example", s.reqs)
	}
	pc := &openova.PlatformCollector{}
	if got := newOrgSync(nil, st, metrics.New(), pc, s, nil).OverheadSink; got != pc {
		t.Fatalf("overhead sink = %v, want the platform collector", got)
	}
}
