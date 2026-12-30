package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const head = `name: tree-guards

on:
  push:
    branches: [main]

jobs:
  tree-guards:
    name: tree-guards
    runs-on: ubuntu-latest
    timeout-minutes: 60
    steps:
      # Two commits.
      - uses: actions/checkout@abc # v4
        with:
          fetch-depth: 2
`

// The step a clean run before the push missed: only a pull request starts it, and it reads the base and the text.
const pullRequestOnly = `      - name: 'words | A pull request adds no ''bad'' word: never'
        if: ${{ !cancelled() && (github.event_name == 'pull_request' || github.event_name == 'merge_group') }}
        env:
          PR_BODY: ${{ github.event.pull_request.body }}
        run: |
          test "$GITHUB_EVENT_NAME" = pull_request
          case "$PR_BODY" in *Allow-Bad*) exit 0 ;; esac

          if git diff HEAD^1 HEAD | grep '^+bad'; then
            exit 1
          fi
`

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- git with the test's own arguments
	cmd.Dir = dir
	text, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, text)
	}
	return strings.TrimSpace(string(text))
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// repository makes a base that holds the workflow and "bad" once, and a commit on it that changes the file words.
// main moves on after the branch left it, so the run has to merge. It gives the folder and the base.
func repository(t *testing.T, steps, words string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, dir, workflowFile, head+steps)
	write(t, dir, "words", "bad old\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "base")
	git(t, dir, "checkout", "-q", "-b", "work")
	write(t, dir, "words", words)
	write(t, dir, "other", "x\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "work")
	git(t, dir, "checkout", "-q", "main")
	write(t, dir, "later", "bad, but not of this branch\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "later")
	git(t, dir, "checkout", "-q", "work")
	return dir, git(t, dir, "rev-parse", "main")
}

func runIn(t *testing.T, dir, base, body string) (int, string) {
	t.Helper()
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	write(t, filepath.Dir(bodyFile), "body.md", body)
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(before) }()
	var out bytes.Buffer
	code := run(context.Background(), []string{"-base", base, "-body-file", bodyFile}, &out)
	return code, out.String()
}

func want(t *testing.T, code, wantCode int, out string, lines ...string) {
	t.Helper()
	if code != wantCode {
		t.Errorf("exit code %d, want %d", code, wantCode)
	}
	for _, line := range lines {
		if !strings.Contains(out, line) {
			t.Errorf("the output lacks %q", line)
		}
	}
	if t.Failed() {
		t.Logf("output:\n%s", out)
	}
}

func TestAStepOnlyAPullRequestStartsIsRedBeforeThePush(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "bad old\nbad new\n")
	code, out := runIn(t, dir, base, "text")
	want(t, code, 1, out, "+bad new", "red: words | A pull request adds no 'bad' word: never\n",
		"tree-guards-run: 2 steps of the job: 1 run (1 red), 1 left out")
	if strings.Contains(out, "+bad, but not of this branch") {
		t.Error("the step was not compared with the given base")
	}
}

func TestACleanCommitPasses(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "bad old\ngood\n")
	code, out := runIn(t, dir, base, "text")
	want(t, code, 0, out, "2 steps of the job: 1 run (0 red), 1 left out")
	if git(t, dir, "status", "--porcelain") != "" || git(t, dir, "rev-parse", "--abbrev-ref", "HEAD") != "work" {
		t.Error("the run changed the work tree of the caller")
	}
}

func TestWhatAStepInstallsWithPipLandsInTheTemporaryFolder(t *testing.T) {
	dir, base := repository(t, `      - name: 'pip'
        run: test "$PIP_TARGET" = "$RUNNER_TEMP/python" && test "$PYTHONPATH" = "$PIP_TARGET"
`, "good\n")
	code, out := runIn(t, dir, base, "text")
	want(t, code, 0, out, "2 steps of the job: 1 run (0 red), 1 left out")
}

func TestAStepReadsTheTextOfThePullRequest(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "bad old\nbad new\n")
	code, out := runIn(t, dir, base, "line one\nAllow-Bad: `reason` $(false)\n")
	want(t, code, 0, out, "(0 red)")
}

func TestEveryStepLeftOutIsNamedWithTheReason(t *testing.T) {
	always := "        if: ${{ !cancelled() }}\n"
	steps := `      - name: Install PyYAML
        run: true # plain
      - name: only a push
        if: ${{ !cancelled() && github.event_name == 'push' }}
        run: exit 1
      - name: new condition
        if: ${{ failure() }}
        run: exit 1
      - name: new key
        shell: python
        run: exit 1
      - name: new expression
        run: echo ${{ github.actor }}
      - name: new variable
        env:
          A: ${{ github.actor }}
        run: exit 1
      - name: new action
        uses: some/action@abc
      - name: check out a commit that is not here
` + always + `        uses: actions/checkout@abc
        with:
          ref: 0123456789012345678901234567890123456789
          path: known-answer
      - name: read that commit
` + always + `        run: ls known-answer
`
	dir, base := repository(t, steps, "x\n")
	code, out := runIn(t, dir, base, "")
	want(t, code, 0, out,
		"LEFT OUT  Run actions/checkout@abc: this run made the merge",
		"LEFT OUT  only a push: its condition is false",
		"LEFT OUT  new condition: this run does not know its condition ${{ failure() }}",
		"LEFT OUT  new key: this run cannot read its key shell",
		"LEFT OUT  new expression: ",
		"LEFT OUT  new variable: this run does not know the expression in its variable A",
		"LEFT OUT  new action: this run does not know the action some/action",
		"LEFT OUT  check out a commit that is not here: this repository does not hold the commit 0123",
		"LEFT OUT  read that commit: it reads the folder known-answer",
		"10 steps of the job: 1 run (0 red), 9 left out")
}

func TestAFixedCommitIsCheckedOutBesideTheTree(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "x\n")
	first := git(t, dir, "rev-list", "--max-parents=0", "HEAD")
	write(t, dir, workflowFile, head+"      - uses: actions/checkout@abc\n        with:\n          ref: "+first+
		"\n          path: known-answer\n      - run: test -f known-answer/words && ! test -e known-answer/other && test -e other\n")
	git(t, dir, "commit", "-q", "-am", "workflow of the branch")
	code, out := runIn(t, dir, base, "")
	want(t, code, 0, out, "3 steps of the job: 2 run (0 red), 1 left out")
}

func TestFilesThatAreNotCommittedAreNamed(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "good\n")
	write(t, dir, "forgotten", "x\n")
	code, out := runIn(t, dir, base, "")
	want(t, code, 0, out, "only the commit "+git(t, dir, "rev-parse", "HEAD")+" is judged", "?? forgotten")
}

func TestItSaysWhenItCannotJudge(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "good\n")
	for name, c := range map[string]struct{ base, reason string }{
		"no such base":         {"nowhere", "rev-parse"},
		"nothing on the base":  {"work", "nothing to judge"},
		"no base":              {"", "usage:"},
		"a base that is a tag": {base + "^{tree}", "rev-parse"},
	} {
		code, out := runIn(t, dir, c.base, "")
		if code != 2 || !strings.Contains(out, c.reason) {
			t.Errorf("%s: exit code %d, output %s", name, code, out)
		}
	}
	git(t, dir, "checkout", "-q", "main")
	write(t, dir, "words", "another change of the same line\n")
	git(t, dir, "commit", "-q", "-am", "conflict")
	git(t, dir, "checkout", "-q", "work")
	code, out := runIn(t, dir, "main", "")
	want(t, code, 2, out, "HEAD does not merge into the base")
}

func TestALineItCannotReadIsAnError(t *testing.T) {
	for name, text := range map[string]string{
		"a folded command":     head + "      - run: >\n          true\n",
		"a value that goes on": head + "      - run: true\n          && false\n",
		"a second job":         head + "  other:\n    steps:\n",
		"variables of the job": strings.Replace(head, "    steps:", "    env:\n      A: b\n    steps:", 1),
		"variables of all":     "env:\n  A: b\n" + head,
		"no steps":             "name: x\n",
	} {
		if steps, err := readSteps(text); err == nil {
			t.Errorf("%s: read as %v", name, steps)
		}
	}
}

// The real workflow: every step is read, and none has a form this run would have to leave out.
func TestTheWorkflowIsReadWhole(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "..", "..", workflowFile))
	if err != nil {
		t.Fatal(err)
	}
	steps, err := readSteps(string(text))
	if err != nil {
		t.Fatal(err)
	}
	if items := len(regexp.MustCompile(`(?m)^ +- (name|uses|run):`).FindAll(text, -1)); items != len(steps) {
		t.Errorf("%d steps read, the file holds %d", len(steps), items)
	}
	for _, s := range steps {
		if _, known := conditions[s.condition]; !known {
			t.Errorf("%s: add its condition to the table: %s", s.name, s.condition)
		}
		name, _, _ := strings.Cut(s.uses, "@")
		if _, tool := tools[name]; s.uses != "" && !tool && name != "actions/checkout" {
			t.Errorf("%s: this run does not know the action %s", s.name, name)
		}
		if s.unknown != "" || strings.Contains(s.run, "${{") || (s.run == "") == (s.uses == "") {
			t.Errorf("%s: a step this run cannot run: key %q", s.name, s.unknown)
		}
		for _, kv := range s.env {
			if kv[1] != bodyExpr && strings.Contains(kv[1], "${{") {
				t.Errorf("%s: this run does not know the expression in %s", s.name, kv[0])
			}
		}
	}
}
