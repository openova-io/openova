package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// chainLog writes the log of one chain that dispatched r1-retry.yaml into each run folder; end is
// what run-push.sh said last.
func chainLog(t *testing.T, end string, runs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, r := range runs {
		fmt.Fprintf(&b, "10:00:00 run-push: dispatch of r1-retry.yaml part=all on main's head abc, run %s\n", r)
		b.WriteString("10:00:01 run-push: runs r1-retry.yaml (workflow_dispatch of abc)\n  build: pending\n")
	}
	p := filepath.Join(t.TempDir(), "chain.log")
	put(t, p, b.String()+end, 0o600)
	return p
}

func chainVerdict(t *testing.T, log string) (int, string) {
	t.Helper()
	var out, errs bytes.Buffer
	code := runChainJudge([]string{"-log", log, "-workflow", "r1-retry.yaml"}, &out, &errs)
	return code, out.String() + errs.String()
}

// chainRun is a run folder of chainJobs with the table given.
func chainRun(t *testing.T, table string) string {
	t.Helper()
	dir := t.TempDir()
	put(t, filepath.Join(dir, "results.tsv"), table, 0o600)
	put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tbuild\tfull\tbuild\t-\t-\tx\n"+
		"run\tr1-retry.yaml\treport\tfull\t"+matrixName+"\tp\tbuild\tx\n", 0o600)
	return dir
}

const chainDone = "10:30:00 run-push: chain done: 1 item(s)\n"

// The whole way: the watcher's own table of two attempts, then the judge.
func TestTheChainGoesOnAfterAGreenSecondAttempt(t *testing.T) {
	dir, err := twoAttempts(t, "retry-attempt2")
	if err != nil {
		t.Fatal(err)
	}
	if code, out := chainVerdict(t, chainLog(t, chainDone, dir)); code != chainGreen {
		t.Errorf("verdict %d, want green:\n%s", code, out)
	}
}

func TestTheChainStopsAfterASecondFailedAttempt(t *testing.T) {
	dir, _ := twoAttempts(t, "retry-attempt1")
	for _, end := range []string{
		chainDone, // the judge reads the table itself: run-push.sh's word alone is not enough
		"10:30:00 run-push: STOPPED at the first failure: r1-retry.yaml (workflow_dispatch of abc), run " + dir + "\n" +
			"10:30:00 run-push: not started: 0 item(s): \n",
	} {
		if code, out := chainVerdict(t, chainLog(t, end, dir)); code != chainRed || !strings.Contains(out, "build: failure") {
			t.Errorf("verdict %d, want red with the failed job:\n%s", code, out)
		}
	}
}

func TestChainVerdicts(t *testing.T) {
	start := func(try string) string { return "r1-retry.yaml\t\tstart\t0\tl\t" + try + "\t\n" }
	row := func(ctx, state, try, job string) string {
		return "r1-retry.yaml\t" + ctx + "\t" + state + "\t1\tl\t" + try + "\t" + job + "\n"
	}
	first := start("1") + row("build", "pending", "1", "build") + row(matrixName, "error", "1", "report")
	build := start("2") + row("build", "success", "2", "build")
	green := first + build + row("report a", "success", "2", "report")
	other := "other.yaml\tx\tfailure\t1\tl\t1\tx\n"
	for name, c := range map[string]struct {
		table, end string
		want       int
	}{
		"failed first attempt, green second": {green, chainDone, chainGreen},
		"a failure of another workflow":      {green + other, chainDone, chainGreen},
		"last attempt has one failure":       {first + build + row("report a", "failure", "2", "report"), chainDone, chainRed},
		"green first, failed second":         {start("1") + row("build", "success", "1", "build") + row("report a", "success", "1", "report") + start("2") + row("build", "failure", "2", "build"), chainDone, chainRed},
		"unexpanded matrix alone":            {row(matrixName, "error", "1", "report"), chainDone, chainUnjudged},
		"unexpanded matrix alone, passed":    {row(matrixName, "success", "1", "report"), chainDone, chainUnjudged},
		"the matrix never expanded":          {first + build, chainDone, chainUnjudged},
		"a selected job without a result":    {build, chainDone, chainUnjudged},
		"no table":                           {"", chainDone, chainUnjudged},
		"not ended":                          {green, "", chainRunning},
		"stopped":                            {green, "10:30:00 run-push: STOPPED at the first failure: other.yaml (push of abc), run r\n", chainRed},
		"refused":                            {green, "10:30:00 run-push: REFUSED by check (x): abc, run r\n", chainRed},
		"judged again":                       {green, "10:30:00 run-push: JUDGED AGAIN by the poller (x): abc, run r\n", chainRed},
		"ended with a held cut":              {green, "10:30:00 run-push: ENDED WITH A HELD CUT after 1 other item(s): cut.yaml base=abc: HELD\n", chainRed},
		"held, and the chain goes on":        {green, "10:30:00 run-push: HELD, no release is cut from abc before the long tests are green on it: x\n", chainRunning},
		"not run here":                       {green, "    not run here: r1-retry.yaml (no line)\n" + chainDone, chainRed},
		"another workflow is not run here":   {green, "    not run here: other.yaml (no line)\n" + chainDone, chainGreen},
		"nothing done":                       {green, "10:30:00 run-push: chain done: 0 item(s)\n", chainRed},
	} {
		if code, out := chainVerdict(t, chainLog(t, c.end, chainRun(t, c.table))); code != c.want {
			t.Errorf("%s: verdict %d, want %d:\n%s", name, code, c.want, out)
		}
	}
	// Every selected job has an outcome and none of them a name: nothing says that a job passed.
	nameless := chainRun(t, row("", "success", "1", "report"))
	put(t, filepath.Join(nameless, "selection.tsv"), "run\tr1-retry.yaml\treport\tfull\t"+matrixName+"\tp\t-\tx\n", 0o600)
	if code, out := chainVerdict(t, chainLog(t, chainDone, nameless)); code != chainUnjudged {
		t.Errorf("no job passed by name: verdict %d, want unjudged:\n%s", code, out)
	}
	good, bad := chainRun(t, green), chainRun(t, start("1")+row("build", "failure", "1", "build"))
	if code, out := chainVerdict(t, chainLog(t, chainDone, bad, good)); code != chainRed {
		t.Errorf("one of two dispatches failed: verdict %d, want red:\n%s", code, out)
	}
	if code, out := chainVerdict(t, chainLog(t, chainDone)); code != chainRed {
		t.Errorf("no dispatch: verdict %d, want red:\n%s", code, out)
	}
	if code, _ := chainVerdict(t, filepath.Join(t.TempDir(), "none")); code != chainNoAnswer {
		t.Errorf("no log: verdict %d, want %d", code, chainNoAnswer)
	}
}

// A chain that stopped names the matrix job that was never expanded: it has no row to be red.
func TestAStoppedChainNamesTheUnexpandedMatrixJob(t *testing.T) {
	dir := chainRun(t, "r1-retry.yaml\tbuild\tsuccess\t1\tl\t1\tbuild\nr1-retry.yaml\t\terror\t1\tl\t1\treport\n")
	stop := "10:30:00 run-push: STOPPED at the first failure: r1-retry.yaml (workflow_dispatch of abc), run " + dir + "\n"
	if code, out := chainVerdict(t, chainLog(t, stop, dir)); code != chainRed || !strings.Contains(out, "the matrix job report was not expanded") {
		t.Errorf("verdict %d, want red with the matrix job:\n%s", code, out)
	}
}

// One chain per log: the green end of the first chain is no word about the second.
func TestALogWithASecondChainHasNoVerdict(t *testing.T) {
	dir := chainRun(t, "r1-retry.yaml\tbuild\tsuccess\t1\tl\t1\tbuild\nr1-retry.yaml\treport a\tsuccess\t1\tl\t1\treport\n")
	second := "11:00:00 run-push: another release chain runs on this machine: this one waits for it\n"
	if code, out := chainVerdict(t, chainLog(t, chainDone+second, dir)); code != chainNoAnswer || !strings.Contains(out, "more than one chain") {
		t.Errorf("verdict %d, want %d:\n%s", code, chainNoAnswer, out)
	}
	if code, out := chainVerdict(t, chainLog(t, chainDone+"unit ended\n", dir)); code != chainGreen {
		t.Errorf("a line of another program after the end: verdict %d, want green:\n%s", code, out)
	}
}

// The judge reads the words run-push.sh writes: a changed word there must change here.
func TestTheChainJudgeReadsTheWordsOfRunPush(t *testing.T) {
	s := slurp(t, filepath.Join("..", "run-push.sh"))
	for _, l := range []string{
		`log() { printf '%s run-push: %s\n' `,
		`log "dispatch of $wf $* on main's head $sha, run $run"`,
		`echo "    not run here: $wf ($reason)`,
		`log "REFUSED by `, `log "JUDGED AGAIN by `, `log "STOPPED at `, `log "ENDED WITH A HELD CUT `,
		`log "chain done: $done_items item(s)"`,
	} {
		if !strings.Contains(s, l) {
			t.Errorf("run-push.sh no longer has: %s", l)
		}
	}
}
