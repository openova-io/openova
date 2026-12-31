package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

type endedStore chan time.Time

func (s endedStore) DeleteEndedRecords(_ context.Context, now time.Time) ([]store.EndedRecords, error) {
	s <- now
	return []store.EndedRecords{{ErasureID: "e", What: "payments", Count: 1}}, errors.New("one erasure failed")
}

// TestEndedRecords_RunsAtTheStartAndAgain: the first run waits for no tick, a
// failure does not end the loop, and the loop ends with its context.
func TestEndedRecords_RunsAtTheStartAndAgain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st, done := make(endedStore), make(chan struct{})
	go func() { endedRecords(ctx, st, time.Millisecond); close(done) }()
	for range 3 {
		if now := <-st; time.Since(now) > time.Minute {
			t.Errorf("a run for %s, want today", now)
		}
	}
	cancel()
	for {
		select {
		case <-st:
		case <-done:
			return
		}
	}
}
