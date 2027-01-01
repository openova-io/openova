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
        if: ${{ !cancelled() && github.event_name == 'pull_request' }}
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

// repository makes a base that holds the workflow and "bad" once, and two commits on it that change the file words.
// main moves on after the branch left it, so the run has to merge. It gives the folder and the base.
func repository(t *testing.T, steps, words string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, dir, workflowFile("tree-guards"), head+steps)
	write(t, dir, "words", "bad old\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "base")
	git(t, dir, "checkout", "-q", "-b", "work")
	write(t, dir, "words", words)
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "work")
	write(t, dir, "other", "x\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "work goes on")
	git(t, dir, "checkout", "-q", "main")
	write(t, dir, "later", "bad, but not of this branch\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "later")
	git(t, dir, "checkout", "-q", "work")
	return dir, git(t, dir, "rev-parse", "main")
}

func runIn(t *testing.T, dir, base, body string, args ...string) (int, string) {
	t.Helper()
	folder := t.TempDir()
	write(t, folder, "body.md", body)
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(before) }()
	var out bytes.Buffer
	code := run(context.Background(), append([]string{"-base", base, "-body-file", filepath.Join(folder, "body.md"), "-job", "tree-guards"}, args...), &out)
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
	want(t, code, 1, out, "+bad new", "\nRED  tree-guards | words | A pull request adds no 'bad' word: never\n",
		"tree-guards: 2 steps of the job: 1 run (1 red), 1 left out, 0 not judged",
		"pull-request-guards: this job did not run (-job)")
	if strings.Contains(out, "+bad, but not of this branch") {
		t.Error("the step was not compared with the given base")
	}
}

func TestACleanCommitPasses(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "bad old\ngood\n")
	code, out := runIn(t, dir, base, "text")
	want(t, code, 0, out, "2 steps of the job: 1 run (0 red), 1 left out, 0 not judged")
	if git(t, dir, "status", "--porcelain") != "" || git(t, dir, "rev-parse", "--abbrev-ref", "HEAD") != "work" {
		t.Error("the run changed the work tree of the caller")
	}
}

func TestWhatAStepInstallsWithPipLandsInTheTemporaryFolder(t *testing.T) {
	dir, base := repository(t, `      - name: 'pip'
        run: test "$PIP_TARGET" = "$RUNNER_TEMP/python" && test "$PYTHONPATH" = "$PIP_TARGET"
`, "good\n")
	code, out := runIn(t, dir, base, "text")
	want(t, code, 0, out, "2 steps of the job: 1 run (0 red)")
}

func TestAStepReadsThePullRequest(t *testing.T) {
	dir, base := repository(t, pullRequestOnly+`      - name: read
        env:
          TITLE: ${{ github.event.pull_request.title }}
          LABELS: ${{ join(github.event.pull_request.labels.*.name, ',') }}
          BASE_SHA: ${{ github.event.pull_request.base.sha || github.event.merge_group.base_sha }}
          FIRST: ${{ github.event.merge_group.base_sha || 'none' }}
        run: |
          echo "title=$TITLE labels=$LABELS first=$FIRST"
          test "$BASE_SHA" = "$(git rev-parse HEAD^1)"
`, "bad old\nbad new\n")
	code, out := runIn(t, dir, base, "line one\nAllow-Bad: `reason` $(false)\n")
	want(t, code, 0, out, "(0 red)", "title=work goes on labels= first=none\n")
	code, out = runIn(t, dir, base, "Allow-Bad", "-title", "a title", "-labels", "a,b")
	want(t, code, 0, out, "title=a title labels=a,b first=none\n")
}

// The end of the real job: the step of the guards never ends the job, the last step does, and its name is the verdict.
func TestTheVerdictOfAStepThatGoesOnIsTheRedStep(t *testing.T) {
	const steps = `      - name: guards
        id: guards
        continue-on-error: true
        run: |
          VERDICT
          exit CODE
      - name: ${{ steps.guards.outputs.verdict || 'the guards did not run to their end' }}
        if: ${{ !cancelled() }}
        env:
          OUTCOME: ${{ steps.guards.outcome }}
        run: test "$OUTCOME" = success
`
	const writes = `echo "verdict=RED: a | b" >> "$GITHUB_OUTPUT"`
	for _, c := range []struct {
		verdict, code, says string
		exit                int
	}{
		{writes, "1", "\nRED  tree-guards | RED: a | b\ntree-guards: 3 steps of the job: 2 run (1 red)", 1},
		{"true", "1", "\nRED  tree-guards | the guards did not run to their end\n", 1},
		{"true", "0", "3 steps of the job: 2 run (0 red)", 0},
	} {
		dir, base := repository(t, strings.NewReplacer("VERDICT\n", c.verdict+"\n", "CODE", c.code).Replace(steps), "x\n")
		code, out := runIn(t, dir, base, "")
		want(t, code, c.exit, out, c.says)
	}
}

func TestAStepThatIsLeftOutIsNamedWithTheReason(t *testing.T) {
	dir, base := repository(t, `      - name: only a merge group
        if: ${{ !cancelled() && github.event_name == 'merge_group' }}
        run: exit 1
      - uses: actions/setup-python@abc
        with:
          python-version: "3.12"
      - name: red
        run: exit 3
      - name: waits for it
        run: echo never
`, "x\n")
	code, out := runIn(t, dir, base, "")
	want(t, code, 1, out,
		"LEFT OUT  tree-guards | Run actions/checkout@abc: this run made the merge",
		"LEFT OUT  tree-guards | only a merge group: its condition is false",
		"LEFT OUT  tree-guards | Run actions/setup-python@abc: the workflow sets up 3.12, this machine's own is used: Python 3",
		"LEFT OUT  tree-guards | waits for it: a step before it is red",
		"5 steps of the job: 1 run (1 red), 4 left out, 0 not judged")
}

// A step this run cannot read is no pass.
func TestAStepItCannotReadIsNotGreen(t *testing.T) {
	dir, base := repository(t, `      - name: green
        run: "true"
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
      - name: a commit that is not here
        uses: actions/checkout@abc
        with:
          ref: 0123456789012345678901234567890123456789
          path: known-answer
`, "x\n")
	code, out := runIn(t, dir, base, "")
	want(t, code, 2, out,
		"NOT JUDGED  tree-guards | new condition: this run does not know its condition ${{ failure() }}",
		"NOT JUDGED  tree-guards | new key: this run cannot read its key shell",
		"NOT JUDGED  tree-guards | new expression: this run does not know the expression github.actor",
		"NOT JUDGED  tree-guards | new variable: this run does not know the expression github.actor",
		"NOT JUDGED  tree-guards | new action: this run does not know the action some/action",
		"NOT JUDGED  tree-guards | a commit that is not here: this repository does not give the commit",
		"8 steps of the job: 1 run (0 red), 1 left out, 6 not judged", "exit code 2")
}

func TestAFixedCommitIsCheckedOutBesideTheTree(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "x\n")
	first := git(t, dir, "rev-list", "--max-parents=0", "HEAD")
	write(t, dir, workflowFile("tree-guards"), head+"      - uses: actions/checkout@abc\n        with:\n          ref: "+first+
		"\n          path: known-answer\n      - run: test -f known-answer/words && ! test -e known-answer/other && test -e other\n")
	git(t, dir, "commit", "-q", "-am", "workflow of the branch")
	code, out := runIn(t, dir, base, "")
	want(t, code, 0, out, "3 steps of the job: 2 run (0 red), 1 left out")
}

func TestFilesThatAreNotCommittedAreNamed(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "good\n")
	write(t, dir, "forgotten", "x\n")
	code, out := runIn(t, dir, base, "")
	want(t, code, 0, out, "1 changes that are not committed; only the commit "+git(t, dir, "rev-parse", "HEAD")+" is judged", "?? forgotten")
}

func TestItSaysWhenItCannotJudge(t *testing.T) {
	dir, base := repository(t, pullRequestOnly, "good\n")
	for name, c := range map[string]struct {
		base, reason string
		args         []string
	}{
		"no such base":         {"nowhere", "rev-parse", nil},
		"nothing on the base":  {"work", "nothing to judge", nil},
		"no base":              {"", "usage:", nil},
		"a base that is a tag": {base + "^{tree}", "rev-parse", nil},
		"a job without guards": {base, "usage:", []string{"-job", "other"}},
	} {
		code, out := runIn(t, dir, c.base, "", c.args...)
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
		if steps, err := readSteps("w.yaml", text); err == nil {
			t.Errorf("%s: read as %v", name, steps)
		}
	}
}

// The real workflows: every step is read, and none has a form this run could not judge.
func TestTheWorkflowsAreReadWhole(t *testing.T) {
	values := map[string]string{"steps.guards.outcome": "", "steps.guards.outputs.verdict": "",
		"github.event.pull_request.base.sha": "", "github.event.pull_request.head.sha": "", "github.sha": ""}
	for name := range pullValues("", "", "") {
		values[name] = ""
	}
	for _, job := range jobNames {
		text, err := os.ReadFile(filepath.Join("..", "..", "..", "..", workflowFile(job)))
		if err != nil {
			t.Fatal(err)
		}
		steps, err := readSteps(workflowFile(job), string(text))
		if err != nil {
			t.Fatal(err)
		}
		if items := len(regexp.MustCompile(`(?m)^ +- (name|uses|run):`).FindAll(text, -1)); items != len(steps) {
			t.Errorf("%s: %d steps read, the file holds %d", job, len(steps), items)
		}
		for _, s := range steps {
			if _, known := conditions[s.condition]; s.condition != "" && !known {
				t.Errorf("%s: add its condition to the table: %s", s.name, s.condition)
			}
			action, _, _ := strings.Cut(s.uses, "@")
			if _, tool := tools[action]; s.uses != "" && !tool && action != "actions/checkout" {
				t.Errorf("%s: this run does not know the action %s", s.name, action)
			}
			if s.unknown != "" || (s.run == "") == (s.uses == "") {
				t.Errorf("%s: a step this run cannot run: key %q", s.name, s.unknown)
			}
			texts := []string{s.name, s.run}
			for _, kv := range s.env {
				texts = append(texts, kv[1])
			}
			for _, text := range texts {
				if _, err := expand(text, values); err != nil {
					t.Errorf("%s: %v", s.name, err)
				}
			}
		}
	}
}
