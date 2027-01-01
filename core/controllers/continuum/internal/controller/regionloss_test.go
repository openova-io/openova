package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// uncoveredSeries reads what the collector would scrape for acme/dr-wp
// (-1 = no series).
func uncoveredSeries(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "continuum_region_loss_uncovered" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["database_namespace"] == "acme" && strings.Contains(labels["database"], "wp") {
				return m.GetGauge().GetValue()
			}
		}
	}
	return -1
}

// The copy of a database stops and runs again: the resource says at every
// moment whether the loss of the region is covered, since when it is not and
// why, and the series the alert reads follows it.
func TestRegionLossCovered_TheCopyStopsAndRunsAgain(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mk := func(region string) *Controller {
		return &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, region}, Peers: simPeers{s}, Region: region, GitRegion: regionA, Now: func() time.Time { return clock }}
	}
	c := mk(regionA)
	run := func(d time.Duration) {
		for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
			_ = c.Reconcile(context.Background())
			s.step(t)
		}
	}
	want := func(when, status, reason, part string, series float64) map[string]interface{} {
		t.Helper()
		got := conditionIn(t, c, "RegionLossCovered")
		msg, _ := got["message"].(string)
		if got == nil || got["status"] != status || got["reason"] != reason || !strings.Contains(msg, part) {
			t.Fatalf("%s: %v, want %s/%s that says %q", when, got, status, reason, part)
		}
		if v := uncoveredSeries(t); v != series {
			t.Fatalf("%s: series %v, want %v", when, v, series)
		}
		return got
	}

	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	run(5 * time.Minute)
	want("the copy follows", "True", "WritesWaitForPeer", "waits for the standby", 0)

	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
	run(DefaultRegionLoss + time.Minute)
	since := want("the copy is stopped", "False", "WritesDoNotWaitForPeer", "not yet protected", 1)["lastTransitionTime"]
	run(time.Hour)
	if got := want("an hour later", "False", "WritesDoNotWaitForPeer", "not yet protected", 1); got["lastTransitionTime"] != since {
		t.Fatalf("since when: %v, want %v", got["lastTransitionTime"], since)
	}

	// The writer's region alone has the series: one state is one alert.
	other := mk(regionB)
	if err := other.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(other.cover) != 0 {
		t.Fatalf("the region without the writer reports %v", other.cover)
	}

	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	run(5 * time.Minute)
	want("the copy runs again", "True", "WritesWaitForPeer", "waits for the standby", 0)

	// A tick that cannot read Git has not looked: it never repeats "covered".
	c.Store = gitIn{s.store, s, regionB}
	s.down[regionB] = true
	run(10 * time.Second)
	want("Git is away", "Unknown", "NotKnown", "not judged", -1)

	c.Store = s.store
	s.down[regionB] = false
	run(5 * time.Minute)
	want("Git is back", "True", "WritesWaitForPeer", "", 0)
	if err := c.Dyn.Resource(ContinuumGVR).Namespace("acme").Delete(context.Background(), "dr-wp", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	run(10 * time.Second)
	if v := uncoveredSeries(t); v != -1 {
		t.Fatalf("a removed database still has its series: %v", v)
	}
}

// Git takes no commit while the state of the copy changes. What the database
// answers has not changed with it: a covered database that is not covered any
// more says so at the next tick, not when Git takes commits again.
func TestRegionLossCovered_WhileGitTakesNoCommit(t *testing.T) {
	for _, tc := range []struct {
		name, part string
		gitFails   bool
		change     func(*sim)
	}{
		// The writer still waits for the peer: the release comes after minutes.
		{"the peer is ahead", "the peer region holds writes the local region lacks (5242880 bytes in " + regionB + ")", false, func(s *sim) {
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False, AheadBytes: 5 << 20}
		}},
		{"the peer is ahead and Git takes no commit", "the peer region holds writes the local region lacks (5242880 bytes in " + regionB + ")", true, func(s *sim) {
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False, AheadBytes: 5 << 20}
		}},
		{"the writer stops naming the peer and Git takes no commit", "does not name it yet", true, func(s *sim) { s.unpinned = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, regionA, regionA)
			clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			fail := false
			c := &Controller{Dyn: newDyn(), Store: leaseWriteFails{s.store, &fail}, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA, Now: func() time.Time { return clock }}
			refused := 0
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					if err := c.Reconcile(context.Background()); err != nil {
						refused++
					}
					s.step(t)
				}
			}
			s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
			run(5 * time.Minute)
			if got := conditionIn(t, c, "RegionLossCovered"); got == nil || got["status"] != "True" || uncoveredSeries(t) != 0 {
				t.Fatalf("before: %v, series %v, want True and 0", got, uncoveredSeries(t))
			}

			tc.change(s)
			fail = tc.gitFails
			want := func(when string) {
				t.Helper()
				got := conditionIn(t, c, "RegionLossCovered")
				if msg, _ := got["message"].(string); got["status"] != "False" || got["reason"] != "WritesDoNotWaitForPeer" || !strings.Contains(msg, tc.part) {
					t.Errorf("%s: %v, want False that says %q", when, got, tc.part)
				}
				if v := uncoveredSeries(t); v != 1 {
					t.Errorf("%s: series %v, want 1", when, v)
				}
			}
			run(20 * time.Second)
			if !s.fields(regionA).PeerStandby {
				t.Fatal("the writer was released already: the test proves nothing")
			}
			want("at once")
			if !tc.gitFails {
				return
			}
			run(24 * time.Hour)
			if !s.fields(regionA).PeerStandby || refused == 0 {
				t.Fatalf("a commit got through (%d refused): the test proves nothing", refused)
			}
			want("a day later")
			if err := c.Reconcile(context.Background()); err == nil {
				t.Error("the refused lease write is no error of the tick any more")
			}
			if msg, _ := conditionIn(t, c, "Ready")["message"].(string); !strings.Contains(msg, "write lease") {
				t.Errorf("Ready says %q, want the refused lease write", msg)
			}
		})
	}
}

// Nothing readable is not "covered".
func TestRegionLossCovered_WhatCannotBeReadIsNotKnown(t *testing.T) {
	for _, tc := range []struct {
		name, part string
		change     func(*sim)
	}{
		{"a chart that does not tell", "does not tell Continuum", func(s *sim) { s.declares = false }},
		{"a writer that says nothing of its standby", "does not say whether", func(s *sim) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, regionA, regionA)
			c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA}
			if tc.change(s); s.declares {
				path := regionfile.AppPath(regionA, "wp")
				objs, err := regionfile.Parse(s.store.files[path])
				if err != nil {
					t.Fatal(err)
				}
				if _, err = regionfile.SetTransitionFields(objs, regionfile.TransitionFields{Primary: regionA, PeerStandby: true}); err != nil {
					t.Fatal(err)
				}
				if s.store.files[path], err = regionfile.Marshal(objs); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := conditionIn(t, c, "RegionLossCovered")
			if msg, _ := got["message"].(string); got == nil || got["status"] != "Unknown" || !strings.Contains(msg, tc.part) {
				t.Fatalf("%v, want Unknown that says %q", got, tc.part)
			}
			if v := uncoveredSeries(t); v != -1 {
				t.Fatalf("series %v for a state nobody knows", v)
			}
		})
	}
}
