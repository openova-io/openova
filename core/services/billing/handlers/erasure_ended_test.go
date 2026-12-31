package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

type endedRuns chan time.Time

func (r endedRuns) DeleteEndedRecords(_ context.Context, now time.Time) ([]store.EndedRecords, error) {
	r <- now
	return []store.EndedRecords{{ErasureID: "e1", What: "paid orders", Count: 1}}, errors.New("one customer failed")
}

// The run does not wait a day after a start, and a failure does not end it.
func TestEndedRecords_RunsAtTheStartAndGoesOnAfterAFailure(t *testing.T) {
	runs := make(endedRuns)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		(&EndedRecords{Store: runs, Interval: time.Millisecond}).Run(ctx)
	}()
	for i := range 3 {
		select {
		case now := <-runs:
			if d := time.Since(now); d < 0 || d > time.Minute {
				t.Fatalf("run %d is for %v, want now", i, now)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("run %d did not come", i)
		}
	}
	cancel()
	for {
		select {
		case <-runs: // a run that had begun
		case <-stopped:
			return
		case <-time.After(10 * time.Second):
			t.Fatal("the loop does not end with its context")
		}
	}
}
