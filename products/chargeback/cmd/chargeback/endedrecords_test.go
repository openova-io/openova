package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

type endedStore chan struct{}

func (s endedStore) DeleteEndedRecords(context.Context) ([]store.EndedRecords, error) {
	s <- struct{}{}
	return []store.EndedRecords{{ErasureID: "e", What: "payments", Count: 1}}, errors.New("one erasure failed")
}

func (endedStore) ErasuresWithoutEndDay(context.Context) (int64, error) { return 1, nil }

// TestEndedRecords_RunsAtTheStartAndAgain: the first run waits for no tick, a
// failure is counted and does not end the loop, and the loop ends with its context.
func TestEndedRecords_RunsAtTheStartAndAgain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st, done := make(endedStore), make(chan struct{})
	reg := metrics.New()
	go func() { endedRecords(ctx, st, reg, time.Millisecond); close(done) }()
	for range 3 {
		<-st
	}
	cancel()
	for {
		select {
		case <-st:
		case <-done:
			failed := reg.Get("chargeback_ended_records_runs_total", map[string]string{"result": "failed"})
			if deleted := reg.Get("chargeback_ended_records_deleted_total", nil); failed < 3 || deleted != failed {
				t.Errorf("%v failed runs and %v deleted records counted, want the same number, three or more", failed, deleted)
			}
			return
		}
	}
}
