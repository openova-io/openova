package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mainLine is main as the state machine sees it: the commits in their order, each named by its
// letter; an upper-case one changes a path of the test.
type mainLine string

func (l mainLine) between(from, to string) ([]change, error) {
	var out []change
	for _, c := range l[strings.Index(string(l), from)+1 : strings.Index(string(l), to)+1] {
		if c >= 'A' && c <= 'Z' {
			out = append(out, change{Commit: string(c), Subject: "change " + string(c)})
		}
	}
	return out, nil
}

// mainStep is one poll: the head of main then, how the run it finds ended ("" for none in flight),
// and the run it starts ("" for none).
type mainStep struct{ head, ended, starts string }

func TestMainIsJudgedPerBatchAndARedNamesItsChange(t *testing.T) {
	const g, r, n = mainGreen, mainRed, mainNoVerdict
	for _, c := range []struct {
		name  string
		line  mainLine
		steps []mainStep
		held  string // what the last step says of a release; "" when none is held
	}{
		{"one run for a batch, none for merges that change nothing of the test", "ABCDefG", []mainStep{
			{"A", "", "head A"}, {"D", g, "head D"}, {"D", g, ""}, {"f", "", ""}, {"G", "", "head G"}, {"G", g, ""},
		}, ""},
		{"one change in the batch: its second red names it", "AbCd", []mainStep{
			{"A", "", "head A"}, {"d", g, "head d"}, {"d", r, "confirm C"}, {"d", r, ""}, {"d", "", ""},
		}, "broken by C (change C)"},
		{"several changes: the runs in between find it", "ABCDEFGH", []mainStep{
			{"A", "", "head A"}, {"H", g, "head H"}, {"H", r, "search E"}, {"H", r, "search C"}, {"H", g, "search D"},
			{"H", g, "confirm E"}, {"H", r, ""},
		}, "broken by E (change E)"},
		{"held while the search goes on", "ABCD", []mainStep{
			{"A", "", "head A"}, {"D", g, "head D"}, {"D", r, "search C"}, {"D", g, "confirm D"},
		}, "broken after C and not after D"},
		{"a red by chance names nobody and lifts the hold", "AB", []mainStep{
			{"A", "", "head A"}, {"B", g, "head B"}, {"B", r, "confirm B"}, {"B", g, ""},
		}, ""},
		{"no change is left: the red commit itself runs again, and its green lifts the hold", "AbCd", []mainStep{
			{"A", "", "head A"}, {"d", g, "head d"}, {"d", r, "confirm C"}, {"d", g, "again d"}, {"d", g, ""},
		}, ""},
		{"no change is left and the red commit is red again", "AbCd", []mainStep{
			{"A", "", "head A"}, {"d", g, "head d"}, {"d", r, "confirm C"}, {"d", g, "again d"}, {"d", r, ""}, {"d", "", ""},
		}, "no single change could be told"},
		{"a search misled by a red by chance goes on after the change it clears", "ABCDE", []mainStep{
			{"A", "", "head A"}, {"E", g, "head E"}, {"E", r, "search C"}, {"E", r, "search B"}, {"E", r, "confirm B"},
			{"E", g, "search D"}, {"E", g, "confirm E"}, {"E", r, ""},
		}, "broken by E (change E)"},
		{"the new head and the search take turns, a green head ends both", "ABCDEFG", []mainStep{
			{"A", "", "head A"}, {"E", g, "head E"}, {"F", r, "search C"}, {"F", g, "head F"}, {"G", r, "search D"}, {"G", g, "head G"}, {"G", g, ""},
		}, ""},
		{"named, then repaired", "ABC", []mainStep{
			{"A", "", "head A"}, {"B", g, "head B"}, {"B", r, "confirm B"}, {"C", r, "head C"}, {"C", g, ""},
		}, ""},
		{"named, and the next batch is still red", "ABC", []mainStep{
			{"A", "", "head A"}, {"B", g, "head B"}, {"B", r, "confirm B"}, {"C", r, "head C"}, {"C", r, ""},
		}, "main is red at C, broken by B (change B)"},
		{"no verdict is not red and runs again", "AB", []mainStep{
			{"A", "", "head A"}, {"B", g, "head B"}, {"B", n, ""}, {"B", "", "head B"}, {"B", g, ""},
		}, ""},
		{"no verdict in the search leaves the hold", "AB", []mainStep{
			{"A", "", "head A"}, {"B", g, "head B"}, {"B", r, "confirm B"}, {"B", n, ""}, {"B", "", "confirm B"},
		}, "broken after A and not after B"},
		{"red at the first run: no green commit to search from", "AB", []mainStep{
			{"A", "", "head A"}, {"A", r, "confirm A"}, {"A", r, ""},
		}, "since before the first run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var s mainState
			now := time.Unix(1_800_000_000, 0)
			for i, st := range c.steps {
				now = now.Add(2 * time.Minute)
				if st.ended == "" && i > 0 {
					now = now.Add(mainRetryMax) // the pause after a run without a verdict is over
				}
				if (s.Run != nil) != (st.ended != "") {
					t.Fatalf("step %d: a run in flight: %v", i, s.Run)
				}
				if s.Run != nil {
					if _, err := s.record(st.ended, now, c.line.between); err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
				}
				commit, why, err := s.next(st.head, now, c.line.between)
				if err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				if got := strings.TrimSpace(why + " " + commit); got != st.starts {
					t.Fatalf("step %d: starts %q, want %q; state %+v", i, got, st.starts, s)
				}
				if commit != "" {
					s.Run = &mainRun{Commit: commit, Why: why}
				}
			}
			said, held := s.held()
			if held != (c.held != "") || !strings.Contains(said, c.held) {
				t.Errorf("held %v: %q, want %q", held, said, c.held)
			}
		})
	}
}

// How a run ended, from its results: only a job's own failure is red.
func TestMainVerdictOfARun(t *testing.T) {
	const sel = "run\tw.yaml\tone\thost\tone\t-\t-\tx\n"
	for _, c := range []struct{ name, sel, state, log, want string }{
		{"passed", sel, "success", "", mainGreen},
		{"failed", sel, "failure", "[ownci] result failure after 9s\n", mainRed},
		{"failed in its case after a pull that says so", sel, "failure", "(failed twice in x)\n[ownci] result failure after 9s\n", mainRed},
		{"failed twice in a setup step", sel, "failure", "[ownci] result failure after 9s (failed twice in Pull the images)\n", mainNoVerdict},
		{"failed, its log is gone", sel, "failure", "-", mainRed},
		{"stopped", sel, "error", "", mainNoVerdict},
		{"pending", sel, "pending", "", mainNoVerdict},
		{"no result", sel, "", "", mainNoVerdict},
		{"no job selected", "", "", "", mainNoVerdict},
		{"no folder", "none", "", "", mainNoVerdict},
	} {
		dir := t.TempDir()
		j := mainJudge{dir: dir, wf: "w.yaml"}
		if c.sel != "none" {
			put(t, j.recordPath(), dir+"\n", 0o600)
			put(t, filepath.Join(dir, "selection.tsv"), c.sel, 0o600)
		}
		if c.log != "-" {
			put(t, filepath.Join(dir, "log"), c.log, 0o600)
		}
		if c.state != "" {
			put(t, filepath.Join(dir, "results.tsv"), fmt.Sprintf("w.yaml\tone\t%s\t9\t%s\t1\tone\t1\n", c.state, filepath.Join(dir, "log")), 0o600)
		}
		if got, err := j.verdict(); err != nil || got != c.want {
			t.Errorf("%s: %q, %v, want %q", c.name, got, err, c.want)
		}
	}
}

// The command on a real clone: the test's own path filter decides what a batch is, the state
// outlives the call, and -hold names the change.
func TestMainJudgeOnAClone(t *testing.T) {
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skip("no yq here")
	}
	ci := t.TempDir()
	src := filepath.Join(ci, "repo.git")
	put(t, filepath.Join(src, ".github", "workflows", "w.yaml"),
		"name: w\non:\n  pull_request:\n    paths: ['a/**', '!a/*.md']\njobs:\n  one:\n    runs-on: x\n    steps:\n      - run: 'true'\n", 0o600)
	gitIn(t, src, "init", "-q", "-b", "main")
	commitIn(t, src, "base")
	tests, active := filepath.Join(ci, "main-tests.txt"), filepath.Join(ci, "active")
	put(t, tests, "# a comment\nw.yaml\n", 0o600)
	call := func(args ...string) (string, int) {
		var out strings.Builder
		code := runMainJudge(append([]string{"-ci", ci, "-tests", tests}, args...), &out, &out)
		return out.String(), code
	}
	// poll ends the run in flight as told and returns the commit the next one starts on.
	run := 0
	poll := func(state string) string {
		t.Helper()
		if state != "" {
			run++
			d := filepath.Join(ci, fmt.Sprint("run-", run))
			put(t, filepath.Join(d, "selection.tsv"), "run\tw.yaml\tone\thost\tone\t-\t-\tx\n", 0o600)
			put(t, filepath.Join(d, "results.tsv"), "w.yaml\tone\t"+state+"\t9\t-\t1\tone\t1\n", 0o600)
			put(t, filepath.Join(ci, "main", "judge", "w.run"), d+"\n", 0o600)
		}
		put(t, active, "", 0o600)
		out, code := call("-active", active)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		_, start, ok := strings.Cut(out, "start w.yaml ")
		if !ok {
			return ""
		}
		commit, unit, _ := strings.Cut(strings.TrimSpace(start), " ")
		if unit != "ownci-main-w-"+commit[:12] {
			t.Fatalf("unit %q", unit)
		}
		put(t, active, unit+".service\n", 0o600)
		if out, code := call("-active", active); code != 0 || out != "" {
			t.Fatalf("a poll while the run goes on: exit %d, %q", code, out)
		}
		return commit
	}
	merge := func(path string) string {
		put(t, filepath.Join(src, path), path, 0o600)
		return commitIn(t, src, "change "+path+" (#7)")
	}

	if out, code := call("-hold"); code != 1 || !strings.Contains(out, "has no green run yet") {
		t.Errorf("before the first run: exit %d, %q", code, out)
	}
	if got := poll(""); got != gitIn(t, src, "rev-parse", "HEAD") {
		t.Fatalf("the first run is on %q", got)
	}
	if got := poll("success"); got != "" {
		t.Fatalf("a run without a merge: %s", got)
	}
	merge("b/x")
	merge("a/read.md")
	if got := poll(""); got != "" {
		t.Fatalf("a run for paths the test does not select: %s", got)
	}
	bad := merge("a/x")
	merge("a/y")
	head := merge("b/y")
	if got := poll(""); got != head {
		t.Fatalf("the batch runs on %q, want its head %s", got, head)
	}
	for _, state := range []string{"failure", "failure"} { // the head, then the change itself
		if got := poll(state); got != bad {
			t.Fatalf("after a %s the next run is on %q, want %s", state, got, bad)
		}
		if out, code := call("-hold"); code != 1 {
			t.Fatalf("not held while main is red: exit %d, %q", code, out)
		}
	}
	if got := poll("failure"); got != "" {
		t.Fatalf("a run after the change is named: %s", got)
	}
	if out, code := call("-hold"); code != 1 || !strings.Contains(out, "broken by "+bad[:12]+" (change a/x (#7))") {
		t.Errorf("exit %d, %q, want the hold to name %s", code, out, bad)
	}
	if got := merge("a/x2"); poll("") != got {
		t.Error("the repair is not run")
	}
	poll("success")
	if out, code := call("-hold"); code != 0 {
		t.Errorf("held after a green main: exit %d, %q", code, out)
	}
	put(t, filepath.Join(ci, "main", "judge", "w.json"), "{", 0o600)
	if out, code := call("-hold"); code != 2 {
		t.Errorf("a state that cannot be read does not hold: exit %d, %q", code, out)
	}
}

// Each test of main-tests.txt is an install check: else a round of a pull request waits for it.
func TestMainTestsAreInstallChecks(t *testing.T) {
	tests, err := readLines(filepath.Join("..", "main-tests.txt"))
	if err != nil || len(tests) == 0 {
		t.Fatalf("main-tests.txt: %v, %v", tests, err)
	}
	host, err := readLines(filepath.Join("..", "host-jobs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	installs := installChecks(host, nil, false)
	for _, wf := range tests {
		if !contains(installs, wf) {
			t.Errorf("%s is judged on main, but no install check of host-jobs.txt", wf)
		}
	}
}

// What poll.sh starts: run-main.sh -commit runs the test on that commit, not on main's head, through
// host-run.sh and without a status, and writes its run folder down; a commit that is not on main runs nothing.
func TestRunMainRunsTheCommitItIsGiven(t *testing.T) {
	dir := t.TempDir()
	ci, src, here, bin := filepath.Join(dir, "ci"), filepath.Join(dir, "gh"), filepath.Join(dir, "here"), filepath.Join(dir, "bin")
	put(t, filepath.Join(src, "f"), "1", 0o600)
	gitIn(t, src, "init", "-q", "-b", "main")
	first := commitIn(t, src, "first")
	commitIn(t, src, "second")
	gitIn(t, src, "checkout", "-q", "-b", "other")
	other := commitIn(t, src, "not merged")
	gitIn(t, src, "checkout", "-q", "main")
	put(t, filepath.Join(ci, "x"), "", 0o600)
	gitIn(t, ci, "clone", "-q", "--bare", src, "repo.git")
	put(t, filepath.Join(here, "run-main.sh"), strings.ReplaceAll(slurp(t, filepath.Join("..", "run-main.sh")), "/var/lib/ci", ci), 0o600)
	put(t, filepath.Join(here, "host-run.sh"), "echo \"$2 dry=$OWNCI_DRY $(git -C \"$1/src\" rev-parse HEAD)\" >> \"$D/ran\"\n", 0o600)
	put(t, filepath.Join(bin, "curl"), "#!/bin/sh\n", 0o700)
	put(t, filepath.Join(bin, "jq"), "#!/bin/sh\n", 0o700)
	put(t, filepath.Join(bin, "ownci"), "#!/bin/sh\n[ \"$1\" != select ] || printf 'run\\ta.yaml\\tj\\thost\\tj\\t-\\t-\\tx\\n'\n", 0o700)
	record := filepath.Join(dir, "record")
	run := func(commit string) (string, int) {
		return runScript("sh \"$D/here/run-main.sh\" -commit "+commit+" a.yaml", bin, "D="+dir, "OWNCI_MAIN_PLACE=1", "OWNCI_MAIN_RECORD="+record)
	}
	if out, code := run(first); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if got, want := slurp(t, filepath.Join(dir, "ran")), "a.yaml dry=true "+first+"\n"; got != want {
		t.Errorf("ran %q, want %q", got, want)
	}
	if got := slurp(t, filepath.Join(strings.TrimSpace(slurp(t, record)), "head.env")); !strings.Contains(got, "HEAD_SHA="+first) {
		t.Errorf("the folder written down holds %q", got)
	}
	if out, code := run(other); code == 0 || !strings.Contains(out, "is not on main") {
		t.Errorf("a commit that is not on main: exit %d, %s", code, out)
	}
}

// The way to another machine keeps the run without statuses.
func TestLightRemoteTakesTheDryRunAlong(t *testing.T) {
	if !strings.Contains(slurp(t, filepath.Join("..", "light-remote.sh")), "--setenv=OWNCI_DRY='${OWNCI_DRY:-}'") {
		t.Error("light-remote.sh starts a run of main on another machine without OWNCI_DRY: it would post statuses")
	}
}
