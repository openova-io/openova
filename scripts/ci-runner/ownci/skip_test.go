package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The gate waits for every selected job but those a run recorded as skipped. These tests play rounds of
// this repository's own workflows through run-pr.sh as it stands, from the selection to its end.

// repoRound is a round that run-pr.sh played: what it posted, ran and recorded.
type repoRound struct {
	run       string
	selection string            // what its last gate was given
	posted    map[string]string // the statuses it wrote itself
	ran       []selJob          // the jobs of the workflows it handed to a machine
	all       []selJob          // the jobs selected for the head
	installs  map[string]bool   // the workflows the rule of host-jobs.txt skips
}

// toolHere builds ownci.
func toolHere(t *testing.T) string {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "ownci")
	build := exec.Command("go", "build", "-o", tool, ".") // #nosec G204 -- this package
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return tool
}

// playRound runs run-pr.sh from its selection on for a pull request that changes this path. Its
// workflows run nowhere: their names are noted. change edits the script first.
func playRound(t *testing.T, tool, path string, listed bool, change func(string) string) *repoRound {
	t.Helper()
	tree, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(tree, ".github", "workflows", "*.y*ml")); len(files) == 0 {
		t.Skip("no repository around scripts/ci-runner (the deploy build)")
	}
	_, script, ok := strings.Cut(slurp(t, filepath.Join("..", "run-pr.sh")), "\n# 2. Changed paths and the selection.\n")
	if !ok {
		t.Fatal("run-pr.sh: no selection")
	}
	if change != nil {
		script = change(script)
	}
	dir := t.TempDir()
	here, bin, ci := filepath.Join(dir, "here"), filepath.Join(dir, "bin"), filepath.Join(dir, "ci")
	run := runIn(t, filepath.Join(ci, "7", "head"), time.Now())
	put(t, filepath.Join(dir, "path"), path+"\n", 0o600)
	put(t, filepath.Join(dir, "tmp", "x"), "", 0o600)
	if listed {
		put(t, filepath.Join(ci, "queue", "install-prs"), "7\n", 0o600)
	}
	for _, f := range []string{"host-jobs.txt", "not-run.txt"} {
		put(t, filepath.Join(here, f), slurp(t, filepath.Join("..", f)), 0o600)
	}
	for _, f := range []string{"light-run.sh", "host-run.sh"} {
		put(t, filepath.Join(here, f), "echo \"$2\" >> \"$1/ran\"\n", 0o600)
	}
	put(t, filepath.Join(bin, "jq"), "#!/bin/sh\necho '{}'\n", 0o700)
	put(t, filepath.Join(bin, "git"), "#!/bin/sh\ncase \"$*\" in *merge-base*) echo base ;; *) cat '"+dir+"/path' ;; esac\n", 0o700)
	put(t, filepath.Join(bin, "ownci"), "#!/bin/sh\ncase \"$1\" in select | installs | skip) exec '"+tool+"' \"$@\" ;; esac\n"+
		"{ printf '%s\\t' \"$@\"; echo; } >> '"+dir+"/calls'\n", 0o700)
	out, code := runScript("set -eu; log() { :; }\n"+strings.ReplaceAll(script, "/var/lib/ci", ci), bin,
		"run="+run, "work="+filepath.Dir(run), "tmp="+filepath.Join(dir, "tmp"), "CI="+ci, "here="+here, "src="+tree, "pr=7", "only=",
		"REPO=o/r", "head_sha=head", "base_sha=base", "base_ref=main", "PARALLEL=10")
	if code != 0 {
		t.Fatalf("%s: exit %d: %s", path, code, out)
	}

	r := &repoRound{run: run, posted: map[string]string{}, installs: map[string]bool{}}
	for l := range strings.Lines(slurp(t, filepath.Join(dir, "calls"))) {
		f := strings.Split(l, "\t")
		after := func(flag string) string {
			if i := slices.Index(f, flag); i >= 0 {
				return f[i+1]
			}
			return ""
		}
		switch f[0] {
		case "status":
			r.posted[after("-context")] = after("-state")
		case "gate":
			r.selection = after("-select")
		}
	}
	if r.all, err = readSelection(filepath.Join(run, "selection-all.tsv")); err != nil {
		t.Fatal(err)
	}
	ran := strings.Fields(slurp(t, filepath.Join(run, "ran")))
	for _, j := range r.all {
		if slices.Contains(ran, j.File) {
			r.ran = append(r.ran, j)
		}
	}
	lines := func(args ...string) []string {
		var o, e bytes.Buffer
		if c := runInstalls(append(args, "-host-jobs", filepath.Join("..", "host-jobs.txt")), &o, &e); c != 0 {
			t.Fatal(e.String())
		}
		return strings.Fields(o.String())
	}
	own := lines("-changed", filepath.Join(dir, "path"))
	for _, w := range lines() {
		r.installs[w] = !listed && !slices.Contains(own, w)
	}
	return r
}

// judge is the gate when every job that ran is green, but for the one at odd, which has this state ("":
// it has not ended).
func (r *repoRound) judge(t *testing.T, odd int, state string) (string, string) {
	t.Helper()
	at := map[string]string{}
	for c, s := range r.posted {
		at[c] = s
	}
	var rs strings.Builder
	for i, j := range r.ran {
		c, s := contextOf(j), "success"
		if i == odd {
			s = state
		}
		if s != "" {
			rs.WriteString(j.File + "\t" + c + "\t" + s + "\t1\tx.log\t1\t" + j.ID + "\t1\n")
		} else {
			s = "pending"
		}
		if stateRank[s] >= stateRank[at[c]] {
			at[c] = s
		}
	}
	write(t, filepath.Join(r.run, "results.tsv"), rs.String(), 0)
	var all []commitStatus
	for c, s := range at {
		all = append(all, commitStatus{Context: c, State: s})
	}
	return judgeOf(r.selection, "ci-gate", 0)(all)
}

// contextOf is a check of the job: one combination of a matrix.
func contextOf(j selJob) string { return strings.NewReplacer("${{", "", "}}", "").Replace(j.Name) }

func TestARoundOfThisRepositoryIsGreenWhenAllThatRanIs(t *testing.T) {
	tool := toolHere(t)
	const chart = "platform/cilium/chart/values.yaml"
	for name, c := range map[string]struct {
		path   string
		listed bool
	}{
		"a chart, an install check's own input": {chart, false},
		"another chart":                         {"platform/gitea/chart/values.yaml", false},
		"a chart, listed in install-prs":        {chart, true},
		"documents only":                        {"docs/GLOSSARY.md", false},
		"the control plane's API":               {"products/catalyst/bootstrap/api/cmd/api/main.go", false},
		"the runner itself":                     {"scripts/ci-runner/run-pr.sh", false},
		"the plan only":                         {"docs/ledger/plan.yaml", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := playRound(t, tool, c.path, c.listed, nil)
			if len(r.ran) == 0 {
				t.Fatal("nothing ran")
			}
			for _, j := range r.all {
				if runs := slices.ContainsFunc(r.ran, func(o selJob) bool { return o.File == j.File }); runs == r.installs[j.File] {
					t.Errorf("%s of %s: ran %v, skipped by the install rule %v", j.Name, j.File, runs, r.installs[j.File])
				}
			}
			if s, d := r.judge(t, -1, ""); s != "success" {
				t.Errorf("all %d jobs that ran are green, the gate says %s: %s", len(r.ran), s, d)
			}
			for i, j := range r.ran {
				for state, want := range map[string]string{"": "pending", "failure": "failure"} {
					if s, d := r.judge(t, i, state); s != want || !strings.Contains(d, contextOf(j)) && !strings.Contains(d, j.Name) {
						t.Errorf("%s of %s has the result %q, the gate says %s: %s; want %s", j.Name, j.File, state, s, d, want)
					}
				}
			}
		})
	}
}

// A line somebody adds to run-pr.sh. One that takes a workflow out of the run in its own way, and
// posts its jobs as skipped, is not known to the gate, which then waits for good (the test above fails
// on it); one that records a workflow that runs all the same hides nothing.
func TestTheGateKnowsNoSkipButTheRecordedOne(t *testing.T) {
	tool := toolHere(t)
	r := playRound(t, tool, "docs/GLOSSARY.md", false, nil)
	// A workflow with one job, whose name no other has.
	wf := ""
	for _, j := range r.ran {
		alone := func(o selJob) bool { return o.ID == j.ID && o.File == j.File || o.File != j.File && o.Name != j.Name }
		if !slices.ContainsFunc(r.all, func(o selJob) bool { return !alone(o) }) {
			wf = j.File
			break
		}
	}
	if wf == "" {
		t.Fatal("no workflow with one job")
	}
	added := func(line string) func(string) string {
		return func(script string) string {
			before, after, ok := strings.Cut(script, "\n# 3. The event")
			if !ok {
				t.Fatal("run-pr.sh: no event")
			}
			return before + "\n" + line + "\n# 3. The event" + after
		}
	}
	index := func(jobs []selJob) int { return slices.IndexFunc(jobs, func(j selJob) bool { return j.File == wf }) }

	r = playRound(t, tool, "docs/GLOSSARY.md", false, added(
		`awk -F'\t' '$2 != "`+wf+`"' "$run/selection.tsv" > "$tmp/s"; cat "$tmp/s" > "$run/selection.tsv"`))
	i := index(r.all)
	if i < 0 || index(r.ran) >= 0 {
		t.Fatalf("%s is not selected, or it ran", wf)
	}
	r.posted[r.all[i].Name] = "success"
	if s, d := r.judge(t, -1, ""); s != "pending" || !strings.Contains(d, r.all[i].Name) {
		t.Errorf("a skip that is not recorded: %s: %s", s, d)
	}

	r = playRound(t, tool, "docs/GLOSSARY.md", false, added(`grep -F "	`+wf+`	" "$run/selection.tsv" >> "$run/`+skippedFile+`"`))
	if i = index(r.ran); i < 0 {
		t.Fatalf("%s did not run", wf)
	}
	for state, want := range map[string]string{"": "pending", "failure": "failure", "success": "success"} {
		if s, d := r.judge(t, i, state); s != want {
			t.Errorf("a job that runs and is recorded as skipped has the result %q, the gate says %s: %s", state, s, d)
		}
	}
}

func TestSkipMovesAWholeWorkflow(t *testing.T) {
	jobs := []selJob{{ID: "a", File: "a.yaml", Name: "a"}, {ID: "x", File: "in.yaml", Name: "x"}, {ID: "y", File: "in.yaml", Name: "y"}, {ID: "x2", File: "in.yaml", Name: "x"}, {ID: "o", File: "other.yaml", Name: "o"}}
	run := t.TempDir()
	sel, rec := filepath.Join(run, "selection.tsv"), filepath.Join(run, skippedFile)
	write(t, sel, selectionOf(jobs), 0)
	for _, c := range []struct {
		wf, names  string
		stay, move []selJob
	}{
		{"none.yaml", "", jobs, nil},
		{"in.yaml", "x\ny\n", []selJob{jobs[0], jobs[4]}, jobs[1:4]},
		{"in.yaml", "", []selJob{jobs[0], jobs[4]}, jobs[1:4]},
		{"other.yaml", "o\n", jobs[:1], jobs[1:]},
	} {
		var out bytes.Buffer
		if err := runSkip([]string{"-run", run, "-workflow", c.wf}, &out); err != nil || out.String() != c.names {
			t.Errorf("%s: %v, names %q", c.wf, err, out.String())
		}
		if got := slurp(t, sel); got != selectionOf(c.stay) {
			t.Errorf("%s: the selection is %q", c.wf, got)
		}
		if c.move == nil {
			if _, err := os.Stat(rec); !os.IsNotExist(err) {
				t.Errorf("%s: a record of nothing: %v", c.wf, err)
			}
		} else if got := slurp(t, rec); got != selectionOf(c.move) {
			t.Errorf("%s: recorded %q", c.wf, got)
		}
	}
}

// When the record cannot be written, the workflow stays in the run and the command fails.
func TestASkipThatIsNotRecordedIsNone(t *testing.T) {
	run := t.TempDir()
	text := selectionOf([]selJob{{ID: "x", File: "in.yaml", Name: "x"}})
	write(t, filepath.Join(run, "selection.tsv"), text, 0)
	if err := os.MkdirAll(filepath.Join(run, skippedFile+".new"), 0o750); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runSkip([]string{"-run", run, "-workflow", "in.yaml"}, &out); err == nil || out.Len() != 0 {
		t.Errorf("error %v, names %q", err, out.String())
	}
	if got := slurp(t, filepath.Join(run, "selection.tsv")); got != text {
		t.Errorf("the selection is %q", got)
	}
}

// Which run's word counts: the newest that took the workflow on or skipped it.
func TestASkipCountsFromTheNewestRunThatNamesTheWorkflow(t *testing.T) {
	all := []selJob{{ID: "a", File: "a.yaml", Name: "a"}, {ID: "in", File: "in.yaml", Name: "install"}, {ID: "in2", File: "in.yaml", Name: "a"}}
	green := map[string]string{"a.yaml": "success"}
	for name, c := range map[string]struct {
		runs []map[string]string // the oldest first; "-": the run skipped it
		at   string              // the status of the install check
		want string
	}{
		"skipped":                                {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}}, "success", "success"},
		"skipped, its status was refused":        {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}}, "", "success"},
		"skipped, a red of an earlier round":     {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}}, "failure", "success"},
		"nobody ran or skipped it":               {[]map[string]string{green}, "success", "pending"},
		"a later run by name of another":         {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}, green}, "success", "success"},
		"another one is red":                     {[]map[string]string{{"a.yaml": "failure", "in.yaml": "-"}}, "success", "failure"},
		"a later run took it on, no result yet":  {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}, {"in.yaml": ""}}, "success", "pending"},
		"a later run took it on, it is red":      {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}, {"in.yaml": "failure"}}, "success", "failure"},
		"a later run skipped what was red":       {[]map[string]string{{"a.yaml": "success", "in.yaml": "failure"}, {"a.yaml": "success", "in.yaml": "-"}}, "success", "success"},
		"the mark of the skipped one counts not": {[]map[string]string{{"a.yaml": "success", "in.yaml": "-"}}, "mark", "success"},
	} {
		t.Run(name, func(t *testing.T) {
			work, sel := t.TempDir(), ""
			for i, r := range c.runs {
				states := map[string]string{}
				for f, s := range r {
					if s != "-" {
						states[f] = s
					}
				}
				sel = ranIn(t, work, time.Now().Add(time.Duration(i-len(c.runs))*time.Minute), all, states)
				if r["in.yaml"] == "-" {
					write(t, filepath.Join(filepath.Dir(sel), skippedFile), selectionOf(all[1:]), 0)
				}
			}
			sts := []commitStatus{{Context: "a", State: "success"}, {Context: "install", State: c.at}}
			switch c.at {
			case "":
				sts = sts[:1]
			case "mark":
				sts[1] = commitStatus{Context: markContext("in.yaml"), State: "failure"}
			}
			if s, d := judgeOf(sel, "ci-gate", 0)(sts); s != c.want {
				t.Errorf("%s: %s; want %s", s, d, c.want)
			}
			rd, err := readRound(sel, 0)
			if err != nil {
				t.Fatal(err)
			}
			if left := rd.leftOut(); left["a"] || left[markContext("a.yaml")] {
				t.Errorf("a judged check is left out: %v", left)
			}
		})
	}
}

// stop-installs.sh records the skip before it ends the install; one it cannot record runs on.
func TestStopInstallsEndsOnlyWhatItRecordedAsSkipped(t *testing.T) {
	_, script, ok := strings.Cut(slurp(t, filepath.Join("..", "stop-installs.sh")), "\nhere=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\n")
	if !ok {
		t.Fatal("stop-installs.sh: no folder")
	}
	const run = "/var/lib/ci/7/abc/run-of-this-test" // the script takes the pull request and the head from its place
	for name, c := range map[string]struct {
		skip  string // what ownci skip does
		calls string
		ended bool
	}{
		"recorded":     {"echo 'job x'; echo y; exit 0", "skip in.yaml " + run + "\nstatus job x\nstatus y\n", true},
		"not recorded": {"exit 1", "skip in.yaml " + run + "\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			install := exec.Command("sleep", "60")
			if err := install.Start(); err != nil {
				t.Fatal(err)
			}
			pid := strconv.Itoa(install.Process.Pid)
			put(t, filepath.Join(dir, "host-jobs.txt"), "in.yaml x install\nother.yaml o\n", 0o600)
			put(t, filepath.Join(dir, "proc", pid, "cmdline"), "sh\x00run-workflow.sh\x00"+run+"\x00in.yaml\x00host\x00", 0o600)
			put(t, filepath.Join(dir, "bin", "pgrep"), "#!/bin/sh\n[ \"$1\" != -f ] || echo "+pid+"\n", 0o700)
			put(t, filepath.Join(dir, "bin", "ownci"), "#!/bin/sh\ncase \"$1\" in\n"+
				"skip) echo \"skip $5 $3\" >> '"+dir+"/calls'; "+c.skip+" ;;\n"+
				"status) echo \"status $7\" >> '"+dir+"/calls' ;;\nesac\n", 0o700)
			text := strings.NewReplacer("/var/lib/ci/queue", dir+"/queue", "/proc/", dir+"/proc/").Replace(script)
			if out, code := runScript("REPO=o/r; here='"+dir+"'\n"+text, filepath.Join(dir, "bin")); code != 0 {
				t.Errorf("exit %d: %s", code, out)
			}
			if got := slurp(t, filepath.Join(dir, "calls")); got != c.calls {
				t.Errorf("the calls are %q, want %q", got, c.calls)
			}
			if !c.ended { // it is still there for this signal
				if err := install.Process.Signal(os.Interrupt); err != nil {
					t.Error(err)
				}
			}
			_ = install.Wait()
			if ended := strings.Contains(install.ProcessState.String(), "terminated"); ended != c.ended {
				t.Errorf("the install ended by the script: %v, want %v (%s)", ended, c.ended, install.ProcessState)
			}
		})
	}
}

// ownci settle ends no wait of an install that was stopped and recorded as skipped.
func TestSettleLeavesASkippedCheckAsItIs(t *testing.T) {
	f, _, token := spentLab(t)
	dir := t.TempDir()
	all := []selJob{{ID: "a", File: "a.yaml", Name: "a"}, {ID: "in", File: "in.yaml", Name: "install"}}
	sel := ranIn(t, t.TempDir(), time.Now(), all, map[string]string{"a.yaml": "success"})
	write(t, filepath.Join(filepath.Dir(sel), skippedFile), selectionOf(all[1:]), 0)
	partsIn(t, dir, share{"install", "in.yaml", killedStart, "pending", "waits"})
	was := slurp(t, filepath.Join(dir, "sha.tsv"))
	err := runSettle([]string{"-repo", "o/r", "-sha", "sha", "-select", sel, "-dir", dir, "-token-file", token})
	if now := slurp(t, filepath.Join(dir, "sha.tsv")); err != nil || now != was || f.calls != 0 {
		t.Errorf("%v, %d calls, the ledger is %q", err, f.calls, now)
	}
}
