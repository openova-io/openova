package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

type endedRuns chan struct{}

func (r endedRuns) DeleteEndedRecords(context.Context) ([]store.EndedRecords, error) {
	r <- struct{}{}
	return []store.EndedRecords{{ErasureID: "e1", What: "paid orders", Count: 1}}, errors.New("one customer failed")
}

// The run does not wait a day after a start, and a failure does not end it.
func TestEndedRecords_RunsAtTheStartAndGoesOnAfterAFailure(t *testing.T) {
	runs := make(endedRuns)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	e := &EndedRecords{Store: runs, Interval: time.Millisecond}
	go func() {
		defer close(stopped)
		e.Run(ctx)
	}()
	for i := range 3 {
		select {
		case <-runs:
		case <-time.After(10 * time.Second):
			t.Fatalf("run %d did not come", i)
		}
	}
	cancel()
	for {
		select {
		case <-runs: // a run that had begun
		case <-stopped:
			// Every run failed and deleted one record.
			w := httptest.NewRecorder()
			e.Metrics(w, nil)
			n := e.failed.Load()
			for _, line := range []string{fmt.Sprintf(`billing_ended_records_runs_total{result="failed"} %d`, n),
				`billing_ended_records_runs_total{result="ok"} 0`, fmt.Sprintf("billing_ended_records_deleted_total %d", n)} {
				if n < 3 || !strings.Contains(w.Body.String(), line+"\n") {
					t.Errorf("after %d failed runs the metrics lack %q:\n%s", n, line, w.Body)
				}
			}
			return
		case <-time.After(10 * time.Second):
			t.Fatal("the loop does not end with its context")
		}
	}
}
