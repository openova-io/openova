package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The fixture: a workflow started only by its script and itself, whose
// script reads a contract file outside those paths.
const workflow = `name: w
on:
  pull_request:
    paths:
      - 'scripts/check.sh'
      - '.github/workflows/w.yaml'
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - name: check
        run: bash scripts/check.sh
`

func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	base := map[string]string{
		".github/workflows/w.yaml": workflow,
		"scripts/check.sh":         "#!/bin/sh\ngrep -q x docs/contracts/keys.txt\n",
		"docs/contracts/keys.txt":  "x\n",
		registerPath:               "# empty register\n",
	}
	for p, c := range files {
		base[p] = c
	}
	dir := t.TempDir()
	for p, c := range base {
		f := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func guard(t *testing.T, dir string) (int, string) {
	t.Helper()
	var out, errw bytes.Buffer
	code := run([]string{"-root", dir}, &out, &errw)
	return code, out.String() + errw.String()
}

func expect(t *testing.T, dir string, code int, has ...string) string {
	t.Helper()
	got, out := guard(t, dir)
	if got != code {
		t.Fatalf("exit %d, want %d:\n%s", got, code, out)
	}
	for _, h := range has {
		if !strings.Contains(out, h) {
			t.Fatalf("output lacks %q:\n%s", h, out)
		}
	}
	return out
}

func TestReadOutsideTheTriggerPathsIsReported(t *testing.T) {
	expect(t, fixture(t, nil), 1,
		"FAIL uncovered .github/workflows/w.yaml: docs/contracts/keys.txt is read by scripts/check.sh:2",
		"fix: add the line - 'docs/contracts/keys.txt' under on.pull_request.paths")
}

func TestAddingThePathToTheTriggerClearsIt(t *testing.T) {
	wf := strings.Replace(workflow, "      - 'scripts/check.sh'\n", "      - 'scripts/check.sh'\n      - 'docs/contracts/**'\n", 1)
	out := expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": wf}), 0)
	if strings.Contains(out, "FAIL") {
		t.Fatalf("a covered read is reported:\n%s", out)
	}
}

func TestAnAcceptedEntryClearsTheGap(t *testing.T) {
	reg := "accepted:\n  - workflow: .github/workflows/w.yaml\n    path: docs/contracts/keys.txt\n    reason: a fixture\n"
	expect(t, fixture(t, map[string]string{registerPath: reg}), 0, "ACCEPTED .github/workflows/w.yaml: docs/contracts/keys.txt")
}

func TestAnAcceptedEntryNeedsAReason(t *testing.T) {
	reg := "accepted:\n  - workflow: .github/workflows/w.yaml\n    path: docs/contracts/keys.txt\n"
	expect(t, fixture(t, map[string]string{registerPath: reg}), 1, "FAIL register", "needs reason")
}

func TestAnAcceptedEntryThatClearsNoGapIsStale(t *testing.T) {
	wf := strings.Replace(workflow, "      - 'scripts/check.sh'\n", "      - 'scripts/check.sh'\n      - 'docs/contracts/keys.txt'\n", 1)
	reg := "accepted:\n  - workflow: .github/workflows/w.yaml\n    path: docs/contracts/keys.txt\n    reason: a fixture\n"
	expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": wf, registerPath: reg}), 1, "FAIL stale", "clears no gap")
}

func TestAnIgnoreEntryClearsTheReadAndNeedsAReason(t *testing.T) {
	expect(t, fixture(t, map[string]string{registerPath: "ignore:\n  - path: docs/contracts/**\n    reason: a fixture\n"}), 0)
	expect(t, fixture(t, map[string]string{registerPath: "ignore:\n  - path: docs/contracts/**\n"}), 1, "FAIL register", "needs reason")
}

func TestAWorkflowWithoutAPathFilterIsNotExamined(t *testing.T) {
	wf := "name: w\non:\n  pull_request:\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: bash scripts/check.sh\n"
	expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": wf}), 0, "0 workflows run on pull_request with a path filter")
}

func TestAStepThatRunsOnlyOnAPushIsNotARead(t *testing.T) {
	wf := strings.Replace(workflow, "      - name: check\n", "      - name: check\n        if: github.event_name == 'push'\n", 1)
	expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": wf}), 0)
}

func TestAJobAfterAJobRunByHandIsNotARead(t *testing.T) {
	head := strings.SplitAfter(workflow, "jobs:\n")[0]
	jobs := `  first:
    if: github.event_name == 'workflow_dispatch'
    runs-on: ubuntu-latest
    steps:
      - run: echo first
  second:
    needs: first
    runs-on: ubuntu-latest
    steps:
      - run: bash scripts/check.sh
  third:
    needs: [second]
    if: ${{ !cancelled() && needs.second.result == 'success' }}
    runs-on: ubuntu-latest
    steps:
      - run: bash scripts/check.sh
`
	expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": head + jobs}), 0)
	// a job that runs whatever its needs did is a read.
	anyway := strings.Replace(jobs, "needs.second.result == 'success'", "always()", 1)
	expect(t, fixture(t, map[string]string{".github/workflows/w.yaml": head + anyway}), 1, "FAIL uncovered")
}

func TestAGoTestPackageIsReadOneLevelDeep(t *testing.T) {
	wf := strings.Replace(workflow, "run: bash scripts/check.sh", "run: go test ./tools/x/", 1)
	files := map[string]string{
		".github/workflows/w.yaml": wf,
		"tools/x/x_test.go":        "package x\n\nconst keys = \"docs/contracts/keys.txt\"\n",
	}
	expect(t, fixture(t, files), 1,
		"tools/x/ is read by .github/workflows/w.yaml:12",
		"docs/contracts/keys.txt is read by tools/x/x_test.go:3")
}

func TestALocalActionIsRead(t *testing.T) {
	wf := strings.Replace(workflow, "run: bash scripts/check.sh", "uses: ./.github/actions/a", 1)
	files := map[string]string{
		".github/workflows/w.yaml":      wf,
		".github/actions/a/action.yml":  "runs:\n  using: composite\n  steps:\n    - shell: bash\n      run: grep -q x docs/contracts/keys.txt\n",
		"docs/contracts/other-keys.txt": "y\n",
	}
	expect(t, fixture(t, files), 1,
		".github/actions/a/ is read by .github/workflows/w.yaml:12",
		"docs/contracts/keys.txt is read by .github/actions/a/action.yml:5")
}

func TestADeclaredReadIsJudged(t *testing.T) {
	reg := "reads:\n  - workflow: .github/workflows/w.yaml\n    path: docs/contracts/other.txt\n    by: a Go test\n    reason: a fixture\n"
	files := map[string]string{"docs/contracts/other.txt": "z\n", registerPath: reg}
	expect(t, fixture(t, files), 1, "docs/contracts/other.txt is read by "+registerPath+":2 (a Go test)")
}

// A chart test that reads a file of another chart is selected when that file
// changes (rule 3 of cmd/chart-suites, the parser of internal/pathscan), so
// the read needs only the trigger; a read the trigger misses still fails.
func TestAChartTestReadingAnotherChartNeedsOnlyTheTrigger(t *testing.T) {
	wf := `name: charts
on:
  pull_request:
    paths:
      - 'platform/*/chart/**'
      - '.github/workflows/charts.yaml'
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo tests
`
	reg := "runs:\n  - workflow: .github/workflows/charts.yaml\n    scripts: platform/*/chart/tests/*.sh\n    reason: a fixture\n"
	files := map[string]string{
		".github/workflows/charts.yaml": wf,
		"platform/a/chart/tests/t.sh":   "#!/bin/sh\ngrep -q x platform/b/chart/values.yaml\ngrep -q y platform/b/README.md\n",
		"platform/b/chart/values.yaml":  "x: 1\n",
		"platform/b/README.md":          "y\n",
		registerPath:                    reg,
	}
	out := expect(t, fixture(t, files), 1, "FAIL uncovered .github/workflows/charts.yaml: platform/b/README.md is read by platform/a/chart/tests/t.sh:3")
	if strings.Contains(out, "platform/b/chart/values.yaml") {
		t.Fatalf("a read of another chart's file that the trigger covers is reported:\n%s", out)
	}
}

// A chart test reads its Blueprint's file from the chart folder
// ("$CHART_DIR/../blueprint.yaml", as the postgres test did): dropping the
// trigger line of that file fails; the line clears it.
func TestADroppedLineWhoseReadFromTheChartFolderExistsFails(t *testing.T) {
	wf := "name: charts\non:\n  pull_request:\n    paths:\n      - 'platform/*/chart/**'\n      - '.github/workflows/charts.yaml'\n" +
		"jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo tests\n"
	files := map[string]string{
		".github/workflows/w.yaml":      strings.Replace(workflow, "      - 'scripts/check.sh'\n", "      - 'scripts/check.sh'\n      - 'docs/contracts/**'\n", 1),
		".github/workflows/charts.yaml": wf,
		"platform/a/chart/tests/t.sh":   "#!/bin/sh\nCHART_DIR=\"$(cd \"${1:-$(dirname \"$0\")/..}\" && pwd)\"\ngrep -q modes \"$CHART_DIR/../blueprint.yaml\"\n",
		"platform/a/blueprint.yaml":     "modes: []\n",
		registerPath:                    "runs:\n  - workflow: .github/workflows/charts.yaml\n    scripts: platform/*/chart/tests/*.sh\n    reason: a fixture\n",
	}
	expect(t, fixture(t, files), 1, "FAIL uncovered .github/workflows/charts.yaml: platform/a/blueprint.yaml is read by platform/a/chart/tests/t.sh:3")
	files[".github/workflows/charts.yaml"] = strings.Replace(wf, "      - '.github/workflows/charts.yaml'\n", "      - '.github/workflows/charts.yaml'\n      - 'platform/a/blueprint.yaml'\n", 1)
	expect(t, fixture(t, files), 0)
}

func TestAnIgnoreEntryForOneWorkflowClearsOnlyThatWorkflow(t *testing.T) {
	v := strings.ReplaceAll(workflow, "w.yaml", "v.yaml")
	reg := "ignore:\n  - workflow: .github/workflows/w.yaml\n    path: docs/contracts/keys.txt\n    reason: a fixture\n"
	out := expect(t, fixture(t, map[string]string{".github/workflows/v.yaml": v, registerPath: reg}), 1,
		"FAIL uncovered .github/workflows/v.yaml: docs/contracts/keys.txt")
	if strings.Contains(out, "FAIL uncovered .github/workflows/w.yaml") {
		t.Fatalf("the entry for w.yaml does not clear its read:\n%s", out)
	}
	stale := "ignore:\n  - workflow: .github/workflows/w.yaml\n    path: docs/other.md\n    reason: a fixture\n"
	expect(t, fixture(t, map[string]string{"docs/other.md": "x\n", registerPath: stale}), 1, "FAIL stale", "clears no read")
}

func TestSimulateCountsTheStartsAnAddedLineCauses(t *testing.T) {
	base := map[string]filter{"a.yaml": {paths: []string{"x/**"}}, "b.yaml": {paths: []string{"y/**"}}}
	head := map[string]filter{"a.yaml": {paths: []string{"x/**", "docs/RUNBOOKS.md"}}, "b.yaml": {paths: []string{"y/**"}}}
	changes := []change{
		{files: []string{"docs/RUNBOOKS.md"}},
		{files: []string{"x/1", "docs/RUNBOOKS.md"}},
		{files: []string{"y/1"}},
	}
	got := compare(base, head, changes)
	if fmtInts(got.base) != "0 1 1" || fmtInts(got.head) != "1 1 1" {
		t.Fatalf("started per change: base %v, head %v", got.base, got.head)
	}
	if n := got.added[[2]string{"a.yaml", "docs/RUNBOOKS.md"}]; n != 1 {
		t.Fatalf("the added line causes %d new starts, want 1 (the second change started a.yaml already)", n)
	}
	if median(got.base) != 1 || median(got.head) != 1 || maximum(got.head) != 1 || median([]int{1, 2}) != 1.5 {
		t.Fatalf("median or maximum is wrong")
	}
}

func fmtInts(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, " ")
}
