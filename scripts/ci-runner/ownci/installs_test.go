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
		{"scripts/check-registry-drain.sh", "registry-drain.yaml"},
		{"tests/registry-drain/fixtures/a.yaml", "registry-drain.yaml"},
		{".github/workflows/registry-drain.yaml", "registry-drain.yaml"},
		{".github/workflows/conformance-local.yaml", "conformance-local.yaml"},
		// What the mesh test and the drain select on but do not test as their own: judged on main.
		{"platform/kyverno-policies/chart/templates/a.yaml", ""},
		{"scripts/local-pack.sh", ""},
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
