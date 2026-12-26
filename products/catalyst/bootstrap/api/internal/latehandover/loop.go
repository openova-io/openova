// Package latehandover brings an install to its hand-over that converged after
// its Phase-1 watch had ended: it asks the cluster again until the record can
// hand over, and counts what the cluster shows (docs/adr/0047).
package latehandover

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// LoopName is the name of the standing loop in lifecycle.Loops.
const LoopName = "converged-late"

// DefaultInterval is the pause between two looks at the cluster.
const DefaultInterval = 5 * time.Minute

// passesNeeded is the number of looks in a row that have to find the cluster
// converged. A release is briefly Ready between two upgrades; one look alone
// would take that moment for the end of the install.
const passesNeeded = 2

// minReady is the absolute floor of Ready HelmReleases: just under the size of
// the bootstrap kit, far above a cluster whose kit was only partly written.
const minReady = 45

const (
	clustersBudget = 2 * time.Minute
	clustersPause  = 5 * time.Second
)

// Loop is the level-triggered look at one record's cluster.
type Loop struct {
	Loops    *lifecycle.Loops
	Log      *slog.Logger
	ID       string
	Interval time.Duration // zero = DefaultInterval

	// Candidate reads the parent's own state alone: the record is still held,
	// nobody asked to wipe it, and its hand-over is outstanding.
	Candidate func() bool
	// Pass reads the hand-over state (the parent's loops end with it).
	Pass func(loop string) lifecycle.Pass
	// Short asks the cluster once and says what is missing; "" = converged.
	Short func() string
	// HandOver runs after passesNeeded looks in a row without anything missing.
	HandOver func()
}

// Run blocks until the record is no candidate any more: handed over, watched
// again, deleted, or asked to be wiped. A second Run for the same record
// returns at once.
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
	converged, said := 0, ""
	for l.Candidate() {
		switch l.Pass(LoopName) {
		case lifecycle.PassEnd:
			return
		case lifecycle.PassSkip:
			converged = 0
		default:
			short := l.Short()
			if short != "" {
				converged = 0
			} else if converged++; converged >= passesNeeded {
				converged = 0
				l.HandOver()
			}
			// A standing look says what changed, not every five minutes the same.
			if short != said {
				said = short
				l.Log.Info("converged-late: looked at the cluster", "id", l.ID, "converged", short == "", "missing", short)
			}
		}
		if l.Candidate() {
			_ = lifecycle.Wait(context.Background(), interval, wake)
		}
	}
}

// Missing applies the bar to one census: every release that is not suspended is
// Ready, and there are enough of them. "" = nothing is missing.
func Missing(ready, total int) string {
	if ready < minReady || ready < total {
		return fmt.Sprintf("%d of %d releases are Ready; every one has to be, and at least %d", ready, total, minReady)
	}
	return ""
}

// AwaitClusters waits, at most two minutes, until the cache lists every region
// of the record again after its quarantine was lifted.
func AwaitClusters(clusters func() []string, id string, regions int) {
	ctx, cancel := context.WithTimeout(context.Background(), clustersBudget)
	defer cancel()
	for len(lifecycle.NetworkRegistryClusters(clusters(), id)) < max(1, regions) {
		if lifecycle.Wait(ctx, clustersPause, nil) != nil {
			return
		}
	}
}
