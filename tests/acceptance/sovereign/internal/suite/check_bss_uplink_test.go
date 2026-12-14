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

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// uplinkInstance is the id of the engine under test.
const uplinkInstance = "0f7c2a4e-9b1d-4c3e-8a5f-6d2e1b0c9a87"

// uplinkWorld is a chargeback engine with an uplink: it reports to its
// parent only in push mode, builds a day's statement once under a revision
// and queues it in the commercial outbox, and never answers its link secret.
type uplinkWorld struct {
	mu     sync.Mutex
	scopes string // the scopes of /api/v1/me; "": "sovereign"

	// The settings the engine starts with.
	mode      string // "": none
	url       string
	secretSet bool

	leak        bool      // the settings also answer the link secret
	instance    string    // the settings answer this instance id; "": uplinkInstance
	badMode     bool      // the settings answer the mode "pull"
	putIgnored  bool      // PUT answers the settings and changes nothing
	putOtherID  bool      // PUT answers another instance id
	putNoSecret bool      // PUT answers that no link secret is stored
	runWhileOff bool      // a day is queued with no parent too
	requeue     bool      // asking again builds a new revision
	runDay      string    // the run answers this day; "": the day asked
	noOutbox    bool      // the statement is not written to the outbox
	never       bool      // the delivery loop never attempts the statement
	attemptErr  string    // the attempt's last error; "": the parent did not answer
	noDays      bool      // the settings list no day
	restoreErr  bool      // PUT back to no parent answers 500
	interrupt   bool      // the run is cancelled when the first day is queued
	now         time.Time // the clock of the check; zero: intakeNow
	forwardErr  bool
	cancel      func()

	secret    string // the link secret stored
	puts      []map[string]string
	runs      []string // the days asked
	days      map[string]int
	outbox    []outboxEntry
	boxQuery  string
	boxReads  int
	overwrote int // PUTs that replaced a stored link secret
	ended     int
}

func (w *uplinkWorld) view() map[string]any {
	instance := uplinkInstance
	if w.instance != "" {
		instance = w.instance
	}
	mode := w.mode
	if mode == "" {
		mode = "none"
	}
	if w.badMode {
		mode = "pull"
	}
	days := []map[string]any{}
	if !w.noDays {
		for d, rev := range w.days {
			days = append(days, map[string]any{"day": d, "revision": rev, "queued_at": "2026-11-20T10:00:00Z", "closed": false})
		}
	}
	v := map[string]any{"mode": mode, "url": w.url, "secret_set": w.secretSet, "instance_id": instance, "updated_at": "2026-11-20T09:00:00Z", "days": days}
	if w.leak {
		v["link_secret"] = w.secret
	}
	return v
}

func (w *uplinkWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	answer := func(v any) {
		_ = json.NewEncoder(rw).Encode(v)
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/me":
		scopes := w.scopes
		if scopes == "" {
			scopes = `"sovereign"`
		}
		_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s]}`, scopes)
	case "GET /api/v1/billing-settings/uplink":
		answer(w.view())
	case "PUT /api/v1/billing-settings/uplink":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.puts = append(w.puts, in)
		if in["mode"] == "none" && w.restoreErr {
			rw.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(rw, `{"error":"the uplink settings were not saved"}`)
			return
		}
		secret := in["secret"]
		if in["mode"] != "push" && in["mode"] != "none" || in["mode"] == "push" && (!strings.HasPrefix(in["url"], "https://") || secret == "" && !w.secretSet) {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(rw, `{"error":"push needs an https address and a link secret"}`)
			return
		}
		if !w.putIgnored {
			if secret != "" {
				if w.secretSet {
					w.overwrote++
				}
				w.secret, w.secretSet = secret, true
			}
			w.mode, w.url = in["mode"], in["url"]
		}
		v := w.view()
		if w.putOtherID {
			v["instance_id"] = "11111111-2222-4333-8444-555555555555"
		}
		if w.putNoSecret {
			v["secret_set"] = false
		}
		answer(v)
	case "POST /api/v1/billing-settings/uplink/run":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.runs = append(w.runs, in["day"])
		if w.mode != "push" && !w.runWhileOff {
			rw.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(rw, `{"error":"the instance reports to no parent"}`)
			return
		}
		if w.days == nil {
			w.days = map[string]int{}
		}
		rev, queued := w.days[in["day"]], false
		if rev == 0 || w.requeue {
			rev, queued = rev+1, true
			w.days[in["day"]] = rev
			if !w.noOutbox {
				w.outbox = append(w.outbox, outboxEntry{DocType: "usage-statement", IdempotencyKey: fmt.Sprintf("%s/%d", in["day"], rev)})
			}
		}
		if w.interrupt {
			w.cancel()
		}
		day := in["day"]
		if w.runDay != "" {
			day = w.runDay
		}
		answer(map[string]any{"day": day, "revision": rev, "queued": queued})
	case "GET /api/v1/commercial/outbox":
		w.boxQuery = r.URL.RawQuery
		// The delivery loop attempts a queued statement after the first
		// read, as the engine's loop does on its next pass.
		if w.boxReads++; w.boxReads > 1 && !w.never {
			for i := range w.outbox {
				if w.outbox[i].Attempts == 0 {
					msg := w.attemptErr
					if msg == "" {
						msg = uplinkUnanswered + ": dial tcp: lookup bss-g13.acceptance.invalid: no such host"
					}
					w.outbox[i].Attempts, w.outbox[i].LastError = 1, msg
				}
			}
		}
		// As the engine's list: no entry answers its document.
		entries := []outboxEntry{{DocType: "invoice", IdempotencyKey: "2026-10/c1"}}
		answer(map[string]any{"entries": append(entries, w.outbox...)})
	default:
		rw.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(rw, `{"error":"no such route"}`)
	}
}

func (w *uplinkWorld) run(t *testing.T) (CheckResult, []*Step) {
	t.Helper()
	w.secret = map[bool]string{true: "the-operators-secret"}[w.secretSet]
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "get deploy chargeback") {
			return []byte("owner@sov.test,other@sov.test"), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		if w.forwardErr {
			return "", nil, errors.New("no running pod")
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() { w.ended++ }, nil
	}
	now := intakeNow
	if !w.now.IsZero() {
		now = w.now
	}
	c := uplinkCheck{kubectl: kubectl, forward: forward, http: http.DefaultClient, now: func() time.Time { return now },
		wait: 300 * time.Millisecond, every: 5 * time.Millisecond}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
	r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(uplinkID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestUplinkCheck(t *testing.T) {
	const parent = "https://bss.parent.example"
	for _, c := range []struct {
		name string
		w    *uplinkWorld
		want string // "" is PASS
		puts int    // the PUTs the check must send
		runs int    // the days the check must ask for
	}{
		{"an instance with no parent reports a day to the check's own", &uplinkWorld{}, "", 2, 3},
		{"an instance with no parent and a stored secret keeps it", &uplinkWorld{url: parent, secretSet: true}, "", 2, 3},
		{"an instance that reports to a parent keeps it", &uplinkWorld{mode: "push", url: parent, secretSet: true}, "", 0, 2},
		// Half an hour past midnight the day before yesterday is still 2026-11-18.
		{"the run starts just after midnight", &uplinkWorld{now: time.Date(2026, 11, 21, 0, 30, 0, 0, time.UTC)}, "", 2, 3},
		{"the address is no sovereign-admin", &uplinkWorld{scopes: `"customer:c1"`}, "scopes [customer:c1]; want sovereign", 0, 0},
		{"the port forward fails", &uplinkWorld{forwardErr: true}, "no running pod", 0, 0},
		{"the settings answer the link secret", &uplinkWorld{leak: true}, `answered the field "link_secret"`, 0, 0},
		{"the settings answer no UUID", &uplinkWorld{instance: "instance-1"}, `the instance id "instance-1"; want a UUID`, 0, 0},
		{"the settings answer another mode", &uplinkWorld{badMode: true}, `the mode "pull"; want push or none`, 0, 0},
		{"push without a secret", &uplinkWorld{mode: "push", url: parent}, "with a link secret false; want a parent's address and a secret", 0, 0},
		{"a day is reported with no parent", &uplinkWorld{runWhileOff: true}, "with no parent: <nil>; want 409", 0, 1},
		{"the settings are not saved", &uplinkWorld{putIgnored: true}, `answered "none" to ""`, 2, 1},
		{"the settings answer another instance", &uplinkWorld{putOtherID: true}, "for \"11111111-2222-4333-8444-555555555555\"", 2, 1},
		{"the settings answer no stored secret", &uplinkWorld{putNoSecret: true}, "with a link secret false for", 2, 1},
		{"the run answers another day", &uplinkWorld{runDay: "2026-11-17"}, `the day "2026-11-17" under revision 1; want 2026-11-18`, 2, 2},
		{"asking again builds a new revision", &uplinkWorld{requeue: true}, "again answered the day \"2026-11-18\" under revision 2 queued true", 2, 3},
		{"the statement is not in the outbox", &uplinkWorld{noOutbox: true}, "the commercial outbox of 1 entries holds no usage statement 2026-11-18/1", 2, 3},
		// No run loop: the row waits with no attempt, and the check fails.
		{"the engine never attempts the statement", &uplinkWorld{never: true}, `2026-11-18/1 shows no delivery attempt whose last error says "the parent did not answer": timed out after 300ms; last observed: 0 attempts`, 2, 3},
		// No uplink wired to the loop: the attempt fails without a parent.
		{"the attempt never reaches a parent", &uplinkWorld{attemptErr: "this instance has no uplink to deliver its usage statements"}, `last observed: 1 attempts, the last error "this instance has no uplink`, 2, 3},
		{"an instance that reports to a parent is never attempted", &uplinkWorld{mode: "push", url: parent, secretSet: true, never: true}, "2026-11-18/1 shows no delivery attempt: timed out after 300ms", 0, 2},
		{"the settings list no day", &uplinkWorld{noDays: true}, "lists 0 days and not 2026-11-18 under revision 1", 2, 3},
		{"the settings are not put back", &uplinkWorld{restoreErr: true}, "the uplink settings were not saved", 2, 3},
		// The run is cancelled, yet the settings are put back.
		{"the run is interrupted", &uplinkWorld{interrupt: true}, "context canceled", 2, 2},
	} {
		prior := c.w.url
		got, steps := c.w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if len(c.w.puts) != c.puts || len(c.w.runs) != c.runs {
			t.Errorf("%s: %d PUTs and %d runs; want %d and %d", c.name, len(c.w.puts), len(c.w.runs), c.puts, c.runs)
		}
		for _, d := range c.w.runs {
			if d != "2026-11-18" {
				t.Errorf("%s: the run asked for %q; want the day before yesterday 2026-11-18", c.name, d)
			}
		}
		if c.w.overwrote != 0 {
			t.Errorf("%s: %d PUTs replaced the stored link secret", c.name, c.w.overwrote)
		}
		if c.puts > 0 {
			first, last := c.w.puts[0], c.w.puts[len(c.w.puts)-1]
			if first["mode"] != "push" || first["url"] != uplinkParent {
				t.Errorf("%s: the first PUT was %v; want push to %s", c.name, first, uplinkParent)
			}
			if !strings.HasPrefix(first["secret"], "bss-g13-") && first["secret"] != "" {
				t.Errorf("%s: the first PUT gave the secret %q; want one of the check's own", c.name, first["secret"])
			}
			if _, given := last["secret"]; last["mode"] != "none" || last["url"] != prior || given {
				t.Errorf("%s: the last PUT was %v; want none to %q, the address held before, and no secret", c.name, last, prior)
			}
			if !c.w.restoreErr && !c.w.putIgnored && (c.w.mode != "none" || c.w.url != prior) {
				t.Errorf("%s: the engine was left in the mode %q to %q", c.name, c.w.mode, c.w.url)
			}
			if !hasStep(steps, uplinkID+".5") {
				t.Errorf("%s: no step %s.5 records the settings put back", c.name, uplinkID)
			}
		} else if hasStep(steps, uplinkID+".5") {
			t.Errorf("%s: step %s.5 put back settings the check never changed", c.name, uplinkID)
		}
		if c.want == "" && c.w.boxQuery != "all=1&limit=500" {
			t.Errorf("%s: the outbox was read with %q; want every entry", c.name, c.w.boxQuery)
		}
		if forwarded := !c.w.forwardErr; forwarded && c.w.ended != 1 {
			t.Errorf("%s: the port forward was ended %d times; want once", c.name, c.w.ended)
		}
	}
}

// TestUplinkCheckGivesASecretOnlyWhenNoneIsStored holds the check to a secret
// of its own when the engine stores none, and to no secret otherwise.
func TestUplinkCheckGivesASecretOnlyWhenNoneIsStored(t *testing.T) {
	w := &uplinkWorld{}
	w.run(t)
	if len(w.puts) == 0 || !strings.HasPrefix(w.puts[0]["secret"], "bss-g13-") || len(w.puts[0]["secret"]) != len("bss-g13-")+48 {
		t.Fatalf("with no secret stored the first PUT was %v; want a secret bss-g13- and 48 hex digits", w.puts)
	}
	other := &uplinkWorld{}
	other.run(t)
	if len(other.puts) == 0 || other.puts[0]["secret"] == w.puts[0]["secret"] {
		t.Fatalf("two runs gave the same secret %q", w.puts[0]["secret"])
	}
	kept := &uplinkWorld{secretSet: true}
	kept.run(t)
	if len(kept.puts) == 0 {
		t.Fatal("with a secret stored the check sent no PUT")
	}
	if _, given := kept.puts[0]["secret"]; given || kept.secret != "the-operators-secret" {
		t.Fatalf("with a secret stored the first PUT was %v and the secret %q; want no secret and the operator's kept", kept.puts, kept.secret)
	}
}

func hasStep(steps []*Step, id string) bool {
	for _, s := range steps {
		if s.ID == id {
			return true
		}
	}
	return false
}

func TestUplinkCheckNeedsARegion(t *testing.T) {
	if err := (uplinkCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || err.Error() != "the run has no region" {
		t.Fatalf("Run with no region = %v; want the run has no region", err)
	}
}
