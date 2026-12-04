package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The recordings of this file are act's own lines of runs on the runner's machines on
// 4 December, the raw output of the steps left out (testdata/act/cases.txt):
//   - cleanup-stop-detect: chart-tests-pr.yaml on pull request 9564 (db64e41bb3), its first try:
//     detect ("which charts changed") succeeded, act could not remove its container in 60 s
//     ("context deadline exceeded"), stopped before chart-tests and exited 1;
//   - collision-detect: the run again of the same workflow, same names: detect's Set up job met
//     its first container still being removed ("removal of container ... is already in
//     progress", "volume is in use");
//   - pass-detect: a later run of the same head on a calm machine: detect and the three
//     combinations of chart-tests passed;
//   - cleanup-stop-gate: foundation-gate.yaml on pull request 9635 (b854f01736): unit and
//     harness succeeded, act could not remove harness's container and never reached addresses,
//     outside and live, whose own if skips them on a pull request.
//
// The jobs' if, needs and outputs below are those of the two workflow files on that day.

const chartTestsJobs = `{"jobs":{
"detect":{"name":"which charts changed","runs-on":"ubuntu-latest","outputs":{"matrix":"${{ steps.changed.outputs.matrix }}"},
  "steps":[{"uses":"actions/checkout@v4"},{"name":"Detect charts to test","id":"changed","run":"echo matrix=... >> \"$GITHUB_OUTPUT\""}]},
"chart-tests":{"name":"chart/tests/*.sh — ${{ matrix.path }}","needs":"detect","if":"${{ needs.detect.outputs.matrix != '{\"include\":[]}' }}",
  "strategy":{"fail-fast":false,"max-parallel":4,"matrix":"${{ fromJSON(needs.detect.outputs.matrix) }}"},"steps":[{"id":"upgrade","run":"true"}]}}}`

const foundationGateJobs = `{"jobs":{
"unit":{"name":"suite unit tests + gate self-tests (no cluster)"},
"harness":{"name":"row map and browser harness self-test (no cluster)","if":"github.event_name == 'pull_request' || github.event_name == 'merge_group'"},
"candidate":{"name":"verify the candidate","if":"inputs.candidate_id != '' && github.event_name != 'pull_request' && github.event_name != 'merge_group'"},
"addresses":{"needs":["unit","candidate"],"if":"${{ !cancelled() && github.event_name != 'pull_request' && github.event_name != 'merge_group' && (github.event_name != 'schedule' || vars.GATE_NIGHTLY_ENV != '') && needs.unit.result == 'success' && (needs.candidate.result == 'success' || (inputs.candidate_id == '' && needs.candidate.result == 'skipped')) }}"},
"outside":{"needs":["addresses"],"if":"${{ !cancelled() && needs.addresses.result == 'success' }}"},
"live":{"needs":["unit","candidate","addresses","outside"],"if":"${{ !cancelled() && github.event_name != 'pull_request' && github.event_name != 'merge_group' && (github.event_name != 'schedule' || vars.GATE_NIGHTLY_ENV != '') && needs.unit.result == 'success' && (needs.candidate.result == 'success' || (inputs.candidate_id == '' && needs.candidate.result == 'skipped')) }}"}}}`

func detectJobs() []*selJob {
	return []*selJob{
		{File: "w.yaml", ID: "detect", Name: "which charts changed"},
		{File: "w.yaml", ID: "chart-tests", Name: "chart/tests/*.sh — ${{ matrix.path }}", MatrixKeys: nil, Needs: []string{"detect"}},
	}
}

func gateJobs() []*selJob {
	return []*selJob{
		{File: "w.yaml", ID: "unit", Name: "suite unit tests + gate self-tests (no cluster)"},
		{File: "w.yaml", ID: "harness", Name: "row map and browser harness self-test (no cluster)"},
		{File: "w.yaml", ID: "candidate", Name: "verify the candidate"},
		{File: "w.yaml", ID: "addresses", Name: "control-plane addresses of ${{ inputs.env || github.event_name == 'schedule' && vars.GATE_NIGHTLY_ENV || '' }}", Needs: []string{"unit", "candidate"}},
		{File: "w.yaml", ID: "outside", Name: "dial the API port and the peer ports from outside", Needs: []string{"addresses"}},
		{File: "w.yaml", ID: "live", Name: "live gate run on ${{ inputs.env || github.event_name == 'schedule' && vars.GATE_NIGHTLY_ENV || '' }}", Needs: []string{"unit", "candidate", "addresses", "outside"}},
	}
}

// runFor is a watcher of w.yaml in dir, as run-workflow.sh starts it: the workflow file, the
// pull_request event of pull request 9653, and the run's kept file.
func runFor(t *testing.T, dir string, attempt, try int, wfJSON string, jobs ...*selJob) *watcher {
	t.Helper()
	w := watcherFor(t, dir, "w.yaml", attempt, try, 100, jobs...)
	w.event = "pull_request"
	w.pr = "9653"
	w.wfRaw = func() ([]byte, error) { return []byte(wfJSON), nil }
	w.keptPath = filepath.Join(dir, "kept-w.jsonl")
	if err := w.loadKept(); err != nil {
		t.Fatal(err)
	}
	return w
}

// A: act could not remove a container after the job's steps passed, and stopped before the jobs
// of the next stage. The jobs that ran are success; addresses and live, whose if is false on a
// pull request, and outside, which needs addresses' success, are skipped as act would have
// skipped them; the workflow passes. On main the first try runs the workflow again and the
// second writes the three error "did not run" (act exit code 1).
func TestACleanupStopIsNoFailureAndAnIfFalseOnTheEventIsASkip(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 1, 1, foundationGateJobs, gateJobs()...)
	if err := w.finish(feed(t, w, "cleanup-stop-gate"), ""); err != nil {
		t.Fatalf("finish: %v, want the workflow passed", err)
	}
	for _, c := range []string{"suite unit tests + gate self-tests (no cluster)", "row map and browser harness self-test (no cluster)"} {
		if s, d := stateOf(t, dir, c); s != "success" || !strings.HasPrefix(d, "success in") {
			t.Errorf("%s: %s %q, want success", c, s, d)
		}
	}
	for c, term := range map[string]string{
		gateJobs()[3].Name: "github.event_name != 'pull_request'",
		gateJobs()[4].Name: "needs.addresses.result == 'success'",
		gateJobs()[5].Name: "github.event_name != 'pull_request'",
	} {
		s, d := stateOf(t, dir, c)
		if s != "success" || !strings.HasPrefix(d, "skipped") || !strings.Contains(d, "its if is false on pull_request: "+term) {
			t.Errorf("%s: %s %q, want success skipped on %q", c, s, d, term)
		}
	}
	if err := runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-check"}); err != nil {
		t.Errorf("the run's verdict: %v", err)
	}
}

// A and B: the first try of chart-tests-pr.yaml. detect passed (its container's removal failed
// after its steps): success, and kept with its output; chart-tests, whose if reads detect's
// output, cannot be judged: the workflow runs once more. The stub hands the same output on.
func TestASuccessIsKeptWithItsOutputs(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 1, 1, chartTestsJobs, detectJobs()...)
	if err := w.finish(feed(t, w, "cleanup-stop-detect"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("finish: %v, want the run again", err)
	}
	if s, d := stateOf(t, dir, "which charts changed"); s != "success" {
		t.Errorf("detect: %s %q, want success", s, d)
	}
	kept, err := readKept(filepath.Join(dir, "kept-w.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"include":[{"path":"platform/cert-manager-powerdns-webhook"},{"path":"platform/powerdns"},{"path":"products/catalyst"}]}`
	if k, ok := kept["detect"]; !ok || k.Outputs["changed"]["matrix"] != want || k.Try != 1 {
		t.Fatalf("kept: %+v, want detect with changed.matrix %s", kept, want)
	}
	defs, err := parseDefs([]byte(chartTestsJobs))
	if err != nil {
		t.Fatal(err)
	}
	stub := stubJob(defs["detect"], kept["detect"].Outputs)
	b, _ := json.Marshal(stub)
	var got struct {
		RunsOn  string            `json:"runs-on"`
		Name    string            `json:"name"`
		Outputs map[string]string `json:"outputs"`
		Steps   []struct {
			ID  string            `json:"id"`
			Env map[string]string `json:"env"`
			Run string            `json:"run"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.RunsOn != keptLabel || got.Name != "which charts changed" || got.Outputs["matrix"] != "${{ steps.changed.outputs.matrix }}" || len(got.Steps) != 2 || got.Steps[1].ID != "changed" {
		t.Fatalf("stub: %s", b)
	}
	if strings.Contains(string(b), "${{ fromJSON") || strings.Contains(got.Steps[1].Env["OWNCI_OUT"], "{") {
		t.Errorf("a recorded value must reach the stub only in base64: %s", b)
	}
	// The stub's step, as act runs it on the machine: GITHUB_OUTPUT gets the recorded value.
	out := filepath.Join(dir, "github_output")
	cmd := exec.Command("bash", "-e", "-c", got.Steps[1].Run) //nolint:gosec // G204: the stub's fixed script
	cmd.Env = append(os.Environ(), "OWNCI_OUT="+got.Steps[1].Env["OWNCI_OUT"], "GITHUB_OUTPUT="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the stub's step: %v %s", err, b)
	}
	if v := readOutputFile(t, out)["matrix"]; v != want {
		t.Errorf("the stub wrote matrix=%q, want %q", v, want)
	}
}

// B, the watcher's part: the run again of the same workflow with detect kept. The recording fed
// (pass-detect) is a run where detect did run again, so this shows that the watcher does not
// read a kept job's lines as a run of it: its success stands (no new status), and the workflow
// passes. That the job is not started again is ownci keep's part (TestKeepPutsTheStubInPlace).
// On main the run again started detect again under the same container name and wrote it failure
// "failed twice in Set up job".
func TestAKeptJobIsNotStartedAgain(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 1, 1, chartTestsJobs, detectJobs()...)
	if err := w.finish(feed(t, w, "cleanup-stop-detect"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("first try: %v", err)
	}
	_, before := stateOf(t, dir, "which charts changed")
	w = runFor(t, dir, 2, 2, chartTestsJobs, detectJobs()...)
	if err := w.finish(feed(t, w, "pass-detect"), ""); err != nil {
		t.Fatalf("the run again: %v, want passed", err)
	}
	if s, d := stateOf(t, dir, "which charts changed"); s != "success" || d != before {
		t.Errorf("detect: %s %q, want its first success %q unchanged", s, d, before)
	}
	if p := w.p.lastPosted("which charts changed"); p != "" {
		t.Errorf("the run again posted detect: %q", p)
	}
	rs, _ := latestResults(filepath.Join(dir, "results.tsv"))
	n := 0
	for _, r := range rs {
		if r.State != "success" || r.Try != 2 {
			t.Errorf("%s: %s (try %d), want success of try 2", r.Context, r.State, r.Try)
		}
		n++
	}
	if n != 4 {
		t.Errorf("%d results, want detect and three combinations of chart-tests: %+v", n, rs)
	}
}

// B: the stub of a kept job runs on the machine; when it does not succeed, the kept success was
// not handed on (its outputs may be missing for the jobs that need it): the job is the runner's
// error, posted once, never its first success left standing.
func TestAStubThatDoesNotSucceedIsTheRunnersError(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 1, 1, chartTestsJobs, detectJobs()...)
	if err := w.finish(feed(t, w, "cleanup-stop-detect"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("first try: %v", err)
	}
	w = runFor(t, dir, 2, 2, chartTestsJobs, detectJobs()...)
	w.handle([]byte(`{"job":"Chart tests (PR) #9564 db64e41 1/which charts changed","jobID":"detect","jobResult":"failure","level":"info","matrix":{},"msg":"🏁  Job failed"}`))
	want := "error: runner error, not the change's: the stub of its kept success ended failure" + byHand
	if got := w.p.lastPosted("which charts changed"); got != want {
		t.Errorf("detect: posted %q, want %q", got, want)
	}
}

// byHand is the command a runner's error of w.yaml names (runFor: pull request 9653).
const byHand = "; by hand: sh /opt/ownci/src/run-pr.sh 9653 w.yaml"

// C (the watcher's part): Set up job met the earlier try's container still being removed. That
// is an error of the runner, not a failure of the change, and the jobs that need the job are the
// runner's too: each is posted once, error, "runner error, not the change's: <cause>; by hand:
// <command>", and the watcher exits 77 (final: nothing starts it again by itself). On main: detect
// failure "failed twice in Set up job", chart-tests error "not run, needs detect which failed".
func TestASetUpJobThatMetARemovalInProgressIsTheRunnersError(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 2, 2, chartTestsJobs, detectJobs()...)
	var err error
	posted := captureStderr(t, func() { err = w.finish(feed(t, w, "collision-detect"), "") })
	if !errors.Is(err, errRunnerError) {
		t.Fatalf("finish: %v, want the runner's error (exit 77)", err)
	}
	for c, want := range map[string]string{
		"which charts changed":                  "error: runner error, not the change's: Set up job met its container still being removed" + byHand,
		"chart/tests/*.sh — ${{ matrix.path }}": "error: runner error, not the change's: not run, needs detect (a runner error)" + byHand,
	} {
		if got := w.p.lastPosted(c); got != want {
			t.Errorf("%s: posted %q, want %q", c, got, want)
		}
		if n := strings.Count(posted, "status "+c+" error: "); n != 1 {
			t.Errorf("%s: posted error %d times, want once", c, n)
		}
	}
}

// C: the runner could not clear the earlier try's containers in time: act is not started, the
// kept job keeps its success (not posted again), and every other job is posted the runner's error
// with the cause and the command that starts the workflow again by hand.
func TestNotStartedWritesTheRunnersErrorButKeepsASuccess(t *testing.T) {
	dir := t.TempDir()
	w := runFor(t, dir, 1, 1, chartTestsJobs, detectJobs()...)
	_ = w.finish(feed(t, w, "cleanup-stop-detect"), "")
	w = runFor(t, dir, 2, 2, chartTestsJobs, detectJobs()...)
	if err := w.notStarted("first try's containers stayed 120 s", ""); !errors.Is(err, errRunnerError) {
		t.Fatalf("notStarted: %v, want the runner's error (exit 77)", err)
	}
	if got := w.p.lastPosted("which charts changed"); got != "" {
		t.Errorf("detect, kept: posted %q, want nothing (its first success stands)", got)
	}
	if s, _ := stateOf(t, dir, "which charts changed"); s != "success" {
		t.Errorf("detect: %s, want its kept success", s)
	}
	want := "error: runner error, not the change's: first try's containers stayed 120 s" + byHand
	if got := w.p.lastPosted("chart/tests/*.sh — ${{ matrix.path }}"); got != want {
		t.Errorf("chart-tests: posted %q, want %q", got, want)
	}
}

// A job that ran in an earlier try of the run and failed, or succeeded without being kept (a
// matrix combination), has a result of the change: notStarted keeps it (its line again for this
// try, its status not posted again) and writes the runner's error only for the jobs with none.
// Before, every job that was not kept became "runner error, not the change's", a real failure too.
func TestNotStartedKeepsAResultOfTheChange(t *testing.T) {
	jobs := []*selJob{
		{File: "w.yaml", ID: "lint", Name: "lint"},
		{File: "w.yaml", ID: "unit", Name: "unit (${{ matrix.go }})", MatrixKeys: []string{"go"}},
		{File: "w.yaml", ID: "e2e", Name: "e2e"},
		{File: "w.yaml", ID: "report", Name: "report", Needs: []string{"e2e"}},
	}
	for _, c := range []struct {
		what, lint string
		want       error
	}{
		{"lint failed", "failure", errRunnerError},
		{"lint passed", "success", errRunnerError},
	} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "results.tsv"), "w.yaml\t\tstart\t0\tact-w.1.jsonl\t1\n"+
			"w.yaml\tlint\t"+c.lint+"\t12\tlint.1.log\t1\tlint\n"+
			"w.yaml\tunit (1.22)\tsuccess\t30\tunit_1.22.1.log\t1\tunit\n"+
			"w.yaml\te2e\tpending\t5\te2e.1.log\t1\te2e\n")
		w := runFor(t, dir, 2, 2, `{"jobs":{}}`, jobs...)
		if err := w.notStarted("first try's containers stayed 120 s", ""); !errors.Is(err, c.want) {
			t.Errorf("%s: notStarted: %v, want %v", c.what, err, c.want)
		}
		for _, ctx := range []string{"lint", "unit (1.22)"} {
			if got := w.p.lastPosted(ctx); got != "" {
				t.Errorf("%s: %s was posted again: %q", c.what, ctx, got)
			}
		}
		for _, ctx := range []string{"e2e", "report"} {
			if got := w.p.lastPosted(ctx); !strings.HasPrefix(got, "error: "+runnerErrorNote+" first try's containers stayed 120 s;") {
				t.Errorf("%s: %s posted %q, want the runner's error", c.what, ctx, got)
			}
		}
		rs, err := latestResults(filepath.Join(dir, "results.tsv"))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range rs {
			got[r.Context] = r.State
		}
		if got["lint"] != c.lint || got["unit (1.22)"] != "success" || got["e2e"] != "error" || got["report"] != "error" {
			t.Errorf("%s: the run's latest results %v, want lint %s, unit success, e2e and report error", c.what, got, c.lint)
		}
	}
	// Nothing without a result: no runner's error; a failure kept is the workflow's failure (exit 1).
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "results.tsv"), "w.yaml\tlint\tfailure\t12\tlint.1.log\t1\tlint\n")
	w := runFor(t, dir, 2, 2, `{"jobs":{}}`, jobs[0])
	if err := w.notStarted("first try's containers stayed 120 s", ""); err == nil || errors.Is(err, errRunnerError) {
		t.Errorf("a failure kept and nothing else: %v, want a failure of the workflow (exit 1)", err)
	}
}

// The command stays whole in the 140 characters GitHub keeps, for the longest workflow file name
// of the repository (47 characters) and a cause too long to fit: the cause is shortened instead.
func TestARunnersErrorKeepsTheCommandWhole(t *testing.T) {
	again := "sh /opt/ownci/src/run-pr.sh 9653 check-cloudinit-primary-kubeconfig-capture.yaml"
	d := runnerErrorDesc("act stopped in a container cleanup before it, and then again before every later job", again)
	if n := len([]rune(d)); n > 140 {
		t.Errorf("%d characters, GitHub keeps 140: %q", n, d)
	}
	if !strings.HasPrefix(d, "runner error, not the change's: act stopped") || !strings.HasSuffix(d, "; by hand: "+again) {
		t.Errorf("%q, want the note, the cause shortened and the command whole", d)
	}
	if d := runnerErrorDesc("disk full in 4 tries", "sh /opt/ownci/src/run-pr.sh 9653 w.yaml"); d != "runner error, not the change's: disk full in 4 tries; by hand: sh /opt/ownci/src/run-pr.sh 9653 w.yaml" {
		t.Errorf("a short one: %q", d)
	}
	for _, c := range []struct{ pr, event, want string }{
		{"9653", "pull_request", "sh /opt/ownci/src/run-pr.sh 9653 w.yaml"},
		{"0", "pull_request", "sh /opt/ownci/src/run-main.sh w.yaml"},
		{"0", "push", "sh /opt/ownci/src/run-push.sh sha w.yaml"},
	} {
		w := &watcher{p: newPoster("o/r", "sha", "", true), workflow: "w.yaml", pr: c.pr, event: c.event}
		if got := w.againByHand(); got != c.want {
			t.Errorf("pr %s, %s: %q, want %q", c.pr, c.event, got, c.want)
		}
	}
}

// D: an if is judged only when it is false with certainty on the event and the run's results.
func TestIfFalse(t *testing.T) {
	done := map[string]string{"a": "skipped", "b": "success", "r": "runner"}
	seen := map[string]bool{"a": true, "b": true, "r": true}
	cases := []struct {
		expr   string
		needs  []string
		false_ bool
	}{
		{"${{ !cancelled() && github.event_name != 'pull_request' && x }}", nil, true},
		{"github.event_name == 'push'", nil, true},
		{"(github.event_name == 'PUSH')", nil, true},
		{"github.event_name == 'Pull_Request'", nil, false},
		{"github.event_name == 'push' || inputs.x", nil, false},
		{"(github.event_name == 'push' || inputs.x) && y", nil, false},
		{"needs.a.result == 'success' && always()", []string{"a"}, true},
		{"needs.b.result == 'success'", []string{"b"}, false},
		{"needs.c.result == 'success'", []string{"c"}, false},
		// r met an error of the runner: its result is not known, so the if is not decided.
		{"needs.r.result == 'success'", []string{"r"}, false},
		{"needs.r.result != 'runner'", []string{"r"}, false},
		{"contains(github.ref, 'a && b')", nil, false},
		{"'x' == 'x && y'", nil, true},
		{"", []string{"a"}, true},
		{"", []string{"b"}, false},
		{"always()", []string{"a"}, false},
		{"inputs.x != ''", nil, false},
		{"false", nil, true},
	}
	for _, c := range cases {
		_, got := ifFalse(&jobDef{If: c.expr, Needs: c.needs}, "pull_request", done, seen)
		if got != c.false_ {
			t.Errorf("ifFalse(%q, needs %v) = %v, want %v", c.expr, c.needs, got, c.false_)
		}
	}
}

// keepable: a matrix job, or one whose outputs come from a step that is not a run step, runs
// again.
func TestKeepable(t *testing.T) {
	defs, err := parseDefs([]byte(`{"jobs":{
"a":{"outputs":{"o":"${{ steps.s.outputs.o }}"},"steps":[{"id":"s","run":"x"}]},
"b":{"outputs":{"o":"${{ steps.s.outputs.o }}"},"steps":[{"id":"s","uses":"some/action@v1"}]},
"c":{"strategy":{"matrix":{"p":[1,2]}},"steps":[{"run":"x"}]},
"d":{"steps":[{"uses":"x/y@v1"}]},
"e":{"uses":"./.github/workflows/other.yaml"},
"f":{"outputs":{"o":"${{ steps.s.outputs.o || 'none' }}"},"steps":[{"id":"s","run":"x"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"a": true, "b": false, "c": false, "d": true, "e": false, "f": false} {
		if got := keepable(defs[id]); got != want {
			t.Errorf("keepable(%s) = %v, want %v", id, got, want)
		}
	}
}

// readOutputFile reads a GITHUB_OUTPUT file of name<<delimiter blocks.
func readOutputFile(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	lines := strings.Split(string(b), "\n")
	for i := 0; i < len(lines); i++ {
		name, delim, ok := strings.Cut(lines[i], "<<")
		if !ok {
			continue
		}
		var v []string
		for i++; i < len(lines) && lines[i] != delim; i++ {
			v = append(v, lines[i])
		}
		out[name] = strings.Join(v, "\n")
	}
	return out
}

// The value in base64 is what keptOutScript decodes.
func TestOutputFileRoundTrip(t *testing.T) {
	v := "line one\nownci_x\n${{ secrets.X }}"
	f := outputFile(map[string]string{"m": v, "n": ""})
	dir := t.TempDir()
	out := filepath.Join(dir, "o")
	cmd := exec.Command("bash", "-e", "-c", keptOutScript) //nolint:gosec // G204: the fixed script
	cmd.Env = append(os.Environ(), "OWNCI_OUT="+base64.StdEncoding.EncodeToString([]byte(f)), "GITHUB_OUTPUT="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	got := readOutputFile(t, out)
	if got["m"] != v || got["n"] != "" || len(got) != 2 {
		t.Errorf("round trip: %q", got)
	}
}

// A runner's error is final for the run: ci-gate counts it red and ends (failure, with the
// count), never pending; so does a context two workflows share when one part is the runner's
// error, in the form ownci restate writes and in the form a watcher writes.
func TestGateCountsARunnersErrorRedAndEnds(t *testing.T) {
	ok := commitStatus{Context: "a", State: "success"}
	runner := commitStatus{Context: "b", State: "error", Description: runnerErrorDesc("act stopped in a container cleanup before it", "sh /opt/ownci/src/run-pr.sh 9653 w.yaml")}
	if st, d := gateVerdict("ci-gate", []commitStatus{ok, runner}); st != "failure" || d != "1 of 2 red: b" {
		t.Errorf("a runner's error: %s %q, want failure \"1 of 2 red: b\"", st, d)
	}
	wfs := []string{"a.yaml", "w.yaml"}
	st, d := aggregate("build", wfs, map[string]string{"a.yaml\tbuild": "error", "w.yaml\tbuild": "success"})
	if v, vd := gateVerdict("ci-gate", []commitStatus{{Context: "lint", State: "success"}, {Context: "build", State: st, Description: d}}); st != "error" || v != "failure" {
		t.Errorf("restate of a shared context with a runner's error: %s %q, ci-gate %s %q, want error and failure", st, d, v, vd)
	}
	w, dir := newFixtureWatcher(t, 1, &selJob{ID: "build", Name: "build", File: "w.yaml"})
	w.shared = map[string][]string{"build": wfs}
	if err := os.WriteFile(filepath.Join(dir, "state", fileName("build")+"@"+fileName(stem("a.yaml"))), []byte("error\t"+runner.Description+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.report(&entry{job: w.jobs["build"], context: "build"}, "success", "success in 1s")
	posted := w.p.lastPosted("build")
	if !strings.HasPrefix(posted, "error: error (a error, w success); ") {
		t.Fatalf("the watcher posted %q, want error naming both parts", posted)
	}
	if v, _ := gateVerdict("ci-gate", []commitStatus{{Context: "build", State: "error", Description: strings.TrimPrefix(posted, "error: ")}}); v != "failure" {
		t.Errorf("ci-gate on the watcher's shared context: %s, want failure", v)
	}
	keepsRunnersError(t, "the watcher, its own part success", strings.TrimPrefix(posted, "error: "), "sh /opt/ownci/src/run-pr.sh 9653 w.yaml")
}

// keepsRunnersError fails the test when the description d of a shared context one part of which
// is a runner's error lost runnerErrorNote or the by-hand command (again), or is longer than the
// 140 characters GitHub keeps (post would cut its end).
func keepsRunnersError(t *testing.T, what, d, again string) {
	t.Helper()
	if !strings.Contains(d, runnerErrorNote) || !strings.HasSuffix(d, "; by hand: "+again) || len([]rune(d)) > 140 {
		t.Errorf("%s: %q (%d characters), want runnerErrorNote and %q whole, in 140 characters", what, d, len([]rune(d)), again)
	}
}

// Fourth review of pull request 9653, I1: a runner's error on a context five workflows share
// ("build"; it is a job of 24 workflows) lost its note and its by-hand command, in the form a
// watcher writes (the list of parts put in front, post cut the end) and in the form ownci
// restate writes (the parts alone). Both keep them, within 140 characters.
func TestASharedContextKeepsARunnersErrorAndItsCommand(t *testing.T) {
	wfs := []string{"a.yaml", "b.yaml", "c.yaml", "d.yaml", "w.yaml"}
	why := "act stopped in a container cleanup before it, and then again before every later job of the workflow"
	// The watcher of w.yaml, whose own part is the runner's error.
	w, dir := newFixtureWatcher(t, 1, &selJob{ID: "build", Name: "build", File: "w.yaml"})
	w.pr = "9653"
	w.shared = map[string][]string{"build": wfs}
	for _, f := range wfs[:4] {
		if err := os.WriteFile(filepath.Join(dir, "state", fileName("build")+"@"+fileName(stem(f))), []byte("success\tsuccess in 1s\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w.runnerErr(&entry{job: w.jobs["build"], context: "build"}, why)
	posted := w.p.lastPosted("build")
	if !strings.HasPrefix(posted, "error: error (w error, 4 success); ") {
		t.Errorf("the watcher posted %q, want error naming its own part and counting the 4 others", posted)
	}
	keepsRunnersError(t, "the watcher, its own part the runner's error", strings.TrimPrefix(posted, "error: "), "sh /opt/ownci/src/run-pr.sh 9653 w.yaml")
	// ownci restate, from the run's results: w's part error, c's part not run and without a result.
	var sel []selJob
	var res strings.Builder
	for _, f := range wfs {
		sel = append(sel, selJob{ID: "build", Name: "build", File: f})
		switch f {
		case "w.yaml":
			res.WriteString(f + "\tbuild\terror\t60\tbuild.log\t1\tbuild\n")
		case "c.yaml":
		default:
			res.WriteString(f + "\tbuild\tsuccess\t5\tbuild.log\t1\tbuild\n")
		}
	}
	results := filepath.Join(t.TempDir(), "results.tsv")
	if err := os.WriteFile(results, []byte(res.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	run := append(append([]selJob{}, sel[:2]...), sel[3:]...)
	st, err := restated(run, sel, results, "", "9653")
	if err != nil {
		t.Fatal(err)
	}
	if st["build"][0] != "error" || !strings.HasPrefix(st["build"][1], "error (c error, w error, 3 success); ") {
		t.Errorf("restate: %q, want error naming c and w and counting the 3 others", st["build"])
	}
	keepsRunnersError(t, "ownci restate", st["build"][1], "sh /opt/ownci/src/run-pr.sh 9653 c.yaml w.yaml")
	if v, _ := gateVerdict("ci-gate", []commitStatus{{Context: "build", State: st["build"][0], Description: st["build"][1]}}); v != "failure" {
		t.Errorf("ci-gate on restate's shared context: %s, want failure", v)
	}
	// A part with no runner's error keeps the form it had.
	if d := fitShared("success", []string{"a success", "w success"}, "success in 1s"); d != "success (a success, w success); success in 1s" {
		t.Errorf("fitShared without a runner's error: %q", d)
	}
}

// needTool fails the test when a tool that the runner's image and machines have (yq) is not on
// PATH: a skip reads as a pass in CI (test-ungated-trees.yaml only warns on one), and this was
// the only test of ownci keep. Only a developer's host, said explicitly by OWNCI_DEV_HOST=1,
// skips it, and says so loudly (second review of pull request 9653, finding 5).
func needTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err == nil {
		return
	}
	if os.Getenv("OWNCI_DEV_HOST") == "1" {
		t.Skipf("SKIPPED, NOT RUN: %s is not on PATH and OWNCI_DEV_HOST=1 says this is a developer's host; the runner's image and machines have it, and there this test runs", name)
	}
	t.Fatalf("%s is not on PATH: the runner's image (image/Containerfile) and machines have it, and this test must run there; on a developer's host without it, OWNCI_DEV_HOST=1 skips it", name)
}

// B, ownci keep's part: in the workflow file act will run, the kept job (detect) is replaced by
// its stub on the machine itself (runs-on ownci-kept, no container, its recorded outputs), so act
// does not start it again; the job that needs it (chart-tests) is left as it was, and keepJobs
// names detect (ownci keep prints it, and only then run-workflow.sh maps ownci-kept to the
// machine: keep_jobs). A kept job that is not in the file, or a job of the workflow's own on
// runs-on ownci-kept, is refused with the file unchanged, and run-workflow.sh then runs every
// job again without the mapping. It needs yq, as run-workflow.sh does (needTool).
func TestKeepPutsTheStubInPlace(t *testing.T) {
	needTool(t, "yq")
	dir := t.TempDir()
	file := filepath.Join(dir, "w.yaml")
	if err := os.WriteFile(file, []byte(chartTestsJobs), 0o600); err != nil {
		t.Fatal(err)
	}
	// Nothing kept yet: nothing replaced, nothing to map.
	if ids, err := keepJobs(filepath.Join(dir, "kept-w.jsonl"), file); err != nil || len(ids) != 0 {
		t.Fatalf("ownci keep with no kept job: %v %v, want none replaced", ids, err)
	}
	w := runFor(t, dir, 1, 1, chartTestsJobs, detectJobs()...)
	if err := w.finish(feed(t, w, "cleanup-stop-detect"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("first try: %v", err)
	}
	ids, err := keepJobs(filepath.Join(dir, "kept-w.jsonl"), file)
	if err != nil {
		t.Fatalf("ownci keep: %v", err)
	}
	if strings.Join(ids, ",") != "detect" {
		t.Errorf("ownci keep replaced %v, want detect", ids)
	}
	raw, err := yqJSON(file)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := parseDefs(raw)
	if err != nil {
		t.Fatal(err)
	}
	var runsOn string
	_ = json.Unmarshal(defs["detect"].Raw["runs-on"], &runsOn)
	if runsOn != keptLabel || defs["detect"].Raw["container"] != nil || len(defs["detect"].RunSteps) == 0 {
		t.Errorf("detect after ownci keep: runs-on %q, %s", runsOn, raw)
	}
	if !defs["chart-tests"].Matrix || defs["chart-tests"].Raw["strategy"] == nil {
		t.Errorf("chart-tests changed by ownci keep: %s", raw)
	}
	for _, c := range []struct{ what, wf string }{
		{"a kept job that is not in the file", `{"jobs":{"lint":{"runs-on":"ubuntu-latest","steps":[{"run":"true"}]}}}`},
		{"a job of the workflow's own on runs-on ownci-kept", strings.Replace(chartTestsJobs, `"chart-tests":{`, `"own":{"runs-on":["ownci-kept"],"steps":[{"run":"true"}]},"chart-tests":{`, 1)},
	} {
		other := filepath.Join(dir, "other.yaml")
		if err := os.WriteFile(other, []byte(c.wf), 0o600); err != nil {
			t.Fatal(err)
		}
		if ids, err := keepJobs(filepath.Join(dir, "kept-w.jsonl"), other); err == nil {
			t.Errorf("%s: ownci keep replaced %v, want a refusal", c.what, ids)
		}
		if b, _ := os.ReadFile(other); string(b) != c.wf { //nolint:gosec // G304: the test's own file
			t.Errorf("%s: ownci keep changed the file it refused: %s", c.what, b)
		}
	}
}

// 3: a job ended while the disk was full and the containers of that try were still there, so
// run-workflow.sh does not queue the workflow again under the same names (disk_full, tries.sh,
// test-run-workflow.sh) and runs the watcher with -runner-error. The job the watcher had written
// "runner disk full ...; queued again" is then posted the runner's error, final for the run, with
// the command that starts the workflow again by hand, and ci-gate counts it red and ends.
func TestADiskFullTryWhoseContainersStayedIsTheRunnersError(t *testing.T) {
	dir := t.TempDir()
	s1 := []*selJob{{File: "s1-shared.yaml", ID: "test", Name: "test"}, {File: "s1-shared.yaml", ID: "x", Name: "x"}}
	w := watcherFor(t, dir, "s1-shared.yaml", 1, 1, 0, s1...)
	if err := w.finish(feed(t, w, "shared-s1-round1"), ""); !errors.Is(err, errDiskFull) {
		t.Fatalf("the try: %v, want the full disk", err)
	}
	if s, d := stateOf(t, dir, "x"); s != "error" || !strings.HasPrefix(d, "runner disk full") {
		t.Fatalf("x after the try: %s %q", s, d)
	}
	w = watcherFor(t, dir, "s1-shared.yaml", 1, 1, 100, s1...)
	w.pr = "9653"
	if err := w.notStarted("disk full, containers stayed 120 s", ""); !errors.Is(err, errRunnerError) {
		t.Fatalf("notStarted: %v, want the runner's error (exit 77)", err)
	}
	want := "error: runner error, not the change's: disk full, containers stayed 120 s; by hand: sh /opt/ownci/src/run-pr.sh 9653 s1-shared.yaml"
	if got := w.p.lastPosted("x"); got != want {
		t.Errorf("x: posted %q, want %q", got, want)
	}
	if got := w.p.lastPosted("test"); got != "" {
		t.Errorf("test, which passed in that try: posted %q, want its success left as it was", got)
	}
	if v, vd := gateVerdict("ci-gate", []commitStatus{{Context: "lint", State: "success"}, {Context: "x", State: "error", Description: strings.TrimPrefix(want, "error: ")}}); v != "failure" {
		t.Errorf("ci-gate: %s %q, want failure: it ends", v, vd)
	}
}
