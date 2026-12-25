package main

import (
	"strings"
	"testing"
)

// The CI runner publishes a listed OpenTofu provider package on a push to main and on a dispatch,
// and never on a pull request: the job publish of mirror-tofu-providers.yaml holds the condition
// on the event, push-run.txt runs the workflow and not-run.txt does not keep it out. A listed
// package that nothing publishes keeps the channel of a release where it was, and stops the copy
// of the release into a Sovereign's registry. (Here, beside runner_dispatch_test.go: tree-guards
// runs this package on every pull request, so a change of a list alone starts it.)
func TestTheRunnerPublishesProviderPackagesOnMainOnly(t *testing.T) {
	const wf = "mirror-tofu-providers.yaml"
	_, job, found := strings.Cut(strings.Join(workflowFile(t, wf), "\n"), "\n  publish:\n")
	head, _, steps := strings.Cut(job, "\n    steps:\n")
	if !found || !steps || !strings.Contains(job, "oras cp ") {
		t.Fatalf("%s has no job publish that pushes with oras cp", wf)
	}
	if !strings.Contains("\n"+head+"\n", "\n    if: github.event_name != 'pull_request'\n") {
		t.Errorf("the job publish of %s has no condition that keeps it from a pull request", wf)
	}
	names := func(list string) bool {
		for _, l := range strings.Split(runnerFile(t, list), "\n") {
			if f := strings.Fields(l); len(f) > 0 && f[0] == wf {
				return true
			}
		}
		return false
	}
	if !names("push-run.txt") {
		t.Errorf("push-run.txt does not run %s: a push to main and a dispatch publish nothing", wf)
	}
	if names("not-run.txt") {
		t.Errorf("not-run.txt keeps %s out of every mode", wf)
	}
}
