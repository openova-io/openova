package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// rawRequest is one request a stand-in sovereign-admin API received.
type rawRequest struct{ Path, Body string }

// rawServer records every request's path and body, byte for byte.
func rawServer(t *testing.T) (*httptest.Server, func() []rawRequest) {
	t.Helper()
	var mu sync.Mutex
	var got []rawRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, rawRequest{r.URL.Path, string(b)})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []rawRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]rawRequest{}, got...)
	}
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

// What the receiver gets: without a decision store the four bodies are
// those of the HTTP client before decisions had an identifier, byte for
// byte; with one each body is the same plus decisionId and sequence, the
// pair RecordDecision returned for that call, recorded unpublished.
func TestHTTPBodiesTheReceiverGets(t *testing.T) {
	paths := []string{
		"/api/v1/internal/organizations/acme/suspend",
		"/api/v1/internal/organizations/acme/resume",
		"/api/v1/internal/organizations/acme/overage-stop",
		"/api/v1/internal/organizations/acme/overage-resume",
	}
	before := []string{
		`{"reason":"45 days overdue"}`,
		`{}`,
		`{"reason":"spend limit reached","until":"2026-12-01T00:00:00Z"}`,
		`{}`,
	}
	after := []string{
		`{"decisionId":"01JCE0R6N00000000000000001","reason":"45 days overdue","sequence":7}`,
		`{"decisionId":"01JCE0R6N00000000000000002","sequence":8}`,
		`{"decisionId":"01JCE0R6N00000000000000003","reason":"spend limit reached","sequence":9,"until":"2026-12-01T00:00:00Z"}`,
		`{"decisionId":"01JCE0R6N00000000000000004","sequence":10}`,
	}
	for _, withStore := range []bool{false, true} {
		t.Run(fmt.Sprintf("decision store %v", withStore), func(t *testing.T) {
			srv, got := rawServer(t)
			c := NewHTTP(srv.URL, "", "")
			c.Client = srv.Client()
			dec := &fakeDecisions{}
			want := before
			if withStore {
				c.Decisions, want = dec, after
			}
			drive(t, c)
			reqs := got()
			if len(reqs) != 4 {
				t.Fatalf("%d requests, want 4", len(reqs))
			}
			for i, r := range reqs {
				if r.Path != paths[i] || r.Body != want[i] {
					t.Errorf("request %d = %s %s, want %s %s", i, r.Path, r.Body, paths[i], want[i])
				}
			}
			wantCalls := []decisionCall{
				{"acme", "suspend", "45 days overdue", "", false},
				{"acme", "resume", "", "", false},
				{"acme", "overage-stop", "spend limit reached", "2026-12-01T00:00:00Z", false},
				{"acme", "overage-resume", "", "", false},
			}
			if !withStore {
				wantCalls = nil
			}
			if calls := dec.recorded(); fmt.Sprint(calls) != fmt.Sprint(wantCalls) {
				t.Fatalf("RecordDecision calls %+v, want %+v", calls, wantCalls)
			}
		})
	}
}

// A decision that cannot be recorded is not sent: the call fails, the
// caller audits it and its next pass tries again.
func TestHTTPSendsNothingWhenTheDecisionIsNotRecorded(t *testing.T) {
	srv, got := rawServer(t)
	c := NewHTTP(srv.URL, "", "")
	c.Client = srv.Client()
	c.Decisions = &fakeDecisions{Err: errors.New("database down")}
	if err := c.SuspendOrganization(context.Background(), "acme", "overdue"); err == nil {
		t.Fatal("a decision that was not recorded was reported sent")
	}
	if n := len(got()); n != 0 {
		t.Fatalf("%d requests; want none", n)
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

// Every combination of the transport, the bus and PLATFORM_API_URL, and
// what enforcement runs through. http keeps today's choice (the HTTP client
// with a URL, else the Nop) and hands it the decision store; events needs
// the bus and never uses the HTTP client; none and an unknown value enforce
// nothing at the platform.
func TestChooseEveryCombination(t *testing.T) {
	cases := []struct {
		transport string
		busOn     bool
		url       bool
		want      string // "http", "events" or "nop"
	}{
		{"http", false, false, "nop"},
		{"http", false, true, "http"},
		{"http", true, false, "nop"},
		{"http", true, true, "http"},
		{"events", false, false, "nop"},
		{"events", false, true, "nop"},
		{"events", true, false, "events"},
		{"events", true, true, "events"},
		{"none", false, false, "nop"},
		{"none", false, true, "nop"},
		{"none", true, false, "nop"},
		{"none", true, true, "nop"},
		{"nats", false, false, "nop"},
		{"nats", false, true, "nop"},
		{"nats", true, false, "nop"},
		{"nats", true, true, "nop"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/bus=%v/url=%v", c.transport, c.busOn, c.url), func(t *testing.T) {
			dec := &fakeDecisions{}
			var h *HTTP
			if c.url {
				h = NewHTTP("http://catalyst-api.example:8080", "", "")
			}
			got, why := Choose(Wiring{Transport: c.transport, BusOn: c.busOn, HTTP: h, Decisions: dec})
			if why == "" {
				t.Error("no sentence for the log")
			}
			kind := "nop"
			switch v := got.(type) {
			case *HTTP:
				kind = "http"
				if v != h || v.Decisions != dec {
					t.Errorf("the HTTP client is not the one given, with the decision store")
				}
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
