package main

import (
	"io/fs"
	"os"
	"strings"
	"testing"
)

// T3: a guard that runs nowhere guards nothing. The check of release-owned lines (P4) runs where
// pushes to main are checked today: the runners' push mode runs what push-run.txt lists, and on
// GitHub the job is gated on the push only, never on a variable nobody sets.
func TestOwnedLinesCheckRunsOnThePushToMain(t *testing.T) {
	root := os.DirFS(repoRoot(t))
	list, err := fs.ReadFile(root, "scripts/ci-runner/push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, l := range strings.Split(string(list), "\n") {
		listed = listed || strings.TrimSpace(l) == "check-release-owned-lines.yaml"
	}
	if !listed {
		t.Error("scripts/ci-runner/push-run.txt does not list check-release-owned-lines.yaml: the runners' push mode never runs P4")
	}
	wf, err := fs.ReadFile(root, ".github/workflows/check-release-owned-lines.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(wf)
	if !strings.Contains(text, "branches: [main]") || !strings.Contains(text, "release-cut push-check") {
		t.Error("check-release-owned-lines.yaml does not run release-cut push-check on a push to main")
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "if:") && strings.Contains(l, "vars.") {
			t.Errorf("the job is gated on a repository variable (%s): unset, it never runs", strings.TrimSpace(l))
		}
	}
}

// The cut's commits carry releaseWriter whatever the checkout's config says; the push access the
// workflows give the release writer configures the same name and e-mail for its other commits.
func TestReleaseWriterIsTheIdentityTheReleaseChainConfigures(t *testing.T) {
	text, err := fs.ReadFile(os.DirFS(repoRoot(t)), "scripts/ci/use-release-writer.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`git config user.name "` + releaseWriter.name + `"`,
		`git config user.email "` + releaseWriter.email + `"`,
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("scripts/ci/use-release-writer.sh lacks %s: the cut's commits and the release writer's other commits would differ", want)
		}
	}
}
