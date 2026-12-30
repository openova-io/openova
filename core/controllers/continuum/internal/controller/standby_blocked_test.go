package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// closedTo is a Git server that refuses every read of one owner's repository.
type closedTo struct {
	*fakeStore
	owner string
}

func (g closedTo) Read(ctx context.Context, r Repo, p string) ([]byte, string, bool, error) {
	if g.owner != "" && r.Owner == g.owner {
		return nil, "", false, errors.New("the repository answers 403")
	}
	return g.fakeStore.Read(ctx, r, p)
}

// shopCR is a stateless Application that names the shared database dr-wp of
// Organization acme in its dependsOn.
func shopCR(owner string) *unstructured.Unstructured {
	o := continuumCR(regionA)
	o.SetName("dr-shop")
	o.SetNamespace(owner)
	_ = unstructured.SetNestedField(o.Object, owner+"/shop", "spec", "applicationRef")
	_ = unstructured.SetNestedField(o.Object, "shop", "spec", "transition", "app")
	_ = unstructured.SetNestedField(o.Object, owner, "spec", "transition", "repo", "owner")
	_ = unstructured.SetNestedField(o.Object, false, "spec", "transition", "stateful")
	_ = unstructured.SetNestedStringSlice(o.Object, []string{"acme/dr-wp"}, "spec", "transition", "dependsOn")
	return o
}

// A group that cannot be planned at all (it spans repositories, its members
// depend on each other in a circle, a file of a neighbour is broken) holds
// every move, and still takes back the wait of a shared database whose peer
// region is lost. Else an Application of one Organization could keep the
// writes of a database it only uses waiting for ever.
func TestStandbyRule_ANeighbourCannotKeepTheDatabaseWaiting(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		closed      bool
		neighbour   func(t *testing.T, c *Controller, s *sim)
		why         string
	}{
		{"an Application of another repository depends on it", "beta", false, nil, "spans repositories"},
		{"and that repository cannot be read", "beta", true, nil, "spans repositories"},
		{"the members depend on each other in a circle", "acme", false, func(t *testing.T, c *Controller, _ *sim) {
			crs := c.Dyn.Resource(ContinuumGVR).Namespace("acme")
			wp, err := crs.Get(context.Background(), "dr-wp", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_ = unstructured.SetNestedStringSlice(wp.Object, []string{"dr-shop"}, "spec", "transition", "dependsOn")
			if _, err := crs.Update(context.Background(), wp, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "dependency cycle"},
		{"a region file of a neighbour is broken", "acme", false, func(_ *testing.T, _ *Controller, s *sim) {
			s.store.files[regionfile.AppPath(regionA, "shop")] = []byte("kind: [HelmRelease\n")
		}, "yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, regionA, regionA)
			git := closedTo{fakeStore: s.store}
			clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			c := &Controller{Dyn: newDyn(), Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA, Now: func() time.Time { return clock }}
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					c.Store = git
					_ = c.Reconcile(context.Background())
					s.step(t)
				}
			}
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
			run(5 * time.Minute)
			if !s.fields(regionA).PeerStandby {
				t.Fatal("the writer never waited for its standby")
			}

			if tc.closed {
				git.owner = tc.owner
			}
			if _, err := c.Dyn.Resource(ContinuumGVR).Namespace(tc.owner).Create(context.Background(), shopCR(tc.owner), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.neighbour != nil {
				tc.neighbour(t, c, s)
			}
			run(5 * time.Minute)
			if !s.fields(regionA).PeerStandby {
				t.Fatal("the wait was taken back while the standby follows")
			}

			s.down[regionB] = true
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
			run(4 * time.Minute)
			if got := conditionIn(t, c, "StandbyWaiting"); !says(got, "may be waiting") {
				t.Errorf("before the release StandbyWaiting = %v", got)
			}
			run(6 * time.Minute)
			if s.fields(regionA).PeerStandby {
				run(24 * time.Hour)
				t.Errorf("10 minutes after the loss of the peer region the writer still waits for it (after 24 more hours: %t)", s.fields(regionA).PeerStandby)
			}
			if got := conditionIn(t, c, "RegionLossUnprotected"); !says(got, "not yet protected") {
				t.Errorf("after the release RegionLossUnprotected = %v", got)
			}
			if got := conditionIn(t, c, "StandbyWaiting"); says(got, "") {
				t.Errorf("after the release StandbyWaiting = %v", got)
			}
			ready := conditionIn(t, c, "Ready")
			if msg, _ := ready["message"].(string); ready["status"] != "False" || !strings.Contains(msg, tc.why) {
				t.Errorf("Ready = %v does not say %q", ready, tc.why)
			}
			if !s.dbs[regionA].primary {
				t.Error("the database in A is no longer the writer")
			}
		})
	}
}

// fencedStore is the Git server behind the writer lease: it takes a commit only
// from the region that holds the lease.
type fencedStore struct {
	*fakeStore
	holds func() bool
}

func (g fencedStore) Write(ctx context.Context, r Repo, p string, d []byte, sha, m string) error {
	if !g.holds() {
		return ErrConflict
	}
	return g.fakeStore.Write(ctx, r, p, d, sha, m)
}

// The writer lease has a witness, the writer is in B and the Git region A is
// lost. Only where B is then promoted by itself may the writer have waited: a
// promotion that waits for a person comes when it comes.
func TestStandbyRule_AWitnessAloneDoesNotMoveTheCommits(t *testing.T) {
	for _, auto := range []bool{true, false} {
		t.Run(map[bool]string{true: "promotes by itself", false: "a person promotes"}[auto], func(t *testing.T) {
			s := pairOf(t, regionB, regionB)
			clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			mk := func(region string, holds func() bool) *Controller {
				return &Controller{Dyn: newDyn(), Store: fencedStore{s.store, holds}, Local: simLocal{s, region}, Peers: simPeers{s}, Region: region, GitRegion: regionA,
					PromotedFrom: func() string { return "" }, GitWriterMoves: auto, Now: func() time.Time { return clock }}
			}
			ca, cb := mk(regionA, func() bool { return true }), mk(regionB, func() bool { return auto && s.down[regionA] })
			ever := false
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					if !s.down[regionA] {
						_ = ca.Reconcile(context.Background())
					}
					_ = cb.Reconcile(context.Background())
					s.step(t)
					ever = ever || s.fields(regionB).PeerStandby
				}
			}
			s.stream = &transition.StandbyStream{Peer: "db-a", Streams: transition.True}
			run(5 * time.Minute)
			if ever != auto {
				t.Fatalf("writes in B were made to wait for A = %t, want %t", ever, auto)
			}
			s.down[regionA] = true
			s.stream = &transition.StandbyStream{Peer: "db-a", Streams: transition.False}
			run(30 * time.Minute)
			if s.fields(regionB).PeerStandby {
				t.Error("writes in B still wait for the lost region")
			}
			if got := conditionIn(t, cb, "RegionLossUnprotected"); !says(got, "not yet protected") {
				t.Errorf("RegionLossUnprotected = %v", got)
			}
		})
	}
}

// Each of the two conditions is told in one event when it appears: not again
// while it stands, and not before it is on the status.
func TestStandbyRule_AnEventWhenAConditionAppears(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dyn, refuse := newDyn(), true
	dyn.PrependReactor("patch", "continuums", func(clienttesting.Action) (bool, runtime.Object, error) {
		return refuse, nil, errors.New("the API server is away")
	})
	c := &Controller{Dyn: dyn, Events: record.NewFakeRecorder(1000), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA, Now: func() time.Time { return clock }}
	run := func(d time.Duration) {
		for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
			_ = c.Reconcile(context.Background())
			s.step(t)
		}
	}
	told := func(when, reason, part string) {
		t.Helper()
		evs := eventsOf(c, reason)
		if part == "" && len(evs) != 0 || part != "" && (len(evs) != 1 || !strings.Contains(evs[0], "Warning") || !strings.Contains(evs[0], part)) {
			t.Errorf("%s: events %s = %q, want one that says %q", when, reason, evs, part)
		}
	}
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
	run(time.Minute)
	told("the status cannot be written", "RegionLossUnprotected", "")
	refuse = false
	run(5 * time.Minute)
	told("the standby does not follow", "RegionLossUnprotected", "not yet protected")

	// The mark reaches Git and not the Cluster: the condition stands, no second event.
	s.unpinned = true
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	run(5 * time.Minute)
	if got := conditionIn(t, c, "RegionLossUnprotected"); !s.fields(regionA).PeerStandby || !says(got, "does not name it yet") {
		t.Errorf("mark %t, not applied: %v", s.fields(regionA).PeerStandby, got)
	}
	told("the mark is not applied", "RegionLossUnprotected", "")
	s.unpinned = false
	run(time.Minute)
	if got := conditionIn(t, c, "RegionLossUnprotected"); says(got, "") {
		t.Errorf("applied: %v", got)
	}

	s.down[regionB] = true
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
	run(4 * time.Minute)
	told("the peer region is lost", "StandbyWaiting", "may be waiting")
	run(6 * time.Minute)
	told("the wait was taken back", "RegionLossUnprotected", "not yet protected")
}

// A misspelt writerRegionID names no region of the Sovereign: the commit that
// ends a wait may then come from the lost one, so nothing waits.
func TestStandbyRule_AGitRegionTheSovereignDoesNotHave(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA + "-1", Regions: []string{regionA, regionB}, Now: func() time.Time { return clock }}
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	for i := 0; i < 60; i, clock = i+1, clock.Add(10*time.Second) {
		_ = c.Reconcile(context.Background())
		s.step(t)
	}
	if got := conditionIn(t, c, "RegionLossUnprotected"); s.fields(regionA).PeerStandby || !says(got, "is none of this Sovereign's") {
		t.Errorf("mark %t, condition %v", s.fields(regionA).PeerStandby, got)
	}
}
