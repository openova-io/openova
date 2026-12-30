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

// A clean end: every step of part two passes but the clauses that only a login
// to a cluster can judge, and those say so and are no pass.
func TestPartTwoJudgesACleanEnd(t *testing.T) {
	w := newPartTwoWorld(t)
	run, out, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, s := range run.Steps {
		switch {
		case s.Status == Pass:
		case s.Status == Skip && strings.HasPrefix(s.Error, "NOT JUDGED: "):
			open = append(open, s.Journey)
		default:
			t.Errorf("%s %s is %s: %s", s.ID, s.Name, s.Status, s.Error)
		}
	}
	if want := []string{parentHoldsNothingID, independenceProofID, independenceProofID, parentSilentID}; !slices.Equal(open, want) {
		t.Errorf("not judged: %v, want %v", open, want)
	}
	want := map[string]string{"SOV-G01": Pass, zeroTouchHandoverID: Pass, "FND-G04": Pass, frontDoorsID: Pass,
		parentHoldsNothingID: Skip, independenceProofID: Skip, parentSilentID: Skip}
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
	for _, k := range []string{"part", "logins", "region_ips", "organization_namespaces", "peer_logins"} {
		if _, there := doc[k]; there {
			t.Errorf("the record carries the field %s of the partial record", k)
		}
	}
	if !strings.Contains(out, "part two") {
		t.Error("nothing printed")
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
	cases := []struct {
		name, step, status, why string
		change                  func(*partTwoWorld)
	}{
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
		{"no record of the key", "signs sessions with one key", Skip, sessionKeyInUse, drop(sessionKeyInUse)},
		{"region down for the session", "region rb refuses the session", Skip, "session of now", func(w *partTwoWorld) { w.regionDown["198.51.100.2"] = true }},
		{"old login accepted", "API server of region ra refuses", Fail, "HTTP 200", func(w *partTwoWorld) { w.apiStatus, w.apiBody = 200, `{"kind":"NamespaceList"}` }},
		{"old login known but forbidden", "API server of region rb refuses", Fail, "HTTP 403", func(w *partTwoWorld) { w.apiStatus = 403 }},
		{"second login accepted", "refuses the login the parent had for the first region", Fail, "HTTP 200", func(w *partTwoWorld) { w.peerStatus = 200 }},
		{"second login not given to the gate", "refuses the login the parent had for the first region", Skip, "is not given to this gate", func(w *partTwoWorld) {
			w.editPartial(func(d map[string]any) { delete(d, "peer_logins") })
			w.seal()
		}},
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

// A pause that the request asked for moves the deadline by its own length.
func TestPartTwoCountsTheAskedPause(t *testing.T) {
	w := newPartTwoWorld(t)
	w.record["startedAt"] = at(w.clk.Add(-5 * time.Hour))
	w.raw[holdRequestedKey], w.raw[holdStartedKey], w.raw[holdUntilKey] = "2", at(w.clk.Add(-3*time.Hour)), at(w.clk.Add(-time.Hour))
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if s := w.step(run, "the hand-over ended complete"); s.Status != Pass {
		t.Errorf("%s: %s", s.Status, s.Error)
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
			w.file(w.cfg.OwnerMailbox, map[string]any{"address": worldOwner, "imap": "imap.test:993", "password": worldPassword, "session": "x"})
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
	good := Config{Part: runPartTwo, Partial: "p", PartialSHA256: "s", Manifest: "m", RunIn: string(RunInCloud)}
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

// Without --part a run selects what it selected before.
func TestSelectForPart(t *testing.T) {
	w := newPartTwoWorld(t)
	m, err := LoadManifest(w.cfg.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	for part, want := range map[string]int{"": 6, runPartOne: 0, runPartTwo: 6} {
		got, err := selectForPart(m, Config{Part: part, Manifest: w.cfg.Manifest, RunIn: string(RunInCloud)})
		if err != nil || len(got) != want {
			t.Errorf("part %q: %d checks, %v; want %d", part, len(got), err, want)
		}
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

// A login is recorded only when the region takes it.
func TestWorkingLogin(t *testing.T) {
	w := newPartTwoWorld(t)
	sleep := func(context.Context, time.Duration) error { return nil }
	for status, want := range map[int]bool{http.StatusOK: true, http.StatusForbidden: true, http.StatusUnauthorized: false, http.StatusBadGateway: false} {
		w.peerStatus = status
		digest, why := workingLogin(context.Background(), w.cfg.OldLogins, "rb.peer.kubeconfig", sleep)
		if (digest != "") != want || (why == "") != want {
			t.Errorf("HTTP %d: digest %q, %q", status, digest, why)
		}
	}
	if digest, why := workingLogin(context.Background(), w.cfg.OldLogins, "ra.peer.kubeconfig", sleep); digest != "" || why != "" {
		t.Errorf("no file: %q %q", digest, why)
	}
}
