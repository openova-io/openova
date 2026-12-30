package platform

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeDecisions is a DecisionStore that numbers each call 7, 8, 9 ... and
// records it; Err, when set, is returned instead.
type fakeDecisions struct {
	mu    sync.Mutex
	calls []decisionCall
	Err   error
}

type decisionCall struct {
	Slug, Decision, Reason string
	Until                  string // RFC 3339, or "" when nil
	Publish                bool
}

func (f *fakeDecisions) RecordDecision(_ context.Context, orgSlug, decision, reason string, until *time.Time, publish bool) (string, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", 0, f.Err
	}
	c := decisionCall{Slug: orgSlug, Decision: decision, Reason: reason, Publish: publish}
	if until != nil {
		c.Until = until.UTC().Format(time.RFC3339)
	}
	f.calls = append(f.calls, c)
	n := len(f.calls)
	return fmt.Sprintf("01JCE0R6N000000000000000%02d", n), int64(6 + n), nil
}

func (f *fakeDecisions) recorded() []decisionCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]decisionCall{}, f.calls...)
}

var stopUntil = time.Date(2026, 12, 1, 4, 0, 0, 0, time.FixedZone("Muscat", 4*3600))

// drive makes the four calls on c, in the order suspend, resume, overage
// stop, overage resume, all about " Acme ".
func drive(t *testing.T, c interface {
	Client
	OverageClient
}) {
	t.Helper()
	ctx := context.Background()
	for i, err := range []error{
		c.SuspendOrganization(ctx, " Acme ", "45 days overdue"),
		c.ResumeOrganization(ctx, " Acme "),
		c.StopOverage(ctx, " Acme ", stopUntil, "spend limit reached"),
		c.ResumeOverage(ctx, " Acme "),
	} {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

// Events records each of the four decisions with publish true, with its
// reason and until, and makes no call to the platform; a failure to record
// is the call's failure.
func TestEventsRecordsAndPublishesEachDecision(t *testing.T) {
	dec := &fakeDecisions{}
	e := &Events{Store: dec}
	drive(t, e)
	want := []decisionCall{
		{" Acme ", "suspend", "45 days overdue", "", true},
		{" Acme ", "resume", "", "", true},
		{" Acme ", "overage-stop", "spend limit reached", "2026-12-01T00:00:00Z", true},
		{" Acme ", "overage-resume", "", "", true},
	}
	if calls := dec.recorded(); fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("RecordDecision calls %+v, want %+v", calls, want)
	}
	if e.Name() != "events" {
		t.Fatalf("Name() = %q", e.Name())
	}
	e.Store = &fakeDecisions{Err: errors.New("database down")}
	if err := e.SuspendOrganization(context.Background(), "acme", "overdue"); err == nil {
		t.Fatal("a decision that was not recorded was reported published")
	}
}

// The Nop records nothing and fails every call with ErrNotConfigured, so the
// caller audits the decision as not executed at the platform.
func TestNopEnforcesNothing(t *testing.T) {
	ctx := context.Background()
	var n Nop
	for i, err := range []error{
		n.SuspendOrganization(ctx, "acme", "overdue"),
		n.ResumeOrganization(ctx, "acme"),
		n.StopOverage(ctx, "acme", stopUntil, "spend limit reached"),
		n.ResumeOverage(ctx, "acme"),
	} {
		if !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("call %d = %v, want ErrNotConfigured", i, err)
		}
	}
}

// Every combination of the transport and the bus, and what enforcement runs
// through. events needs the bus; none, the retired http and an unknown value
// enforce nothing at the platform.
func TestChooseEveryCombination(t *testing.T) {
	cases := []struct {
		transport string
		busOn     bool
		want      string // "events" or "nop"
	}{
		{"events", false, "nop"},
		{"events", true, "events"},
		{" events ", true, "events"},
		{"none", false, "nop"},
		{"none", true, "nop"},
		{"http", false, "nop"},
		{"http", true, "nop"},
		{"nats", false, "nop"},
		{"nats", true, "nop"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/bus=%v", c.transport, c.busOn), func(t *testing.T) {
			dec := &fakeDecisions{}
			got, why := Choose(Wiring{Transport: c.transport, BusOn: c.busOn, Decisions: dec})
			if why == "" {
				t.Error("no sentence for the log")
			}
			kind := "nop"
			switch v := got.(type) {
			case *Events:
				kind = "events"
				if v.Store != dec {
					t.Errorf("Events does not record into the decision store")
				}
			case Nop:
			default:
				t.Fatalf("Choose returned %T", got)
			}
			if kind != c.want {
				t.Fatalf("Choose = %s (%s), want %s", kind, why, c.want)
			}
			if _, ok := got.(OverageClient); !ok {
				t.Fatalf("%T does not hold an Organization at its package: the spend-limit evaluator would not run", got)
			}
		})
	}
	// events without a decision store has nothing to write into.
	if got, _ := Choose(Wiring{Transport: "events", BusOn: true}); got != (Nop{}) {
		t.Fatalf("events without a decision store = %T, want the Nop", got)
	}
}
