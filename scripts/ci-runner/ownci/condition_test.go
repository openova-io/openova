package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What a job's own condition is, of a run on a pull request, with a red needed job (success is
// false) and with every needed job green. Whatever is not known is unknown, never false.
func TestOwnCondition(t *testing.T) {
	pr := runFacts{event: "pull_request", ref: "refs/pull/7/merge", payload: map[string]any{
		"action": "opened", "number": float64(7), "pull_request": map[string]any{"draft": false}}}
	for _, c := range []struct {
		expr       string
		red, green truth
	}{
		{"", tUnknown, tUnknown}, // act names success() for a job without an if
		{"success()", isFalse, isTrue},
		{"github.event_name == 'push' && github.ref == 'refs/heads/main'", isFalse, isFalse},
		{"${{ github.event_name == 'push' && github.ref == 'refs/heads/main' }}", isFalse, isFalse},
		{"github.event_name == 'pull_request'", isFalse, isTrue},
		{"github.event_name != 'pull_request'", isFalse, isFalse},
		{"github.event_name == 'PULL_REQUEST'", isFalse, isTrue},
		{"github.event.pull_request.draft", isFalse, isFalse},
		{"!github.event.pull_request.draft", isFalse, isTrue},
		{"startsWith(github.ref, 'refs/tags/')", isFalse, isFalse},
		{"github.event_name == 'push' || github.event_name == 'pull_request' && github.ref == 'x'", isFalse, isFalse},
		{"(github.event_name == 'push' || github.event_name == 'pull_request') && github.event.number == 7", isFalse, isTrue},
		// A false part decides an "and" beside a part that is not known, not an "or".
		{"github.event_name == 'push' && needs.build.result == 'success'", isFalse, isFalse},
		{"github.event_name == 'push' || needs.build.result == 'success'", isFalse, tUnknown},
		{"needs.build.result == 'success'", isFalse, tUnknown},
		{"needs.build.outputs.changed == 'true'", isFalse, tUnknown},
		{"!failure()", tUnknown, tUnknown},
		{"always() && github.event_name == 'push'", isFalse, isFalse},
		{"vars.DEPLOY == 'yes'", isFalse, tUnknown},
		{"github.event.absent == 'x'", isFalse, tUnknown},
		{"github.actor == 'x'", isFalse, tUnknown},
		// What does not parse is not known as a whole.
		{"github.event_name == 'push", tUnknown, tUnknown},
		{"github.event_name == 'push' && (", tUnknown, tUnknown},
		{"github.event_name == 'push' github.ref", tUnknown, tUnknown},
	} {
		if got := ownCondition(c.expr, pr, isTrue); got != c.green {
			t.Errorf("%q with green needs is %d, want %d", c.expr, got, c.green)
		}
		if got := ownCondition(c.expr, pr, isFalse); got != c.red && c.red != tUnknown {
			t.Errorf("%q with a red need is %d, want %d", c.expr, got, c.red)
		}
	}
	if got := ownCondition("github.event_name == 'push'", runFacts{}, isTrue); got != tUnknown {
		t.Errorf("a condition of an event that is not known is %d, want unknown", got)
	}
}

func TestReadFacts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "event.json")
	for _, c := range []struct{ event, payload, ref string }{
		{"pull_request", `{"number": 11301}`, "refs/pull/11301/merge"},
		{"push", `{"ref": "refs/heads/main"}`, "refs/heads/main"},
		{"schedule", `{"ref": "refs/heads/main"}`, ""},
	} {
		if err := os.WriteFile(file, []byte(c.payload), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := readFacts(c.event, file)
		if err != nil || f.ref != c.ref || f.event != c.event {
			t.Errorf("%s: event %q, ref %q, %v; want ref %q", c.event, f.event, f.ref, err, c.ref)
		}
	}
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFacts("push", file); err == nil {
		t.Error("a payload that is no JSON is read without an error")
	}
	if _, err := readFacts("push", file+".absent"); err == nil {
		t.Error("a payload file that is absent is read without an error")
	}
}

// c8-own-condition.yaml: build is red and every other job needs it, or needs one that does. act
// prints the same line for all of them. Only publish, whose own condition is false on a push, and
// after, whose only need is publish, are skipped; the rest did not run because of build.
func TestAJobIsSkippedByItsOwnConditionBesideARedNeed(t *testing.T) {
	run := func(f runFacts) (string, map[string]string) {
		dir := t.TempDir()
		wf := "c8-own-condition.yaml"
		w := watcherFor(t, dir, wf, 1, 1, 100,
			&selJob{File: wf, ID: "build", Name: "build"},
			&selJob{File: wf, ID: "publish", Name: "publish", Needs: []string{"build"}},
			&selJob{File: wf, ID: "deploy", Name: "deploy", Needs: []string{"build"}},
			&selJob{File: wf, ID: "announce", Name: "announce", Needs: []string{"build"}},
			&selJob{File: wf, ID: "after", Name: "after", Needs: []string{"publish"}},
			&selJob{File: wf, ID: "summary", Name: "summary", Needs: []string{"build", "publish"}})
		w.facts = f
		if err := w.finish(feed(t, w, "own-condition"), ""); err == nil {
			t.Error("a run with a red job ends without an error")
		}
		rs, err := latestResults(filepath.Join(dir, "results.tsv"))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range rs {
			got[r.Context] = r.State
		}
		if err := runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-check"}); err == nil {
			t.Error("ownci results -check passes a run with a red job")
		}
		return dir, got
	}

	dir, got := run(runFacts{event: "push", ref: "refs/heads/main"})
	for ctx, want := range map[string][2]string{
		"build": {"failure", "failure"}, "publish": {"skipped", "success"}, "after": {"skipped", "success"},
		"deploy": {"error", "error"}, "announce": {"error", "error"}, "summary": {"error", "error"},
	} {
		if got[ctx] != want[0] {
			t.Errorf("results.tsv says %q for %s, want %q", got[ctx], ctx, want[0])
		}
		s, d := stateOf(t, dir, ctx)
		if s != want[1] {
			t.Errorf("the status of %s is %q (%s), want %q", ctx, s, d, want[1])
		}
		if want[0] == "error" && !strings.Contains(d, "needs build") {
			t.Errorf("the status of %s does not name the red job: %q", ctx, d)
		}
	}

	// Of an event that is not known no condition is known to be false: nothing is skipped.
	_, got = run(runFacts{})
	for _, ctx := range []string{"publish", "deploy", "announce", "after", "summary"} {
		if got[ctx] != "error" {
			t.Errorf("without the event results.tsv says %q for %s, want error", got[ctx], ctx)
		}
	}
}

// The job image has what a build of native code needs on GitHub's runner image.
func TestTheJobImageBuildsNativeCode(t *testing.T) {
	b, err := os.ReadFile("../image/Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	install := regexp.MustCompile(`apt-get install [^;]*;`).FindString(strings.ReplaceAll(string(b), "\\\n", " "))
	for _, p := range []string{"build-essential", "pkg-config", "libssl-dev"} {
		if !strings.Contains(install, " "+p+" ") && !strings.Contains(install, " "+p+";") {
			t.Errorf("image/Containerfile does not install %s: %q", p, install)
		}
	}
}
