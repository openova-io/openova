package main

// ownci main-judge: the long tests of main-tests.txt are judged on main, once per batch of
// merges. poll.sh calls it at every poll. For each test it reads how the test's last run ended,
// keeps what is known of main in <ci>/main/judge/<test>.json, and names the one run to start next
// ("start <workflow> <commit> <unit>" on standard output; everything else it says is a log line).
//
//   - A batch is every commit since the last one judged up to the one the newest release chain
//     builds (push/last-main; main's head before the first chain). It gets one run, on that commit,
//     when one of its commits changes a path the test's own pull_request filter selects; a batch
//     that touches none of them is as good as the commit before it. What is merged during a run
//     belongs to the next batch.
//   - A run is green (every selected job passed), red (a job of it failed) or no verdict (it was
//     stopped or lost, ran out of time, or failed twice in a setup step, which is the machine's or
//     a registry's fault). No verdict is never red: the test runs again, after a growing pause.
//   - After a red run the change that caused it lies between the last green commit and the red one.
//     The runs in between halve that range until one commit is left, and that commit is run once
//     more by itself: only a second red names it. A green there clears it, so a test that failed
//     once by chance names nobody. When that leaves no change, the red commit itself runs again:
//     only its own green takes its red back. While main moves on, a run of the search and a run of
//     the new head take turns.
//   - A green run of a newer main ends all of it.
//
// ownci main-judge -hold -commit <c> is asked before a release candidate is cut from c (run-push.sh).
// Exit 0 only when main is not red and each test has a GREEN run that covers c: a run of c, or of a
// commit with no change of the test's own paths between it and c, and no commit in that stretch is
// red by its latest run. Never run, running, stopped, out of time: not green, so held (exit 1). Exit 2
// when it cannot be read, which holds the cut too.
//
// A held cut with release=true (-cut) is written to push/held-cuts. Its commit is run before a newer
// one, and once the hold passes the poll prints "cut <unit> <arguments>": poll.sh starts it again.

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Why a run was started.
const (
	runHead    = "head"    // the newest commit of main: a new batch
	runSearch  = "search"  // a commit between the last green and the first red one
	runConfirm = "confirm" // the one commit that is left, once more
	runAgain   = "again"   // the red commit itself: no change of the test's paths explains its red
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
	mainResults   = 50               // the verdicts that are kept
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

// mainResult is the latest verdict of one commit's own runs, green or red.
type mainResult struct {
	Commit, Verdict string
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
	Results []mainResult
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
	next.Results = nil
	for _, r := range s.Results {
		if r.Commit != run.Commit {
			next.Results = append(next.Results, r)
		}
	}
	next.Results = append(next.Results, mainResult{run.Commit, verdict})
	next.Results = next.Results[max(0, len(next.Results)-mainResults):]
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
	case verdict == mainRed && run.Why == runAgain:
		next.Settled = true
		said = "red a second time at " + at + ", and no change of the test's own paths explains it"
	case verdict == mainRed:
		next.Bad = run.Commit
	case run.Commit == s.Red: // only the red commit's own green takes its red back
		said = "the red did not repeat: main is green at " + at + ", releases are no longer held by this test"
		next.clear(run.Commit)
	default: // green in the search: what broke main came later
		next.Good = run.Commit
		if run.Why != runSearch {
			next.Bad = s.Red
			said = "green at " + at + " the second time: that change is cleared"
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
	case 0:
		return s.Bad, runAgain, nil
	case 1:
		return cs[0].Commit, runConfirm, nil
	}
	return cs[(len(cs)-1)/2].Commit, runSearch, nil
}

// held says whether main is red by this test, and the words for it.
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
	if err != nil || len(out) == 0 {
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
	d, err := os.MkdirTemp("", "main-judge") // a hold and a poll may ask at once
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(d) }()
	f := filepath.Join(d, j.wf)
	if err := os.WriteFile(f, out, 0o600); err != nil {
		return nil, err
	}
	return yqJSON(f)
}

// contains says whether commit has old in its history (or is it).
func (j mainJudge) contains(commit, old string) (bool, error) {
	out, err := j.runGit("rev-list", "-n", "1", old, "^"+commit)
	return len(out) == 0, err
}

// commitOf is the full id of a commit of main.
func (j mainJudge) commitOf(rev string) (string, error) {
	out, err := j.runGit("rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(out))
	if on, err := j.contains("refs/heads/main", commit); err != nil || !on {
		return "", errors.Join(err, fmt.Errorf("%s is not on main", commit))
	}
	return commit, nil
}

// hold says whether a release from this commit is held by this test, and the words for it.
func (j mainJudge) hold(commit string) (string, bool, error) {
	s, err := j.read()
	if err != nil {
		return "", true, err
	}
	if s.Red != "" {
		said, _ := s.held()
		return said, true, nil
	}
	green, red := "", ""
	for _, r := range s.Results {
		after, err := j.between(r.Commit, commit)
		if err != nil {
			return "", true, err
		}
		before, err := j.between(commit, r.Commit)
		if err != nil {
			return "", true, err
		}
		switch {
		case len(after)+len(before) > 0:
		case r.Verdict == mainRed:
			red = r.Commit
		default:
			green = r.Commit
		}
	}
	switch {
	case red != "":
		return fmt.Sprintf("%.12s is not green: the last run of %.12s was red", commit, red), true, nil
	case green != "":
		return fmt.Sprintf("%.12s is green by the run of %.12s", commit, green), false, nil
	case s.Run != nil:
		return fmt.Sprintf("%.12s has no green run yet; the run of %.12s goes on", commit, s.Run.Commit), true, nil
	case s.NoRun > 0:
		return fmt.Sprintf("%.12s has no green run yet; the last %d run(s) gave no verdict", commit, s.NoRun), true, nil
	}
	return fmt.Sprintf("%.12s has no green run yet", commit), true, nil
}

// heads lists the commits a new run may be for, the most wanted first: those of the held cuts, the
// newest first, then the one the newest release chain builds.
func (j mainJudge) heads(ci string) ([]string, error) {
	cuts, err := readHeldCuts(ci)
	if err != nil {
		return nil, err
	}
	var hs []string
	for _, c := range slices.Backward(cuts) {
		hs = append(hs, c.commit)
	}
	last, err := readLines(filepath.Join(ci, "push", "last-main"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	rev := "refs/heads/main"
	if len(last) > 0 {
		rev = last[0]
	}
	h, err := j.commitOf(rev)
	return append(hs, h), err
}

// heldCut is one line of push/held-cuts: the commit the release is cut from, and the arguments of
// `run-push.sh -dispatch`.
type heldCut struct{ commit, args string }

func heldCutsPath(ci string) string { return filepath.Join(ci, "push", "held-cuts") }

func readHeldCuts(ci string) ([]heldCut, error) {
	lines, err := readLines(heldCutsPath(ci))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var cuts []heldCut
	for _, l := range lines {
		commit, args, _ := strings.Cut(l, " ")
		cuts = append(cuts, heldCut{commit, args})
	}
	return cuts, nil
}

// noteCut keeps push/held-cuts when a cut asks (under push.lock, so one at a time): a held one with
// release=true is written down, one that starts takes itself and every older one out.
func noteCut(j mainJudge, ci string, cut heldCut, held bool) error {
	cuts, err := readHeldCuts(ci)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, c := range cuts {
		drop := c == cut
		if !drop && !held {
			if drop, err = j.contains(cut.commit, c.commit); err != nil {
				return err
			}
		}
		if !drop {
			b.WriteString(c.commit + " " + c.args + "\n")
		}
	}
	if held && slices.Contains(strings.Fields(cut.args), "release=true") {
		b.WriteString(cut.commit + " " + cut.args + "\n")
	}
	tmp := heldCutsPath(ci) + ".new"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, heldCutsPath(ci))
}

func (j mainJudge) runGit(args ...string) ([]byte, error) {
	out, err := exec.Command("git", append([]string{"-C", j.git}, args...)...).Output() // #nosec G204 -- the runner's own clone, commits it read itself
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

// next is the state's next run: for the first of the wanted commits that has one.
func (j mainJudge) next(s *mainState, heads []string, now time.Time) (commit, why string, err error) {
	for _, h := range heads {
		if known := cmp.Or(s.Red, s.Green); known != "" {
			// A commit behind what is known is no new batch: only the search goes on.
			newer, err := j.contains(h, known)
			if err != nil {
				return "", "", err
			}
			if !newer {
				h = known
			}
		}
		if commit, why, err = s.next(h, now, j.between); commit != "" || err != nil {
			return commit, why, err
		}
	}
	return "", "", nil
}

// poll is one look at the test: the run that ended, then the run to start.
func (j mainJudge) poll(ci string, active map[string]bool, now time.Time, stdout io.Writer) error {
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
	heads, err := j.heads(ci)
	if err != nil {
		return err
	}
	commit, why, err := j.next(&s, heads, now)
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
	hold := fl.Bool("hold", false, "say whether a release from -commit is held (exit 1) and why")
	commit := fl.String("commit", "refs/heads/main", "with -hold: the commit the release is cut from")
	cut := fl.String("cut", "", "with -hold: the arguments of run-push.sh -dispatch of the cut that asks")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *tests == "" || fl.NArg() != 0 || (*hold == (*activeFile != "")) {
		_, _ = fmt.Fprintln(stderr, "usage: ownci main-judge [-ci <folder>] -tests <main-tests.txt> -active <file> | -hold [-commit <c>] [-cut <arguments>]")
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
	var js []mainJudge
	for _, wf := range wfs {
		js = append(js, mainJudge{dir: dir, git: filepath.Join(*ci, "repo.git"), wf: wf})
	}
	if *hold {
		c, err := js[0].commitOf(*commit)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
			return 2
		}
		code := mainHold(js, c, stdout, stderr)
		if *cut != "" {
			if err := noteCut(js[0], *ci, heldCut{c, *cut}, code != 0); err != nil {
				_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
				return 2
			}
		}
		return code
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
	for _, j := range js {
		if err := j.poll(*ci, active, time.Now(), stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "ownci main-judge: %s: %v\n", j.wf, err)
			code = 1
		}
	}
	cuts, err := readHeldCuts(*ci)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci main-judge:", err)
		return 1
	}
	for _, c := range slices.Backward(cuts) {
		if mainHold(js, c.commit, io.Discard, stderr) == 0 {
			_, _ = fmt.Fprintf(stdout, "cut ownci-push-%.8s-held %s\n", c.commit, c.args)
			break
		}
	}
	return code
}

func mainHold(js []mainJudge, commit string, stdout, stderr io.Writer) int {
	code := 0
	for _, j := range js {
		said, held, err := j.hold(commit)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "ownci main-judge: %s: %v\n", j.wf, err)
			code = 2
			continue
		}
		_, _ = fmt.Fprintf(stdout, "%s: %s\n", j.wf, said)
		if held && code == 0 {
			code = 1
		}
	}
	return code
}
