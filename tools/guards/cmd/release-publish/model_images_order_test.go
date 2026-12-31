package main

import (
	"slices"
	"strings"
	"testing"
)

// The runner takes the workflows of one push in the order of push-run.txt and stops at the first
// that fails. The warm-up copies every first-party image the kit names and fails on one that is
// not published. So the workflow that publishes the model images stands before every workflow a
// push starts with the warm-up as a job: behind it, the push that lists a new model image would
// stop before the image is published, and so would every later one. The check of release-owned
// lines stays in front of it.
func TestTheModelImagesArePublishedBeforeTheWarmUp(t *testing.T) {
	const (
		wf     = "mirror-model-images.yaml"
		judge  = "check-release-owned-lines.yaml"
		warmUp = "uses: ./.github/workflows/warmup-bastion-harbor.yaml"
	)
	var order []string
	for _, l := range strings.Split(runnerFile(t, "push-run.txt"), "\n") {
		if f := strings.Fields(l); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
			order = append(order, f[0]) // the rest of the line holds options, such as a time limit
		}
	}
	at := slices.Index(order, wf)
	if at < 0 {
		t.Fatalf("push-run.txt does not run %s: nothing publishes a new model image", wf)
	}
	if j := slices.Index(order, judge); j < 0 || j > at {
		t.Errorf("push-run.txt does not run %s before %s", judge, wf)
	}
	seen := 0
	for i, listed := range order {
		push, warms := false, false
		for _, l := range workflowFile(t, listed) {
			push = push || strings.HasPrefix(l, "  push:")
			warms = warms || strings.TrimSpace(l) == warmUp
		}
		if !push || !warms {
			continue // a workflow without a push trigger is started by hand only
		}
		seen++
		if i < at {
			t.Errorf("push-run.txt runs %s before %s: its warm-up stops the chain on a model image that is not published yet", listed, wf)
		}
	}
	if seen == 0 {
		t.Fatal("no workflow of push-run.txt with a push trigger runs the warm-up: this test reads the workflows wrongly")
	}
}
