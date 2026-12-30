package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The install checks of this tree's host-jobs.txt, and which of them a pull request changes the
// own inputs of: the mesh test and the registry drain are install checks like conformance-local,
// each run on a pull request only for a change to its own file or the paths its line names.
func TestAnInstallCheckRunsOnAPullRequestThatChangesItsOwnInputs(t *testing.T) {
	hostJobs := filepath.Join("..", "host-jobs.txt")
	installs := func(changed ...string) string {
		t.Helper()
		args := []string{"-host-jobs", hostJobs}
		if changed != nil {
			f := filepath.Join(t.TempDir(), "changed.txt")
			put(t, f, strings.Join(changed, "\n")+"\n", 0o600)
			args = append(args, "-changed", f)
		}
		var out, errOut bytes.Buffer
		if code := runInstalls(args, &out, &errOut); code != 0 {
			t.Fatalf("ownci installs %v: exit %d: %s", args, code, errOut.String())
		}
		return strings.Join(strings.Fields(out.String()), " ")
	}
	if got, want := installs(), "conformance-local.yaml test-mesh-hermetic.yaml registry-drain.yaml"; got != want {
		t.Errorf("the install checks: %q, want %q", got, want)
	}
	for _, c := range []struct{ path, want string }{
		{"tests/hermetic/mesh/mesh-test.sh", "test-mesh-hermetic.yaml"},
		{"platform/cilium/chart/values.yaml", "test-mesh-hermetic.yaml"},
		{"platform/gateway-api/chart/Chart.yaml", "test-mesh-hermetic.yaml"},
		{".github/workflows/test-mesh-hermetic.yaml", "test-mesh-hermetic.yaml"},
		{"scripts/local-pack.sh", "test-mesh-hermetic.yaml"},
		{"scripts/check-registry-drain.sh", "registry-drain.yaml"},
		{"platform/self-sovereign-cutover/chart/templates/04-registry-pivot-daemonset.yaml", "registry-drain.yaml"},
		{"platform/harbor/chart/tests/roll-strategy.sh", "registry-drain.yaml"},
		{"tests/registry-drain/fixtures/a.yaml", "registry-drain.yaml"},
		{".github/workflows/registry-drain.yaml", "registry-drain.yaml"},
		{".github/workflows/conformance-local.yaml", "conformance-local.yaml"},
		// What the mesh test and the drain select on but do not test as their own: judged on main.
		{"platform/kyverno-policies/chart/templates/a.yaml", ""},
		{"platform/harbor/chart/values.yaml", ""},
		{"infra/providers/_shared/k3s-images/v1.35.10+k3s1.txt", ""},
		{"tests/hermetic/meshes.sh", ""},
	} {
		if got := installs(c.path); got != c.want {
			t.Errorf("%s: runs %q, want %q", c.path, got, c.want)
		}
	}
	if got := installs("docs/a.md", "tests/registry-drain/x", "platform/cilium/README.md"); got != "test-mesh-hermetic.yaml registry-drain.yaml" {
		t.Errorf("a change of both: %q", got)
	}
}

func TestInstallsRefusesAMissingList(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runInstalls(nil, &out, &errOut); code != 2 {
		t.Errorf("without -host-jobs: exit %d, want 2", code)
	}
	if code := runInstalls([]string{"-host-jobs", filepath.Join(t.TempDir(), "none.txt")}, &out, &errOut); code != 1 {
		t.Errorf("a host-jobs.txt that is not there: exit %d, want 1", code)
	}
}

// The skip of run-pr.sh, run as it stands with ownci in front of it: a pull request that is not in
// install-prs keeps in its selection only the install check whose own inputs it changes, and every
// other one is written as skipped; one that install-prs lists keeps them all.
func TestRunPrSkipsOnlyTheInstallsWhoseOwnInputsStayed(t *testing.T) {
	block := part(t, slurp(t, filepath.Join("..", "run-pr.sh")), "ownci installs -host-jobs", "fi")
	if !strings.Contains(block, "/var/lib/ci/queue/install-prs") {
		t.Fatalf("run-pr.sh: the skip does not read install-prs:\n%s", block)
	}
	for _, listed := range []bool{false, true} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		// ownci installs answers as the tool would for a change of own.yaml's own input; every other
		// call is written down.
		put(t, filepath.Join(bin, "ownci"), "#!/bin/sh\n[ \"$1\" = installs ] && { echo own.yaml; exit 0; }\necho \"$*\" >> \"$OWNCI_CALLS\"\n", 0o700)
		put(t, filepath.Join(dir, "host-jobs.txt"), "in.yaml up install\nown.yaml mesh install tests/x/**\nhost.yaml h\n", 0o600)
		put(t, filepath.Join(dir, "changed.txt"), "tests/x/a.sh\n", 0o600)
		sel := "run\tin.yaml\tup\thost\tinstall it\n" +
			"run\town.yaml\tmesh\thost\tmesh\n" +
			"run\thost.yaml\th\thost\thermetic\n" +
			"run\tlight.yaml\tl\tlight\tlint\n"
		put(t, filepath.Join(dir, "selection.tsv"), sel, 0o600)
		prs := filepath.Join(dir, "install-prs")
		if listed {
			put(t, prs, "7\n", 0o600)
		}
		script := "set -eu; here=\"$D\"; run=\"$D\"; pr=7; REPO=o/r; head_sha=abc; log() { :; }\n" +
			strings.ReplaceAll(block, "/var/lib/ci/queue/install-prs", prs)
		out, code := runScript(script, bin, "D="+dir, "OWNCI_CALLS="+filepath.Join(dir, "calls"))
		if code != 0 {
			t.Fatalf("listed %v: exit %d: %s", listed, code, out)
		}
		if own := slurp(t, filepath.Join(dir, "install-own.txt")); own != "own.yaml\n# end\n" {
			t.Errorf("listed %v: install-own.txt is %q, want the list and its end", listed, own)
		}
		got := slurp(t, filepath.Join(dir, "selection.tsv"))
		calls := ""
		if b, err := os.ReadFile(filepath.Join(dir, "calls")); err == nil { //nolint:gosec // G304: the test's own file
			calls = string(b)
		}
		if listed {
			if got != sel || calls != "" {
				t.Errorf("listed in install-prs: selection %q, calls %q", got, calls)
			}
			continue
		}
		if strings.Contains(got, "in.yaml") || !strings.Contains(got, "own.yaml") || !strings.Contains(got, "host.yaml") || !strings.Contains(got, "light.yaml") {
			t.Errorf("not listed: the selection is %q", got)
		}
		if !strings.Contains(calls, "-context install it -state success") || strings.Contains(calls, "-context mesh") || strings.Count(calls, "\n") != 1 {
			t.Errorf("not listed: the statuses written are %q", calls)
		}
	}
}

// poll.sh settles an old wait with no install check left out when the run's install-own.txt is
// missing (a run of an older release), empty or cut short (a run that died while it wrote it).
func TestPollLeavesNoInstallCheckOutWithoutAWholeOwnList(t *testing.T) {
	text := slurp(t, filepath.Join("..", "poll.sh"))
	_, rest, _ := strings.Cut(text, "  [ -n \"$sel\" ] || continue\n")
	block, _, ok := strings.Cut(rest, "  ownci settle ")
	if !ok {
		t.Fatal("poll.sh: no lines between the newest selection and ownci settle")
	}
	dir := t.TempDir()
	put(t, filepath.Join(dir, "host-jobs.txt"), "in.yaml up install\n", 0o600)
	put(t, filepath.Join(dir, "selection-all.tsv"), "run\tin.yaml\tup\thost\tinstall it\n", 0o600)
	for _, c := range []struct {
		name, own string
		out       bool
	}{{"missing", "", false}, {"empty", "", false}, {"cut short", "other.yaml\n", false}, {"whole", "# end\n", true}} {
		if c.name != "missing" {
			put(t, filepath.Join(dir, "install-own.txt"), c.own, 0o600)
		}
		got, code := runScript("set -eu; here=\"$D\"; sel=\"$D/selection-all.tsv\"\n"+block+"echo \"$excl\"", dir, "D="+dir)
		if code != 0 || strings.Contains(got, "install it") != c.out {
			t.Errorf("%s: exit %d, left out %q, want the install check left out: %v", c.name, code, got, c.out)
		}
	}
}

// run-main.sh, from its selection on: a workflow it was given that selected no job ends it
// non-zero and is named, and the others still run; so does a job that did not pass.
func TestRunMainRefusesAWorkflowThatSelectedNoJob(t *testing.T) {
	_, block, ok := strings.Cut(slurp(t, filepath.Join("..", "run-main.sh")), "-all > \"$run/selection-all.tsv\"\n")
	if !ok {
		t.Fatal("run-main.sh: no selection")
	}
	for _, c := range []struct {
		name, given, check string
		code               int
	}{{"both selected", "a.yaml b.yaml", "0", 0}, {"one renamed", "gone.yaml a.yaml b.yaml", "0", 1}, {"a red job", "a.yaml b.yaml", "1", 1}} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "bin", "ownci"), "#!/bin/sh\ncase \"$*\" in *-check) exit \"$CHECK\" ;; esac\n", 0o700)
		put(t, filepath.Join(dir, "run-workflow.sh"), "echo \"$2\" >> \"$1/ran\"\n", 0o600)
		put(t, filepath.Join(dir, "selection-all.tsv"), "run\ta.yaml\tj\thost\ta\nrun\tb.yaml\tj\thost\tb\nskip\tgone.yaml\tj\thost\tg\n", 0o600)
		out, code := runScript("set -eu; here=\"$D\"; run=\"$D\"; sha=abc; set -- "+c.given+"\n"+block,
			filepath.Join(dir, "bin"), "D="+dir, "CHECK="+c.check)
		if code != c.code {
			t.Errorf("%s: exit %d, want %d: %s", c.name, code, c.code, out)
		}
		if strings.Contains(c.given, "gone.yaml") != strings.Contains(out, "gone.yaml did not run") {
			t.Errorf("%s: it says %q", c.name, out)
		}
		if ran := slurp(t, filepath.Join(dir, "ran")); ran != "a.yaml\nb.yaml\n" {
			t.Errorf("%s: ran %q, want a.yaml and b.yaml", c.name, ran)
		}
	}
}

// Only conformance-local, which fetches github.sha from GitHub, is given GitHub's merge commit when
// the runner made its own merge; the other install checks test the run's checkout.
func TestOnlyConformanceLocalKeepsGitHubsMergeCommit(t *testing.T) {
	block := part(t, slurp(t, filepath.Join("..", "run-workflow.sh")), "EVENT_FILE=", "fi")
	hostJobs, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for wf, want := range map[string]bool{"conformance-local.yaml": true, "test-mesh-hermetic.yaml": false, "registry-drain.yaml": false} {
		dir := t.TempDir()
		for _, tool := range []string{"git", "jq"} {
			put(t, filepath.Join(dir, "bin", tool), "#!/bin/sh\n", 0o700)
		}
		put(t, filepath.Join(dir, "src", "f"), "x", 0o600)
		out, code := runScript("set -eu; run=\"$D\"; stem=s; SRC=\"\"; GH_MERGE_SHA=abc; GH_BASE_SHA=def\n"+block+"\necho \"src=$SRC\"",
			filepath.Join(dir, "bin"), "D="+dir, "here="+hostJobs, "wf="+wf)
		if code != 0 || strings.Contains(out, "src="+dir) != want {
			t.Errorf("%s: exit %d, GitHub's merge commit wanted %v: %s", wf, code, want, out)
		}
	}
}
