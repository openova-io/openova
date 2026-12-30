package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// A move that waits, and one that has failed, renews its lease again and
// again. None of these commits is on the branch the Flux sources follow: there
// the move makes the commits of its region files and no other, so the
// Kustomizations of the repository are not held back by revisions that carry
// nothing for them.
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
		if len(followed) != 1 || followed[0] != regionfile.AppPath(regionA, "wp") {
			t.Fatalf("round %d: %d commits on the branch Flux follows, want the one of the region file: %.6q", i, len(followed), followed)
		}
		if renewals < last+10 {
			t.Fatalf("round %d: %d lease commits, %d before: the lease was not renewed and the test proves nothing", i, renewals, last)
		}
		last = renewals
	}
}

// The lease of a transition that an earlier version began lies on main. It is
// respected and resumed, and from then on it is written on the lease branch
// only.
func TestLeaseOnMain_IsResumedOnTheLeaseBranch(t *testing.T) {
	w := fake.New()
	defer w.Close()
	main := gitwrite.Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}
	path := regionfile.LeasePath("acme--dr-wp")
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rec := &transition.Record{ID: "move-1", From: regionA, To: regionB, StartedAt: clock.Format(time.RFC3339), Outcome: transition.OutcomeTransitioning}
	old, err := transition.LeaseFile{Group: "acme--dr-wp", Holder: regionA, RenewedAt: clock.Format(time.RFC3339), TTLSeconds: 60, Transition: rec}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	w.Put(main, path, old)
	w.Put(main, regionfile.AppPath(regionA, "wp"), regionFile(t, regionA, regionA, regionB))
	w.Put(main, regionfile.AppPath(regionB, "wp"), regionFile(t, regionB, regionA, regionB))

	mirror := newFakeStore() // what the simulated regions have applied: nothing new
	mirror.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionB)
	mirror.files[regionfile.AppPath(regionB, "wp")] = regionFile(t, regionB, regionA, regionB)
	s := &sim{store: mirror, dbs: map[string]*liveDB{regionA: {primary: true}, regionB: {}}, down: map[string]bool{}}
	tick := func(region string) {
		t.Helper()
		c := &Controller{Dyn: newDyn(), Store: GiteaStore{Writer: w}, Local: simLocal{s, region}, Peers: simPeers{s}, Region: region, Now: func() time.Time { return clock }}
		if err := c.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	// Region B respects the live holder it reads on main.
	tick(regionB)
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("region B committed %d times while region A holds the lease on main", n)
	}
	// The holder goes on: at the latest its second tick writes.
	for i := 0; i < 3; i++ {
		clock = clock.Add(10 * time.Second)
		tick(regionA)
	}
	data, _, err := w.Read(context.Background(), gitwrite.OrgRendered(), gitwrite.Repo{Owner: "acme", Name: "catalyst-tenant", Branch: regionfile.LeaseBranch}, path)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := transition.ParseLease(data)
	if err != nil || lease.Holder != regionA || lease.Transition == nil || lease.Transition.ID != "move-1" || lease.RenewedAt == clock.Add(-30*time.Second).Format(time.RFC3339) {
		t.Fatalf("lease on the lease branch = %+v (%v), want move-1 resumed and renewed by region A", lease, err)
	}
	onLeases := 0
	for _, c := range w.Commits() {
		for _, p := range c.Paths {
			if p != path {
				continue
			}
			if c.Repo.Branch != regionfile.LeaseBranch {
				t.Errorf("lease committed on %s", c.Repo.Branch)
			}
			onLeases++
		}
	}
	if onLeases == 0 {
		t.Error("no lease commit was made: the test proves nothing")
	}
}
