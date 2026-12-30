package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// A move that waits, and one that has failed, renews its lease again and
// again. None of these commits is on the branch the Flux sources follow: there
// the move makes the commits of its region files, and before the group's first
// move the one that hands its lease over, so the Kustomizations of the
// repository are not held back by revisions that carry nothing for them.
func TestAWaitingMove_RenewsItsLeaseWithoutARevisionOfTheRegionFiles(t *testing.T) {
	store := newFakeStore()
	store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionB)
	store.files[regionfile.AppPath(regionB, "wp")] = regionFile(t, regionB, regionA, regionB)
	s := &sim{store: store, dbs: map[string]*liveDB{regionA: {primary: true}, regionB: {}}, down: map[string]bool{}}
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var ctl []*Controller
	for _, r := range []string{regionA, regionB} {
		ctl = append(ctl, &Controller{Dyn: newDyn(), Store: store, Local: simLocal{s, r}, Peers: simPeers{s}, Region: r, Now: func() time.Time { return clock }})
	}
	count := func() (followed []string, renewals int) {
		for _, c := range store.commits {
			key := strings.Fields(c)[0]
			if key == regionfile.LeaseBranch+":"+regionfile.LeasePath("acme--dr-wp") {
				renewals++
			} else {
				followed = append(followed, key)
			}
		}
		return followed, renewals
	}
	// The regions never apply the first commit (no s.step), so the move waits:
	// five minutes, then for hours, past every deadline of a phase.
	for i, last := 0, 0; i < 1500; i++ {
		for _, c := range ctl {
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		clock = clock.Add(10 * time.Second)
		if i != 30 && i != 1499 {
			continue
		}
		followed, renewals := count()
		if len(followed) != 2 || followed[0] != regionfile.LeasePath("acme--dr-wp") || followed[1] != regionfile.AppPath(regionA, "wp") {
			t.Fatalf("round %d: %d commits on the branch Flux follows, want the hand-over and the one of the region file: %.6q", i, len(followed), followed)
		}
		if renewals < last+10 {
			t.Fatalf("round %d: %d lease commits, %d before: the lease was not renewed and the test proves nothing", i, renewals, last)
		}
		last = renewals
	}
}
