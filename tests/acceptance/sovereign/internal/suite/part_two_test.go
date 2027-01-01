package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A clean end: every step and every check of part two passes.
func TestPartTwoJudgesACleanEnd(t *testing.T) {
	w := newPartTwoWorld(t)
	run, out, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range run.Steps {
		if s.Status != Pass {
			t.Errorf("%s %s is %s: %s", s.ID, s.Name, s.Status, s.Error)
		}
	}
	want := map[string]string{"SOV-G01": Pass, zeroTouchHandoverID: Pass, "FND-G04": Pass, frontDoorsID: Pass,
		parentHoldsNothingID: Pass, independenceProofID: Pass, parentSilentID: Pass}
	for _, c := range run.Checks {
		if c.Status != want[c.ID] {
			t.Errorf("check %s is %s, want %s", c.ID, c.Status, want[c.ID])
		}
		delete(want, c.ID)
	}
	if len(want) > 0 {
		t.Errorf("checks missing from the record: %v", want)
	}
	if run.Journeys[partTwoJourney] != Pass || w.deletes != 1 || w.app != "" {
		t.Errorf("journey P2 is %s, %d deletes, left %q", run.Journeys[partTwoJourney], w.deletes, w.app)
	}
	if w.chain() != chainComplete {
		t.Errorf("chain file %q", w.chain())
	}
	files := w.records()
	if len(files) != 1 || filepath.Base(files[0]) != "stand-in-run-1.json" {
		t.Fatalf("records %v, want the one of run-1", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"part", "logins", "region_ips", "organization_namespaces", "part_two_from"} {
		if _, there := doc[k]; there {
			t.Errorf("the record carries the field %s of the partial record", k)
		}
	}
	if !strings.Contains(out, "part two") {
		t.Error("nothing printed")
	}
}

// worldNeedsAge gives the world a check that needs an installation of age. The
// check reads the console with the owner's session.
func worldNeedsAge(t *testing.T, w *partTwoWorld, id string, age time.Duration) {
	t.Helper()
	before, had := registry[id]
	t.Cleanup(func() {
		if delete(registry, id); had {
			registry[id] = before
		}
	})
	delete(registry, id)
	RegisterCheck(agedFake{fakeCheck{id: id, run: func(cc *CheckContext, rec StepRecorder) error {
		rec.Step(id+".1", "the console shows the owner the old data", func(ev Evidence) error {
			rows, _, err := readRows(context.Background(), cc.getOnce, cc.Deploy.ID, "machinerun", ev)
			if err == nil && len(rows) == 0 {
				err = errors.New("no finished scan")
			}
			return err
		})
		return nil
	}}, age})
	raw, err := os.ReadFile(w.cfg.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["checks"] = append(m["checks"].([]any), map[string]any{"id": id, "state": StateRequired, "runs_in": []string{"cloud"},
		"implementation": "tests/acceptance/sovereign/internal/suite/x.go"})
	w.file(w.cfg.Manifest, m)
}

// A check that needs an age is waited for: part two refuses to begin before the
// installation has it, without a sign-in and without a record, and judges the check
// from then on as the owner. It is never skipped and never passed for its youth.
func TestPartTwoStartsAtTheAgeOfItsChecks(t *testing.T) {
	const id = "INF-G11"
	for name, c := range map[string]struct {
		from func(w *partTwoWorld) string
		row  bool
		want string // the refusal, "" for a run
		is   string // the check in the record
	}{
		"old enough":              {func(w *partTwoWorld) string { return at(w.clk) }, true, "", Pass},
		"old enough, without it":  {func(w *partTwoWorld) string { return at(w.clk) }, false, "", Fail},
		"one minute too young":    {func(w *partTwoWorld) string { return at(w.clk.Add(time.Minute)) }, true, "too young for the checks of part two until ", ""},
		"part one named no time":  {func(*partTwoWorld) string { return "" }, true, "part one recorded no time", ""},
		"part one named no times": {func(*partTwoWorld) string { return "tomorrow" }, true, `"tomorrow", not a time`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			worldNeedsAge(t, w, id, 30*time.Hour)
			if c.row {
				w.rows["machinerun"] = []map[string]any{{"cluster": "home", "metadata": map[string]any{"namespace": "catalyst-infra", "name": "nodes-a"}}}
			}
			w.editPartial(func(p map[string]any) { p["part_two_from"] = c.from(w) })
			w.seal()
			run, _, err := w.run()
			if c.want != "" {
				if !errors.Is(err, ErrJoin) || !strings.Contains(err.Error(), c.want) || len(w.records()) != 0 || len(w.mail) != 0 {
					t.Fatalf("error %v, %d records, %d mails; want the refusal %q before anything", err, len(w.records()), len(w.mail), c.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(run.Checks, func(x CheckResult) bool { return x.ID == id })
			if i < 0 || run.Checks[i].Status != c.is || w.step(run, "the old data").ID != id+".P1" {
				t.Fatalf("the check in the record: %+v", run.Checks)
			}
			if (run.Result == Pass) != (c.is == Pass) {
				t.Errorf("the record is %s with the check %s", run.Result, c.is)
			}
		})
	}
}

// Part one names the time from which part two starts: the greatest age counted from
// the creation of the youngest region, from its own start when that was not read.
func TestPartTwoFrom(t *testing.T) {
	began := time.Date(2026, 12, 1, 3, 0, 0, 500, time.FixedZone("x", 3600))
	born := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	checks := []Check{fakeCheck{id: "a"}, agedFake{fakeCheck{id: "b"}, 20 * time.Hour}, agedFake{fakeCheck{id: "c"}, 30 * time.Hour}}
	read := &Provision{Installation: &Installation{CreatedAt: born.Add(-4 * time.Hour), youngest: born}}
	for name, c := range map[string]struct {
		run    *Run
		checks []Check
		want   string
	}{
		"no age":              {&Run{StartedAt: began, Provision: read}, checks[:1], ""},
		"the greatest age":    {&Run{StartedAt: began, Provision: read}, checks, "2026-12-02T06:00:00Z"},
		"creation not read":   {&Run{StartedAt: began, Provision: &Provision{Installation: &Installation{}}}, checks, "2026-12-02T08:00:01Z"},
		"nothing measured":    {&Run{StartedAt: began, Provision: &Provision{}}, checks, "2026-12-02T08:00:01Z"},
		"nothing at all read": {&Run{StartedAt: began}, checks, "2026-12-02T08:00:01Z"},
	} {
		if got := partTwoFrom(c.run, c.checks, io.Discard); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Each mark, each region and each answer that part two judges, broken alone:
// exactly the named step says so.
func TestPartTwoFindsEachFault(t *testing.T) {
	set := func(key, value string) func(*partTwoWorld) { return func(w *partTwoWorld) { w.raw[key] = value } }
	drop := func(key string) func(*partTwoWorld) { return func(w *partTwoWorld) { delete(w.raw, key) } }
	custody := func(key string, value any) func(*partTwoWorld) {
		return func(w *partTwoWorld) { w.custody[key] = value }
	}
	// fact changes keys of one fact of the report, region i.
	fact := func(i int, name string, kv ...any) func(*partTwoWorld) {
		return func(w *partTwoWorld) {
			w.access = func(rep map[string]any) {
				f := rep["regions"].([]any)[i].(map[string]any)[name].(map[string]any)
				for n := 0; n+1 < len(kv); n += 2 {
					f[kv[n].(string)] = kv[n+1]
				}
			}
		}
	}
	report := func(change func(w *partTwoWorld, rep map[string]any)) func(*partTwoWorld) {
		return func(w *partTwoWorld) { w.access = func(rep map[string]any) { change(w, rep) } }
	}
	// proof changes keys of the proof of the silence that region ra has on record.
	proof := func(key string, value any) func(*partTwoWorld) {
		return report(func(_ *partTwoWorld, rep map[string]any) {
			// The report has no proof before the silence lasted long enough.
			if p, ok := rep["regions"].([]any)[0].(map[string]any)["requests"].(map[string]any)["proof"].(map[string]any); ok {
				p[key] = value
			}
		})
	}
	// called is a call on record, as the report gives it.
	called := func(accepted int) map[string]any {
		return map[string]any{"since": "2030-01-01T00:00:00Z", "last": "2030-01-01T00:01:00Z", "count": 1, "accepted": accepted}
	}
	const (
		units    = "no unit of the first boot"
		accounts = "region rb no longer holds the account"
		pulls    = "no pull Secret of region rb"
		handover = "region rb no longer holds the first login of its hand-over account"
		requests = "no request of the parent reached the API of region ra"
		noAPI    = "no request of the parent reached the API of region rb"
		length   = "the hold lasted what this installation is set to"
		speaks   = "speaks of every region"
	)
	cases := []struct {
		name, step, status, why string
		change                  func(*partTwoWorld)
	}{
		{"the parent's account is in", accounts, Fail, "not out", fact(1, "account", "state", "in", "why", "it is there")},
		{"the parent's address is in", units, Fail, "not out", fact(0, "addresses", "state", "in")},
		{"says out and counts an address", units, Fail, "counts 1 address", fact(0, "addresses", "units", map[string]int{"provisioner-access": 1})},
		{"nothing said about the units", units, Skip, "says nothing", report(func(_ *partTwoWorld, rep map[string]any) {
			delete(rep["regions"].([]any)[0].(map[string]any), "addresses")
		})},
		{"a login of the origin is in", pulls, Fail, "not out", fact(1, "pullSecrets", "state", "in", "count", 1)},
		{"says out and counts a login", pulls, Fail, "counts 1 pull", fact(1, "pullSecrets", "count", 1)},
		{"a request of the parent was taken", requests, Fail, "not out", fact(0, "requests", "state", "in", "count", 1, "accepted", 1)},
		{"a request of the parent was refused", requests, Fail, "sent 1 request", fact(0, "requests", "count", 1)},
		{"a recorded request that was let in", requests, Fail, "holds 1 request(s) that the parent sent after its release, 1 of them let in", fact(0, "requests", "called", called(1))},
		{"a recorded request that was refused", requests, Fail, "0 of them let in", fact(0, "requests", "called", called(0))},
		{"a recorded request, and nothing else was read", requests, Fail, "0 of them let in", fact(0, "requests", "state", "not-read", "why", "x", "proof", nil, "called", called(0))},
		{"a present log of five seconds", requests, Skip, "the present log holds 5s", report(func(w *partTwoWorld, rep map[string]any) {
			q := rep["regions"].([]any)[0].(map[string]any)["requests"].(map[string]any)
			q["coveredFrom"], q["coveredTo"] = at(w.clk.Add(-5*time.Second)), at(w.clk)
		})},
		{"a call that nobody can tell the caller of, with a proof on record", requests, Skip, "whose they were is not known",
			fact(0, "requests", "state", "not-read", "why", "1 call(s) came while the parent's key could not be read: whose they were is not known")},
		{"the API of the second region is down", noAPI, Skip, "the API of this region does not run", fact(1, "requests", "state", "not-read", "why", "the API of this region does not run")},
		{"no region runs an API", noAPI, Skip, "no other region's API could be judged", fact(0, "requests", "state", "no-api", "why", "x")},
		{"no region runs an API, the first one's step", requests, Skip, "no other region's API could be judged", fact(0, "requests", "state", "no-api", "why", "x")},
		{"no API, and the other region has no proof", noAPI, Skip, "no other region's API could be judged", fact(0, "requests", "proof", nil)},
		{"no API, and requests counted", noAPI, Skip, "no-api", fact(1, "requests", "count", 1)},
		{"no API, and a call on record", noAPI, Fail, "0 of them let in", fact(1, "requests", "called", called(0))},
		{"no API, read long ago", noAPI, Skip, "longer than", fact(1, "requests", "readAt", "2026-01-01T00:00:00Z")},
		{"no API is no word about the account", accounts, Skip, "no-api", fact(1, "account", "state", "no-api")},
		{"requests counted from another time", requests, Skip, "not from the end", fact(0, "requests", "since", "2026-01-01T00:00:00Z")},
		{"a request of the parent is in the proof", requests, Fail, "sent 2 request", proof("count", 2)},
		{"no proof of the silence", requests, Skip, "no proof of the silence", fact(0, "requests", "proof", nil)},
		{"a proof of another release", requests, Skip, "the proof on record goes from", proof("since", "2026-01-01T00:00:00Z")},
		{"a proof without its count", requests, Skip, "the proof on record goes from", proof("count", nil)},
		{"a proof that ends in the future", requests, Skip, "the proof on record goes from", proof("until", "2099-01-01T00:00:00Z")},
		{"the present log was not read", requests, Skip, "what the present log holds", fact(0, "requests", "coveredFrom", "")},
		{"the hand-over login is still good", handover, Fail, "not out", fact(1, "handoverAccount", "state", "in", "why", "x")},
		{"the hand-over login was not read", handover, Skip, "not-read", fact(1, "handoverAccount", "state", "not-read", "why", "x")},
		{"nothing is said about the hand-over login", handover, Skip, "says nothing about the hand-over account", report(func(_ *partTwoWorld, rep map[string]any) {
			delete(rep["regions"].([]any)[1].(map[string]any), "handoverAccount")
		})},
		{"requests counted before a release", requests, Skip, "not from the end", fact(0, "requests", "released", false)},
		{"a proof too short", requests, Skip, "asked for are 10m0s", func(w *partTwoWorld) {
			released, _ := time.Parse(time.RFC3339, w.raw["step.parent-release.finishedAt"])
			proof("until", at(released.Add(9*time.Minute)))(w)
		}},
		{"a region not read", accounts, Skip, "no answer of the region", fact(1, "account", "state", "not-read", "why", "no answer of the region")},
		{"a state nobody knows", accounts, Skip, "gone", fact(1, "account", "state", "gone")},
		{"no state at all", accounts, Skip, "no reason given", fact(1, "account", "state", "")},
		{"a fact without a time", accounts, Skip, "when the fact was read", fact(1, "account", "readAt", "")},
		{"an old fact", accounts, Skip, "longer than", report(func(w *partTwoWorld, rep map[string]any) {
			rep["regions"].([]any)[1].(map[string]any)["account"].(map[string]any)["readAt"] = at(w.clk.Add(-accessMaxAge - time.Second))
		})},
		{"an old report", accounts, Skip, "longer than", report(func(_ *partTwoWorld, rep map[string]any) { rep["ageSeconds"] = 301 })},
		{"a fact of the future", accounts, Skip, "in the future", report(func(w *partTwoWorld, rep map[string]any) {
			rep["regions"].([]any)[1].(map[string]any)["account"].(map[string]any)["readAt"] = at(w.clk.Add(time.Hour))
		})},
		{"a fact of before the end", accounts, Skip, "before the cutover ended", func(w *partTwoWorld) { w.raw["cutoverFinishedAt"] = at(w.clk.Add(time.Hour)) }},
		{"a region the report leaves out", accounts, Skip, "does not speak of region rb", report(func(_ *partTwoWorld, rep map[string]any) { rep["regions"] = rep["regions"].([]any)[:1] })},
		{"the regions of part one", speaks, Skip, "[ra]", report(func(_ *partTwoWorld, rep map[string]any) { rep["regions"] = rep["regions"].([]any)[:1] })},
		{"a region named as not read", speaks, Skip, "region rc", report(func(_ *partTwoWorld, rep map[string]any) { rep["notRead"] = []string{"region rc"} })},
		{"a region twice", accounts, Skip, "twice", report(func(_ *partTwoWorld, rep map[string]any) {
			r := rep["regions"].([]any)
			rep["regions"] = append(r, r[1])
		})},
		{"no report at all", accounts, Skip, "gives no report", report(func(_ *partTwoWorld, rep map[string]any) { clear(rep) })},
		{"a longer hold is set", length, Fail, "less than 900", report(func(_ *partTwoWorld, rep map[string]any) { rep["egressHold"].(map[string]any)["seconds"] = 900 })},
		{"the length was not read", length, Skip, "could not read", report(func(_ *partTwoWorld, rep map[string]any) { rep["egressHold"].(map[string]any)["notRead"] = "no answer" })},
		{"cutover not complete", "the hand-over ended complete", Fail, "cutoverComplete", set("cutoverComplete", "false")},
		{"ended too late", "the hand-over ended complete", Fail, "after the deadline", func(w *partTwoWorld) { w.record["startedAt"] = at(w.clk.Add(-5 * time.Hour)) }},
		{"pause longer than asked", "the pause before", Fail, "longer than", func(w *partTwoWorld) {
			w.raw[holdRequestedKey], w.raw[holdStartedKey], w.raw[holdUntilKey] = "1", at(w.clk.Add(-3*time.Hour)), at(w.clk.Add(-time.Hour))
		}},
		{"pause without a request", "the pause before", Fail, holdRequestedKey, set(holdStartedKey, "2026-01-01T00:00:00Z")},
		{"pause of 30 hours", "the pause before", Fail, "0 to 24", set(holdRequestedKey, "30")},
		{"step without result", "each of the six steps", Fail, "step.parent-release.result", drop("step.parent-release.result")},
		{"region without result", "last step recorded success for region rb", Fail, "not recorded", drop(zeroTouchHandoverRegionKey("rb"))},
		{"release began during part one", "part one ended before", Fail, "still ran", func(w *partTwoWorld) { w.raw["step.parent-release.startedAt"] = at(w.clk.Add(-time.Hour)) }},
		{"a step repeated by hand", "nobody repeated", Fail, "1 retry calls", func(w *partTwoWorld) { w.record["retryCalls"] = []any{map[string]any{"route": "x"}} }},
		{"release mark missing", "every part of the parent release", Fail, "release.access-revoke", drop("release.access-revoke")},
		{"cloud not released", "every part of the parent release", Fail, "one", set(releasedCloudsKey, "")},
		{"custody elsewhere", "holder of its custody", Fail, "parent", set("custodyHolder", "parent")},
		{"parent holds a loop", "names no hold", Fail, "standingLoops", custody("holds", map[string]any{"standingLoops": 1})},
		{"report of another installation", "names no hold", Fail, "dep2", custody("deploymentId", "dep2")},
		{"report says held", "report is whole", Fail, "still holds", custody("nothingHeld", false)},
		{"report with an unknown", "report is whole", Fail, "could not look at", custody("notKnown", []string{"jobRecords"})},
		{"report older than the release", "report is whole", Fail, "older", custody("generatedAt", "2020-01-01T00:00:00Z")},
		{"no custody report", "names no hold", Skip, "HTTP 503", func(w *partTwoWorld) { w.custodyCode = http.StatusServiceUnavailable }},
		{"two session keys", "signs sessions with one key", Fail, worldOldKey, func(w *partTwoWorld) { w.lying = true }},
		{"old session still good", "region ra refuses the session", Fail, "still takes", func(w *partTwoWorld) { w.lying = true }},
		{"a session of another key", "signs sessions with one key", Fail, "not signed with", func(w *partTwoWorld) { w.signs = worldOtherKey }},
		{"a first session of another key", "region ra refuses the session", Skip, "none of the keys", func(w *partTwoWorld) { w.signs = worldOtherKey }},
		{"the first key not served", "region ra refuses the session", Skip, "is not known", func(w *partTwoWorld) { w.noKeys = true }},
		{"signed in after the end", "region ra refuses the session", Skip, "after the key was replaced", func(w *partTwoWorld) { w.kid = worldNewKey }},
		{"no record of the key", "signs sessions with one key", Skip, sessionKeyInUse, drop(sessionKeyInUse)},
		{"region down for the session", "region rb refuses the session", Skip, "session of now", func(w *partTwoWorld) { w.regionDown["198.51.100.2"] = true }},
		{"old login accepted", "API server of region ra refuses", Fail, "HTTP 200", func(w *partTwoWorld) { w.apiStatus, w.apiBody = 200, `{"kind":"NamespaceList"}` }},
		{"old login known but forbidden", "API server of region rb refuses", Fail, "HTTP 403", func(w *partTwoWorld) { w.apiStatus = 403 }},
		{"the parent's console hands the code out", "names no hold", Fail, "the code itself", func(w *partTwoWorld) { w.echo = "console.parent.test" }},
		{"401 that is not the API server's", "API server of region ra refuses", Skip, "not an answer of an API server", func(w *partTwoWorld) { w.apiBody = "<html>" }},
		{"probe failed", "the probe " + independenceProbes[0], Fail, "not pass", set(independenceProbes[0], "7:fail")},
		{"probe of an older attempt", "the probe " + independenceProbes[0], Fail, "another attempt", set(independenceProbes[0], "6:pass")},
		{"no fresh pull", "freshPull passed", Fail, "records no", drop(independenceRecord + "freshPull")},
		{"hold too short", "deny-egress hold covered", Fail, "less than", set(independenceRecord+"region.rb.holdSeconds", "7:60")},
		{"hold without a region", "deny-egress hold covered", Fail, "region rb: the hold was not read back", func(w *partTwoWorld) {
			for _, f := range independenceRegionRecords {
				delete(w.raw, independenceRecord+"region.rb."+f)
			}
		}},
		{"standing loop", "no standing loop", Fail, "standing loop", custody("holds", map[string]any{"standingLoops": 2})},
		{"release not Ready", "every release of region rb", Fail, "Ready=False", func(w *partTwoWorld) {
			w.rows["helmrelease"][1]["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
		}},
		{"crash loop", "no container of the platform in region ra", Fail, "CrashLoopBackOff", func(w *partTwoWorld) {
			w.rows["pod"][0]["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "c", "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}
		}},
		{"no pod of a region", "no container of the platform in region rb", Fail, "nothing was measured", func(w *partTwoWorld) { w.rows["pod"] = w.rows["pod"][:1] }},
		{"region serves nothing", "region rb itself serves", Fail, "no answer", func(w *partTwoWorld) { w.regionDown["198.51.100.2"] = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			c.change(w)
			run, _, err := w.run()
			if err != nil {
				t.Fatal(err)
			}
			s := w.step(run, c.step)
			if s.Status != c.status || !strings.Contains(s.Error, c.why) {
				t.Errorf("step %q is %s: %q; want %s with %q", s.Name, s.Status, s.Error, c.status, c.why)
			}
			for _, r := range run.Checks {
				if r.ID == s.Journey && r.Status == Pass {
					t.Errorf("check %s passes over it", r.ID)
				}
			}
			if c.status == Fail && run.Result != Fail {
				t.Errorf("the record's result is %s", run.Result)
			}
		})
	}
}

// The log that is there now begins 30 minutes after the release: the API was
// replaced. By itself it says nothing about those minutes. With the proof that
// was written before, it passes, and the time that nobody knows is named.
func TestPartTwoANewLogIsNotSilence(t *testing.T) {
	for _, proven := range []bool{false, true} {
		w := newPartTwoWorld(t)
		released := w.clk.Add(-45 * time.Minute)
		w.raw["step.parent-release.finishedAt"] = at(released)
		w.access = func(rep map[string]any) {
			q := rep["regions"].([]any)[0].(map[string]any)["requests"].(map[string]any)
			q["coveredFrom"], q["coveredTo"] = at(released.Add(30*time.Minute)), at(released.Add(42*time.Minute))
			q["proof"].(map[string]any)["until"] = at(released.Add(12 * time.Minute))
			if !proven {
				delete(q, "proof")
			}
		}
		run, _, err := w.run()
		if err != nil {
			t.Fatal(err)
		}
		s := w.step(run, "no request of the parent reached the API of region ra")
		if gap, _ := s.Evidence["not_known_between"].(string); (s.Status == Pass) != proven || (gap != "") != proven {
			t.Errorf("proof on record %t: %s %s, %v", proven, s.Status, s.Error, s.Evidence)
		}
	}
}

// A pause that the request asked for moves the deadline by its own length.
func TestPartTwoCountsTheAskedPause(t *testing.T) {
	w := newPartTwoWorld(t)
	w.cfg.HoldHours = "2"
	w.record["startedAt"] = at(w.clk.Add(-5 * time.Hour))
	w.raw[holdRequestedKey], w.raw[holdStartedKey], w.raw[holdUntilKey] = "2", at(w.clk.Add(-3*time.Hour)), at(w.clk.Add(-time.Hour))
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if s := w.step(run, "the hand-over ended complete"); s.Status != Pass {
		t.Errorf("%s: %s", s.Status, s.Error)
	}
	if s := w.step(run, "the pause before the parent release"); s.Status != Pass {
		t.Errorf("%s: %s", s.Status, s.Error)
	}
}

// The record's own word for the pause does not count: it is held against the
// hours of the create request, which the run was told.
func TestPartTwoHoldsThePauseAgainstTheRequest(t *testing.T) {
	for asked, want := range map[string]string{
		"":  "names no hours of the create request",
		"3": "the create request asked for 3",
	} {
		w := newPartTwoWorld(t)
		w.cfg.HoldHours = asked
		w.record["startedAt"] = at(w.clk.Add(-5 * time.Hour))
		w.raw[holdRequestedKey], w.raw[holdStartedKey], w.raw[holdUntilKey] = "2", at(w.clk.Add(-3*time.Hour)), at(w.clk.Add(-time.Hour))
		run, _, err := w.run()
		if err != nil {
			t.Fatal(err)
		}
		if s := w.step(run, "the pause before the parent release"); s.Status != Fail || !strings.Contains(s.Error, want) {
			t.Errorf("asked %q: %s: %s", asked, s.Status, s.Error)
		}
	}
}

// An installation that is not whole stops the judging: the record fails and no
// check of part two is a pass.
func TestPartTwoNeedsEveryRegionAndTheSameRelease(t *testing.T) {
	cases := map[string]struct {
		why    string
		change func(*partTwoWorld)
	}{
		"region missing from the list": {"region rb is missing", func(w *partTwoWorld) { w.regions = []string{"ra"} }},
		"region missing from the rows": {"rb", func(w *partTwoWorld) {
			w.clusters = w.clusters[:1]
			w.rows["helmrelease"], w.rows["node"] = w.rows["helmrelease"][:1], w.rows["node"][:1]
		}},
		"region without a node": {"no nodes of region rb", func(w *partTwoWorld) { w.rows["node"] = w.rows["node"][:1] }},
		"a release gone": {"1 releases that part one recorded are gone: rb/flux-system/two", func(w *partTwoWorld) {
			w.editPartial(func(d map[string]any) { addChart(d, "rb", "flux-system", "two") })
			w.seal()
		}},
		"a release of an Organization gone, its namespace not recorded": {"rb/own/app", func(w *partTwoWorld) {
			w.editPartial(func(d map[string]any) { addChart(d, "rb", "own", "app"); delete(d, "organization_namespaces") })
			w.seal()
		}},
		"a Node that is not Ready": {"Ready=False", func(w *partTwoWorld) { w.rows["node"][1]["status"] = nodeStatus("False", w.clk) }},
		"a Node not heard since":   {"before the parent release ended", func(w *partTwoWorld) { w.rows["node"][1]["status"] = nodeStatus("True", w.clk.Add(-7*time.Minute)) }},
		"a Node that fell silent": {"not within 15m0s", func(w *partTwoWorld) {
			w.silent = true
			w.raw["step.parent-release.finishedAt"] = at(w.clk.Add(-time.Hour))
			w.rows["node"][1]["status"] = nodeStatus("True", w.clk.Add(-20*time.Minute))
		}},
		"no end of the parent release": {"step.parent-release.finishedAt", func(w *partTwoWorld) { delete(w.raw, "step.parent-release.finishedAt") }},
		"another version": {"1.2.3 -> 1.2.4", func(w *partTwoWorld) {
			w.rows["helmrelease"][1]["status"].(map[string]any)["history"] = []any{map[string]any{"status": "deployed", "chartVersion": "1.2.4"}}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			c.change(w)
			run, _, err := w.run()
			if err != nil {
				t.Fatal(err)
			}
			found := slices.ContainsFunc(run.Steps, func(s *Step) bool {
				return s.Journey == "D0" && s.Status == Fail && strings.Contains(s.Error, c.why)
			})
			if !found || run.Result != Fail || w.n != 3 {
				t.Errorf("found %t, result %s, sign-ins %d; want a failed D0 step with %q", found, run.Result, w.n, c.why)
			}
			for _, r := range run.Checks {
				if r.ID != "SOV-G01" && r.Status == Pass {
					t.Errorf("check %s passes", r.ID)
				}
			}
		})
	}
}

// Without the owner's own session nothing is judged and no record is written.
func TestPartTwoSignsInAsTheOwnerOnly(t *testing.T) {
	cases := map[string]func(*partTwoWorld){
		"no mail":              func(w *partTwoWorld) { w.noMail = true },
		"an old mail":          func(w *partTwoWorld) { w.noMail, w.mail = true, []string{"111111"} },
		"another person":       func(w *partTwoWorld) { w.person["email"] = "other@mail.test" },
		"not an owner":         func(w *partTwoWorld) { w.person["tier"] = "viewer" },
		"one Organization":     func(w *partTwoWorld) { w.person["orgScoped"] = true },
		"another installation": func(w *partTwoWorld) { w.person["sovereignFQDN"] = "other.test" },
		"another deployment":   func(w *partTwoWorld) { w.person["deploymentId"] = "dep2" },
		"wrong password": func(w *partTwoWorld) {
			w.file(w.cfg.OwnerMailbox, map[string]any{"address": worldOwner, "imap": "imap.test:993", "password": "another-long-password", "folder": "Codes"})
			w.secrets = append(w.secrets, "another-long-password")
		},
		"a file with a key more": func(w *partTwoWorld) {
			w.file(w.cfg.OwnerMailbox, map[string]any{"address": worldOwner, "imap": "imap.test:993", "password": worldPassword, "folder": "Codes", "session": "x"})
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			change(w)
			run, _, err := w.run()
			if err == nil || run != nil || len(w.records()) > 0 || w.chain() != "" || w.reads > 0 {
				t.Errorf("run %v err %v records %v chain %q status reads %d; want an error and nothing else", run != nil, err, w.records(), w.chain(), w.reads)
			}
		})
	}
}

// The end of the chain is one word; only a complete one gives a record.
func TestPartTwoNamesTheEndOfTheChain(t *testing.T) {
	cases := map[string]struct {
		raw  map[string]string
		word string
	}{
		"halted":           {map[string]string{"phase": "Running", "failedStep": "parent-release", "autoRetryStep": "parent-release", "autoRetryHalted": "true"}, chainHalted},
		"failed":           {map[string]string{"phase": "Failed", "failedStep": "parent-release"}, chainFailed},
		"will be repeated": {map[string]string{"phase": "Failed", "failedStep": "parent-release", "autoRetryStep": "parent-release"}, chainNotEnded},
		"held":             {map[string]string{"phase": "Running", "currentStep": "parent-release"}, chainNotEnded},
		"no status at all": {nil, chainNotEnded},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			w.raw = c.raw
			run, _, err := w.run()
			if !errors.Is(err, errChain) || run != nil || len(w.records()) > 0 || w.chain() != c.word || w.app != "" {
				t.Errorf("chain %q err %v records %v; want %q and no record", w.chain(), err, w.records(), c.word)
			}
		})
	}
}

// A console that ends every session gets a bounded number of sign-ins.
func TestPartTwoDoesNotAskForAMailAtEveryRead(t *testing.T) {
	w := newPartTwoWorld(t)
	w.shutOut = true
	run, _, err := w.run()
	if !errors.Is(err, errChain) || run != nil || w.chain() != chainNotEnded || w.n != 1+partTwoSignIns {
		t.Errorf("chain %q, %d sign-ins, err %v; want %q after %d", w.chain(), w.n, err, chainNotEnded, 1+partTwoSignIns)
	}
}

// A part one of another run, candidate or release does not join, and is refused
// before the first sign-in.
func TestPartTwoRefusesAnotherPartOne(t *testing.T) {
	edit := func(w *partTwoWorld, change func(map[string]any), seal bool) {
		w.editPartial(change)
		if seal {
			w.seal()
		}
	}
	cases := map[string]func(*partTwoWorld){
		"another candidate":   func(w *partTwoWorld) { w.cfg.CandidateID = "candidate-2" },
		"another environment": func(w *partTwoWorld) { w.cfg.Env = "other" },
		"changed on the way": func(w *partTwoWorld) {
			edit(w, func(d map[string]any) { d["result"] = "PASS "; d["steps"] = nil }, false)
		},
		"without a seal":              func(w *partTwoWorld) { w.cfg.PartialSHA256 = "" },
		"another run id":              func(w *partTwoWorld) { edit(w, func(d map[string]any) { d["run_id"] = "run-2" }, true) },
		"another suite":               func(w *partTwoWorld) { edit(w, func(d map[string]any) { d["suite_git_sha"] = "ff" }, true) },
		"a whole record":              func(w *partTwoWorld) { edit(w, func(d map[string]any) { delete(d, "part") }, true) },
		"another set of capabilities": func(w *partTwoWorld) { w.cfg.Capabilities = "multi-region" },
		"a check of both that part one never judged": func(w *partTwoWorld) {
			w.file(w.cfg.Manifest, map[string]any{"schema": ManifestSchema, "checks": []any{map[string]any{"id": "FND-G04", "state": StateRequired,
				"runs_in": []string{"cloud"}, "part": "both", "implementation": "tests/acceptance/sovereign/internal/suite/x.go"}}})
		},
		"no file": func(w *partTwoWorld) { w.cfg.Partial += "x" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			change(w)
			run, _, err := w.run()
			if !errors.Is(err, ErrJoin) || run != nil || w.n != 0 || len(w.records()) > 0 {
				t.Errorf("err %v, %d sign-ins, records %v; want ErrJoin before the first sign-in", err, w.n, w.records())
			}
		})
	}
}

// A check of both parts passes only when it passed in both.
func TestJoinKeepsTheWorseResult(t *testing.T) {
	for _, c := range []struct{ one, two, want string }{{Pass, Pass, Pass}, {Fail, Pass, Fail}, {Pass, Fail, Fail}, {Pass, Skip, Skip}, {Skip, Pass, Skip},
		{Pass, "ERROR", "ERROR"}, {"ERROR", Fail, "ERROR"}, {"NOT-MEASURED", Skip, "NOT-MEASURED"}} {
		if got := worseCheck(CheckResult{Status: c.one}, CheckResult{Status: c.two}).Status; got != c.want {
			t.Errorf("%s and %s give %s, want %s", c.one, c.two, got, c.want)
		}
	}
}

// Part two does not start with a login to a cluster, inside a cluster, or with
// a session it did not sign in for.
func TestPartTwoRefusesALoginToACluster(t *testing.T) {
	login := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(login, []byte("clusters:\n- cluster: {server: https://x}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	good := Config{Part: PartTwo, Partial: "p", PartialSHA256: "s", Manifest: "m", RunIn: string(RunInCloud)}
	none := func(string) string { return "" }
	if err := checkPart(good, none); err != nil {
		t.Fatalf("a part two without a login is refused: %v", err)
	}
	env := func(name, value string) func(string) string {
		return func(k string) string {
			if k == name {
				return value
			}
			return ""
		}
	}
	cases := map[string]struct {
		change func(*Config)
		env    func(string) string
	}{
		"kubeconfig a":    {func(c *Config) { c.KubeconfigA = login }, none},
		"kubeconfig b":    {func(c *Config) { c.KubeconfigB = login }, none},
		"workload region": {func(c *Config) { c.WorkloadKubeconfig = login }, none},
		"KUBECONFIG":      {func(*Config) {}, env("KUBECONFIG", login)},
		"in a cluster":    {func(*Config) {}, env("KUBERNETES_SERVICE_HOST", "192.0.2.1")},
		"a session":       {func(c *Config) { c.Session = "s" }, none},
		"no partial":      {func(c *Config) { c.Partial = "" }, none},
		"no seal":         {func(c *Config) { c.PartialSHA256 = "" }, none},
		"in itself":       {func(c *Config) { c.RunIn = string(RunInSelf) }, none},
	}
	for name, c := range cases {
		cfg := good
		c.change(&cfg)
		if err := checkPart(cfg, c.env); err == nil {
			t.Errorf("%s: part two starts", name)
		}
	}
	if err := checkPart(Config{}, env("KUBECONFIG", login)); err != nil {
		t.Errorf("a whole run is refused: %v", err)
	}
}

// The command reaches part two without a login: it stops at the partial record
// that is not there.
func TestExecuteReachesPartTwo(t *testing.T) {
	t.Setenv("KUBECONFIG", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	w := newPartTwoWorld(t)
	w.cfg.Partial = filepath.Join(t.TempDir(), "none.partial.json")
	if _, err := Execute(context.Background(), w.cfg, io.Discard); !errors.Is(err, ErrJoin) {
		t.Errorf("got %v, want the refused join", err)
	}
}

// An installation cannot speak for its own parent.
func TestParentConsoleIsAnother(t *testing.T) {
	for console, ok := range map[string]bool{"": true, worldParent: true, "https://console.sovereign.test": false,
		"https://api.sovereign.test/sovereign": false, "http://console.parent.test": false} {
		if err := parentIsAnother(Config{Console: "https://console.sovereign.test", ParentConsole: console}); (err == nil) != ok {
			t.Errorf("%q: %v", console, err)
		}
	}
}

// The Application is removed when the journey fails in the middle, and a
// refused create leaves nothing to remove.
func TestPartTwoRemovesItsApplication(t *testing.T) {
	w := newPartTwoWorld(t)
	w.cfg.InstallTimeout = time.Minute
	w.regions = []string{"ra", "rb"}
	w.createStatus = http.StatusConflict
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if run.Journeys[partTwoJourney] != Fail || w.deletes != 0 {
		t.Errorf("a refused create: P2 %s, %d deletes", run.Journeys[partTwoJourney], w.deletes)
	}

	w = newPartTwoWorld(t)
	deps := w.deps()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleep := deps.sleep
	deps.sleep = func(c context.Context, d time.Duration) error {
		w.mu.Lock()
		cut := w.app != "" // the run is cut right after the create
		w.mu.Unlock()
		if cut {
			cancel()
		}
		return sleep(c, d)
	}
	_, err = executePartTwo(ctx, w.cfg, io.Discard, deps)
	if w.deletes != 1 || w.app != "" {
		t.Errorf("the cut run left the Application %q (%d deletes, err %v)", w.app, w.deletes, err)
	}
}

// addChart adds a release to those part one recorded.
func addChart(doc map[string]any, region, namespace, release string) {
	art := doc["artifacts"].(map[string]any)
	art["charts"] = append(art["charts"].([]any), map[string]any{"region": region, "namespace": namespace, "release": release, "chart": "c", "version": "1.0.0", "pinned": ""})
}

// What an Organization removed between the parts is no fault of the installation.
func TestPartTwoExcusesAnOrganizationsOwnRelease(t *testing.T) {
	w := newPartTwoWorld(t)
	w.editPartial(func(d map[string]any) { addChart(d, "rb", "own", "app") })
	w.seal()
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if s := w.step(run, "every region still runs"); s.Status != Pass || !slices.Equal(s.Evidence["gone_in_organizations"].([]string), []string{"rb/own/app"}) {
		t.Errorf("%s %s %v", s.Status, s.Error, s.Evidence)
	}
}

// A kubelet that speaks a few minutes later is waited for.
func TestPartTwoWaitsForANodesNextWord(t *testing.T) {
	w := newPartTwoWorld(t)
	w.rows["node"][1]["status"] = nodeStatus("True", w.clk.Add(-7*time.Minute))
	w.heardIn = 4 * time.Minute
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if s := w.step(run, "answers for every region"); s.Status != Pass {
		t.Errorf("%s: %s", s.Status, s.Error)
	}
}

// Both wordings of the mail are known; mails of others, a console that is busy
// and a refused code do not end the only part two.
func TestPartTwoSignsInPastDisturbances(t *testing.T) {
	cases := map[string]struct {
		codes  int
		change func(*partTwoWorld)
	}{
		"the notification service's wording": {3, func(w *partTwoWorld) { w.form = "notice" }},
		"mails of others all the time":       {3, func(w *partTwoWorld) { w.foreign = true }},
		"the first code refused":             {4, func(w *partTwoWorld) { w.refuse = 1 }},
		"no answer at first":                 {3, func(w *partTwoWorld) { w.busy = 2 }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newPartTwoWorld(t)
			w.readsToEnd = 0
			w.kid = worldNewKey
			c.change(w)
			run, _, err := w.run()
			if err != nil {
				t.Fatal(err)
			}
			if s := w.step(run, "after the end of the chain"); s.Status != Pass || w.n != c.codes {
				t.Errorf("%s %s, %d codes, want %d", s.Status, s.Error, w.n, c.codes)
			}
		})
	}
}

func TestNamesConsole(t *testing.T) {
	const base = "https://console.a.test/sovereign"
	for text, want := range map[string]bool{
		"Enter it at https://console.a.test/sovereign/login\r\n":      true,
		"<a>https://console.a.test/sovereign/login</a>":               true,
		"at https://console.a.test/sovereign/login.":                  true,
		"Someone asked to sign in to a.test with this mail address.":  true,
		"Someone asked to sign in to A.test.":                         true,
		"Someone asked to sign in to a.test.example with":             false,
		"Someone asked to sign in to b.a.test with":                   false,
		"Someone asked to sign in with this mail address, not a.test": false,
		"at https://console.a.test/login":                             false,
		"at https://console.a.test/sovereign/login/other":             false,
		"at https://console.a.test/sovereign/login-other":             false,
	} {
		if got := namesConsole(text, base); got != want {
			t.Errorf("%q: %t", text, got)
		}
	}
}
