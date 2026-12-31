package main

// ownci main-judge: the long tests of main-tests.txt are judged on main, once per batch of
// merges. poll.sh calls it at every poll. For each test it reads how the test's last run ended,
// keeps what is known of main in <ci>/main/judge/<test>.json, and names the one run to start next
// ("start <workflow> <commit> <unit>" on standard output; everything else it says is a log line).
//
//   - A batch is every commit since the last one judged. It gets one run, on main's newest commit,
//     when one of its commits changes a path the test's own pull_request filter selects; a batch
//     that touches none of them is as good as the commit before it. Merges that arrive during a
//     run are the next batch.
//   - A run is green (every selected job passed), red (a job of it failed) or no verdict (it was
//     stopped or lost, ran out of time, or failed twice in a setup step, which is the machine's or
//     a registry's fault). No verdict is never red: the test runs again, after a growing pause.
//   - After a red run the change that caused it lies between the last green commit and the red one.
//     The runs in between halve that range until one commit is left, and that commit is run once
//     more by itself: only a second red names it. A green there clears it, so a test that failed
//     once by chance names nobody. While main moves on, a run of the search and a run of the new
//     head take turns.
//   - A green run of a newer main ends all of it.
//
// ownci main-judge -hold is asked before a release candidate is cut (run-push.sh): exit 1 while
// main is red by one of these tests, with the change that caused it; exit 2 when that cannot be
// read, which holds the cut too.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Why a run was started.
const (
	runHead    = "head"    // the newest commit of main: a new batch
	runSearch  = "search"  // a commit between the last green and the first red one
	runConfirm = "confirm" // the one commit that is left, once more
)

// How a run ended.
const (
	mainGreen     = "green"
	mainRed       = "red"
	mainNoVerdict = "no verdict"
)

const (
	mainRetryStep = 30 * time.Minute // the pause after a run without a verdict, times their number
	mainRetryMax  = 6 * time.Hour    // docker.io's rate limit is counted over six hours
)

// change is one commit of main's first-parent line.
type change struct {
	Commit, Subject string
	Paths           []string
}

func (c change) String() string { return fmt.Sprintf("%.12s (%s)", c.Commit, c.Subject) }

// mainRun is the run in flight.
type mainRun struct {
	Commit, Why, Unit string
}

// mainState is what is known of main by one test.
type mainState struct {
	Green   string   // the newest commit known to be good; "" before the first green
	Red     string   // the newest commit found red; "" while main is not red
	Good    string   // the search: the change lies after this commit ...
	Bad     string   // ... and is this one or an earlier one
	Named   string   // the change that caused the red, with its subject, after its second red
	Settled bool     // the search has ended: Named, or a red that is older than the first run
	Last    string   // why the last run was started
	Run     *mainRun // the run in flight
	NoRun   int      // runs without a verdict in a row
	After   int64    // no run before this time (Unix seconds)
	Judged  int64    // when the last verdict came (Unix seconds)
}

// record takes in how the run in flight ended and says it in words. between lists the changes that
// matter to the test after the first commit up to the second, the oldest first.
func (s *mainState) record(verdict string, now time.Time, between func(from, to string) ([]change, error)) (string, error) {
	run := *s.Run
	at := fmt.Sprintf("%.12s", run.Commit)
	if verdict == mainNoVerdict {
		s.Run = nil
		s.NoRun++
		pause := min(time.Duration(s.NoRun)*mainRetryStep, mainRetryMax)
		s.After = now.Add(pause).Unix()
		return fmt.Sprintf("the run of %s gave no verdict (%d in a row): it runs again after %s", at, s.NoRun, pause), nil
	}
	said := fmt.Sprintf("main is %s at %s", verdict, at)
	next := *s
	next.Run, next.NoRun, next.After, next.Judged, next.Last = nil, 0, 0, now.Unix(), run.Why
	switch {
	case run.Why == runHead && verdict == mainGreen:
		if s.Red != "" {
			said = "main is green again at " + at + ": releases are no longer held by this test"
		}
		next.clear(run.Commit)
	case run.Why == runHead:
		if s.Red == "" {
			next.Good, next.Bad, next.Named, next.Settled = s.Green, run.Commit, "", false
			said += ": releases are held, the change that caused it is searched for"
		}
		next.Red = run.Commit
	case verdict == mainRed && run.Why == runConfirm:
		next.Settled = true
		said = "red a second time at " + at + ": the red is older than the first run of this test on main"
		if s.Good != "" {
			cs, err := between(s.Good, run.Commit)
			if err != nil {
				return "", err
			}
			next.Named = at
			if len(cs) > 0 {
				next.Named = cs[len(cs)-1].String()
			}
			said = "red a second time: main was broken by " + next.Named
		}
	case verdict == mainRed:
		next.Bad = run.Commit
	default: // green in the search: what broke main came later
		next.Good = run.Commit
		if run.Why == runConfirm {
			next.Bad = s.Red
			said = "green at " + at + " the second time: that change is cleared"
		}
		cs, err := between(next.Good, next.Bad)
		if err != nil {
			return "", err
		}
		if len(cs) == 0 {
			said = "the red did not repeat: main is green at " + at + ", releases are no longer held by this test"
			next.clear(next.Bad)
		}
	}
	*s = next
	return said, nil
}

func (s *mainState) clear(green string) {
	s.Green, s.Red, s.Good, s.Bad, s.Named, s.Settled = green, "", "", "", "", false
}

// next names the commit to run next and why, or "" when there is nothing to run.
func (s *mainState) next(head string, now time.Time, between func(from, to string) ([]change, error)) (commit, why string, err error) {
	if s.Run != nil || now.Unix() < s.After {
		return "", "", nil
	}
	base := s.Green
	if s.Red != "" {
		base = s.Red
	}
	if base == "" {
		return head, runHead, nil
	}
	batch, err := between(base, head)
	if err != nil {
		return "", "", err
	}
	if len(batch) == 0 && s.Red == "" {
		s.Green = head
	}
	searching := s.Red != "" && !s.Settled
	if len(batch) > 0 && (!searching || s.Last != runHead) {
		return head, runHead, nil
	}
	if !searching {
		return "", "", nil
	}
	if s.Good == "" { // red at the first run: there is no green commit to search from
		return s.Bad, runConfirm, nil
	}
	cs, err := between(s.Good, s.Bad)
	if err != nil {
		return "", "", err
	}
	switch len(cs) {
	case 0: // the test's path filter itself changed in between: only a new head can say more
		s.Settled = true
		return "", "", nil
	case 1:
		return cs[0].Commit, runConfirm, nil
	}
	return cs[(len(cs)-1)/2].Commit, runSearch, nil
}

// held says whether releases are held by this test, and the words for it.
func (s *mainState) held() (string, bool) {
	switch {
	case s.Red == "" && s.Green == "":
		return "not judged on main yet", false
	case s.Red == "":
		return fmt.Sprintf("main is green up to %.12s", s.Green), false
	case s.Named != "":
		return fmt.Sprintf("main is red at %.12s, broken by %s", s.Red, s.Named), true
	case s.Settled && s.Good != "":
		return fmt.Sprintf("main is red at %.12s, broken after %.12s and not after %.12s; no single change could be told", s.Red, s.Good, s.Bad), true
	case s.Settled:
		return fmt.Sprintf("main is red at %.12s, since before the first run of this test", s.Red), true
	case s.Good == "":
		return fmt.Sprintf("main is red at %.12s, at the first run of this test", s.Red), true
	}
	return fmt.Sprintf("main is red at %.12s, broken after %.12s and not after %.12s; the change is searched for", s.Red, s.Good, s.Bad), true
}

// mainJudge is one call for one test.
type mainJudge struct {
	dir, git, wf string
}

func (j mainJudge) stem() string {
	return strings.TrimSuffix(strings.TrimSuffix(j.wf, ".yml"), ".yaml")
}
func (j mainJudge) statePath() string  { return filepath.Join(j.dir, j.stem()+".json") }
func (j mainJudge) recordPath() string { return filepath.Join(j.dir, j.stem()+".run") }

func (j mainJudge) read() (mainState, error) {
	var s mainState
	b, err := os.ReadFile(j.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s: %w", j.statePath(), err)
	}
	return s, nil
}

func (j mainJudge) write(s mainState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := j.statePath() + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, j.statePath())
}

// verdict reads the run whose folder run-main.sh wrote down (OWNCI_MAIN_RECORD).
func (j mainJudge) verdict() (string, error) {
	b, err := os.ReadFile(j.recordPath())
	if errors.Is(err, fs.ErrNotExist) {
		return mainNoVerdict, nil // it ended before it had a folder
	}
	if err != nil {
		return "", err
	}
	run := strings.TrimSpace(string(b))
	selected, err := readSelection(filepath.Join(run, "selection.tsv"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	rows, unexpanded, err := readResults(filepath.Join(run, "results.tsv"))
	if err != nil {
		return "", err
	}
	green := false
	for _, s := range selected {
		green = green || s.File == j.wf
	}
	for _, r := range rows {
		if r.Workflow != j.wf || passed(r.State) {
			continue
		}
		if r.State == "failure" && !failedInSetup(r.Log) {
			return mainRed, nil
		}
		green = false
	}
	if !green || len(withoutVerdict(rows, unexpanded, selected, j.wf)) > 0 {
		return mainNoVerdict, nil
	}
	return mainGreen, nil
}

// failedInSetup reads from a job's log whether it failed twice in a setup step (watch.go,
// setupStep). A log that cannot be read says nothing for the job: its failure counts.
func failedInSetup(log string) bool {
	lines, _ := readLines(log)
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "[ownci] result ") {
			return strings.Contains(lines[i], "(failed twice in ")
		}
	}
	return false
}

// between lists the first-parent commits of main after from up to to that change a path the
// workflow's pull_request filter selects (the filter as it stands at to) or the workflow itself.
func (j mainJudge) between(from, to string) ([]change, error) {
	if from == to {
		return nil, nil
	}
	out, err := j.runGit("-c", "core.quotePath=false", "log", "--first-parent", "-m", "--no-renames", "--reverse",
		"--name-only", "--format=%x00%H%x09%s", from+".."+to)
	if err != nil {
		return nil, err
	}
	raw, err := j.workflow(to)
	if err != nil {
		return nil, err
	}
	var cs []change
	for _, block := range strings.Split(string(out), "\x00") {
		head, paths, _ := strings.Cut(block, "\n")
		commit, subject, ok := strings.Cut(head, "\t")
		if !ok {
			continue
		}
		c := change{Commit: commit, Subject: subject}
		own := false
		for _, p := range strings.Split(paths, "\n") {
			if p != "" {
				c.Paths = append(c.Paths, p)
				own = own || p == ".github/workflows/"+j.wf
			}
		}
		sels, err := selectWorkflow(j.wf, raw, c.Paths, "main", "synchronize", nil)
		if err != nil {
			return nil, err
		}
		if own || (len(sels) > 0 && sels[0].Decision == "run") {
			cs = append(cs, c)
		}
	}
	return cs, nil
}

// workflow is the test's workflow file at a commit, in JSON.
func (j mainJudge) workflow(commit string) ([]byte, error) {
	out, err := j.runGit("show", commit+":.github/workflows/"+j.wf)
	if err != nil {
		return nil, err
	}
	f := filepath.Join(j.dir, j.wf)
	if err := os.WriteFile(f, out, 0o600); err != nil {
		return nil, err
	}
	return yqJSON(f)
}

func (j mainJudge) runGit(args ...string) ([]byte, error) {
	out, err := exec.Command("git", append([]string{"-C", j.git}, args...)...).Output() // #nosec G204 -- the runner's own clone, commits it read itself
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

// poll is one look at the test: the run that ended, then the run to start.
func (j mainJudge) poll(active map[string]bool, now time.Time, stdout io.Writer) error {
	s, err := j.read()
	if err != nil {
		return err
	}
	if s.Run != nil && active[s.Run.Unit] {
		return nil
	}
	say := func(format string, a ...any) {
		_, _ = fmt.Fprintf(stdout, "%s: %s\n", j.wf, fmt.Sprintf(format, a...))
	}
	if s.Run != nil {
		v, err := j.verdict()
		if err != nil {
			return err
		}
		said, err := s.record(v, now, j.between)
		if err != nil {
			return err
		}
		if err := j.write(s); err != nil {
			return err
		}
		say("%s", said)
	}
	head, err := j.runGit("rev-parse", "--verify", "refs/heads/main^{commit}")
	if err != nil {
		return err
	}
	commit, why, err := s.next(strings.TrimSpace(string(head)), now, j.between)
	if err != nil {
		return err
	}
	if commit != "" {
		// Before the start: a run is read only by the folder it writes down itself.
		if err := os.Remove(j.recordPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		s.Run = &mainRun{Commit: commit, Why: why, Unit: fmt.Sprintf("ownci-main-%s-%.12s", j.stem(), commit)}
	}
	if err := j.write(s); err != nil {
		return err
	}
	if commit != "" {
		say("runs on %.12s (%s)", commit, why)
		_, _ = fmt.Fprintf(stdout, "start %s %s %s\n", j.wf, commit, s.Run.Unit)
	}
	return nil
}

func runMainJudge(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("main-judge", flag.ContinueOnError)
	fl.SetOutput(stderr)
	ci := fl.String("ci", "/var/lib/ci", "the runner's folder")
	tests := fl.String("tests", "", "main-tests.txt")
	activeFile := fl.String("active", "", "file with the active units ownci-main-*, one per line")
	hold := fl.Bool("hold", false, "say whether releases are held (exit 1) and by which change")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *tests == "" || fl.NArg() != 0 || (*hold == (*activeFile != "")) {
		_, _ = fmt.Fprintln(stderr, "usage: ownci main-judge [-ci <folder>] -tests <main-tests.txt> -active <file> | -hold")
		return 2
	}
	wfs, err := readLines(*tests)
	if err == nil && len(wfs) == 0 {
		err = fmt.Errorf("%s names no test", *tests)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
		return 2
	}
	dir := filepath.Join(*ci, "main", "judge")
	if *hold {
		return mainHold(dir, wfs, stdout, stderr)
	}
	units, err := readLines(*activeFile)
	if err == nil {
		err = os.MkdirAll(dir, 0o750)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
		return 2
	}
	active := map[string]bool{}
	for _, u := range units {
		active[strings.TrimSuffix(strings.Fields(u)[0], ".service")] = true
	}
	code := 0
	for _, wf := range wfs {
		if err := (mainJudge{dir: dir, git: filepath.Join(*ci, "repo.git"), wf: wf}).poll(active, time.Now(), stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "ownci main-judge: %s: %v\n", wf, err)
			code = 1
		}
	}
	return code
}

func mainHold(dir string, wfs []string, stdout, stderr io.Writer) int {
	code := 0
	for _, wf := range wfs {
		s, err := (mainJudge{dir: dir, wf: wf}).read()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
			code = 2
			continue
		}
		said, held := s.held()
		_, _ = fmt.Fprintf(stdout, "%s: %s\n", wf, said)
		if held && code == 0 {
			code = 1
		}
	}
	return code
}
