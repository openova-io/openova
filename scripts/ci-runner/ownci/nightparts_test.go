package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// store lays the flight store of the run with the facts given: "name=value".
func (l *nightLab) store(run string, facts ...string) {
	l.t.Helper()
	s := filepath.Join(l.keys, "flight")
	refuse := func(code int, format string, a ...any) int {
		l.t.Fatalf(format, a...)
		return code
	}
	if _, err := os.Lstat(s); err != nil {
		flightBegin(s, run, io.Discard, refuse)
	}
	for _, f := range facts {
		name, v, _ := strings.Cut(f, "=")
		flightPut(s, run, name, "-", strings.NewReader(v), refuse)
	}
}

// pausing is a night whose flight handed over an installation that pauses 14 hours before its release.
func (l *nightLab) pausing() *nightRecord {
	l.t.Helper()
	r := l.at(nightInstalled)
	r.CreatedAt, r.ReadyAt = l.clock.Add(-2*time.Hour), l.clock
	r.Gate = []string{"flight_run=f", "env=hw9", "deployment_id=" + nightNew, "part=one", "hold_hours=14"}
	l.ok(l.save(r))
	l.git["refs/heads/main docs/ledger/acceptance/"] = ""
	l.store("f", "deployment_id="+nightNew, "part=one")
	return r
}

func (l *nightLab) sealed(until, from string) {
	l.store("f", "partial_sha256=0a", "hold_until="+until, "part_two_from="+from, "partial_record=x")
}

func (l *nightLab) answered(result string) {
	l.git["show refs/heads/main:docs/ledger/gates.yaml"] = "checks"
	l.git[".checks "+l.path("gates.yaml")] = `[{"id":"C1","runs_in":["cloud"]}]`
	l.git["refs/heads/main docs/ledger/acceptance/"] = "docs/ledger/acceptance/hw9-1.json\n"
	l.git["show refs/heads/main:docs/ledger/acceptance/hw9-1.json"] = `{"deployment_id":"` + nightNew + `","result":"` + result + `","finished_at":"2027-01-04T00:00:00Z","checks":[{"id":"C1","state_at_run":"required","status":"` + result + `"}]}`
}

const lineTwo = "release-gate.yaml flight_run=f env=hw9 deployment_id=" + nightNew + " part=two hold_hours=14"

// The clock of the lab is 2027-01-02 19:00 UTC; the pause ends the next day at 09:00.
func TestANightThatPausesIsJudgedByPartTwo(t *testing.T) {
	for _, c := range []struct {
		name, from string
		starts     time.Time
	}{
		{"no check needs an age", "none", time.Date(2027, 1, 3, 5, 0, 0, 0, time.UTC)},
		{"a check needs an older installation", "2027-01-04T00:30:00Z", time.Date(2027, 1, 4, 0, 30, 0, 0, time.UTC)},
		{"that age comes inside the pause", "2027-01-03T01:00:00Z", time.Date(2027, 1, 3, 5, 0, 0, 0, time.UTC)},
	} {
		for _, result := range []string{"PASS", "FAIL"} {
			t.Run(c.name+", "+result, func(t *testing.T) {
				l := newNightLab(t).seeded()
				r := l.pausing()
				l.ok(l.poll())
				if !strings.HasSuffix(l.lastStart(), "part=one hold_hours=14") || l.state() != nightJudging {
					t.Fatalf("part one: %q, %s", l.lastStart(), l.state())
				}
				// Part one took the parent's kubeconfig with it: part two is not given it.
				l.ok(os.Remove(filepath.Join(l.keys, "parent-kubeconfig")))
				l.sealed("2027-01-03T09:00:00Z", c.from)
				for _, at := range []time.Time{l.clock.Add(5 * time.Hour), c.starts.Add(-time.Minute)} {
					l.clock = at
					l.log.Reset()
					l.ok(l.poll())
					if len(l.started) != 1 || l.state() != nightPaused || !strings.Contains(l.log.String(), c.starts.Format(time.DateTime)) {
						t.Fatalf("at %s: started %v, %s, said %q", at, l.started, l.state(), l.log)
					}
				}
				l.clock = c.starts
				l.ok(l.poll())
				if l.lastStart() != lineTwo || l.state() != nightJudgingTwo {
					t.Fatalf("part two: %q, %s", l.lastStart(), l.state())
				}
				l.clock = l.clock.Add(6 * time.Hour)
				l.answered(result)
				l.ok(l.poll())
				got, err := l.current()
				l.ok(err)
				if got.Verdict != result || got.HasFailed {
					t.Fatalf("the night ends as %+v", got)
				}
				if result == "PASS" {
					if l.lastStart() != "release-night-end.yaml night="+r.ID {
						t.Fatalf("after a green part two: %q", l.lastStart())
					}
					return
				}
				// A red one stands from its judgment on, however old it was then.
				if got.State != nightJudged || len(l.started) != 2 {
					t.Fatalf("a red installation: %s, started %v", got.State, l.started)
				}
				if end := got.holdEnd(nil); end.Sub(l.clock) != nightHold || !end.Before(got.partTwoBy()) {
					t.Errorf("it stands until %s; its key until %s", end, got.partTwoBy())
				}
			})
		}
	}
}

func TestAPartTwoThatNeverAnswersEndsTheNightAsFailed(t *testing.T) {
	failed := func(l *nightLab, why string) {
		l.t.Helper()
		if r, _ := l.current(); r.State != nightFailed || !r.HasFailed || !strings.Contains(r.Why, why) {
			l.t.Fatalf("the night is %s (%s), want failed: %s", r.State, r.Why, why)
		}
		n := len(l.started)
		l.ok(l.poll())
		if len(l.started) != n {
			l.t.Fatalf("a failed night started %q", l.lastStart())
		}
	}
	paused := func(t *testing.T) *nightLab {
		l := newNightLab(t).seeded()
		l.pausing()
		l.ok(l.poll())
		l.sealed("2027-01-03T09:00:00Z", "none")
		l.ok(l.poll())
		l.clock = time.Date(2027, 1, 3, 6, 0, 0, 0, time.UTC)
		return l
	}
	t.Run("part two ends twice without a record", func(t *testing.T) {
		l := paused(t)
		l.ok(l.poll())
		l.ok(l.poll()) // killed: once more
		if len(l.started) != 3 || l.lastStart() != lineTwo {
			t.Fatalf("started %d, %q", len(l.started), l.lastStart())
		}
		l.ok(l.poll())
		failed(l, "ended 2 times without a record")
	})
	t.Run("its login is gone and nobody lays it again", func(t *testing.T) {
		l := paused(t)
		l.ok(os.Remove(filepath.Join(l.keys, "owner-mailbox")))
		for l.clock.Before(time.Date(2027, 1, 5, 18, 59, 0, 0, time.UTC)) {
			l.ok(l.poll())
			if l.state() != nightPaused || len(l.started) != 1 {
				t.Fatalf("%s: %s, started %v", l.clock, l.state(), l.started)
			}
			l.clock = l.clock.Add(time.Hour)
		}
		l.clock = time.Date(2027, 1, 5, 19, 0, 0, 0, time.UTC)
		l.ok(l.poll())
		failed(l, "gave no answer until 2027-01-05 19:00:00 UTC")
	})
	t.Run("the machine restarted in the pause: its memory is empty", func(t *testing.T) {
		l := paused(t)
		l.ok(os.RemoveAll(filepath.Join(l.keys, "flight")))
		l.ok(l.poll())
		failed(l, "holds no sealed part one")
	})
	t.Run("part two refused the sealed record and ended the store", func(t *testing.T) {
		l := paused(t)
		l.ok(l.poll())
		l.ok(os.RemoveAll(filepath.Join(l.keys, "flight")))
		l.ok(l.poll())
		failed(l, "part two of the gate ended without a record on main")
	})
	t.Run("another flight's store is there", func(t *testing.T) {
		l := paused(t)
		l.ok(os.RemoveAll(filepath.Join(l.keys, "flight")))
		l.store("g", "partial_sha256=0b", "hold_until=2027-01-03T09:00:00Z", "part_two_from=none")
		l.ok(l.poll())
		failed(l, "begun by run g")
	})
	for name, c := range map[string]struct{ until, from, why string }{
		"part one sealed nothing":             {"", "", "sealed no record"},
		"the end of the pause cannot be read": {"soon", "none", `but "soon"`},
		"the age cannot be read":              {"2027-01-03T09:00:00Z", "later", `but "later"`},
		"the age comes after its logins end":  {"2027-01-03T09:00:00Z", "2027-01-06T00:00:00Z", "its logins end at"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newNightLab(t).seeded()
			l.pausing()
			l.ok(l.poll())
			if c.until != "" {
				l.sealed(c.until, c.from)
			}
			l.ok(l.poll())
			failed(l, c.why)
		})
	}
}

// Without a pause the gate is one whole run, as before, and nothing of the store is asked.
func TestANightWithoutAPauseHasNoPartTwo(t *testing.T) {
	for _, part := range []string{"part=", "env=hw9"} {
		l := newNightLab(t).seeded()
		r := l.pausing()
		r.Gate = []string{"flight_run=f", part, "hold_hours="}
		l.ok(l.save(r))
		l.ok(os.Remove(filepath.Join(l.keys, "owner-mailbox"))) // a whole run starts without it
		l.ok(l.poll())
		if l.lastStart() != "release-gate.yaml flight_run=f "+part+" hold_hours=" {
			t.Fatalf("the gate: %q", l.lastStart())
		}
		l.sealed("2027-01-03T09:00:00Z", "none")
		l.ok(l.poll())
		if got, _ := l.current(); got.State != nightFailed || got.Why != "the gate ended without a record on main" {
			t.Fatalf("without a record: %s, %s", got.State, got.Why)
		}
	}
}

// No flight starts beside a store: the one a dead part of the gate left ends with its night, and only that one.
func TestANightEndsTheStoreOfItsOwnFlight(t *testing.T) {
	for run, stays := range map[string]bool{"f": false, "g": true} {
		l := newNightLab(t).seeded()
		r := l.at(nightRemoving)
		r.Gate = []string{"flight_run=f", "part=one"}
		l.ok(l.save(r))
		l.store(run, "partial_record=x")
		report := filepath.Join(t.TempDir(), "s")
		writeFile(t, report, `{"leftoverCount":0}`)
		l.ok(l.removed(r.ID, report))
		if _, err := os.Lstat(filepath.Join(l.keys, "flight")); (err == nil) != stays || l.state() != "" {
			t.Errorf("the store of run %s: %v, the night is %q", run, err, l.state())
		}
	}
}

// Part one reads the mailbox file as part two does: without it the step waits and the run is not refused.
func TestANightsPartOneWaitsForTheMailboxFile(t *testing.T) {
	l := newNightLab(t).seeded()
	l.pausing()
	box := filepath.Join(l.keys, "owner-mailbox")
	l.ok(os.Rename(box, box+".away"))
	l.ok(l.poll())
	if len(l.started) != 0 || l.state() != nightInstalled || !strings.Contains(l.log.String(), "owner-mailbox") {
		t.Fatalf("started %v, %s, said %q", l.started, l.state(), l.log)
	}
	l.ok(os.Rename(box+".away", box))
	l.ok(l.poll())
	if len(l.started) != 1 || l.state() != nightJudging {
		t.Fatalf("started %v, %s", l.started, l.state())
	}
}

// A record that an older runner wrote names no time of the hand-over: the start of the night stands for it.
func TestTheLoginsOfAnOlderNightRecordEndEarlierNeverLater(t *testing.T) {
	at := time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC)
	if got := (&nightRecord{CreatedAt: at}).partTwoBy(); !got.Equal(at.Add(loginLife)) {
		t.Errorf("without a hand-over: %s", got)
	}
}

// A person may send part two by hand while the night is paused. Its record on main is the night's result, whether
// the store is still there or that run has ended it, and no second part two starts beside it.
func TestAPausedNightTakesTheRecordOfAPartTwoSentByHand(t *testing.T) {
	for _, store := range []bool{true, false} {
		for result, state := range map[string]string{"PASS": nightJudged, "FAIL": nightJudged} {
			l := newNightLab(t).seeded()
			l.pausing()
			l.ok(l.poll())
			l.sealed("2027-01-03T09:00:00Z", "none")
			l.ok(l.poll())
			l.clock = time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)
			l.answered(result)
			if !store {
				l.ok(os.RemoveAll(filepath.Join(l.keys, "flight")))
			}
			l.ok(l.poll())
			r, err := l.current()
			l.ok(err)
			if r.Verdict != result || r.HasFailed || result == "FAIL" && r.State != state || l.lastStart() == lineTwo {
				t.Errorf("store %v, %s: %s (%s), verdict %q, started %v", store, result, r.State, r.Why, r.Verdict, l.started)
			}
		}
	}
}

// A request that part one sealed with a broken value fails its own night and nothing after it: once its log is
// read and it is removed, the next night starts.
func TestOneNightsBrokenValueDoesNotStopTheNextNight(t *testing.T) {
	l := newNightLab(t).seeded()
	r := l.pausing()
	l.ok(l.poll())
	l.sealed("soon", "none")
	l.ok(l.poll())
	if got, _ := l.current(); got.State != nightFailed {
		t.Fatalf("the night is %s", got.State)
	}
	l.ok(l.end(r, nightRemoved, ""))
	l.clock = l.clock.AddDate(0, 0, 1)
	l.ok(l.poll())
	if got, _ := l.current(); got == nil || got.ID == r.ID || got.State != nightStarted {
		t.Fatalf("the next night: %+v, said %q", got, l.log)
	}
}
