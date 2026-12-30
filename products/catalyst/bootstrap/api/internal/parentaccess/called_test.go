package parentaccess

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
)

// A call that was seen is not forgotten with the log that held it. now is the
// log of an API that has just been replaced.
func TestASeenCallOutlivesTheLog(t *testing.T) {
	now := quietLog(testNow.Add(-5*time.Second), 0)
	for name, c := range map[string]struct {
		logs     []string // what each reading before the replacement adds to the log
		record   string
		state    string
		accepted int
	}{
		"let in":                   {[]string{call(ago(2), routes[0], 201)}, calls(ago(30), ago(2), 1, 1), In, 1},
		"failed inside":            {[]string{call(ago(2), routes[0], 500)}, calls(ago(30), ago(2), 1, 0), Out, 0},
		"not served, then let in":  {[]string{call(ago(3), routes[0], 503), call(ago(2), routes[0], 201)}, calls(ago(30), ago(2), 2, 1), In, 1},
		"refused":                  {[]string{call(ago(2), routes[3], 401)}, calls(ago(30), ago(2), 1, 0), Out, 0},
		"refused, then let in":     {[]string{call(ago(3), routes[3], 401), call(ago(2), routes[0], 201)}, calls(ago(30), ago(2), 2, 1), In, 1},
		"let in, then refused":     {[]string{call(ago(3), routes[0], 201), call(ago(2), routes[3], 401)}, calls(ago(30), ago(3), 1, 1), In, 1},
		"let in, then let in more": {[]string{call(ago(3), routes[0], 201), call(ago(2), routes[0], 201)}, calls(ago(30), ago(3), 1, 1), In, 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.report(t) // the silence is on record before the first call
			for _, line := range c.logs {
				w.a.log += line
				w.report(t)
			}
			if got := w.status[calledKey+"ra"]; got != c.record || w.status[calledKey+"rb"] != "" {
				t.Errorf("on record %q, want %q; of the other region %q", got, c.record, w.status[calledKey+"rb"])
			}
			w.a.log = now
			writes := w.writes
			rep := w.report(t)
			q := rep.Regions[0].Requests
			if rep.State != c.state || q.State != c.state || q.Called == nil || q.Called.Accepted != c.accepted || q.Count != 0 {
				t.Errorf("after the restart: %s; %s %q, called %+v, count %d", rep.State, q.State, q.Why, q.Called, q.Count)
			}
			if c.state == In && (q.SinceThen == nil || q.SinceThen.State != In || !strings.Contains(q.Why, "the cutover's record keeps it")) {
				t.Errorf("why %q, since then %+v", q.Why, q.SinceThen)
			}
			if w.writes != writes {
				t.Errorf("%d writes by a reading that saw nothing new", w.writes-writes)
			}
		})
	}
}

// The parent's routes stand on a public address. What anybody sends there leaves
// no record and changes no headline, also when the API is replaced afterwards;
// so does the call of a child's region on an installation that is itself a
// parent, which the same route answers with 201.
func TestAStrangersRequestLeavesNothing(t *testing.T) {
	for name, line := range map[string]string{
		"GET answered 405":          anybody(ago(2), http.MethodGet, routes[0], 405),
		"POST without a login, 401": anybody(ago(2), http.MethodPost, routes[0], 401),
		"a 503":                     anybody(ago(2), http.MethodPost, routes[0], 503),
		"a child's region, 201":     anybody(ago(2), http.MethodPost, routes[3], 201),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.report(t) // the silence is on record before it
			kept := maps.Clone(w.status)
			w.a.log += line
			for range 2 {
				rep := w.report(t)
				if q := rep.Regions[0].Requests; rep.State != Out || q.State != Out || q.Count != 0 || q.Called != nil {
					t.Errorf("headline %s; %+v", rep.State, q)
				}
				w.a.log = quietLog(ago(0), 0) // the API is replaced
			}
			if !maps.Equal(kept, w.status) {
				t.Errorf("on record %v, before %v", w.status, kept)
			}
		})
	}
}

// Without a proof, too, a recorded call keeps the fact; and no silence is
// written while one that was let in is on record.
func TestARecordedCallWithoutAProof(t *testing.T) {
	w := newWorld(t)
	w.status[calledKey+"ra"] = calls(ago(30), ago(20), 1, 1)
	if q := w.report(t).Regions[0].Requests; q.State != In || q.Proof != nil || w.status[silenceKey+"ra"] != "" {
		t.Errorf("%+v, on record %q", q, w.status[silenceKey+"ra"])
	}
	w.a.noPod = true
	if q := w.report(t).Regions[0].Requests; q.State != In {
		t.Errorf("a log that was not read outweighs the recorded call: %+v", q)
	}
}

// What is no call after this release is not taken for one, and none is written.
func TestWhatIsNoRecordedCall(t *testing.T) {
	for name, on := range map[string]string{
		"no JSON":         "in",
		"an empty entry":  "{}",
		"no calls":        calls(ago(30), ago(20), 0, 0),
		"more let in":     calls(ago(30), ago(20), 1, 2),
		"another release": calls(ago(300), ago(290), 1, 1),
		"not accepted":    `{"since":"` + stamp(ago(30)) + `","last":"` + stamp(ago(20)) + `","count":1}`,
	} {
		w := newWorld(t)
		w.status[calledKey+"ra"] = on
		if q := w.report(t).Regions[0].Requests; q.State != Out || q.Called != nil || w.status[calledKey+"ra"] != on {
			t.Errorf("%s: %+v, on record %q", name, q, w.status[calledKey+"ra"])
		}
	}
	t.Run("before the release", func(t *testing.T) {
		w := newWorld(t)
		delete(w.status, releaseStep+"result")
		w.a.log += call(ago(1), routes[0], 201)
		if q := w.report(t).Regions[0].Requests; q.Count != 1 || q.Called != nil || w.writes != 0 {
			t.Errorf("%+v, %d writes", q, w.writes)
		}
	})
	t.Run("the record takes no write", func(t *testing.T) {
		w := newWorld(t)
		w.refuse = true
		w.a.log += call(ago(1), routes[0], 201)
		if q := w.report(t).Regions[0].Requests; q.State != In || q.Called != nil {
			t.Errorf("%+v", q)
		}
	})
}

// Two regions that give one name: nothing says whose the proof is, so neither
// takes it and neither writes one. A call is kept, and is said of both.
func TestTwoRegionsWithOneNameShareNoProof(t *testing.T) {
	w := newWorld(t)
	w.b.noAPI = false
	w.b.vars["SOVEREIGN_REGION_KEY"] = "ra"
	w.b.log = quietLog(ago(12), 11)
	for range 2 {
		rep := w.report(t)
		if a, b := rep.Regions[0].Requests, rep.Regions[1].Requests; rep.State != NotRead || a.State != Out || a.Proof != nil || b.State != NotRead || b.Proof != nil {
			t.Errorf("%s; %+v; %+v", rep.State, a, b)
		}
	}
	// One that was written under the name before is taken by neither.
	w.status[silenceKey+"ra"] = entry(stamp(ago(30)), stamp(ago(5)), 0)
	kept := maps.Clone(w.status)
	if q := w.report(t).Regions[1].Requests; q.State != NotRead || q.Proof != nil || !maps.Equal(kept, w.status) {
		t.Errorf("%+v, on record %v", q, w.status)
	}
	w.b.log += call(ago(1), routes[0], 201)
	w.report(t)
	w.b.log = quietLog(ago(0), 0)
	if rep := w.report(t); rep.State != In || rep.Regions[1].Requests.State != In {
		t.Errorf("the call is forgotten: %s", rep.State)
	}
}

// The API's container was started again after the release, in the same Pod: the
// log before it is read too. The two are one only when nothing is missing
// between them.
func TestTheLogOfTheContainerBefore(t *testing.T) {
	start := ago(25)
	before := quietLog(ago(31), 6) // the last line at the start of the next container
	after := quietLog(start.Add(5*time.Second), 24)
	for name, c := range map[string]struct {
		before, log string
		state       string
		from        time.Time
		calls       int
	}{
		"whole together":                         {before, after, Out, ago(31), 0},
		"the present one has no request yet":     {quietLog(ago(31), 25), strings.Replace(quietLog(start.Add(5*time.Second), 0), "INFO http", "INFO", 1), Out, ago(31), 0},
		"the kubelet has none":                   {"", after, NotRead, start.Add(5 * time.Second), 0},
		"the one before began after it too":      {quietLog(ago(28), 3), after, NotRead, ago(28), 0},
		"the present one was cut":                {before, quietLog(ago(20), 19), NotRead, ago(20), 0},
		"a call in the one before":               {before + call(ago(26), routes[0], 201), after, In, ago(31), 1},
		"a refused call in the one before":       {before + call(ago(26), routes[0], 401), after, Out, ago(31), 1},
		"a call before, and the present was cut": {before + call(ago(26), routes[0], 201), quietLog(ago(20), 19), In, ago(20), 1},
		"calls in both":                          {before + call(ago(26), routes[0], 401), after + call(ago(0), routes[0], 401), Out, ago(31), 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.a.started, w.a.before, w.a.log = start, c.before, c.log
			q := w.report(t).Regions[0].Requests
			if q.State != c.state || q.CoveredFrom != stamp(c.from) || q.Count != c.calls || (q.Proof != nil) != (c.state == Out) || (q.Called != nil) != (c.calls > 0) {
				t.Errorf("%+v, want %s from %s with %d call(s)", q, c.state, stamp(c.from), c.calls)
			}
		})
	}
	// Started again before the release: the present log goes back to it alone.
	w := newWorld(t)
	w.a.started, w.a.before = ago(31), call(ago(20), routes[0], 201)
	if q := w.report(t).Regions[0].Requests; q.State != Out || q.Count != 0 {
		t.Errorf("%+v", q)
	}
}

// withoutKey is what the API logs when the parent really calls and the file with
// its public key cannot be read. The call is answered 503.
func withoutKey(t *testing.T, at time.Time) string {
	t.Helper()
	const own = "child.example.test"
	priv, _, err := handoverjwt.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := handoverjwt.New(priv, "https://parent.example.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	v := parentcall.Verifier{OwnFQDN: func() string { return own }, ParentKey: func() (*rsa.PublicKey, error) { return nil, errors.New("no file") },
		Gate: func(context.Context) error { return nil }, Log: slog.New(slog.NewJSONHandler(&log, nil))}
	srv := httptest.NewServer(v.Only(parentcall.JobsImport)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the handler was reached") })))
	resp, err := parentcall.Client(&http.Client{}, signer, own, parentcall.JobsImport).Post(srv.URL+routes[1], "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	srv.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("answered %d", resp.StatusCode)
	}
	return at.Format(time.RFC3339Nano) + " " + strings.TrimSpace(log.String()) + "\n" + anybody(at, http.MethodPost, routes[1], resp.StatusCode)
}

// The parent's key could not be read when a call came. It may have been the
// parent's: no silence is proven. It may have been anybody's: it is no recorded
// call, and "in" is not said.
func TestACallWhileTheKeyIsNotReadIsNotKnown(t *testing.T) {
	line := withoutKey(t, ago(20))
	notKnown := func(t *testing.T, w *world) Requests {
		t.Helper()
		rep := w.report(t)
		q := rep.Regions[0].Requests
		if rep.State != NotRead || q.State != NotRead || !strings.Contains(q.Why, "whose they were is not known") || q.Count != 0 || q.Called != nil || w.status[calledKey+"ra"] != "" || proven(rep) && q.Proof == nil {
			t.Errorf("headline %s; %+v; on record %v", rep.State, q, w.status)
		}
		return q
	}
	t.Run("no proof is written", func(t *testing.T) {
		w := newWorld(t)
		w.a.log += line
		if q := notKnown(t, w); q.Proof != nil || w.writes != 0 {
			t.Errorf("a silence is proven: %+v, %d writes", q.Proof, w.writes)
		}
	})
	t.Run("a proof on record does not turn it to out", func(t *testing.T) {
		w := newWorld(t)
		w.report(t)
		kept := maps.Clone(w.status)
		w.a.log += line
		if q := notKnown(t, w); q.Proof == nil || q.SinceThen == nil || q.SinceThen.State != NotRead || !maps.Equal(kept, w.status) {
			t.Errorf("%+v, since then %+v", q, q.SinceThen)
		}
	})
	t.Run("in the log of the container before", func(t *testing.T) {
		w := newWorld(t)
		w.a.started, w.a.before, w.a.log = ago(15), quietLog(ago(31), 16)+line, quietLog(ago(15).Add(5*time.Second), 14)
		if q := notKnown(t, w); q.Proof != nil {
			t.Errorf("a silence is proven: %+v", q.Proof)
		}
	})
	t.Run("a call that was let in says in", func(t *testing.T) {
		w := newWorld(t)
		w.a.log += line + call(ago(2), routes[0], 201)
		if rep := w.report(t); rep.State != In || rep.Regions[0].Requests.State != In {
			t.Errorf("headline %s; %+v", rep.State, rep.Regions[0].Requests)
		}
	})
	t.Run("before the release it says nothing", func(t *testing.T) {
		w := newWorld(t)
		w.a.log = strings.ReplaceAll(line, ago(20).Format(time.RFC3339Nano), ago(31).Format(time.RFC3339Nano)) + w.a.log
		if rep := w.report(t); rep.State != Out || rep.Regions[0].Requests.Proof == nil {
			t.Errorf("headline %s; %+v", rep.State, rep.Regions[0].Requests)
		}
	})
}

// A call on record under the name of a region without an API is still said.
func TestARecordedCallOutweighsNoAPI(t *testing.T) {
	w := newWorld(t)
	w.status[calledKey+"rb"] = calls(ago(30), ago(20), 1, 1)
	if rep := w.report(t); rep.State != In || rep.Regions[1].Requests.State != In {
		t.Errorf("headline %s; %+v", rep.State, rep.Regions[1].Requests)
	}
}
