package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// A job that calls a reusable workflow (`uses:` at the job level) runs as GitHub runs it: act
// v0.2.98 runs a job that calls a local workflow (`uses: ./.github/workflows/<file>`) itself, so
// the tool's copy of the workflow (run-workflow.sh, $run/variants/<file>) must stay a workflow
// act accepts. GitHub's schema, and act's, give a calling job no `steps`; a job with both is
// refused before anything runs: "Line: 1812 Column 5: Failed to match job-factory: ... Unknown
// Property uses ... Failed to match workflow-job: ... Unknown Property steps" (blueprint-release.yaml,
// the main chain of 21 December). These tests run the preparation of run-workflow.sh itself.

const (
	prepStart = "# Steps left out (step-drop.txt), and in push mode whole jobs (job-drop-push.txt): the workflow"
	prepEnd   = `file="$run/variants/$wf"`
)

// callerKeys are the keys GitHub allows a job that calls a reusable workflow.
var callerKeys = map[string]bool{"name": true, "uses": true, "with": true, "secrets": true, "needs": true, "if": true, "permissions": true, "strategy": true, "concurrency": true}

// registryLoginRE is run-workflow.sh's own test for a registry login with GITHUB_TOKEN.
var registryLoginRE = regexp.MustCompile(`(password: |helm registry login).*secrets\.GITHUB_TOKEN|secrets\.GITHUB_TOKEN.*helm registry login`)

// dispatchRE finds the workflows a workflow dispatches (`gh workflow run <file>`): push mode runs
// them next, through the same preparation.
var dispatchRE = regexp.MustCompile(`gh workflow run ([A-Za-z0-9._-]+\.ya?ml)`)

// preparation returns the lines of run-workflow.sh that make the run's copy of the workflow:
// from the comment on the steps left out to the line that points $file at the copy.
func preparation(t *testing.T) string {
	t.Helper()
	return scriptPart(t, prepStart, prepEnd)
}

// scriptPart returns the lines of run-workflow.sh from the line first to the line last.
func scriptPart(t *testing.T, first, last string) string {
	t.Helper()
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	start, end := -1, -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case first:
			if start >= 0 {
				t.Fatalf("run-workflow.sh has %q twice", first)
			}
			start = i
		case last:
			if end >= 0 {
				t.Fatalf("run-workflow.sh has %q twice", last)
			}
			end = i
		}
	}
	if start < 0 || end < start {
		t.Fatalf("run-workflow.sh has no part from %q to %q", first, last)
	}
	return strings.Join(lines[start:end+1], "\n")
}

// prepare runs the preparation of run-workflow.sh in push mode on tree's workflow wf, with the
// lists of here, and returns the copy act would play and what the preparation said.
func prepare(t *testing.T, here, tree, wf string) (variant, said string) {
	t.Helper()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skipf("yq is not on this host: %v", err)
	}
	run := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", "set -eu\n"+preparation(t)+"\nprintf '%s\\n' \"$file\"") // #nosec G204 -- the preparation of run-workflow.sh of this tree
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"here=" + here,
		"wf=" + wf,
		"file=" + filepath.Join(tree, ".github", "workflows", wf),
		"run=" + run,
		"EVENT=push",
		"PR=0",
		"HEAD_SHA=0000000000000000000000000000000000000000",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the preparation of %s: %v\n%s", wf, err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	variant = lines[len(lines)-1]
	if variant != filepath.Join(run, "variants", wf) {
		t.Fatalf("the preparation of %s points $file at %q", wf, variant)
	}
	return variant, string(out)
}

// yqOut is yq's answer to expr on file.
func yqOut(t *testing.T, expr, file string) string {
	t.Helper()
	out, err := exec.Command("yq", expr, file).CombinedOutput() // #nosec G204 -- the test's own query
	if err != nil {
		t.Fatalf("yq %s %s: %v\n%s", expr, file, err, out)
	}
	return strings.TrimSpace(string(out))
}

// actAccepts lists the jobs of file with act, as the runner plays them (checkout tree, -W file),
// and runs nothing: act refuses here what it refuses before a run. ok is false when act refuses
// file (the test fails); ran is false when act is not on this host (the job image has none; the
// runner machines have it).
func actAccepts(t *testing.T, tree, file string) (ok, ran bool) {
	t.Helper()
	act, err := exec.LookPath("act")
	if err != nil {
		return true, false
	}
	home := t.TempDir()
	// Without a .actrc act asks for its default image and waits.
	if err := os.WriteFile(filepath.Join(home, ".actrc"), []byte("-P ubuntu-latest=catthehacker/ubuntu:act-24.04\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(act, "workflow_dispatch", "-l", "-C", tree, "-W", file, // #nosec G204 -- act lists a workflow of this tree, runs nothing
		"--secret-file", "/dev/null", "--env-file", "/dev/null", "--var-file", "/dev/null", "--input-file", "/dev/null")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "is not valid") || strings.Contains(string(out), "Unknown Property") {
		t.Errorf("act refuses %s: %v\n%s", file, err, out)
		return false, true
	}
	return true, true
}

// writeFiles writes files (path relative to dir: content).
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		f := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

const callingWorkflow = `name: calls a reusable workflow
on:
  workflow_dispatch:
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/upload-artifact@v7
        with:
          name: a
          path: a
  warmup:
    needs: [build]
    if: ${{ always() }}
    uses: ./.github/workflows/called.yaml
    secrets:
      token: ${{ secrets.TOKEN }}
`

const calledWorkflow = `name: called
on:
  workflow_call:
    secrets:
      token:
        required: false
jobs:
  warm:
    runs-on: ubuntu-latest
    steps:
      - run: echo warm
`

// The known answer: a workflow whose step names an action of uses-map.txt and whose other job
// calls a reusable workflow (blueprint-release.yaml's shape). The step runs the mapped action;
// the calling job gains no steps and act accepts the copy.
func TestAJobThatCallsAReusableWorkflowGainsNoSteps(t *testing.T) {
	here := t.TempDir()
	writeFiles(t, here, map[string]string{
		"uses-map.txt":      "actions/upload-artifact@v7 actions/upload-artifact@v4\n",
		"step-drop.txt":     "",
		"job-drop-push.txt": "",
	})
	tree := t.TempDir()
	writeFiles(t, tree, map[string]string{
		".github/workflows/calls-a-reusable-workflow.yaml": callingWorkflow,
		".github/workflows/called.yaml":                    calledWorkflow,
	})
	variant, said := prepare(t, here, tree, "calls-a-reusable-workflow.yaml")
	if !strings.Contains(said, "runs actions/upload-artifact@v4 where it names actions/upload-artifact@v7") {
		t.Errorf("the preparation did not map the action:\n%s", said)
	}
	if got := yqOut(t, ".jobs.build.steps[0].uses", variant); got != "actions/upload-artifact@v4" {
		t.Errorf("the step runs %q, want actions/upload-artifact@v4", got)
	}
	if got := yqOut(t, `.jobs.warmup | has("steps")`, variant); got != "false" {
		t.Errorf("the job that calls a reusable workflow has steps in the copy act plays:\n%s", yqOut(t, ".jobs.warmup", variant))
	}
	if got := yqOut(t, ".jobs.warmup.uses", variant); got != "./.github/workflows/called.yaml" {
		t.Errorf("the calling job calls %q", got)
	}
	if _, ran := actAccepts(t, tree, variant); !ran {
		t.Log("act is not on this host: the copy's shape is checked, act's verdict is not")
	}
}

// usesMap is uses-map.txt as run-workflow.sh reads it: the actions it replaces.
func usesMap(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path) // #nosec G304 -- the tool's own list
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var from []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		w := strings.Fields(sc.Text())
		if len(w) >= 2 && !strings.HasPrefix(w[0], "#") {
			from = append(from, w[0])
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return from
}

// The class: every workflow push mode runs (push-run.txt's run lines, the release cut's among
// them) and every workflow they dispatch is prepared by the tool and accepted by act; no job
// that calls a reusable workflow gains a key GitHub does not allow it. A called local workflow
// is read by act from the checkout, not from the copy: it must be accepted as it is and name
// nothing the preparation would have changed (an action of uses-map.txt, a registry login with
// GITHUB_TOKEN). The repository's workflows are not in the runner's deploy build (scripts/ci-runner
// alone): there the test is skipped.
func TestEveryWorkflowOfPushModeIsAcceptedThroughTheTool(t *testing.T) {
	tree, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree, ".github", "workflows")); err != nil {
		t.Skipf("no repository around scripts/ci-runner (the deploy build): %v", err)
	}
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skipf("yq is not on this host: %v", err)
	}
	f, err := os.Open("../push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	list, err := parseRunList(f, "push-run.txt")
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var queue []string
	seen := map[string]bool{}
	for _, r := range list.runs {
		if !seen[r.workflow] {
			seen[r.workflow] = true
			queue = append(queue, r.workflow)
		}
	}
	runLines := len(queue)
	mapped := usesMap(t, "../uses-map.txt")
	called := map[string]bool{}
	accepted, withAct := 0, false
	for i := 0; i < len(queue); i++ {
		wf := queue[i]
		src := filepath.Join(tree, ".github", "workflows", wf)
		b, err := os.ReadFile(src) // #nosec G304 -- a workflow of this tree
		if err != nil {
			t.Errorf("%s: %v", wf, err)
			continue
		}
		for _, m := range dispatchRE.FindAllStringSubmatch(string(b), -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				queue = append(queue, m[1])
			}
		}
		variant, _ := prepare(t, filepath.Join(tree, "scripts", "ci-runner"), tree, wf)
		good := true
		if got := yqOut(t, `[.jobs[] | select(has("uses")) | keys[]] | unique | .[]`, variant); got != "" {
			for _, k := range strings.Split(got, "\n") {
				if !callerKeys[k] {
					t.Errorf("%s: a job that calls a reusable workflow has %q in the copy act plays (GitHub allows %v)", wf, k, setKeys(callerKeys))
					good = false
				}
			}
		}
		if got := yqOut(t, `.jobs[] | select(has("uses")) | .uses`, variant); got != "" {
			for _, u := range strings.Split(got, "\n") {
				if strings.HasPrefix(u, "./") {
					called[strings.TrimPrefix(u, "./")] = true
				}
			}
		}
		ok, ran := actAccepts(t, tree, variant)
		withAct = ran
		if good && ok {
			accepted++
		}
	}
	calledOK := 0
	for _, c := range setKeys(called) {
		b, err := os.ReadFile(filepath.Join(tree, c)) // #nosec G304 -- a workflow of this tree
		if err != nil {
			t.Errorf("a workflow of push mode calls %s: %v", c, err)
			continue
		}
		bad := false
		for _, from := range mapped {
			if strings.Contains(string(b), "uses: "+from) {
				t.Errorf("%s names %s: act reads it from the checkout, not from the copy, so the job runs %s (uses-map.txt maps it)", c, from, from)
				bad = true
			}
		}
		if registryLoginRE.Match(b) {
			t.Errorf("%s logs in to the registry with GITHUB_TOKEN: act reads it from the checkout, so the registry credential never reaches it", c)
			bad = true
		}
		if ok, _ := actAccepts(t, tree, filepath.Join(tree, c)); ok && !bad {
			calledOK++
		}
	}
	verdict := "accepted by act"
	if !withAct {
		verdict = "prepared without a key GitHub refuses (act is not on this host)"
	}
	t.Logf("%d of %d workflows of push mode (%d run lines of push-run.txt, %d they dispatch) %s; %d of %d workflows they call",
		accepted, len(queue), runLines, len(queue)-runLines, verdict, calledOK, len(called))
}

func setKeys(m map[string]bool) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}
