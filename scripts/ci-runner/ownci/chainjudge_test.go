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
		"not run here":                       {green, "    not run here: r1-retry.yaml (no line)\n" + chainDone, chainRed},
		"another workflow is not run here":   {green, "    not run here: other.yaml (no line)\n" + chainDone, chainGreen},
		"nothing done":                       {green, "10:30:00 run-push: chain done: 0 item(s)\n", chainRed},
	} {
		if code, out := chainVerdict(t, chainLog(t, c.end, chainRun(t, c.table))); code != c.want {
			t.Errorf("%s: verdict %d, want %d:\n%s", name, code, c.want, out)
		}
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

// The judge reads the words run-push.sh writes: a changed word there must change here.
func TestTheChainJudgeReadsTheWordsOfRunPush(t *testing.T) {
	s := slurp(t, filepath.Join("..", "run-push.sh"))
	for _, l := range []string{
		`log() { printf '%s run-push: %s\n' `,
		`log "dispatch of $wf $* on main's head $sha, run $run"`,
		`echo "    not run here: $wf ($reason)`,
		`log "REFUSED by `, `log "JUDGED AGAIN by `, `log "STOPPED at `,
		`log "chain done: $done_items item(s)"`,
	} {
		if !strings.Contains(s, l) {
			t.Errorf("run-push.sh no longer has: %s", l)
		}
	}
}
