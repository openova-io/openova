package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The right goes back to both regions only after the writer was seen to wait for
// StandbyHold, not before RegionLoss has passed since it was taken, and never
// while something moves: the commit that used it may still be on its way.
func TestRights_GivenBackOnlyWhenTheWriterIsSeenToWait(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	m := transition.Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"a", "b"}}
	g := transition.Group{Members: []transition.Member{m}}
	p := transition.Policy{RegionLoss: DefaultRegionLoss}
	hold := WriterHold{Region: "a", Term: 1}
	view := func(at time.Time, follows bool) transition.View {
		s := &transition.StandbyStream{Peer: "db-b", Streams: transition.False, Pinned: true}
		if follows {
			s.Streams = transition.True
		}
		return transition.View{Now: at,
			Files: map[string]map[string]transition.FileView{m.Key(): {
				"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}},
				"b": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}}}},
			Regions: map[string]transition.RegionView{
				"a": {Reachable: true, Members: map[string]transition.MemberStatus{m.Key(): {Observed: true, DB: transition.DBStatus{Found: true, PeerRule: true, Primary: true, RunningPrimary: transition.True, Standby: s}}}},
				"b": {Reachable: true, Members: map[string]transition.MemberStatus{m.Key(): {Observed: true, DB: transition.DBStatus{Found: true, PeerRule: true, RunningPrimary: transition.False}}}}}}
	}
	// after is when, from the start, the right is with both again (0 = not within the hour).
	after := func(t *testing.T, taken time.Duration, broken error, res transition.Result, follows func(time.Duration) bool) time.Duration {
		w := newWitness(nil)
		w.held[m.Key()], w.err = Right{Regions: "a", Generation: 1, Since: start.Add(taken)}, broken
		w.now = func() time.Time { return start }
		c := &Controller{Region: "a", Rights: w, GitWriter: func() WriterHold { return hold }}
		for d := time.Duration(0); d <= time.Hour; d += 10 * time.Second {
			c.settle(context.Background(), hold, g, nil, view(start.Add(d), follows(d)), p, res)
			if w.held[m.Key()].Regions == "a+b" {
				return d
			}
		}
		return 0
	}
	always := func(time.Duration) bool { return true }
	for _, tc := range []struct {
		name    string
		taken   time.Duration
		broken  error
		res     transition.Result
		follows func(time.Duration) bool
		want    time.Duration
	}{
		{"taken long ago", -time.Hour, nil, transition.Result{}, always, transition.StandbyHold},
		{"taken now", 0, nil, transition.Result{}, always, DefaultRegionLoss},
		{"one reading that does not follow starts the minute again", -time.Hour, nil, transition.Result{},
			func(d time.Duration) bool { return d != 50*time.Second }, time.Minute + transition.StandbyHold},
		{"the standby never follows", -time.Hour, nil, transition.Result{}, func(time.Duration) bool { return false }, 0},
		{"a commit is on its way", -time.Hour, nil, transition.Result{Commit: &transition.Commit{Member: m.Key()}}, always, 0},
		{"the witness does not answer", -time.Hour, errors.New("no answer"), transition.Result{}, always, 0},
	} {
		if got := after(t, tc.taken, tc.broken, tc.res, tc.follows); got != tc.want {
			t.Errorf("%s: both again after %s, want %s", tc.name, got, tc.want)
		}
	}
}

// A group in which one database cannot have the right takes none, and says why.
func TestRights_TheWholeGroupOrNone(t *testing.T) {
	regions := []string{"a", "b"}
	pg := transition.Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	docs := transition.Member{Name: "dr-docs", Namespace: "acme", App: "docs", Stateful: true, Regions: regions}
	g := transition.Group{Members: []transition.Member{pg, docs}}
	w := newWitness(time.Now)
	w.held[pg.Key()] = Right{Regions: "a+b", Generation: 1}
	w.held[docs.Key()] = Right{Regions: "a", Generation: 1}
	c := &Controller{Region: "b", Rights: w}
	res := transition.Result{Record: &transition.Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true}}
	if why := c.takeRights(context.Background(), WriterHold{Region: "b", Term: 1}, g, nil, transition.View{}, res); why == "" {
		t.Error("the group moves although a may have writes that b does not have")
	}
	if got := w.held[pg.Key()].Regions; got != "a+b" {
		t.Errorf("the right of the first database is with %q now", got)
	}
	w.held[docs.Key()] = Right{Regions: "a+b", Generation: 1}
	if why := c.takeRights(context.Background(), WriterHold{Region: "b", Term: 1}, g, nil, transition.View{}, res); why != "" {
		t.Error(why)
	}
	if w.held[pg.Key()].Regions != "b" || w.held[docs.Key()].Regions != "b" {
		t.Errorf("after the move: %+v", w.held)
	}
}
