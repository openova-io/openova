package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const canonical = `concurrency:
  group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
`

const ledgerPush = `  push:
    branches: [main]
    # the files of the ledger bots
    paths-ignore:
      - 'docs/ledger/TRACKER.md'
      - "docs/ledger/north-star-dashboard.md"
      - docs/ledger/north-star-dashboard.html
      - 'docs/ledger/dashboard/**'
`

const job = `jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: |
          echo "cancel-in-progress: true is text of a script, not a key"
        name: a step whose run comes first
      - name: another
        run: echo hi
`

// goodTree is the tree of the repair, with every form the reader must read.
func goodTree() map[string]string {
	t := map[string]string{
		"tree-guards.yaml": "name: tree-guards\n\non:\n  pull_request:\n  merge_group:\n" + ledgerPush + "  workflow_dispatch:\n\npermissions:\n  contents: read\n\n" + canonical + "\n" + job,
		"go-lint.yaml": "name: go-lint\non:\n  pull_request:\n  merge_group:\n" + ledgerPush +
			"concurrency:\n  group: go-lint-${{ github.event.pull_request.number || github.run_id }}\n  cancel-in-progress: ${{ github.event_name != 'push' }}\n" + job,
		"redact-guard.yml": "name: privacy-redact-guard\non:\n  pull_request:\n  merge_group:\n  push:\n" + canonical + job,
		// A workflow of pull requests and merge groups only may key on the ref (console-lint).
		"console-lint.yaml": "name: console-lint\non:\n  pull_request:\n  merge_group:\nconcurrency:\n  group: console-lint-${{ github.ref }}\n  cancel-in-progress: true\n" + job,
		// ... or on the merge group's head (ci-gate).
		"ci-gate.yaml": "name: ci-gate\non:\n  pull_request:\n    types: [opened, synchronize, labeled]\n  merge_group:\nconcurrency:\n  group: ci-gate-${{ github.event.pull_request.number || github.event.merge_group.head_sha }}\n  cancel-in-progress: true\n" + job,
		// The inline forms of on and a head-ref key.
		"inline.yaml": "on: [pull_request, push]\nconcurrency:\n  group: inline-${{ github.head_ref || github.run_id }}\n  cancel-in-progress: true\n" + job,
		"list.yml":    "---\nname: list\non:\n  - pull_request\n  - workflow_dispatch\n" + canonical + job,
		// A build cancels the run of a pull request's earlier head, never a run of another event.
		"x-build.yaml": "name: x-build\non:\n  pull_request:\n    paths: ['x/**']\n  push:\n    branches: [main]\n" + canonical + job,
		// A build of main only may keep no concurrency.
		"z-build.yaml": "name: z-build\non:\n  push:\n    branches: [main]\n" + job,
		// Push only: not judged.
		"nightly.yaml": "name: nightly\non:\n  schedule:\n    - cron: '0 1 * * *'\n" + job,
	}
	for _, e := range neverCancel {
		t[e.file] = "name: " + strings.TrimSuffix(e.file, ".yaml") + "\non:\n  pull_request:\n  workflow_dispatch:\n" +
			"concurrency:\n  group: ${{ github.workflow }}-${{ github.ref }}\n  cancel-in-progress: false\n" +
			"jobs:\n  live:\n    concurrency:\n      group: one-live-run\n      cancel-in-progress: false\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"
	}
	return t
}

func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func runOn(t *testing.T, files map[string]string) (int, string) {
	t.Helper()
	var out, errw bytes.Buffer
	code := run([]string{"-root", write(t, files)}, &out, &errw)
	return code, out.String() + errw.String()
}

func TestGoodTreePasses(t *testing.T) {
	code, out := runOn(t, goodTree())
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
	want := "15 workflows start on pull_request: 8 cancel the run of a pull request's earlier head, 7 must finish"
	if !strings.Contains(out, want) {
		t.Fatalf("the summary does not say %q:\n%s", want, out)
	}
}

// Every rule can fail: each case changes the good tree once and names the finding.
func TestEveryRuleCanFail(t *testing.T) {
	cases := []struct {
		name, file, body, want string
	}{
		{"C1 a pull_request workflow without concurrency", "plain.yaml",
			"name: plain\non:\n  pull_request:\n" + job, "FAIL C1 .github/workflows/plain.yaml: starts on pull_request and has no workflow-level concurrency"},
		{"C1 a concurrency of a job only is not the block", "jobonly.yaml",
			"name: jobonly\non:\n  pull_request:\njobs:\n  a:\n    concurrency:\n      group: x\n    runs-on: ubuntu-latest\n", "FAIL C1 .github/workflows/jobonly.yaml"},
		{"C2 a ref key with a push to main", "ref.yaml",
			"name: ref\non:\n  pull_request:\n  push:\n    branches: [main]\nconcurrency:\n  group: ref-${{ github.ref }}\n  cancel-in-progress: true\n" + job,
			`FAIL C2 .github/workflows/ref.yaml:6: the group is keyed on "github.ref"`},
		{"C2 a ref fallback with a start by hand", "dispatch.yaml",
			"name: dispatch\non:\n  pull_request:\n  workflow_dispatch:\nconcurrency:\n  group: d-${{ github.event.pull_request.number || github.ref }}\n  cancel-in-progress: true\n" + job,
			`FAIL C2 .github/workflows/dispatch.yaml:5: the group is keyed on "github.event.pull_request.number || github.ref"`},
		{"C2 a sha in the group keeps every head apart", "sha.yaml",
			"name: sha\non:\n  pull_request:\nconcurrency:\n  group: s-${{ github.event.pull_request.number }}-${{ github.sha }}\n  cancel-in-progress: true\n" + job,
			"FAIL C2 .github/workflows/sha.yaml:4: the group \"s-${{ github.event.pull_request.number }}-${{ github.sha }}\" has 2 keys"},
		{"C2 a group with no key", "nokey.yaml",
			"name: nokey\non:\n  pull_request:\nconcurrency:\n  group: ${{ github.workflow }}\n  cancel-in-progress: true\n" + job, "FAIL C2 .github/workflows/nokey.yaml:4"},
		{"C3 no cancel-in-progress", "nocancel.yaml",
			"name: nocancel\non:\n  pull_request:\nconcurrency:\n  group: n-${{ github.event.pull_request.number || github.run_id }}\n" + job,
			"FAIL C3 .github/workflows/nocancel.yaml:4: the concurrency has no cancel-in-progress"},
		{"C3 cancel-in-progress false", "false.yaml",
			"name: false\non:\n  pull_request:\nconcurrency:\n  group: f-${{ github.event.pull_request.number || github.run_id }}\n  cancel-in-progress: false\n" + job,
			"FAIL C3 .github/workflows/false.yaml:4: cancel-in-progress is false"},
		{"C3 the inline form has no cancel", "inlineconc.yaml",
			"name: inlineconc\non:\n  pull_request:\nconcurrency: i-${{ github.event.pull_request.number || github.run_id }}\n" + job,
			"FAIL C3 .github/workflows/inlineconc.yaml:4"},
		{"C4 two workflows share a literal group", "other-console.yaml",
			"name: other\non:\n  pull_request:\n  merge_group:\nconcurrency:\n  group: console-lint-${{ github.ref }}\n  cancel-in-progress: true\n" + job,
			"is the group of .github/workflows/console-lint.yaml too"},
		{"C4 two workflows share a name", "second-list.yaml",
			"name: list\non:\n  pull_request:\n" + canonical + job, "FAIL C4 .github/workflows/second-list.yaml"},
		{"C5 a job-level concurrency that cancels", "jobcancel.yaml",
			"name: jobcancel\non:\n  push:\njobs:\n  a:\n    concurrency:\n      group: shared\n      cancel-in-progress: true\n    runs-on: ubuntu-latest\n",
			"FAIL C5 .github/workflows/jobcancel.yaml:8: a job-level cancel-in-progress is true"},
		{"C1 a build of pull requests without concurrency", "x-build.yaml",
			"name: x-build\non:\n  pull_request:\n  push:\n    branches: [main]\n" + job,
			"FAIL C1 .github/workflows/x-build.yaml: starts on pull_request and has no workflow-level concurrency"},
		{"C6 a build that cancels a run of another event", "x-build.yaml",
			"name: x-build\non:\n  pull_request:\n  push:\n    branches: [main]\nconcurrency:\n  group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}\n  cancel-in-progress: true\n" + job,
			"FAIL C6 .github/workflows/x-build.yaml:6: a build publishes from a run that is not a pull request's and must finish it: its cancel-in-progress is true"},
		{"C6 a build of main that cancels", "z-build.yaml",
			"name: z-build\non:\n  push:\n    branches: [main]\nconcurrency:\n  group: z-${{ github.ref }}\n  cancel-in-progress: ${{ github.event_name != 'push' }}\n" + job,
			"FAIL C6 .github/workflows/z-build.yaml:5: a build publishes"},
		{"C6 a release that cancels", "blueprint-release.yaml",
			"name: Blueprint Release\non:\n  push:\n    branches: [main]\nconcurrency:\n  group: r-${{ github.run_id }}\n  cancel-in-progress: true\n" + job,
			"FAIL C6 .github/workflows/blueprint-release.yaml:5: the workflow must finish once started (publishes the charts"},
		{"C5 a cut whose job cancels", "cut-release-candidate.yaml",
			"name: cut\non:\n  workflow_dispatch:\njobs:\n  cut:\n    concurrency:\n      group: cut\n      cancel-in-progress: ${{ true }}\n    runs-on: ubuntu-latest\n",
			"FAIL C5 .github/workflows/cut-release-candidate.yaml:8"},
		{"C7 tree-guards runs for a bot commit", "tree-guards.yaml",
			"name: tree-guards\non:\n  pull_request:\n  merge_group:\n  push:\n    branches: [main]\n" + canonical + job,
			"FAIL C7 .github/workflows/tree-guards.yaml: the push trigger's paths-ignore is [], not the files the ledger bots write"},
		{"C7 go-lint leaves out one file too few", "go-lint.yaml",
			"name: go-lint\non:\n  pull_request:\n  merge_group:\n" + strings.Replace(ledgerPush, "      - 'docs/ledger/dashboard/**'\n", "", 1) + canonical + job,
			"FAIL C7 .github/workflows/go-lint.yaml: the push trigger's paths-ignore is [docs/ledger/TRACKER.md docs/ledger/north-star-dashboard.md docs/ledger/north-star-dashboard.html]"},
		{"C7 tree-guards leaves out more than the bot files", "tree-guards.yaml",
			"name: tree-guards\non:\n  pull_request:\n  merge_group:\n" + strings.Replace(ledgerPush, "      - 'docs/ledger/TRACKER.md'\n", "      - 'docs/ledger/TRACKER.md'\n      - 'docs/**'\n", 1) + canonical + job,
			"FAIL C7 .github/workflows/tree-guards.yaml: the push trigger's paths-ignore is"},
		{"C7 a path filter on the pull requests of the required check", "tree-guards.yaml",
			"name: tree-guards\non:\n  pull_request:\n    paths-ignore: ['docs/**']\n  merge_group:\n" + ledgerPush + canonical + job,
			"FAIL C7 .github/workflows/tree-guards.yaml: the pull_request trigger has a path filter"},
		{"C7 tree-guards without merge groups", "tree-guards.yaml",
			"name: tree-guards\non:\n  pull_request:\n" + ledgerPush + canonical + job,
			"FAIL C7 .github/workflows/tree-guards.yaml: does not start on merge_group"},
		{"C7 a push filter by paths", "go-lint.yaml",
			"name: go-lint\non:\n  pull_request:\n  merge_group:\n" + ledgerPush + "    paths: ['core/**']\n" + canonical + job,
			"FAIL C7 .github/workflows/go-lint.yaml: the push trigger has paths [core/**]"},
		{"C7 the privacy guard skips the bot commit", "redact-guard.yml",
			"name: privacy-redact-guard\non:\n  pull_request:\n  merge_group:\n" + ledgerPush + canonical + job,
			"FAIL C7 .github/workflows/redact-guard.yml: the push trigger has a path filter"},
		{"C7 the privacy guard without push", "redact-guard.yml",
			"name: privacy-redact-guard\non:\n  pull_request:\n  merge_group:\n" + canonical + job,
			"FAIL C7 .github/workflows/redact-guard.yml: does not start on push"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tree := goodTree()
			tree[c.file] = c.body
			code, out := runOn(t, tree)
			if code != 1 || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want 1 with %q:\n%s", code, c.want, out)
			}
		})
	}
}

func TestMissingFilesAreFindings(t *testing.T) {
	for _, gone := range []string{"foundation-gate.yaml", "tree-guards.yaml", "redact-guard.yml"} {
		tree := goodTree()
		delete(tree, gone)
		code, out := runOn(t, tree)
		if code != 1 || !strings.Contains(out, ".github/workflows/"+gone+": ") {
			t.Fatalf("without %s: exit %d, want 1 naming it:\n%s", gone, code, out)
		}
	}
}

func TestUnreadableStops(t *testing.T) {
	for name, body := range map[string]string{
		"no on":       "name: x\njobs:\n  a:\n    runs-on: ubuntu-latest\n",
		"empty on":    "name: x\non:\njobs:\n  a:\n    runs-on: ubuntu-latest\n",
		"not a key":   "name: x\non:\n  push:\njust text\n",
		"on not keys": "name: x\non:\n  pull_request\njobs: {}\n",
	} {
		tree := goodTree()
		tree["broken.yaml"] = body
		if code, out := runOn(t, tree); code != 2 {
			t.Fatalf("%s: exit %d, want 2:\n%s", name, code, out)
		}
	}
	var out, errw bytes.Buffer
	if code := run([]string{"-root", t.TempDir()}, &out, &errw); code != 2 {
		t.Fatalf("a tree without workflows: exit %d, want 2", code)
	}
}

// The reader skips the content of block scalars and reads the key after one.
func TestReaderSkipsBlockScalars(t *testing.T) {
	doc := "name: x\non:\n  pull_request:\njobs:\n  a:\n    steps:\n      - run: |\n          concurrency:\n          cancel-in-progress: true\n        name: n\n      - name: m\n        run: >-\n          x: |\n\n          y\n    concurrency:\n      cancel-in-progress: false\n"
	w, err := parse("x.yaml", doc)
	if err != nil {
		t.Fatal(err)
	}
	if w.conc != nil {
		t.Fatalf("a concurrency inside a run block was read as the workflow's")
	}
	if len(w.jobs) != 1 || w.jobs[0].no != 17 {
		t.Fatalf("job-level cancels %+v, want the one of line 17 only", w.jobs)
	}
}
