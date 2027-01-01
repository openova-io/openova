package controller

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// balkyGit is a Git server that for a while takes no commit, or does not give
// one file.
type balkyGit struct {
	*fakeStore
	readOnly *bool
	hidden   *string
}

func (g balkyGit) Read(ctx context.Context, r Repo, p string) ([]byte, string, bool, error) {
	if p == *g.hidden {
		return nil, "", false, errors.New("timeout")
	}
	return g.fakeStore.Read(ctx, r, p)
}

func (g balkyGit) Write(ctx context.Context, r Repo, p string, d []byte, sha, m string) error {
	if *g.readOnly {
		return ErrConflict
	}
	return g.fakeStore.Write(ctx, r, p, d, sha, m)
}

// The time a copy was behind is counted from its true beginning when the
// members of the group change, there and back, also when the controller starts
// anew in between and when the first ticks after the change cannot write or
// cannot read what was recorded.
func TestCarry_TheGapKeepsItsBeginningWhenTheMembersChange(t *testing.T) {
	const alone, both = "acme--dr-wp", "acme--dr-shop_dr-wp"
	repo := Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}
	for _, hinder := range []string{"nothing", "no commit is taken", "the former lease cannot be read"} {
		t.Run(hinder, func(t *testing.T) {
			ctx := context.Background()
			s := pairOf(t, regionA, regionA)
			for _, r := range []string{regionA, regionB} {
				s.store.files[regionfile.AppPath(r, "shop")] = bytes.ReplaceAll(regionFile(t, r, regionA, regionA), []byte("dr-wp"), []byte("dr-shop"))
			}
			clock, readOnly, hidden := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), false, ""
			dyn := newDyn()
			mk := func() *Controller {
				return &Controller{Dyn: dyn, Store: balkyGit{s.store, &readOnly, &hidden}, Local: simLocal{s, regionA}, Peers: simPeers{s},
					Region: regionA, GitRegion: regionA, Now: func() time.Time { return clock }}
			}
			c := mk()
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					_ = c.Reconcile(ctx)
					s.step(t)
				}
			}
			gapOf := func(group string) (transition.StandbyGap, bool) {
				t.Helper()
				l, err := c.readLease(ctx, repo, regionfile.LeasePath(group))
				if err != nil {
					t.Fatal(err)
				}
				gap, open := l.Gaps["acme/wp"]
				return gap, open
			}
			// change puts the group from one set of members to the other.
			change := func(from string, do func() error) {
				t.Helper()
				if err := do(); err != nil {
					t.Fatal(err)
				}
				switch hinder {
				case "no commit is taken":
					readOnly = true
				case "the former lease cannot be read":
					hidden = regionfile.LeasePath(from)
				}
				run(3 * time.Minute)
				c = mk() // a restart
				run(time.Minute)
				readOnly, hidden = false, ""
				run(3 * time.Minute)
			}
			shops := dyn.Resource(ContinuumGVR).Namespace("acme")
			join := func() error {
				_, err := shops.Create(ctx, shopCR("acme"), metav1.CreateOptions{})
				return err
			}
			leave := func() error { return shops.Delete(ctx, "dr-shop", metav1.DeleteOptions{}) }

			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
			run(5 * time.Minute)
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
			run(DefaultRegionLoss + 2*time.Minute)
			first, open := gapOf(alone)
			if !open {
				t.Fatal("no gap after the release")
			}

			change(alone, join)
			if gap, open := gapOf(both); !open || gap.ReleasedAt != first.ReleasedAt {
				t.Errorf("a member more: the gap begins at %q (open %t), want %s", gap.ReleasedAt, open, first.ReleasedAt)
			}
			change(both, leave)
			if gap, open := gapOf(alone); !open || gap.ReleasedAt != first.ReleasedAt {
				t.Errorf("a member less: the gap begins at %q (open %t), want %s", gap.ReleasedAt, open, first.ReleasedAt)
			}

			// It is over in the larger group, and the file of the smaller one still
			// names it: it does not come back with that group.
			change(alone, join)
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
			run(5 * time.Minute)
			if gap, open := gapOf(both); open || !s.fields(regionA).PeerStandby {
				t.Fatalf("the gap did not end: %+v", gap)
			}
			if _, open := gapOf(alone); !open {
				t.Fatal("the file of the former group was changed")
			}
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True, LagBytes: 1 << 30}
			change(both, leave)
			if gap, open := gapOf(alone); open {
				t.Errorf("a gap that was over is open again: %+v", gap)
			}
		})
	}
}

// The count of a member goes through the hand-over of the lease to its branch:
// into the mark, and out of it while the branch holds nothing yet.
func TestCarry_TheCountGoesThroughTheHandOver(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	gap := transition.StandbyGap{Member: "acme/wp", Writer: regionA, Peer: regionB, ReleasedAt: "2026-11-30T00:00:00Z"}
	s.store.files[mainLease] = leaseBody(t, transition.LeaseFile{TTLSeconds: 60,
		Gaps: map[string]transition.StandbyGap{"acme/wp": gap}, Moves: map[string]int{"acme/wp": 3}})
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True} // the gap ends: a lease is due
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA,
		Now: func() time.Time { return clock }}
	for range 30 {
		if err := c.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.step(t)
		clock = clock.Add(10 * time.Second)
	}
	if written, err := transition.ParseLease(s.store.files[branchLease]); err != nil || written.Moves["acme/wp"] != 3 {
		t.Errorf("the lease on its branch: %+v (%v)", written, err)
	}
	mark, err := transition.ParseLease(s.store.files[mainLease])
	if err != nil || !mark.IsHandOverMark() || mark.Moves["acme/wp"] != 3 {
		t.Fatalf("the mark: %+v (%v)", mark, err)
	}
	delete(s.store.files, branchLease)
	l, err := c.readLease(context.Background(), Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}, mainLease)
	if err != nil || l.Moves["acme/wp"] != 3 || l.Gaps["acme/wp"].ReleasedAt != gap.ReleasedAt {
		t.Errorf("read out of the mark: %+v (%v)", l.LeaseFile, err)
	}
}

// A Continuum that for a while says nothing of its region files is in no group.
// Its status goes on naming the last one, where its records lie.
func TestCarry_AContinuumWithoutAGroupKeepsNamingTheLastOne(t *testing.T) {
	ctx := context.Background()
	s := pairOf(t, regionA, regionA)
	c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA,
		Now: func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }}
	crs := c.Dyn.Resource(ContinuumGVR).Namespace("acme")
	for _, app := range []string{"wp", ""} {
		cr, err := crs.Get(ctx, "dr-wp", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if app == "" {
			unstructured.RemoveNestedField(cr.Object, "spec", "transition")
			if _, err = crs.Update(ctx, cr, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		_ = c.Reconcile(ctx)
		if cr, err = crs.Get(ctx, "dr-wp", metav1.GetOptions{}); err != nil {
			t.Fatal(err)
		}
		outcome, _, _ := unstructured.NestedString(cr.Object, "status", "transition", "outcome")
		if got := statusGroup(member{cr: cr}); got != "acme--dr-wp" || (outcome == "NotGitDelivered") != (app == "") {
			t.Errorf("app %q: group %q, outcome %s", app, got, outcome)
		}
	}
}
