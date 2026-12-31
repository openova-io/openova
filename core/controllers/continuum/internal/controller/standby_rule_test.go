package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// gitIn is the writer Git server: it lies in one region and is lost with it.
type gitIn struct {
	*fakeStore
	s      *sim
	region string
}

func (g gitIn) Read(ctx context.Context, r Repo, p string) ([]byte, string, bool, error) {
	if g.s.down[g.region] {
		return nil, "", false, fmt.Errorf("git in %s: timeout", g.region)
	}
	return g.fakeStore.Read(ctx, r, p)
}

func (g gitIn) Write(ctx context.Context, r Repo, p string, d []byte, sha, m string) error {
	if g.s.down[g.region] {
		return fmt.Errorf("git in %s: timeout", g.region)
	}
	return g.fakeStore.Write(ctx, r, p, d, sha, m)
}

func pairOf(t *testing.T, writer, desired string) *sim {
	t.Helper()
	store := newFakeStore()
	for _, r := range []string{regionA, regionB} {
		store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, writer, desired)
	}
	return &sim{store: store, declares: true, dbs: map[string]*liveDB{regionA: {primary: writer == regionA}, regionB: {primary: writer == regionB}}, down: map[string]bool{}}
}

func conditionIn(t *testing.T, c *Controller, typ string) map[string]interface{} {
	t.Helper()
	cr, err := c.Dyn.Resource(ContinuumGVR).Namespace("acme").Get(context.Background(), "dr-wp", metav1GetOptions())
	if err != nil {
		t.Fatal(err)
	}
	conds, _, _ := unstructured.NestedSlice(cr.Object, "status", "conditions")
	for _, x := range conds {
		if m := x.(map[string]interface{}); m["type"] == typ {
			return m
		}
	}
	return nil
}

func says(cond map[string]interface{}, part string) bool {
	msg, _ := cond["message"].(string)
	return cond != nil && cond["status"] == "True" && strings.Contains(msg, part)
}

// After a planned move the writer is in B, and Git, the only place the release
// can be written to, is in A. A is lost with it: writes in B must never have
// been made to wait for A, and the resource says so in the meantime.
func TestStandbyRule_TheGitRegionIsLostWhileTheWriterIsInTheOther(t *testing.T) {
	for _, tc := range []struct {
		name, git string
		pinned    bool
	}{
		{"Git beside the writer", regionB, true},
		{"Git in the region that is lost", regionA, false},
		{"Git in a region nobody named", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, regionB, regionB)
			clock := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
			lost := tc.git
			if lost == "" {
				lost = regionA
			}
			c := &Controller{Dyn: newDyn(), Store: gitIn{s.store, s, lost}, Local: simLocal{s, regionB}, Peers: simPeers{s},
				Region: regionB, GitRegion: tc.git, Now: func() time.Time { return clock }}
			var ever bool
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					_ = c.Reconcile(context.Background()) // fails while Git is away
					s.step(t)
					ever = ever || s.fields(regionB).PeerStandby
				}
			}
			s.stream = &transition.StandbyStream{Peer: "db-a", Streams: transition.True}
			run(5 * time.Minute)
			if ever != tc.pinned {
				t.Fatalf("writes in B were made to wait for A = %t, want %t", ever, tc.pinned)
			}
			if got := conditionIn(t, c, "RegionLossUnprotected"); says(got, "not yet protected") == tc.pinned {
				t.Fatalf("condition before the loss: %v", got)
			}
			s.down[regionA] = true
			s.stream = &transition.StandbyStream{Peer: "db-a", Streams: transition.False}
			run(24 * time.Hour)
			if s.fields(regionB).PeerStandby {
				t.Fatal("writes in B still wait for the lost region after 24 hours")
			}
			// Also a tick that cannot read Git leaves the sentence standing.
			if got := conditionIn(t, c, "RegionLossUnprotected"); !says(got, "not yet protected") {
				t.Fatalf("condition after the loss: %v", got)
			}
		})
	}
}

// A pair whose chart does not declare the rule (two instances, or a chart from
// before it) is not judged by its streams: its planned moves run as before, there and
// back, and none of the conditions of the rule ever shows.
func TestStandbyRule_APairOfAnotherChartMovesAsBefore(t *testing.T) {
	s := pairOf(t, regionA, regionB)
	s.declares = false
	s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.Unknown, Detail: "connection refused"}
	clock := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	var cs []*Controller
	for _, r := range []string{regionA, regionB} {
		cs = append(cs, &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, r}, Peers: simPeers{s}, Region: r, GitRegion: regionA, Now: func() time.Time { return clock }})
	}
	move := func(to, from string) {
		t.Helper()
		for i := 0; i < 60; i++ {
			for _, c := range cs {
				if err := c.Reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
				for _, typ := range []string{"RegionLossUnprotected", "StandbyWaiting", "PromotedWhileBehind"} {
					if got := conditionIn(t, c, typ); got != nil {
						t.Fatalf("a chart that does not declare the rule got %v", got)
					}
				}
			}
			s.step(t)
			if s.fields(regionA).PeerStandby || s.fields(regionB).PeerStandby {
				t.Fatal("a chart that does not know the mark got it")
			}
			clock = clock.Add(10 * time.Second)
		}
		if !s.dbs[to].primary || s.dbs[from].primary {
			t.Fatalf("the writer did not move to %s: %+v %+v", to, s.dbs[regionA], s.dbs[regionB])
		}
	}
	move(regionB, regionA)
	for _, r := range []string{regionA, regionB} {
		s.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, regionB, regionA)
	}
	move(regionA, regionB)
	for path, data := range s.store.files {
		if strings.Contains(string(data), "gaps:") || strings.Contains(string(data), "peerStandby") {
			t.Fatalf("%s carries a field of the rule:\n%s", path, data)
		}
	}
}

// eventsOf are the events c recorded with reason.
func eventsOf(c *Controller, reason string) (out []string) {
	for {
		select {
		case e := <-c.Events.(*record.FakeRecorder).Events:
			if strings.Contains(e, " "+reason+" ") {
				out = append(out, e)
			}
		default:
			return out
		}
	}
}

// Writes in A were released from a peer that had stopped following, then A was
// lost and B promoted. That B may lack confirmed writes stays readable: in the
// condition, in one event, after a restart of the controller and after every
// later tick.
func TestStandbyRule_APromotionOfAPeerThatWasBehindStaysOnTheRecord(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	promoted := ""
	mk := func(region string) *Controller {
		return &Controller{Dyn: newDyn(), Events: record.NewFakeRecorder(100), Store: s.store, Local: simLocal{s, region}, Peers: simPeers{s}, Region: region, GitRegion: regionA,
			Now: func() time.Time { return clock }, PromotedFrom: func() string { return promoted }, GitWriterMoves: true}
	}
	run := func(c *Controller, d time.Duration) {
		t.Helper()
		for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			s.step(t)
		}
	}
	ca, cb := mk(regionA), mk(regionB)
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	run(ca, 5*time.Minute)
	if !s.fields(regionA).PeerStandby {
		t.Fatal("writes do not wait for a peer that follows")
	}
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
	run(ca, DefaultRegionLoss+time.Minute)
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True, LagBytes: 1 << 30}
	run(ca, 2*time.Minute) // it is back and has not caught up
	if s.fields(regionA).PeerStandby || !says(conditionIn(t, ca, "RegionLossUnprotected"), "not yet protected") {
		t.Fatalf("not released: %v", conditionIn(t, ca, "RegionLossUnprotected"))
	}
	if got := conditionIn(t, ca, "PromotedWhileBehind"); got != nil {
		t.Fatalf("nothing was promoted: %v", got)
	}

	s.down[regionA], promoted = true, regionA
	run(cb, 20*time.Minute)
	if !s.dbs[regionB].primary {
		t.Fatal("a peer that is behind is still promoted when the region is lost")
	}
	const position = "1073741824 bytes behind " + regionA
	for name, c := range map[string]*Controller{"the promoting controller": cb, "a restarted controller": mk(regionB)} {
		run(c, 30*time.Second)
		got := conditionIn(t, c, "PromotedWhileBehind")
		if !says(got, position) || !says(got, "region "+regionB+" became the writer") || !says(got, "since 2026-12-01T10:1") || got["reason"] != "WritesDidNotWaitForPeer" {
			t.Fatalf("%s: %v", name, got)
		}
	}
	if evs := eventsOf(cb, "PromotedWhileBehind"); len(evs) != 1 || !strings.Contains(evs[0], position) {
		t.Fatalf("events: %v", evs)
	}

	// A comes back, follows, and the writer moves back to it as the placement
	// says: that planned move adds nothing, and the record stays.
	s.down[regionA], promoted = false, ""
	s.stream = &transition.StandbyStream{Peer: "db-a", Streams: transition.True}
	run(cb, 10*time.Minute)
	got := conditionIn(t, cb, "PromotedWhileBehind")
	if s.fields(regionA).Primary != regionA || !says(got, position) || strings.Contains(fmt.Sprint(got["message"]), "; acme/wp") {
		t.Fatalf("after the return: %+v %v", s.fields(regionA), got)
	}
}
