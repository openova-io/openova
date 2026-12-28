package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// FND-639: a workflow whose first attempt failed in a setup step ran a second time in the same
// run folder and passed; the table of results kept a line of the first attempt under the name of
// a matrix job that was never expanded, and the release chain stopped at a failure that was none.

const matrixName = "report ${{ matrix.p }}"

// chainJobs is r1-retry.yaml's shape with one job more between its two: build, mid (needs build)
// and report, a matrix job (needs mid). Only build fails in its setup step.
func chainJobs() []*selJob {
	return []*selJob{{File: "r1-retry.yaml", ID: "build", Name: "build"},
		{File: "r1-retry.yaml", ID: "mid", Name: "mid", Needs: []string{"build"}},
		{File: "r1-retry.yaml", ID: "report", Name: matrixName, MatrixKeys: []string{"p"}, Needs: []string{"mid"}}}
}

// feedChain gives the watcher a recording of r1-retry.yaml as act prints it for chainJobs: each
// recorded line of report is also mid's line (the names replaced), and a report that ran carries
// its matrix values. No line is written by hand.
func feedChain(t *testing.T, w *watcher, name string) int {
	t.Helper()
	text := slurp(t, filepath.Join("testdata", "act", name+".jsonl"))
	ran := strings.Contains(text, `"jobID":"report","jobResult":"success"`)
	var mid, report []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.Contains(l, `"jobID":"report"`) {
			if w.keep([]byte(l)) {
				w.handle([]byte(l))
			}
			continue
		}
		mid = append(mid, strings.NewReplacer("r1/report", "r1/mid", `"report"`, `"mid"`, "'report'", "'mid'").Replace(l))
		if ran {
			l = strings.Replace(l, `"matrix":{}`, `"matrix":{"p":"a"}`, 1)
		}
		report = append(report, l)
	}
	for _, l := range append(mid, report...) {
		if w.keep([]byte(l)) {
			w.handle([]byte(l))
		}
	}
	code, err := strconv.Atoi(strings.TrimSpace(slurp(t, filepath.Join("testdata", "act", name+".exit"))))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// twoAttempts runs chainJobs twice in one run folder: the first attempt fails in build's setup
// step, the second is the recording named.
func twoAttempts(t *testing.T, second string) (dir string, err error) {
	t.Helper()
	dir = t.TempDir()
	put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tbuild\tfull\tbuild\t-\t-\tx\n"+
		"run\tr1-retry.yaml\tmid\tfull\tmid\t-\tbuild\tx\n"+
		"run\tr1-retry.yaml\treport\tfull\t"+matrixName+"\tp\tmid\tx\n", 0o600)
	w := watcherFor(t, dir, "r1-retry.yaml", 1, 1, 100, chainJobs()...)
	if err := w.finish(feedChain(t, w, "retry-attempt1"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("attempt 1: %v, want the run again", err)
	}
	w = watcherFor(t, dir, "r1-retry.yaml", 2, 2, 100, chainJobs()...)
	return dir, w.finish(feedChain(t, w, second), "")
}

func check(dir string) error {
	return runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-workflow", "r1-retry.yaml",
		"-select", filepath.Join(dir, "selection.tsv"), "-check"})
}

func TestAGreenSecondAttemptIsGreenAlsoWithAMatrixJobBehindTheFailedOne(t *testing.T) {
	dir, err := twoAttempts(t, "retry-attempt2")
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if err := check(dir); err != nil {
		t.Errorf("the verdict of run-push.sh: %v, want passed", err)
	}
	if b := slurp(t, filepath.Join(dir, "results.tsv")); strings.Contains(b, "${{") {
		t.Errorf("a matrix job that was never expanded has a row under its template name:\n%s", b)
	}
	if s, d := stateOf(t, dir, matrixName); s != "(none)" {
		t.Errorf("attempt 1 judged the matrix job that waits for the run again: %s %q", s, d)
	}
}

func TestASecondAttemptThatFailsTooIsRed(t *testing.T) {
	dir, err := twoAttempts(t, "retry-attempt1")
	if err == nil {
		t.Fatal("attempt 2 passed")
	}
	if err := check(dir); err == nil {
		t.Error("the verdict of run-push.sh passed a workflow that failed twice")
	}
	rs, _ := latestResults(filepath.Join(dir, "results.tsv"))
	got := map[string]string{}
	for _, r := range rs {
		got[r.Context] = r.State
	}
	if len(got) != 2 || got["build"] != "failure" || got["mid"] != "error" {
		t.Errorf("rows %v, want build failure and mid error, and none of the matrix job", got)
	}
}

// Tables as the watcher wrote them before FND-639 (the row under the template name) and as it
// writes them now (an outcome without a name): an unexpanded matrix job is no row, and it is
// neither a failure once the job has run in a later try, nor a pass while it has not.
func TestAnUnexpandedMatrixJobIsNoRow(t *testing.T) {
	start := func(try string) string { return "r1-retry.yaml\t\tstart\t0\tl\t" + try + "\t\n" }
	row := func(ctx, state, try, job string) string {
		return "r1-retry.yaml\t" + ctx + "\t" + state + "\t1\tl\t" + try + "\t" + job + "\n"
	}
	first := start("1") + row("build", "pending", "1", "build") + row("mid", "error", "1", "mid")
	green := start("2") + row("build", "success", "2", "build") + row("mid", "success", "2", "mid")
	for name, c := range map[string]struct {
		table string
		rows  int
		pass  bool
	}{
		"named row of a failed first attempt, green second": {first + row(matrixName, "error", "1", "report") + green + row("report a", "success", "2", "report"), 3, true},
		"unnamed outcome, green second":                     {first + row("", "error", "1", "report") + green + row("report a", "success", "2", "report"), 3, true},
		"second attempt has one failure":                    {first + row("", "error", "1", "report") + green + row("report a", "failure", "2", "report"), 3, false},
		"named row alone":                                   {green + row(matrixName, "error", "2", "report"), 2, false},
		"unnamed outcome alone":                             {green + row("", "error", "2", "report"), 2, false},
		"not expanded in the first, no word in the second":  {first + row("", "error", "1", "report") + green, 2, false},
		"act skipped the whole matrix job":                  {green + row("", "success", "2", "report"), 2, true},
	} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "results.tsv"), c.table, 0o600)
		put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tbuild\tfull\tbuild\t-\t-\tx\n"+
			"run\tr1-retry.yaml\tmid\tfull\tmid\t-\tbuild\tx\n"+
			"run\tr1-retry.yaml\treport\tfull\t"+matrixName+"\tp\tmid\tx\n", 0o600)
		rs, err := latestResults(filepath.Join(dir, "results.tsv"))
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) != c.rows {
			t.Errorf("%s: %d rows, want %d: %v", name, len(rs), c.rows, rs)
		}
		if err := check(dir); (err == nil) != c.pass {
			t.Errorf("%s: check %v, want pass %v", name, err, c.pass)
		}
	}
}

// A matrix job without an expression in its name has its values behind the name ("report (a)"):
// a row of an old table under the bare name is not expanded once the job ran in a later try. A
// combination that ran in an earlier try and has no line in the latest stays pending until that
// try has ended green, and a job without a matrix keeps its row whatever expression its name holds.
func TestOnlyAnUnexpandedMatrixJobLosesItsRow(t *testing.T) {
	lines := "w.yaml\treport\terror\t1\tl\t1\treport\n" +
		"w.yaml\ttest (b)\tpending\t1\tl\t1\ttest\n" +
		"w.yaml\tbuild ${{ inputs.x }}\tsuccess\t1\tl\t2\tbuild\n" +
		"w.yaml\ttest (a)\tsuccess\t1\tl\t2\ttest\n" +
		"w.yaml\treport (a)\tsuccess\t1\tl\t2\treport\n"
	const ended = "build ${{ inputs.x }}: success, report (a): success, test (a): success"
	for more, want := range map[string]string{
		"":                           ended + ", test (b): pending",
		"w.yaml\t\tend\t0\tl\t2\t\n": ended,
		// No evidence: the end of an earlier try, and of another workflow.
		"w.yaml\t\tend\t0\tl\t1\t\n": ended + ", test (b): pending",
		"v.yaml\t\tend\t0\tl\t2\t\n": ended + ", test (b): pending",
		// A job of the first try with no line at all in the ended one is not judged by it.
		"w.yaml\tlost (a)\tsuccess\t1\tl\t1\tlost\nw.yaml\t\tend\t0\tl\t2\t\n": "build ${{ inputs.x }}: success, lost (a): pending, report (a): success, test (a): success",
		// Nor is a line that names no job.
		"w.yaml\ttest (c)\tsuccess\t1\tl\t1\nw.yaml\t\tend\t0\tl\t2\t\n": ended + ", test (c): pending",
	} {
		p := filepath.Join(t.TempDir(), "results.tsv")
		if err := os.WriteFile(p, []byte(lines+more), 0o600); err != nil {
			t.Fatal(err)
		}
		rs, err := latestResults(p)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rs {
			got = append(got, r.Context+": "+r.State)
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("after %q: rows %s\nwant %s", more, strings.Join(got, ", "), want)
		}
	}
}

const signName = "sign ${{ matrix.ref }}@${{ matrix.digest }}"

// signJobs is the shape of a workflow whose first job lists what is not signed yet, and whose
// matrix job signs each entry of that list: a second attempt has a smaller matrix.
func signJobs() []*selJob {
	return []*selJob{{File: "r1-retry.yaml", ID: "stage", Name: "stage"},
		{File: "r1-retry.yaml", ID: "sign", Name: signName, Needs: []string{"stage"}}}
}

func feedLines(w *watcher, ls ...string) {
	for _, l := range ls {
		if w.keep([]byte(l)) {
			w.handle([]byte(l))
		}
	}
}

func jobLine(id, matrix, rest string) string {
	return `{"jobID":"` + id + `","matrix":` + matrix + `,` + rest + `}`
}

// What the first attempt signed is in no combination of the second: once the second ended green,
// the first one's combinations are history. An attempt that was cut short or failed is red.
func TestASecondAttemptWithASmallerMatrix(t *testing.T) {
	const (
		none = `{}`
		a    = `{"ref":"a","digest":"1"}`
		b    = `{"ref":"b","digest":"2"}`
		ok   = `"msg":"Job succeeded","jobResult":"success"`
		fail = `"msg":"Job failed","jobResult":"failure"`
	)
	stage := jobLine("stage", none, ok)
	for name, c := range map[string]struct {
		second []string
		code   int
		cut    bool // the watcher of the second attempt never came to its end
		green  bool
	}{
		"smaller": {second: []string{stage, jobLine("sign", b, ok)}, green: true},
		"same":    {second: []string{stage, jobLine("sign", a, ok), jobLine("sign", b, ok)}, green: true},
		"nothing left: skipped": {second: []string{stage,
			jobLine("sign", none, `"level":"debug","msg":"Skipping job 'sign'","jobResult":"skipped"`)}, green: true},
		"cut short after one of two":   {second: []string{stage, jobLine("sign", b, ok)}, cut: true},
		"act died after one of two":    {second: []string{stage, jobLine("sign", b, ok)}, code: 1},
		"smaller, and it failed again": {second: []string{stage, jobLine("sign", b, fail)}, code: 1},
	} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tstage\tfull\tstage\t-\t-\tx\n"+
			"run\tr1-retry.yaml\tsign\tfull\t"+signName+"\t-\tstage\tx\n", 0o600)
		w := watcherFor(t, dir, "r1-retry.yaml", 1, 1, 100, signJobs()...)
		feedLines(w, stage, jobLine("sign", a, ok),
			jobLine("sign", b, `"msg":"  ❌  Failure - Main Install oras v1.2.2 [1s]"`), jobLine("sign", b, fail))
		if err := w.finish(1, ""); !errors.Is(err, errRunAgain) {
			t.Fatalf("%s: attempt 1: %v, want the run again", name, err)
		}
		w = watcherFor(t, dir, "r1-retry.yaml", 2, 2, 100, signJobs()...)
		feedLines(w, c.second...)
		if !c.cut {
			if err := w.finish(c.code, ""); (err == nil) != c.green {
				t.Errorf("%s: attempt 2: %v", name, err)
			}
		}
		if err := check(dir); (err == nil) != c.green {
			t.Errorf("%s: the verdict of run-push.sh: %v, want passed %v", name, err, c.green)
		}
		want := chainRed
		if c.green {
			want = chainGreen
		}
		if code, out := chainVerdict(t, chainLog(t, chainDone, dir)); code != want {
			t.Errorf("%s: chain-judge %d, want %d:\n%s", name, code, want, out)
		}
	}
}

// A matrix job that never started while the disk was full is queued again: nothing is posted
// under its template name, which no later attempt would replace.
func TestAFullDiskPostsNothingForAnUnexpandedMatrixJob(t *testing.T) {
	dir := t.TempDir()
	w := watcherFor(t, dir, "r1-retry.yaml", 2, 2, 0, signJobs()...)
	feedLines(w, jobLine("stage", "{}", `"msg":"Job succeeded","jobResult":"success"`))
	if err := w.finish(1, ""); !errors.Is(err, errDiskFull) {
		t.Fatalf("%v, want the full disk", err)
	}
	if s, d := stateOf(t, dir, signName); s != "(none)" {
		t.Errorf("posted under the template name: %s %q", s, d)
	}
}

// The reason a job has no row reaches the caller also without -check: run-push.sh prints it into
// the chain's log.
func TestResultsNamesAnUnexpandedMatrixJobWithoutCheck(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "results.tsv"), "w.yaml\t\terror\t1\tl\t1\tm\n", 0o600)
	old := os.Stderr
	f, err := os.Create(filepath.Join(dir, "stderr")) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = f
	err = runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-workflow", "w.yaml"})
	os.Stderr = old
	_ = f.Close()
	if err != nil {
		t.Errorf("without -check: %v, want no verdict", err)
	}
	if s := slurp(t, filepath.Join(dir, "stderr")); !strings.Contains(s, "the matrix job m was not expanded") {
		t.Errorf("the reason is missing: %q", s)
	}
}

// An outcome of the first try alone does not judge a matrix job in the second.
func TestUnrunJudgesAMatrixJobTheSecondAttemptNeverReached(t *testing.T) {
	run, _ := unrunRound(t, "w.yaml\t\terror\t1\tl\t1\tm\nw.yaml\t\tstart\t0\tl\t2\t\n"+
		"w.yaml\tone\tsuccess\t1\tl\t2\ta\nw.yaml\ttwo\tsuccess\t1\tl\t2\tb\n", "act died\n")
	if err := unrun(newPoster("o/r", "sha", "", true), run, "w.yaml", "r", 1); err == nil {
		t.Error("a second attempt that did not judge its matrix job passed")
	}
	if s := slurp(t, filepath.Join(run, "results.tsv")); strings.Count(s, "\terror\t") != 2 {
		t.Errorf("no error of the matrix job in the second try:\n%s", s)
	}
}

// ownci unrun gives a matrix job that never ran a red outcome, under no template name, once.
func TestUnrunWritesNoRowOfAnUnexpandedMatrixJob(t *testing.T) {
	run, _ := unrunRound(t, "w.yaml\tone\tsuccess\t1\tl\t1\ta\nw.yaml\ttwo\tsuccess\t1\tl\t1\tb\n", "act died\n")
	p := newPoster("o/r", "sha", "", true)
	if err := unrun(p, run, "w.yaml", "r", 1); err == nil {
		t.Error("a workflow that did not judge its matrix job passed")
	}
	res := filepath.Join(run, "results.tsv")
	if b := slurp(t, res); strings.Contains(b, "${{") {
		t.Errorf("a row under the template name:\n%s", b)
	}
	if err := runResults([]string{"-file", res, "-workflow", "w.yaml", "-check"}); err == nil {
		t.Error("the table is green although the matrix job never ran")
	}
	if err := unrun(p, run, "w.yaml", "r", 1); err != nil {
		t.Errorf("a second unrun: %v, want nothing left", err)
	}
}
