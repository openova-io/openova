//go:build go1.25

//go:debug asynctimerchan=0

package endedsessions_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

// The record is down when a grant is changed: the sessions of the person are
// ended once it is back, also when the request that changed the grant is over.
func TestEndPersonUntilWrittenOutlastsAnOutage(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		store := endedsessionstest.NewMemory()
		record := endedsessions.New(store)
		old := session("jti:old", time.Now().Add(-time.Hour), "ada@example.com")
		ctx, cancel := context.WithCancel(context.Background())

		store.SetDown(true)
		record.EndPersonUntilWritten(ctx, log, "ada@example.com")
		cancel()
		time.Sleep(10 * time.Minute)
		want(t, "during the outage", record.Check(context.Background(), old), endedsessions.ErrUnavailable)

		store.SetDown(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		want(t, "after the outage", record.Check(context.Background(), old), endedsessions.ErrEnded)
	})
}

// It gives up when no session given before the change can be left: the bubble
// of synctest ends only when the retry has ended too.
func TestEndPersonUntilWrittenEndsWithTheLastSession(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		store := endedsessionstest.NewMemory()
		store.SetDown(true)
		endedsessions.New(store).EndPersonUntilWritten(context.Background(), log, "ada@example.com")
		time.Sleep(endedsessions.Lifetime + time.Minute)
		synctest.Wait()
		store.SetDown(false)
		time.Sleep(time.Hour)
		if n := store.Len(); n != 0 {
			t.Errorf("%d entries written after the last session ran out; want none", n)
		}
	})
}

// Without a record (the parent) and without a person there is nothing to do.
func TestEndPersonUntilWrittenWithoutARecordOrAPerson(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var none *endedsessions.Record
	none.EndPersonUntilWritten(context.Background(), log, "ada@example.com")
	synctest.Test(t, func(t *testing.T) {
		endedsessions.New(endedsessionstest.NewMemory()).EndPersonUntilWritten(context.Background(), log, " ")
	})
}
