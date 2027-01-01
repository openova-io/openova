package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

const handPin = "refused\tchanges a release-owned line"

// newAcceptFixture is the judge fixture with a push-run.txt; commit 2 changes docs/b only, commit 6
// what catalyst-build.yaml builds.
func newAcceptFixture(t *testing.T) *judgeFixture {
	f := newJudgeFixture(t)
	f.a.here = t.TempDir()
	writeTestFile(t, filepath.Join(f.a.here, "push-run.txt"), pushCheckWorkflow+"\ncatalyst-build.yaml\nservices-build.yaml")
	return f
}

// accept runs the command a person runs and returns what it said, or its error.
func (f *judgeFixture) accept(commit, by, reason string) (string, error) {
	var out bytes.Buffer
	saved := pushJudgeOut
	pushJudgeOut = &out
	defer func() { pushJudgeOut = saved }()
	err := runPushJudge([]string{"-ci", f.a.ci, "-accept", commit, "-by", by, "-reason", reason})
	return out.String(), err
}

// A refused commit that starts no build is counted until a person has marked it, then no more.
func TestPushAcceptACommitThatStartsNoBuild(t *testing.T) {
	f := newAcceptFixture(t)
	docs := f.commits[2]
	all := []string{"run catalyst-build.yaml", "run services-build.yaml"}
	wantLines(t, "refused", f.judge(t, map[int]string{2: handPin}, false), all...)
	said, err := f.accept(docs, " A Person ", "a typing error, put right")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{docs + " is marked as judged by A Person: a typing error", "changes a release-owned line"} {
		if !strings.Contains(said, w) {
			t.Errorf("the mark says %q, want %q in it", said, w)
		}
	}
	writeTestFile(t, f.path(f.a.before, ".judged-again"), "3")
	wantLines(t, "marked", f.judge(t, map[int]string{2: handPin}, false), append(all, "accepted")...)
	wantFile(t, f.path(f.a.before, ".judged-again"), "<absent>")
	// Judged once, it is not asked about again when GitHub does not answer; another commit is.
	wantLines(t, "marked and unanswered", f.judge(t, map[int]string{2: "unanswered\tGitHub answered 502"}, false), append(all, "accepted")...)
	wantLines(t, "another one unanswered", f.judge(t, map[int]string{2: handPin, 4: "unanswered\tGitHub answered 502"}, false), "again")
	// Another refused commit beside it holds as before.
	wantLines(t, "another one refused", f.judge(t, map[int]string{2: handPin, 6: handPin}, false), "withhold catalyst-build.yaml", "run services-build.yaml")
	wantLines(t, "another one without a build", f.judge(t, map[int]string{2: handPin, 4: handPin}, false), all...)
}

// Verdicts that end early name a marked commit and are silent about the rest: nobody has judged those.
func TestPushAcceptNeedsAVerdictOfEveryCommit(t *testing.T) {
	f := newAcceptFixture(t)
	docs, all := f.commits[2], []string{"run catalyst-build.yaml", "run services-build.yaml"}
	pin := map[int]string{2: handPin}
	f.judge(t, pin, false)
	if _, err := f.accept(docs, "A Person", "a typing error"); err != nil {
		t.Fatal(err)
	}
	wantLines(t, "whole", f.judge(t, pin, false), append(all, "accepted")...)

	tsv := filepath.Join(f.a.run, "dispatch", "push-check.tsv")
	whole := readTestFile(tsv)
	rows := strings.Split(whole, "\n")
	judge := func(text string) []string {
		t.Helper()
		writeTestFile(t, tsv, text)
		got, err := judgePush(f.a)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for name, text := range map[string]string{
		"cut off after the marked one": strings.Join(rows[:2], "\n"),
		"the last line cut off":        whole[:strings.LastIndex(whole, "\t")],
		"the first line missing":       strings.Join(rows[1:], "\n"),
		"a word nobody knows":          strings.Replace(whole, "\tpass\t", "\tperhaps\t", 1),
	} {
		wantLines(t, name, judge(text), "again")
		if err := removeFile(judgeStatePath(f.a)); err != nil {
			t.Fatal(err)
		}
	}
	// After the last try the silent ones count as refused, each with its own builds; the marked one does not.
	f.a.retries = 1
	wantLines(t, "the last try", judge(strings.Join(rows[:5], "\n")), "withhold catalyst-build.yaml", "run services-build.yaml")
	wantFile(t, refusalPath(f.a.ci, f.commits[4]), "<absent>")
	wantLines(t, "whole again", judge(whole), append(all, "accepted")...)
}

// A commit that starts a build cannot be marked, and a mark that is there all the same counts for
// nothing: not on such a commit, not when its paths cannot be read, not without a name.
func TestPushAcceptNeverCoversAnImage(t *testing.T) {
	f := newAcceptFixture(t)
	pin := map[int]string{6: handPin}
	held := []string{"withhold catalyst-build.yaml", "run services-build.yaml"}
	wantLines(t, "refused", f.judge(t, pin, false), held...)
	if _, err := f.accept(f.commits[6], "A Person", "looks good"); err == nil || !strings.Contains(err.Error(), "starts catalyst-build.yaml") {
		t.Errorf("a mark of a commit with an image: %v", err)
	}
	wantFile(t, judgmentPath(f.a.ci, f.commits[6]), "<absent>")
	mark := personsJudgment{By: "A Person", Reason: "looks good", At: judgeNow}
	if err := writeJSON(judgmentPath(f.a.ci, f.commits[6]), mark); err != nil {
		t.Fatal(err)
	}
	wantLines(t, "a mark laid by hand", f.judge(t, pin, false), held...)

	// A [skip ci] push runs the check alone; what the commit starts is read from its paths.
	writeTestFile(t, filepath.Join(f.a.run, "workflows.txt"), pushCheckWorkflow)
	if got := f.judge(t, pin, false); len(got) != 0 {
		t.Errorf("[skip ci]: %q, want nothing", got)
	}

	g := newAcceptFixture(t)
	docs := map[int]string{2: handPin}
	if err := writeJSON(judgmentPath(g.a.ci, g.commits[2]), mark); err != nil {
		t.Fatal(err)
	}
	pushJudgeSelect = fakePushSelect(errors.New("yq: no such file"))
	wantLines(t, "paths that cannot be read", g.judge(t, docs, false), "withhold catalyst-build.yaml", "withhold services-build.yaml")
	pushJudgeSelect = fakePushSelect(nil)
	writeTestFile(t, judgmentPath(g.a.ci, g.commits[2]), `{"By": "", "Reason": "x"}`)
	wantLines(t, "a mark without a name", g.judge(t, docs, false), "run catalyst-build.yaml", "run services-build.yaml")
}

func TestPushAcceptRefusesWhatNobodyRefusedOrSigned(t *testing.T) {
	f := newAcceptFixture(t)
	docs := f.commits[2]
	f.judge(t, map[int]string{2: handPin}, false)
	for name, c := range map[string][3]string{
		"no name":            {docs, " ", "why"},
		"no reason":          {docs, "A Person", ""},
		"two lines":          {docs, "A Person", "a\nb"},
		"a short id":         {docs[:12], "A Person", "why"},
		"no commit":          {"", "A Person", "why"},
		"a path":             {"../last-main", "A Person", "why"},
		"a commit that pass": {f.commits[4], "A Person", "why"},
	} {
		if said, err := f.accept(c[0], c[1], c[2]); err == nil {
			t.Errorf("%s: marked: %s", name, said)
		}
	}
	if _, err := f.accept(docs, "A Person", "why"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.accept(docs, "Another", "why not"); err == nil || !strings.Contains(err.Error(), "judged already, by A Person") {
		t.Errorf("a second mark: %v", err)
	}
	// The next chain records the refusal anew and leaves the mark.
	f.judge(t, map[int]string{2: handPin, 4: handPin}, false)
	if j, err := readJudgment(f.a.ci, docs); err != nil || j.By != "A Person" {
		t.Errorf("the mark after another chain: %+v, %v", j, err)
	}
}
