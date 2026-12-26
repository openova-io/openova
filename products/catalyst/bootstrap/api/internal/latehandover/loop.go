// Package latehandover brings an install to its hand-over that converged after
// its Phase-1 watch had ended: it asks the cluster again until the record can
// become ready, and counts what the cluster shows.
package latehandover

import (
	"context"
	"log/slog"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// LoopName is the name of the standing loop in lifecycle.Loops.
const LoopName = "converged-late"

// DefaultInterval is the pause between two looks at the cluster.
const DefaultInterval = 5 * time.Minute

const (
	clustersBudget = 2 * time.Minute
	clustersPoll   = 5 * time.Second
)

// Loop is the level-triggered look at one record's cluster.
type Loop struct {
	Loops    *lifecycle.Loops
	Log      *slog.Logger
	ID       string
	Interval time.Duration // zero = DefaultInterval

	// Candidate reads the record alone: it ended failed on an outcome the
	// cluster can outgrow and has not handed over.
	Candidate func() bool
	// Pass reads the hand-over state (the parent's loops end with it).
	Pass func(loop string) lifecycle.Pass
	// Linked says whether the regions reach each other. The hand-over ends the
	// parent's link loop, so the link has to stand first.
	Linked func() bool
	// Rescue looks at the cluster once and hands over if it has converged.
	Rescue func()
}

// Run blocks until the record is no candidate any more: ready, handed over,
// watched again or wiped. A second Run for the same record returns at once.
func (l Loop) Run() {
	wake, started := l.Loops.Start(l.ID, LoopName)
	if !started {
		return
	}
	defer l.Loops.Stop(l.ID, LoopName)
	defer func() {
		if r := recover(); r != nil {
			l.Log.Error("converged-late: panic recovered", "id", l.ID, "panic", r)
		}
	}()
	interval := l.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	for l.Candidate() {
		switch l.Pass(LoopName) {
		case lifecycle.PassEnd:
			return
		case lifecycle.PassSkip:
		default:
			if l.Linked() {
				l.Rescue()
			} else {
				l.Log.Info("converged-late: the link between the regions has not landed; record stays failed", "id", l.ID)
			}
		}
		if l.Candidate() {
			_ = lifecycle.Wait(context.Background(), interval, wake)
		}
	}
}

// AwaitClusters waits, at most two minutes, until the cache lists every region
// of the record again after its quarantine was lifted.
func AwaitClusters(clusters func() []string, id string, regions int) {
	for end := time.Now().Add(clustersBudget); time.Now().Before(end); time.Sleep(clustersPoll) {
		if len(lifecycle.NetworkRegistryClusters(clusters(), id)) >= max(1, regions) {
			return
		}
	}
}
