package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	rc1 = "20270101T010000Z-1111111"
	rc2 = "20270101T020000Z-2222222"
	rc3 = "20270101T030000Z-3333333"
)

// standLab is a runner's folder with a copy of the repository (three candidates on main), and
// stand-ins for the dispatch and for GitHub.
type standLab struct {
	t       *testing.T
	s       *standing
	repo    string
	out     bytes.Buffer
	commits map[string]string
	pulls   map[string]string // the texts GitHub has; a number that is missing is not answered
	args    []string          // what was dispatched
	seen    []string          // the state and step the record named when a dispatch began
	during  func(n int)       // runs while dispatch n runs
	result  map[int]string    // of dispatch n: red, exit, no row, no end; green otherwise
}

func newStandLab(t *testing.T) *standLab {
	l := &standLab{t: t, commits: map[string]string{}, pulls: map[string]string{}, result: map[int]string{}}
	ci := t.TempDir()
	l.repo = filepath.Join(ci, "repo.git")
	if err := os.MkdirAll(filepath.Join(ci, "push"), 0o750); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ci, "init", "-q", "-b", "main", l.repo)
	l.file("docs/ledger/plan.yaml", "packages:\n  - {id: T-1, flips: [G-1]}\n  - {id: T-2, flips: [G-1]}\n  - {id: T-3}\n  - {id: T-4}\n  - {id: T-5, flips: [G-2]}\n")
	l.file("docs/ledger/gates.yaml", "checks:\n  - {id: G-1, state: required, runs_in: [cloud]}\n  - {id: G-2, state: required, runs_in: [cloud], delivered_by: T-5}\n"+
		"  - {id: G-3, state: required, runs_in: [ci], implemented_by: T-4}\n")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	l.s = &standing{ci: ci, out: &l.out, dispatch: l.dispatch,
		now: func() time.Time { now = now.Add(time.Second); return now },
		pullText: func(n string) (string, error) {
			if text, ok := l.pulls[n]; ok {
				return text, nil
			}
			return "", errors.New("HTTP 502")
		}}
	return l
}

func (l *standLab) file(path, text string) {
	l.t.Helper()
	p := filepath.Join(l.repo, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		l.t.Fatal(err)
	}
	put(l.t, p, text, 0o600)
}

// cut commits a message on the current branch and stages a candidate of it.
func (l *standLab) cut(id, message string) string {
	l.t.Helper()
	c := commitIn(l.t, l.repo, message)
	gitIn(l.t, l.repo, "branch", "rc/"+id)
	l.commits[id] = c
	l.stage(id)
	return c
}

func (l *standLab) stage(line string) {
	l.t.Helper()
	p := filepath.Join(l.s.ci, "push", "staged")
	old, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		l.t.Fatal(err)
	}
	put(l.t, p, string(old)+line+"\n", 0o600)
}

func (l *standLab) dispatch(args []string, log string, _ *os.File) error {
	l.args = append(l.args, strings.Join(args, " "))
	n := len(l.args)
	r := l.record()
	l.seen = append(l.seen, r.State+" "+r.Step+" "+r.Target)
	if l.during != nil {
		l.during(n)
	}
	dir := l.t.TempDir()
	state, end := "success", chainDone
	switch l.result[n] {
	case "red":
		state = "failure"
	case "no row":
		state = "pending"
	case "no end":
		end = ""
	}
	put(l.t, filepath.Join(dir, "selection.tsv"), "run\t"+standingWorkflow+"\tone\tfull\tone\t-\t-\tx\n", 0o600)
	put(l.t, filepath.Join(dir, "results.tsv"), standingWorkflow+"\t\tstart\t0\tl\t1\t\n"+standingWorkflow+"\tone\t"+state+"\t1\tl\t1\tone\n", 0o600)
	put(l.t, log, fmt.Sprintf("10:00:00 run-push: dispatch of %s x=y on main's head abc, run %s\n%s", standingWorkflow, dir, end), 0o600)
	if l.result[n] == "exit" {
		return errors.New("exit status 1")
	}
	return nil
}

func (l *standLab) record() *standingRecord {
	l.t.Helper()
	r, err := l.s.load()
	if err != nil || r == nil {
		l.t.Fatalf("no record: %v", err)
	}
	return r
}

func (l *standLab) do(want int, verb string, more ...string) {
	l.t.Helper()
	arg := append(more, "", "", "")
	var commits []string
	if len(more) > 3 {
		commits = more[3:]
	}
	if code, err := l.s.verb(verb, arg[0], arg[1], arg[2], commits); code != want || err != nil {
		l.t.Fatalf("%s: exit %d (%v), want %d\n%s", verb, code, err, want, l.out.String())
	}
}

func (l *standLab) begin() { l.t.Helper(); l.do(standingOK, "begin", "stand", rc1) }

// is compares the state, what the installation stands on and the number of dispatches, and holds
// the text for a person to the same facts.
func (l *standLab) is(state, on string, dispatches int) *standingRecord {
	l.t.Helper()
	r := l.record()
	if r.State != state || r.StandsOn != on || r.Commit != l.commits[on] || len(l.args) != dispatches {
		l.t.Fatalf("state %s on %s (%s) after %d dispatches, want %s on %s after %d\n%s", r.State, r.StandsOn, r.Commit, len(l.args), state, on, dispatches, l.out.String())
	}
	text, err := os.ReadFile(l.s.path("STANDING.md"))
	if err != nil {
		l.t.Fatal(err)
	}
	for _, w := range []string{"stand: " + state, "rc/" + on, r.Commit, "why: " + r.Reason} {
		if r.Reason == "" || !strings.Contains(string(text), w) {
			l.t.Fatalf("the text for a person does not say %q:\n%s", w, text)
		}
	}
	return r
}

func TestStandingTakesTheNewestCandidateInPlace(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.do(standingIdle, "due") // nobody has begun
	l.do(standingIdle, "follow")
	l.begin()
	l.do(standingIdle, "due")
	l.cut(rc2, "two")
	l.cut(rc3, "three")
	l.stage("20990101T000000Z-zzzzzzz") // no id of a candidate
	l.do(standingOK, "due")
	l.do(standingOK, "follow")
	l.is(stFollowing, rc3, 3)
	d := "-dispatch " + standingWorkflow + " candidate_id=" + rc3 + " env=stand execution=parent step="
	if got, want := strings.Join(l.args, "|"), d+"update|"+d+"gate|"+d+"gate"; got != want {
		t.Errorf("dispatched\n%s\nwant\n%s", got, want)
	}
	if got, want := strings.Join(l.seen, "|"), "updating update "+rc3+"|gating gate 1 "+rc3+"|gating gate 2 "+rc3; got != want {
		t.Errorf("the record during the steps: %s, want %s", got, want)
	}
	l.do(standingIdle, "due")
	l.do(standingIdle, "follow")
	l.is(stFollowing, rc3, 3)
	history, err := os.ReadFile(l.s.path("history.log"))
	if err != nil || strings.Count(string(history), "\n") != 5 {
		t.Errorf("the history has not one line per change (%v):\n%s", err, history)
	}
}

func TestStandingNeverRunsTwoUpdatesAtOnce(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	l.during = func(int) {
		for _, verb := range []string{"follow", "due", "resume", "begin", "done"} {
			if code, err := l.s.verb(verb, "stand", rc1, "x", nil); !errors.Is(err, errLocked) {
				t.Fatalf("%s beside a step that runs: exit %d, %v", verb, code, err)
			}
		}
	}
	l.do(standingOK, "follow")
	l.is(stFollowing, rc2, 3)
}

// The process a step started outlives this program: the lock is still held.
func TestStandingLockLivesAsLongAsTheStep(t *testing.T) {
	l := newStandLab(t)
	here, end := t.TempDir(), filepath.Join(t.TempDir(), "end")
	put(t, filepath.Join(here, "run-push.sh"),
		"echo \"$OWNCI_PUSH_BESIDE $OWNCI_STANDING_LOCKED $*\"\n( while [ ! -e '"+end+"' ]; do sleep 0.05; done ) &\n", 0o600)
	lock, err := l.s.lock()
	if err != nil {
		t.Fatal(err)
	}
	log := l.s.path("log", "x.log")
	if err := runPush(here)([]string{"-dispatch", "x"}, log, lock); err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	_, err = l.s.lock()
	put(t, end, "", 0o600)
	if !errors.Is(err, errLocked) {
		t.Fatalf("the lock is free while a process of the step lives: %v", err)
	}
	if b, _ := os.ReadFile(log); string(b) != "1 1 -dispatch x\n" { //nolint:gosec // G304: a file of the test
		t.Errorf("run-push.sh got %q", b)
	}
	for i := 0; ; i++ {
		if again, err := l.s.lock(); err == nil {
			_ = again.Close()
			return
		}
		if i == 200 {
			t.Fatal("the lock stays held after the step's last process ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestStandingNeverStartsAStepAgainWhoseRunDied(t *testing.T) {
	for _, state := range []string{stUpdating, stGating} {
		for _, verb := range []string{"due", "follow"} {
			l := newStandLab(t)
			l.cut(rc1, "one")
			l.begin()
			l.cut(rc2, "two")
			r := l.record()
			r.State, r.Target, r.Step = state, rc2, "update"
			if err := l.s.save(r); err != nil {
				t.Fatal(err)
			}
			l.do(map[string]int{"due": standingIdle, "follow": standingStopped}[verb], verb)
			l.do(standingIdle, "due")
			if r := l.is(stStopped, rc1, 0); !strings.Contains(r.Reason, "without a verdict") || r.Next == "" {
				t.Errorf("%s: %+v", state, r)
			}
		}
	}
}

func TestStandingStopsAtTheFirstStepThatIsNotGreen(t *testing.T) {
	for n := 1; n <= 3; n++ {
		for _, how := range []string{"red", "exit", "no row", "no end"} {
			l := newStandLab(t)
			l.cut(rc1, "one")
			l.begin()
			l.cut(rc2, "two")
			l.result[n] = how
			l.do(standingStopped, "follow")
			on := rc2
			if n == 1 {
				on = rc1 // a failed update moves nothing on the record
			}
			r := l.is(stStopped, on, n)
			if !strings.Contains(r.Reason, "the step "+standingSteps[n-1].name+" for rc/"+rc2) || r.Next == "" || r.Log == "" {
				t.Errorf("step %d %s: the record does not say what stopped: %+v", n, how, r)
			}
			// No later candidate is taken until a person says what the installation runs.
			l.cut(rc3, "three")
			l.do(standingIdle, "due")
			l.do(standingStopped, "follow")
			l.is(stStopped, on, n)
			if _, err := l.s.verb("resume", "", on, "", nil); err == nil {
				t.Error("resumed without a reason")
			}
			l.do(standingOK, "resume", "", on, "repaired by hand")
			l.result = nil
			l.do(standingOK, "follow")
			l.is(stFollowing, rc3, n+3)
		}
	}
}

func TestStandingHoldsBeforeAStepForAPerson(t *testing.T) {
	const none = "**What changes**\nThe step before the upgrade is gone.\n"
	for name, c := range map[string]struct {
		message, pull string
		held          bool
	}{
		"in the commit alone":           {"fix: x (#7)\n\nHand-Step: move the volume", none, true},
		"in the pull request alone":     {"fix: x (#7)", "Refs #1\r\n\r\n**Hand-Step:** move the volume\r\n", true},
		"a list item of a merge commit": {"Merge pull request #7 from x/y", "- hand step: move the volume", true},
		"in its own words":              {"fix: x (#7)", "## Before the upgrade\nmove the volume", true},
		"without a pull request":        {"fix: x\n\nHand-Step: move the volume", "", true},
		"none, said":                    {"fix: x (#7)", "Hand-Step: none\n\nBefore the upgrade nothing is needed", false},
		"none":                          {"fix: x (#7)", none, false},
	} {
		l := newStandLab(t)
		l.cut(rc1, "one")
		l.begin()
		l.pulls["7"] = c.pull
		sha := l.cut(rc2, c.message)
		l.cut(rc3, "three")
		if !c.held {
			l.do(standingOK, "follow")
			l.is(stFollowing, rc3, 3)
			continue
		}
		l.do(standingIdle, "follow")
		r := l.is(stHeld, rc1, 0)
		if !strings.Contains(r.Reason, sha) || !strings.Contains(r.Next, "-commit "+sha) {
			t.Errorf("%s: the record does not name the commit: %+v", name, r)
		}
		l.do(standingIdle, "due") // held stays held
		l.do(standingIdle, "follow")
		l.do(standingOK, "done", "", "", "moved", sha)
		l.do(standingOK, "follow")
		l.is(stFollowing, rc3, 3)
	}
}

// A step done does not release another one, and a newer candidate is held by the same step.
func TestStandingHoldsUntilEveryStepIsDone(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	a := commitIn(t, l.repo, "a\n\nHand-Step: first")
	b := l.cut(rc2, "b\n\nHand-Step: second")
	l.do(standingIdle, "follow")
	l.do(standingOK, "done", "", "", "did the first", a)
	l.do(standingIdle, "follow")
	if r := l.is(stHeld, rc1, 0); strings.Contains(r.Reason, a) || !strings.Contains(r.Reason, b) {
		t.Errorf("held by %s", r.Reason)
	}
	l.cut(rc3, "three")
	l.do(standingOK, "due")
	l.do(standingIdle, "follow")
	if r := l.is(stHeld, rc1, 0); r.Target != rc3 {
		t.Errorf("held before %s", r.Target)
	}
}

func TestStandingStartsNothingItCannotJudge(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "fix: x (#8)") // GitHub does not answer
	l.do(standingIdle, "follow")
	l.is(stFollowing, rc1, 0)
	l.do(standingOK, "due") // asked again
	l.pulls["8"] = "Hand-Step: move the volume"
	l.do(standingIdle, "follow")
	l.is(stHeld, rc1, 0)

	l = newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	gitIn(t, l.repo, "checkout", "-q", "--orphan", "other")
	l.cut(rc2, "work of another line")
	l.do(standingIdle, "follow")
	if r := l.is(stHeld, rc1, 0); !strings.Contains(r.Reason, "does not contain the commit") {
		t.Errorf("held by %s", r.Reason)
	}

	l = newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	r := l.record()
	r.Commit = strings.Repeat("a", 40)
	l.commits[rc1] = r.Commit
	if err := l.s.save(r); err != nil {
		t.Fatal(err)
	}
	l.stage(rc2) // and the candidate has no branch
	l.do(standingIdle, "follow")
	l.is(stHeld, rc1, 0)
	l.cut(rc3, "three")
	l.do(standingIdle, "follow")
	if r := l.is(stHeld, rc1, 0); !strings.Contains(r.Reason, "is not in the repository") {
		t.Errorf("held by %s", r.Reason)
	}
}

// No record, no step: neither with a record that cannot be written nor with one that cannot be read.
func TestStandingStartsNoStepWithoutItsRecord(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	blocked := l.s.path("standing.json.new")
	if err := os.Mkdir(blocked, 0o750); err != nil {
		t.Fatal(err)
	}
	if code, err := l.s.verb("follow", "", "", "", nil); code != standingNoGo || err == nil || len(l.args) != 0 {
		t.Errorf("exit %d (%v), %d dispatches with a record that cannot be written", code, err, len(l.args))
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	put(t, l.s.path("standing.json"), "{", 0o600)
	for _, verb := range []string{"due", "follow"} {
		if code, err := l.s.verb(verb, "", "", "", nil); code != standingNoGo || err == nil || len(l.args) != 0 {
			t.Errorf("%s: exit %d (%v), %d dispatches with a record that cannot be read", verb, code, err, len(l.args))
		}
	}
}

func TestAPersonStopsTheFollowing(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	l.during = func(n int) {
		if n == 1 {
			l.do(standingOK, "stop", "", "", "a flight takes it")
		}
	}
	l.do(standingStopped, "follow")
	if r := l.is(stStopped, rc2, 1); !strings.Contains(r.Reason, "a flight takes it") {
		t.Errorf("stopped by %s", r.Reason)
	}
	l.do(standingOK, "resume", "", rc2, "go on")
	if _, err := l.s.verb("begin", "stand", rc1, "", nil); err == nil {
		t.Error("begun again while it follows")
	}
	l.do(standingOK, "stop", "", "", "at rest")
	l.is(stStopped, rc2, 1)
	l.do(standingOK, "begin", "stand", rc1)
	l.is(stFollowing, rc1, 1)
}

// T-4 is validated by a check that does not run in the cloud, T-1 by both gate runs. T-2 has a
// later commit that is not deployed, T-3 has no check, the check of T-5 passed once only.
func TestStandingCountsTheTasks(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one\n\nRepair-Task: T-4")
	commitIn(t, l.repo, "a\n\nWork-Package: T-1")
	commitIn(t, l.repo, "b\n\nRepair-Task: T-2")
	l.cut(rc2, "c\n\nRepair-Task: T-3\nRepair-Task: T-5")
	commitIn(t, l.repo, "later\n\nRepair-Task: T-2\nWork-Package: PLAN")
	l.begin()
	if got, want := *l.record().Tasks, (standingTasks{Merged: 5, NotDeployed: 4, NotValidated: 4}); got != want {
		t.Fatalf("at the begin %+v, want %+v", got, want)
	}
	l.during = func(n int) {
		if n == 1 {
			return
		}
		second := []string{"", "", "FAIL", "PASS"}[n]
		l.file(fmt.Sprintf("docs/ledger/acceptance/stand-%d.json", n), fmt.Sprintf(`{"env": "stand", "started_at": "2027-01-01T0%d:00:00Z",
			"candidate": {"id": %q, "commit": %q}, "checks": [{"id": "G-1", "status": "PASS"}, {"id": "G-2", "status": %q}]}`, n, rc2, l.commits[rc2], second))
		commitIn(t, l.repo, "record")
	}
	l.do(standingOK, "follow")
	want := standingTasks{Merged: 5, NotDeployed: 1, NotValidated: 3, NoCheck: 1, Before: "4 not yet deployed, 4 not yet validated"}
	r := l.is(stFollowing, rc2, 3)
	if *r.Tasks != want {
		t.Errorf("after the round %+v, want %+v", *r.Tasks, want)
	}
	if text := r.text(); !strings.Contains(text, "Of 5 merged tasks 1 are not yet deployed here and 3 not yet validated") || !strings.Contains(text, want.Before) {
		t.Errorf("the text has no numbers:\n%s", text)
	}
}

func TestHandStepsOfAText(t *testing.T) {
	for text, want := range map[string]int{
		"Hand-Step: a\nHand-Step: b":                     2,
		"> * **Hand steps:** a":                          1,
		"Hand-Step: None.":                               0,
		"Hand-Step: none\nHand-Step: a":                  1,
		"### Upgrade notes\nx":                           1,
		"After the update: restart it":                   1,
		"Manual steps":                                   1,
		"The upgrade notes name no hand step: it is one": 0,
		"Handling of steps":                              0,
	} {
		if got := handSteps(text); len(got) != want {
			t.Errorf("%q names %q, want %d", text, got, want)
		}
	}
}
