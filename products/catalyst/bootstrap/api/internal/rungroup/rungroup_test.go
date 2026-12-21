package rungroup

import (
	"context"
	"testing"
	"time"
)

// TestWait_JoinsTheRunsItTracks: Wait reports false while a tracked run is
// still running and its context has ended, and true once the run returned.
func TestWait_JoinsTheRunsItTracks(t *testing.T) {
	var g Group
	release := make(chan struct{})
	g.Go(func() { <-release })

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if g.Wait(ended) {
		t.Fatal("Wait reported the runs joined while one is still running")
	}

	close(release)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	if !g.Wait(ctx) {
		t.Fatal("Wait did not join a run that returned")
	}
}

// TestWait_NoRunReturnsAtOnce: a Group no run was started on joins at once.
func TestWait_NoRunReturnsAtOnce(t *testing.T) {
	var g Group
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	if !g.Wait(ctx) {
		t.Fatal("Wait on a Group with no run did not report every run returned")
	}
}
