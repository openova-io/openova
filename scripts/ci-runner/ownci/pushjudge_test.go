package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var judgeNow = time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)

// judgeFixture: a base commit, five merges and a hand push changing a pin (commits[6]).
type judgeFixture struct {
	a       judgeArgs
	src     string
	commits []string
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commitIn commits everything (an empty commit when nothing changed) and returns its id.
func commitIn(t *testing.T, dir, msg string) string {
	t.Helper()
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "--allow-empty", "-m", msg)
	return gitIn(t, dir, "rev-parse", "HEAD")
}

// rangeLogOf is what run-push.sh's git prints for the push from before to sha.
func rangeLogOf(t *testing.T, dir, before, sha string) string {
	t.Helper()
	return gitIn(t, dir, "log", "--first-parent", "-m", "--no-renames", "--name-only", "--format=commit %H", before+".."+sha)
}

func writeTestFile(t *testing.T, path, s string) {
	t.Helper()
	if err := writeLine(path, s); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(path string) string {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "<absent>"
	}
	return strings.TrimSpace(string(b))
}

func newJudgeFixture(t *testing.T) *judgeFixture {
	dir := t.TempDir()
	f := &judgeFixture{src: filepath.Join(dir, "src")}
	gitIn(t, dir, "init", "-q", "-b", "main", "src")
	for _, p := range []string{"README.md", "services/a", "docs/b", "services/c", "docs/d", "services/e", "products/catalyst/chart/Chart.yaml"} {
		writeTestFile(t, filepath.Join(f.src, p), p)
		f.commits = append(f.commits, commitIn(t, f.src, p))
	}
	ci := filepath.Join(dir, "ci")
	f.a = judgeArgs{ci: ci, before: f.commits[0], sha: f.commits[6], here: "/opt/ci-runner", retries: 12}
	f.a.run = filepath.Join(ci, "push", f.a.sha, "run-1")
	writeTestFile(t, filepath.Join(f.a.run, "workflows.txt"), pushCheckWorkflow+"\ncatalyst-build.yaml\nservices-build.yaml")
	writeTestFile(t, f.path("last-main"), f.a.sha)
	writeTestFile(t, f.path(f.a.sha, ".pushed"), "")
	savedNow, savedSelect, savedOut := pushJudgeNow, pushJudgeSelect, pushJudgeOut
	t.Cleanup(func() { pushJudgeNow, pushJudgeSelect, pushJudgeOut = savedNow, savedSelect, savedOut })
	pushJudgeNow = func() time.Time { return judgeNow }
	pushJudgeSelect = fakePushSelect(nil)
	pushJudgeOut = io.Discard
	return f
}

// fakePushSelect selects the build of products/catalyst/ and of services/.
func fakePushSelect(err error) func(string, []string, string) ([]string, error) {
	return func(_ string, paths []string, _ string) ([]string, error) {
		var out []string
		for _, p := range paths {
			if strings.HasPrefix(p, "products/catalyst/") {
				out = append(out, "catalyst-build.yaml")
			}
			if strings.HasPrefix(p, "services/") {
				out = append(out, "services-build.yaml")
			}
		}
		return out, err
	}
}

func (f *judgeFixture) path(p ...string) string {
	return filepath.Join(append([]string{f.a.ci, "push"}, p...)...)
}

// judge writes the verdicts (nil: none; a commit not named passed) and the range, and judges.
func (f *judgeFixture) judge(t *testing.T, verdicts map[int]string, passed bool) []string {
	t.Helper()
	tsv := filepath.Join(f.a.run, "dispatch", "push-check.tsv")
	if err := removeFile(tsv); err != nil {
		t.Fatal(err)
	}
	if verdicts != nil {
		var b strings.Builder
		for i, c := range f.commits[1:] {
			v, ok := verdicts[i+1]
			if !ok {
				v = "pass\tno release-owned line"
			}
			fmt.Fprintf(&b, "%s\t%s\n", c, v)
		}
		writeTestFile(t, tsv, strings.TrimSpace(b.String()))
	}
	f.a.rangeLog = filepath.Join(f.a.run, "range.log")
	writeTestFile(t, f.a.rangeLog, rangeLogOf(t, f.src, f.a.before, f.a.sha))
	f.a.passed = passed
	out, err := judgePush(f.a)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *judgeFixture) rerun(withheld string) string {
	return strings.TrimSpace(fmt.Sprintf("OWNCI_PUSH_BEFORE=%s sh /opt/ci-runner/run-push.sh %s %s", f.a.before, f.a.sha, withheld))
}

// due is what `ownci push-judge -due` prints, reading the state from its file as the poller does.
func (f *judgeFixture) due(t *testing.T, before string) string {
	t.Helper()
	var out bytes.Buffer
	pushJudgeOut = &out
	defer func() { pushJudgeOut = io.Discard }()
	if err := runPushJudge([]string{"-due", "-ci", f.a.ci, "-before", before}); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}

func wantLines(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	if got := readTestFile(path); got != want {
		t.Errorf("%s: %q, want %q", path, got, want)
	}
}

// Five ordinary merges: every release workflow runs once and an earlier count is cleared.
func TestPushJudgeFiveMergesRunEverythingOnce(t *testing.T) {
	f := newJudgeFixture(t)
	f.a.sha = f.commits[5]
	writeTestFile(t, f.path(f.a.before, ".judged-again"), "3")
	wantLines(t, "passed", f.judge(t, nil, true), "run catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
	wantFile(t, f.path(f.a.sha, "to-rerun"), "<absent>")
	wantFile(t, f.path("last-main"), f.commits[6])
}

// A hand push that changes a pin withholds only what its paths select; to-rerun runs it later.
func TestPushJudgeAHandPushWithholdsOnlyWhatItsPathsSelect(t *testing.T) {
	f := newJudgeFixture(t)
	writeTestFile(t, f.path(f.a.before, ".judged-again"), "2")
	got := f.judge(t, map[int]string{6: "refused\tchanges a release-owned line"}, false)
	wantLines(t, "refused", got, "withhold catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, f.path(f.a.sha, "to-rerun"), f.rerun("catalyst-build.yaml"))
	wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
	wantFile(t, filepath.Join(f.a.run, "verdicts.tsv"), readTestFile(filepath.Join(f.a.run, "dispatch", "push-check.tsv")))
	wantFile(t, f.path(f.a.sha, ".pushed"), "")
}

// The API unreachable for two polls, then back: judged again at each poll, then every build once.
func TestPushJudgeTheAPIUnreachableTwoPollsThenBack(t *testing.T) {
	f := newJudgeFixture(t)
	down := map[int]string{}
	for i := 1; i <= 6; i++ {
		down[i] = "unanswered\tGitHub answered 502"
	}
	var all []string
	for poll := 1; poll <= 2; poll++ {
		got := f.judge(t, down, false)
		wantLines(t, "poll", got, "again")
		all = append(all, got...)
		wantFile(t, f.path("last-main"), f.commits[0])
		wantFile(t, f.path(f.a.sha, ".pushed"), "<absent>")
		wantFile(t, f.path(f.a.before, ".judged-again"), fmt.Sprint(poll))
		if at := f.due(t, f.a.before); at != "" {
			t.Errorf("poll %d without a spent rate limit: not judged before %s", poll, at)
		}
		writeTestFile(t, f.path("last-main"), f.a.sha)
		writeTestFile(t, f.path(f.a.sha, ".pushed"), "")
	}
	all = append(all, f.judge(t, nil, true)...)
	wantLines(t, "three polls", all, "again", "again", "run catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
	wantFile(t, f.path(f.a.sha, "to-rerun"), "<absent>")
}

// A chain started by hand (last-main is not the push) is judged again by to-rerun.
func TestPushJudgeAChainByHandIsJudgedAgainByToRerun(t *testing.T) {
	for name, verdicts := range map[string]map[int]string{"no verdict": nil, "all passed": {}} {
		f := newJudgeFixture(t)
		writeTestFile(t, f.path("last-main"), f.commits[3])
		wantLines(t, name, f.judge(t, verdicts, false), "again")
		wantFile(t, f.path(f.a.sha, "to-rerun"), f.rerun(""))
		wantFile(t, f.path("last-main"), f.commits[3])
		wantFile(t, f.path(f.a.before, ".judged-again"), "1")
	}
}

// A spent rate limit: `again` at once, the latest reset recorded in the state file; -due (a new
// reading of the file, as after a restart) skips the push until then; it is judged after.
func TestPushJudgeARateLimitedPushIsSkippedUntilTheResetThenJudged(t *testing.T) {
	f := newJudgeFixture(t)
	at := func(d time.Duration) string { return judgeNow.Add(d).Format(time.RFC3339) }
	got := f.judge(t, map[int]string{
		1: "unanswered\tGitHub's rate limit is spent\t" + at(20*time.Minute),
		2: "unanswered\tGitHub's rate limit is spent\t" + at(40*time.Minute),
		6: "unanswered\tGitHub's rate limit is spent\t" + at(10*time.Minute),
		4: "unanswered\tGitHub answered 502",
	}, false)
	wantLines(t, "rate limit", got, "again")
	state := f.path(f.a.before, ".judged-again")
	wantFile(t, state, "1\nnot-before "+at(40*time.Minute))
	wantFile(t, f.path("last-main"), f.commits[0])
	wantFile(t, f.path(f.a.sha, ".pushed"), "<absent>")

	for _, c := range []struct {
		after time.Duration
		want  string
	}{{0, at(40 * time.Minute)}, {39 * time.Minute, at(40 * time.Minute)}, {40 * time.Minute, ""}, {2 * time.Hour, ""}} {
		pushJudgeNow = func() time.Time { return judgeNow.Add(c.after) }
		if got := f.due(t, f.a.before); got != c.want {
			t.Errorf("-due %v after the judgment: %q, want %q", c.after, got, c.want)
		}
	}

	writeTestFile(t, f.path("last-main"), f.a.sha)
	wantLines(t, "after the reset, a 502", f.judge(t, map[int]string{4: "unanswered\tGitHub answered 502"}, false), "again")
	wantFile(t, state, "2")
	writeTestFile(t, f.path("last-main"), f.a.sha)
	wantLines(t, "then passed", f.judge(t, nil, true), "run catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, state, "<absent>")
}

// While one push waits for the reset, another push of the run is judged at once.
func TestPushJudgeAnotherPushOfTheRunIsJudgedAtOnce(t *testing.T) {
	f := newJudgeFixture(t)
	reset := judgeNow.Add(30 * time.Minute).Format(time.RFC3339)
	wantLines(t, "rate limit", f.judge(t, map[int]string{2: "unanswered\tGitHub's rate limit is spent\t" + reset}, false), "again")

	g := &judgeFixture{a: f.a, src: f.src, commits: f.commits}
	g.a.before, g.a.sha = f.commits[3], f.commits[5]
	g.a.run = g.path(g.a.sha, "run-1")
	writeTestFile(t, filepath.Join(g.a.run, "workflows.txt"), pushCheckWorkflow+"\ncatalyst-build.yaml\nservices-build.yaml")
	if at := g.due(t, g.a.before); at != "" {
		t.Errorf("the other push: not judged before %s", at)
	}
	wantLines(t, "the other push", g.judge(t, map[int]string{5: "refused\tchanges a release-owned line"}, false), "run catalyst-build.yaml", "withhold services-build.yaml")
	wantFile(t, g.path(g.a.sha, "to-rerun"), g.rerun("services-build.yaml"))
	wantFile(t, f.path(f.a.before, ".judged-again"), "1\nnot-before "+reset)
	if at := f.due(t, f.a.before); at != reset {
		t.Errorf("the waiting push: -due %q, want %q", at, reset)
	}
}

// A state file that is not the runner's is an error, never a push skipped for ever.
func TestPushJudgeStateFileMustBeTheRunners(t *testing.T) {
	for _, bad := range []string{"x", "1\nnot-before soon", "1\nwhatever"} {
		f := newJudgeFixture(t)
		writeTestFile(t, f.path(f.a.before, ".judged-again"), bad)
		if _, err := judgeDue(f.a); err == nil {
			t.Errorf("state %q: -due gave no error", bad)
		}
		if _, err := readJudgeState(f.path(f.a.before, ".judged-again")); err == nil {
			t.Errorf("state %q: no error", bad)
		}
	}
	if err := runPushJudge([]string{"-due", "-ci", "/x"}); err == nil {
		t.Error("push-judge -due without -before: no error")
	}
}

func TestRateLimitWaitIsUntilTheResetAtMost90Minutes(t *testing.T) {
	for reset, want := range map[string]time.Duration{
		judgeNow.Add(25 * time.Minute).Format(time.RFC3339): 25 * time.Minute,
		judgeNow.Add(3 * time.Hour).Format(time.RFC3339):    90 * time.Minute,
		judgeNow.Add(-time.Minute).Format(time.RFC3339):     0,
		"unknown":    time.Hour,
		"not a time": time.Hour,
	} {
		if got := rateLimitWait(reset, judgeNow); got != want {
			t.Errorf("rateLimitWait(%q) = %v, want %v", reset, got, want)
		}
	}
}

// After the last judgment the commits not judged count as refused and the count is cleared.
func TestPushJudgeRetriesEndAsRefused(t *testing.T) {
	cases := []struct {
		name     string
		verdicts map[int]string
		want     []string
		withheld string
	}{
		{"unanswered", map[int]string{6: "unanswered\tGitHub answered 502"}, []string{"withhold catalyst-build.yaml", "run services-build.yaml"}, "catalyst-build.yaml"},
		{"no verdict", nil, []string{"withhold catalyst-build.yaml", "withhold services-build.yaml"}, "catalyst-build.yaml services-build.yaml"},
	}
	for _, c := range cases {
		f := newJudgeFixture(t)
		f.a.retries = 3
		writeTestFile(t, f.path(f.a.before, ".judged-again"), "2")
		wantLines(t, c.name, f.judge(t, c.verdicts, false), c.want...)
		wantFile(t, f.path(f.a.sha, "to-rerun"), f.rerun(c.withheld))
		wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
		wantFile(t, f.path("last-main"), f.a.sha)
	}
}

// A refused commit beside an unanswered one is judged again; at the last judgment both count.
func TestPushJudgeAnUnansweredCommitBesideARefusedOneIsJudgedAgain(t *testing.T) {
	f := newJudgeFixture(t)
	v := map[int]string{1: "refused\tchanges a release-owned line", 6: "unanswered\tGitHub answered 502"}
	wantLines(t, "first", f.judge(t, v, false), "again")
	wantFile(t, f.path(f.a.sha, "to-rerun"), "<absent>")
	wantFile(t, f.path("last-main"), f.commits[0])
	f.a.retries = 2
	writeTestFile(t, f.path("last-main"), f.a.sha)
	writeTestFile(t, f.path(f.a.sha, ".pushed"), "")
	wantLines(t, "last", f.judge(t, v, false), "withhold catalyst-build.yaml", "withhold services-build.yaml")
	wantFile(t, f.path(f.a.sha, "to-rerun"), f.rerun("catalyst-build.yaml services-build.yaml"))
	wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
}

// Paths that select nothing withhold nothing; paths that cannot be read withhold everything.
func TestPushJudgeWithheldWhenThePathsSelectNothingOrCannotBeRead(t *testing.T) {
	f := newJudgeFixture(t)
	wantLines(t, "docs", f.judge(t, map[int]string{2: "refused\tchanges a release-owned line"}, false), "run catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, f.path(f.a.sha, "to-rerun"), "<absent>")
	pushJudgeSelect = fakePushSelect(errors.New("yq: no such file"))
	wantLines(t, "select fails", f.judge(t, map[int]string{1: "refused\tchanges a release-owned line"}, false), "withhold catalyst-build.yaml", "withhold services-build.yaml")
	wantFile(t, f.path(f.a.sha, "to-rerun"), f.rerun("catalyst-build.yaml services-build.yaml"))

	pushJudgeSelect = fakePushSelect(nil)
	refused := "\trefused\tchanges a release-owned line"
	writeTestFile(t, filepath.Join(f.a.run, "dispatch", "push-check.tsv"), f.commits[6]+refused+"\n"+strings.Repeat("0", 40)+refused)
	got, err := judgePush(f.a)
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "a refused commit not in the range", got, "withhold catalyst-build.yaml", "withhold services-build.yaml")

	writeTestFile(t, filepath.Join(f.a.run, "dispatch", "push-check.tsv"), f.commits[2]+refused)
	for name, log := range map[string]string{"missing": "", "not git's": "services/a\ncommit " + f.commits[2] + "\ndocs/b"} {
		f.a.rangeLog = filepath.Join(f.a.run, "range-"+strings.ReplaceAll(name, " ", "-")+".log")
		if log != "" {
			writeTestFile(t, f.a.rangeLog, log)
		}
		got, err := judgePush(f.a)
		if err != nil {
			t.Fatal(err)
		}
		wantLines(t, "the range "+name, got, "withhold catalyst-build.yaml", "withhold services-build.yaml")
	}

	f.a.retries = 1
	writeTestFile(t, filepath.Join(f.a.run, "dispatch", "push-check.tsv"), "")
	if _, err := judgePush(f.a); err == nil || !strings.Contains(err.Error(), "the commits of the push") {
		t.Errorf("the last judgment with no verdict and no range: %v, want an error naming the commits of the push", err)
	}
}

// Empty commits, merges, quoted paths and SHA-256 ids are read; anything else is an error.
func TestParseRangeLog(t *testing.T) {
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64)
	cases := []struct {
		name, text string
		commits    []string
		paths      map[string][]string
		err        string
	}{
		{"nothing", "", nil, map[string][]string{}, ""},
		{"empty, merge, quoted", "commit " + a + "\ncommit " + b + "\n\nservices/x\n\"side/\\303\\274 \\\"q\\\".txt\"\n", []string{a, b}, map[string][]string{a: {}, b: {"services/x", "side/ü \"q\".txt"}}, ""},
		{"sha-256", "commit " + c + "\n\ndocs/y\n", []string{c}, map[string][]string{c: {"docs/y"}}, ""},
		{"a path first", "docs/y\ncommit " + a + "\n", nil, nil, "comes before any"},
		{"a short id is a path", "commit abc123\n", nil, nil, "comes before any"},
		{"twice", "commit " + a + "\n\nx\ncommit " + a + "\n", nil, nil, "twice"},
		{"bad quote", "commit " + a + "\n\n\"x\\q\"\n", nil, nil, "quoted path"},
	}
	for _, tc := range cases {
		r, err := parseRangeLog(tc.text)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, want an error with %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(r.commits, tc.commits) || !reflect.DeepEqual(r.paths, tc.paths) {
			t.Errorf("%s: %q %q, want %q %q", tc.name, r.commits, r.paths, tc.commits, tc.paths)
		}
	}
}

// What run-push.sh's git prints on a real history with an empty commit and a merge, newest first.
func TestParseRangeLogReadsWhatGitPrints(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	gitIn(t, dir, "init", "-q", "-b", "main", "src")
	writeTestFile(t, filepath.Join(src, "README.md"), "r")
	base := commitIn(t, src, "base")
	gitIn(t, src, "checkout", "-q", "-b", "side")
	writeTestFile(t, filepath.Join(src, "side", "ü x.txt"), "s")
	commitIn(t, src, "side")
	gitIn(t, src, "checkout", "-q", "main")
	writeTestFile(t, filepath.Join(src, "services", "a"), "a")
	ordinary := commitIn(t, src, "ordinary")
	gitIn(t, src, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "--no-verify", "-m", "merge", "side")
	merge := gitIn(t, src, "rev-parse", "HEAD")
	empty := commitIn(t, src, "empty")

	r, err := parseRangeLog(rangeLogOf(t, src, base, empty))
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "commits", r.commits, empty, merge, ordinary)
	want := map[string][]string{empty: {}, merge: {"side/ü x.txt"}, ordinary: {"services/a"}}
	if !reflect.DeepEqual(r.paths, want) {
		t.Errorf("paths %q, want %q", r.paths, want)
	}
}

func TestPushJudgeNeedsTheRunAndTheRange(t *testing.T) {
	if err := runPushJudge([]string{"-run", "/x", "-before", "a", "-sha", "b"}); err == nil {
		t.Error("push-judge without -here: no error")
	}
	t.Setenv("OWNCI_PUSH_RETRIES", "4")
	if n := envRetries(); n != 4 {
		t.Errorf("OWNCI_PUSH_RETRIES=4: %d", n)
	}
	t.Setenv("OWNCI_PUSH_RETRIES", "")
	if n := envRetries(); n != 12 {
		t.Errorf("OWNCI_PUSH_RETRIES unset: %d", n)
	}
}
