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

// TestEnd_EndsTheRunAndWaitsForItsReturn: End ends the context of the runs of
// one id, returns after their return, and leaves another id's run alone.
func TestEnd_EndsTheRunAndWaitsForItsReturn(t *testing.T) {
	var g Group
	returned := false
	other := make(chan struct{})
	g.Run("a", func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // the run's last writes
		returned = true
	})
	g.Run("b", func(ctx context.Context) {
		<-other
		if ctx.Err() != nil {
			t.Error("the run of b ended with a's")
		}
	})
	if !g.End("a") || !returned {
		t.Fatalf("End returned before the run did (returned %v)", returned)
	}
	if g.End("a") || g.End("unknown") {
		t.Error("End reported a run where none is")
	}
	close(other)
	g.Wait(context.Background())
}

// TestRun_AfterEndHasEnded: a run started after the End of its id finds its
// context ended.
func TestRun_AfterEndHasEnded(t *testing.T) {
	var g Group
	g.End("a")
	g.Run("a", func(ctx context.Context) {
		if ctx.Err() == nil {
			t.Error("a run started after End may go on")
		}
	})
	g.Wait(context.Background())
}

// TestLeave_TakesTheRunOutOfEndsReach: End neither waits for a run that left
// nor ends it; after an End, Leave refuses and the run is still waited for.
func TestLeave_TakesTheRunOutOfEndsReach(t *testing.T) {
	var g Group
	left, release := make(chan struct{}), make(chan struct{})
	g.Run("a", func(ctx context.Context) {
		if !g.Leave("a") {
			t.Error("Leave refused before any End")
		}
		close(left)
		<-release
		if ctx.Err() != nil {
			t.Error("End ended a run that had left")
		}
	})
	<-left
	if g.End("a") {
		t.Error("End reported the run that left")
	}
	close(release)

	returned := false
	g.Run("b", func(ctx context.Context) {
		<-ctx.Done()
		if g.Leave("b") {
			t.Error("Leave let the run go on after End")
		}
		returned = true
	})
	if !g.End("b") || !returned {
		t.Error("End did not wait for the run whose Leave was refused")
	}
	g.Wait(context.Background())
}
