package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sinceFixture: a remote with an older and the newest candidate, a branch under rc/ that is no
// candidate, an id that is no candidate (and sorts after the newest), and main after them.
func sinceFixture(t *testing.T) (origin, work, base string) {
	t.Helper()
	origin, work = scratchRemote(t)
	writeFile(t, work, "docs/old.md", "old\n")
	writeFile(t, work, "platform/kyverno-policies/chart/values.yaml", "a: 1\n")
	older := commitAll(t, work, "older candidate")
	writeFile(t, work, "docs/old.md", "changed before the newest candidate\n")
	newest := commitAll(t, work, "newest candidate")
	writeFile(t, work, "platform/kyverno-policies/chart/values.yaml", "a: 2\n")
	writeFile(t, work, "docs/a b.md", "a name with a space\n")
	base = commitAll(t, work, "main after the newest candidate")
	mustGit(t, work, "push", "--quiet", "origin",
		"main:refs/heads/main",
		older+":refs/heads/rc/20261101T000000Z-1111111",
		newest+":refs/heads/rc/20261201T000000Z-2222222",
		older+":refs/heads/rc/nested/keep",
		older+":refs/heads/rc/20261231T000000Z-notahex")
	return origin, work, base
}

func runSinceT(t *testing.T, args ...string) (stdout string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(append([]string{"since-candidate"}, args...), &out, &errb)
	t.Logf("since-candidate %s: exit %d\n%s", strings.Join(args, " "), code, errb.String())
	return out.String(), code
}

// C1: the paths are those between the NEWEST candidate and the base, not the older one's, and
// neither a branch under rc/ nor an id that is no candidate counts.
func TestSinceCandidateListsPathsSinceNewest(t *testing.T) {
	setGitEnv(t)
	_, work, base := sinceFixture(t)
	want := "docs/a b.md\nplatform/kyverno-policies/chart/values.yaml\n"
	if got, code := runSinceT(t, "-repo", work, "-base", base); code != 0 || got != want {
		t.Fatalf("since-candidate = %q exit %d, want %q exit 0", got, code, want)
	}
}

// C1 in CI: the checkout is shallow; -depth 1 fetches the candidate one commit deep and the list
// is the same.
func TestSinceCandidateShallowCheckout(t *testing.T) {
	setGitEnv(t)
	origin, _, base := sinceFixture(t)
	shallow := filepath.Join(t.TempDir(), "shallow")
	mustGit(t, filepath.Dir(shallow), "init", "--quiet", "-b", "main", shallow)
	mustGit(t, shallow, "remote", "add", "origin", origin)
	mustGit(t, shallow, "fetch", "--quiet", "--depth=1", "origin", "main")
	want := "docs/a b.md\nplatform/kyverno-policies/chart/values.yaml\n"
	if got, code := runSinceT(t, "-repo", shallow, "-base", base, "-depth", "1"); code != 0 || got != want {
		t.Fatalf("since-candidate -depth 1 = %q exit %d, want %q exit 0", got, code, want)
	}
}

func TestSinceCandidateWithoutCandidatePrintsNothing(t *testing.T) {
	setGitEnv(t)
	_, work := scratchRemote(t)
	writeFile(t, work, "docs/a.md", "a\n")
	base := commitAll(t, work, "only main")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	if got, code := runSinceT(t, "-repo", work, "-base", base); code != 0 || got != "" {
		t.Fatalf("since-candidate without a candidate = %q exit %d, want nothing and exit 0", got, code)
	}
}

func TestSinceCandidateArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"-base", "x", "extra"}, {"-base", "x", "-depth", "-1"}, {"-nope"}} {
		if _, code := runSinceT(t, args...); code != 2 {
			t.Errorf("since-candidate %q: exit %d, want 2", args, code)
		}
	}
	var out, errb bytes.Buffer
	if code := run(nil, &out, &errb); code != 2 {
		t.Errorf("no subcommand: exit %d, want 2", code)
	}
	if code := run([]string{"nope"}, &out, &errb); code != 2 {
		t.Errorf("an unknown subcommand: exit %d, want 2", code)
	}
}

// C1, the pack's selection: a chart that changed on main after the newest candidate and that
// the pull request does not touch is taken from the tree once since-candidate's paths join the
// changed list (as conformance-local.yaml joins them); with the pull request's paths alone it
// is taken as published.
func TestSinceCandidatePackTakesMainChartFromTree(t *testing.T) {
	needTools(t, "bash", "kubectl", "yq")
	setGitEnv(t)
	_, work, base := sinceFixture(t)
	since, code := runSinceT(t, "-repo", work, "-base", base)
	if code != 0 || !strings.Contains(since, "platform/kyverno-policies/chart/values.yaml") {
		t.Fatalf("since-candidate = %q exit %d", since, code)
	}
	pr := "docs/README.md\n"
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	writeFile(t, dir, "kubeconfig", "")
	pack := func(changed string) string {
		t.Helper()
		file := filepath.Join(dir, "changed-paths.txt")
		if err := os.WriteFile(file, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := command(repoRoot(t), "bash", filepath.Join(repoRoot(t), "scripts", "local-pack.sh"), "charts", "--changed", file)
		cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local-pack.sh charts --changed: %v\n%s", err, out)
		}
		return string(out)
	}
	tree := regexp.MustCompile(`(?m)^.*TREE \./platform/kyverno-policies/chart at the commit under test.*$`)
	published := regexp.MustCompile(`(?m)^.*bp-kyverno-policies.*published oci://.*$`)

	alone := pack(pr)
	if tree.MatchString(alone) || !published.MatchString(alone) {
		t.Fatalf("with the pull request's paths alone the chart must be taken as published:\n%s", alone)
	}
	joined := pack(pr + since)
	if line := tree.FindString(joined); !strings.Contains(line, "platform/kyverno-policies/chart/values.yaml") {
		t.Fatalf("with since-candidate's paths the chart must be taken from the tree:\n%s", joined)
	}
}
