package controller

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The loss drill runs with every tick, and its error does not end the loop.
func TestStart_RunsTheLossDrillAfterEachTick(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := &sim{store: newFakeStore(), dbs: map[string]*liveDB{regionA: {primary: true}, regionB: {}}, down: map[string]bool{}}
	n := 0
	c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionB}, Peers: simPeers{s}, Region: regionB,
		Tick: time.Millisecond, Drill: func(context.Context) error {
			if n++; n == 3 {
				cancel()
			}
			return errors.New("the Git server does not answer")
		}}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if n < 3 {
		t.Fatalf("the drill ran %d times, want one run per tick", n)
	}
}
