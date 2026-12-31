package transition

import (
	"strings"
	"testing"
	"time"
)

// gapRun drives Plan and NextGaps together as the controller does.
type gapRun struct {
	gaps       map[string]StandbyGap
	promotions []StandbyGap
	rec        *Record
	// lose: the so manieth commit from now on does not reach Git (0 = none).
	lose int
	// restarts: before so many ticks the controller starts anew. It holds what
	// the lease file holds, and its clocks begin again.
	restarts int
}

func (s *gapRun) restart(w *world) {
	b, err := LeaseFile{Group: "g", Transition: s.rec, Gaps: s.gaps, Promotions: s.promotions}.Marshal()
	if err != nil {
		w.t.Fatal(err)
	}
	l, err := ParseLease(b)
	if err != nil {
		w.t.Fatal(err)
	}
	s.rec, s.gaps, s.promotions = l.Transition, l.Gaps, l.Promotions
	for k := range w.clocks {
		w.clocks[k] = map[string]StandbyClock{}
	}
}

func (s *gapRun) ticks(w *world, g Group, p Policy, n int) {
	for i := 0; i < n; i++ {
		if s.restarts > 0 {
			s.restarts--
			s.restart(w)
		}
		v := w.view()
		res := Plan(g, s.rec, v, p)
		if res.Record != nil {
			s.rec = res.Record
		}
		s.gaps, s.promotions, _ = NextGaps(s.gaps, s.promotions, g, s.rec, v, res.Commit)
		if res.Commit != nil {
			if s.lose != 1 {
				w.lossMove = s.rec != nil && s.rec.LossMode
				w.commit(*res.Commit)
			}
			s.lose = max(s.lose-1, 0)
		}
		w.apply()
		w.now = w.now.Add(10 * time.Second)
	}
}

// The peer stops following, the writer is released and goes on alone, then its
// region is lost and the peer is promoted: the record says so, and says it still
// after the region is back, after the move back and after a second such time.
func TestGap_APromotionOutOfItStaysOnTheRecord(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	s.ticks(w, g, p, 6)
	if len(s.gaps) != 0 || len(s.promotions) != 0 {
		t.Fatalf("a gap while every write waits: %+v", s)
	}
	w.standby["a"] = behind
	s.ticks(w, g, p, 2)
	w.standby["a"] = notStreaming
	s.ticks(w, g, p, 20)
	gap, open := s.gaps[key]
	if !open || gap.Writer != "a" || gap.Peer != "b" || !strings.Contains(gap.Why, "has not followed the writer") {
		t.Fatalf("no gap after the release: %+v", s.gaps)
	}
	released := gap.ReleasedAt
	w.standby["a"] = behind
	s.ticks(w, g, p, 2)
	seen := s.gaps[key].SeenAt
	if s.gaps[key].BehindBytes != behind.LagBytes || seen == "" {
		t.Fatalf("the last position is not kept: %+v", s.gaps[key])
	}

	w.down["a"] = w.now
	s.ticks(w, g, p, 40)
	if len(s.promotions) != 1 {
		t.Fatalf("the promotion is not on the record: %+v", s)
	}
	pr := s.promotions[0]
	if pr.Writer != "a" || pr.PromotedIn != "b" || pr.ReleasedAt != released || pr.SeenAt != seen || pr.BehindBytes != behind.LagBytes {
		t.Fatalf("the record: %+v", pr)
	}
	msg := PromotedWhileBehind(s.promotions, key)
	for _, want := range []string{"region b became the writer", "had not waited for b since " + released, "bytes behind a", "may be missing"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q lacks %q", msg, want)
		}
	}
	if PromotedWhileBehind(s.promotions, "other/m") != "" {
		t.Error("said of another member")
	}

	delete(w.down, "a")
	delete(w.standby, "a")
	s.ticks(w, g, p, 80)
	if f := w.files[key]["a"].Fields; f.Primary != "a" || !f.PeerStandby {
		t.Fatalf("the move back: %+v", f)
	}
	if len(s.promotions) != 1 || s.promotions[0] != pr {
		t.Fatalf("the move back changed the record: %+v", s.promotions)
	}
	if len(s.gaps) != 0 {
		t.Fatalf("a gap stays open while every write waits: %+v", s.gaps)
	}
}

// A planned move hands over every write: it leaves no such record.
func TestGap_APlannedMoveIsNone(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b")
	p := policy
	p.GitWriterMoves, p.GitRegion = false, "a"
	s := &gapRun{}
	w.setDesired("b")
	s.ticks(w, g, p, 40)
	w.setDesired("a")
	s.ticks(w, g, p, 40)
	if len(w.commits) < 4 || len(s.promotions) != 0 {
		t.Fatalf("%d commits, %+v", len(w.commits), s.promotions)
	}
}

// Positions are kept in memory and written every gapWriteEvery.
func TestGap_PositionsAreWrittenSparingly(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration, behind int64) map[string]StandbyGap {
		return map[string]StandbyGap{"m": {Writer: "a", ReleasedAt: ts(t0), SeenAt: ts(t0.Add(d)), BehindBytes: behind}}
	}
	none := map[string]StandbyGap{"m": {Writer: "a", ReleasedAt: ts(t0)}}
	for name, c := range map[string]struct {
		stored, next map[string]StandbyGap
		now          time.Duration
		want         bool
	}{
		"nothing known":            {none, none, 0, false},
		"the first position":       {none, at(0, 5), 0, true},
		"another one a minute on":  {at(0, 5), at(time.Minute, 6), time.Minute, false},
		"another one an hour on":   {at(0, 5), at(time.Hour, 6), time.Hour, false},
		"another one 6 hours on":   {at(0, 5), at(6*time.Hour, 6), 6 * time.Hour, true},
		"the same one 6 hours on":  {at(0, 5), at(6*time.Hour, 5), 6 * time.Hour, false},
		"no reading since, a year": {at(0, 5), at(0, 5), 8760 * time.Hour, false},
	} {
		if got := GapsDue(c.stored, c.next, t0.Add(c.now)); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
	if got := RememberGaps(at(0, 5), at(time.Minute, 6))["m"]; got.BehindBytes != 6 {
		t.Errorf("the later position is lost: %+v", got)
	}
	if got := RememberGaps(none, map[string]StandbyGap{}); len(got) != 1 {
		t.Errorf("a stored gap is lost: %+v", got)
	}
	if got := RememberGaps(nil, at(0, 5)); len(got) != 0 {
		t.Errorf("a gap that was closed is back: %+v", got)
	}
}
