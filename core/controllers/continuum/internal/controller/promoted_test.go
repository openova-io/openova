package controller

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The survivor's Continuum moves a group off the lost region only once the
// writer was promoted away from it (ADR-0027 R5); autoPromoteOnRegionLoss
// stays false on the Continuum.
func TestRegionLoss_MovesOnlyAfterTheWriterIsPromotedAway(t *testing.T) {
	for _, tc := range []struct {
		name     string
		promoted string
		moved    bool
	}{
		{"no promotion", "", false},
		{"promoted from another region", "hw-me-east-215-c-rtz-prod", false},
		{"promoted from the lost region", regionA, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionA)
			store.files[regionfile.AppPath(regionB, "wp")] = regionFile(t, regionB, regionA, regionA)
			s := &sim{store: store, dbs: map[string]*liveDB{regionA: {primary: true}, regionB: {}}, down: map[string]bool{regionA: true}}
			clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			promoted := tc.promoted
			cb := &Controller{Dyn: newDyn(), Store: store, Local: simLocal{s, regionB}, Peers: simPeers{s}, Region: regionB,
				Now: func() time.Time { return clock }, PromotedFrom: func() string { return promoted }}
			ctx := context.Background()
			for i := 0; i < 80; i++ {
				if err := cb.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				s.step(t)
				clock = clock.Add(10 * time.Second)
			}
			if got := s.fields(regionB).Primary == regionB; got != tc.moved {
				t.Fatalf("B's file names B primary = %v, want %v (B's file primary %q)", got, tc.moved, s.fields(regionB).Primary)
			}
			if s.dbs[regionB].primary != tc.moved {
				t.Fatalf("B runs the primary = %v, want %v", s.dbs[regionB].primary, tc.moved)
			}
			if tc.moved && s.fields(regionA).Primary != regionB {
				t.Fatalf("A's file must name B before B is promoted, got %q", s.fields(regionA).Primary)
			}
		})
	}
}
