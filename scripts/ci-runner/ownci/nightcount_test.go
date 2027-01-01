package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// judge lets the gate of a new night say result with these checks, and returns the record after the poll.
func (l *nightLab) judge(result, checks string) *nightRecord {
	l.t.Helper()
	l.deps = nil
	night := l.at(nightJudging)
	night.CreatedAt = l.clock
	l.ok(l.save(night))
	l.git["show refs/heads/main:docs/ledger/gates.yaml"] = "checks"
	l.git[".checks "+l.path("gates.yaml")] = `[{"id":"L1","runs_in":["local","cloud"]},{"id":"L2","runs_in":["local"]}]`
	l.git["refs/heads/main docs/ledger/acceptance/"] = "docs/ledger/acceptance/hw9-1.json\n"
	l.git["show refs/heads/main:docs/ledger/acceptance/hw9-1.json"] = `{"deployment_id":"` + nightNew + `","result":"` + result + `","finished_at":"2027-01-02","checks":[` + checks + `]}`
	l.log.Reset()
	l.started = nil
	l.ok(l.poll())
	r, err := l.current()
	l.ok(err)
	return r
}

// A night in which no test ran says nothing about the release: whatever the gate calls it, no reader of
// its record or of its line takes it for a green one.
func TestANightInWhichNoTestRanIsNeverGreen(t *testing.T) {
	const skipped = `{"id":"L2","state_at_run":"required","status":"SKIP"},{"id":"L1","state_at_run":"required","status":"SKIP"},{"id":"P","state_at_run":"pending","status":"FAIL"}`
	for _, c := range []struct{ name, result, checks, line string }{
		{"discovery failed", "FAIL", skipped, "UNKNOWN\tred=-\tleft-out=-\tunknown=-\tnot-run=2\t\tL1 L2\n"},
		{"all skipped and the gate says PASS", "PASS", skipped, "UNKNOWN\tred=-\tleft-out=-\tunknown=-\tnot-run=2\t\tL1 L2\n"},
		{"a record without a check", "PASS", "", "UNKNOWN\tred=-\tleft-out=-\tunknown=-\tnot-run=0\t\t\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.judge(c.result, c.checks)
			if r.Verdict != "UNKNOWN" || !strings.Contains(r.Why, "no required test ran") || !strings.Contains(r.Why, c.result) {
				t.Errorf("the record says %q (%s)", r.Verdict, r.Why)
			}
			if s := l.log.String(); !strings.Contains(s, "judged UNKNOWN") || !strings.Contains(s, "no required test ran") {
				t.Errorf("the poll says %q", s)
			}
			// It is held like a red one, not taken away at once like a green one.
			if r.State != nightJudged || len(l.started) != 0 {
				t.Errorf("the state is %s, started %v", r.State, l.started)
			}
			l.log.Reset()
			l.ok(l.counts())
			if !strings.HasSuffix(l.log.String(), c.line) {
				t.Errorf("counts prints %q, want %q", l.log, c.line)
			}
		})
	}
}

// A test that was skipped is named, in a night that is otherwise green or red.
func TestARequiredTestThatDidNotRunIsNamed(t *testing.T) {
	l := newNightLab(t).seeded()
	r := l.judge("PASS", `{"id":"L1","state_at_run":"required","status":"PASS"},{"id":"L2","state_at_run":"required","status":"SKIP"},{"id":"P","state_at_run":"pending","status":"SKIP"}`)
	if r.Verdict != "PASS" || r.Count.Ran != 1 || !slices.Equal(r.Count.NotRun, []string{"L2"}) {
		t.Errorf("the record is %+v, its count %+v", r, r.Count)
	}
	if s := l.log.String(); !strings.Contains(s, "1 required tests did not run: L2") {
		t.Errorf("the poll says %q", s)
	}
	l.log.Reset()
	l.ok(l.counts())
	if !strings.HasSuffix(l.log.String(), "PASS\tred=0\tleft-out=0\tunknown=0\tnot-run=1\t\tL2\n") {
		t.Errorf("counts prints %q", l.log)
	}
}

// The pull requests of a night are those since the last night in which tests ran, and a test that night
// did not run is not known: a round before it may have left it out.
func TestTheCountStartsFromANightWhoseTestsRan(t *testing.T) {
	l := newNightLab(t).seeded()
	past := func(day, candidate, verdict string, c *nightCount) {
		id := "n202612" + day + "-0123456789ab"
		at, err := time.Parse("20060102", "202612"+day)
		l.ok(err)
		l.ok(writeNight(l.path("history", id+".json"), &nightRecord{ID: id, Mark: nightMarkPrefix + id, State: nightRemoved, Candidate: candidate, CreatedAt: at, Verdict: verdict, Count: c}))
	}
	past("30", "20261230T030405Z-1111111", "FAIL", &nightCount{Ran: 5, NotRun: []string{"L2"}})
	past("31", "20261231T030405Z-2222222", "UNKNOWN", &nightCount{NotRun: []string{"L1", "L2"}})
	l.git["log --format=%s 1111111..abcdef0"] = "" // no pull request
	r := l.judge("FAIL", `{"id":"L1","state_at_run":"required","status":"FAIL"},{"id":"L2","state_at_run":"required","status":"FAIL"}`)
	if !slices.Equal(r.Count.Unknown, []string{"L2"}) || len(r.Count.names()) != 0 {
		t.Errorf("the count is %+v", r.Count)
	}
}
