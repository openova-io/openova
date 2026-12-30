package transition

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// moveUntil drives the planned move of a standbyWorld towards region to until
// n commits stand, and returns its record.
func moveUntil(t *testing.T, w *world, g Group, to string, n int, p Policy) *Record {
	t.Helper()
	w.setDesired(to)
	var rec *Record
	for i := 0; i < 80; i++ {
		_, rec = w.tick(g, rec, p)
		if len(w.commits) == n {
			return rec
		}
	}
	t.Fatalf("the move to %s made %d commits, want %d: %+v", to, len(w.commits), n, w.commits)
	return nil
}

// A planned move is called back after its first commit (the old writer is
// demoted) or after its second (the new one is promoted). No region was lost,
// so the writer ends where it was, with its wait for the peer. A peer that no
// longer follows by then holds the writes up for no longer than RegionLoss.
func TestPlannedMove_CalledBack(t *testing.T) {
	p := policy
	p.GitWriterMoves, p.GitRegion = false, "a"
	for _, at := range []int{1, 2} {
		for _, follows := range []bool{true, false} {
			t.Run(fmt.Sprintf("after commit %d, the peer follows %t", at, follows), func(t *testing.T) {
				w, g, key := standbyWorld(t, "a", "a", "b")
				rec := moveUntil(t, w, g, "b", at, p)
				if w.files[key]["a"].Fields.Primary != "b" {
					t.Fatalf("the old writer is not demoted: %+v", w.commits)
				}
				w.setDesired("a")
				if !follows {
					w.standby["a"] = notStreaming
				}
				var writesSince, released time.Time
				var res Result
				for i := 0; i < 80; i++ {
					res, rec = w.tick(g, rec, p)
					if w.live[key]["a"].DB.Primary && writesSince.IsZero() {
						writesSince = w.now
						if !w.files[key]["a"].Fields.PeerStandby {
							t.Fatalf("the writer that is back does not wait for its peer: %+v", w.commits)
						}
					}
					if !writesSince.IsZero() && released.IsZero() && !w.files[key]["a"].Fields.PeerStandby {
						released = w.now
					}
				}
				if res.Outcome != OutcomeConverged || res.Committed != "a" || writesSince.IsZero() {
					t.Fatalf("not back at a: %+v", res)
				}
				if rec.LossMode {
					t.Fatalf("a call back is on the record as a loss: %+v", rec)
				}
				if follows {
					if !released.IsZero() || res.StandbyReleased != "" {
						t.Fatalf("the peer follows and the writer was released: %s %+v", res.StandbyReleased, w.commits)
					}
					return
				}
				if d := released.Sub(writesSince); released.IsZero() || d > p.RegionLoss+30*time.Second {
					t.Fatalf("the writer waited %s for a peer that does not follow: %+v", d, w.commits)
				}
				if !strings.Contains(res.StandbyReleased, "does not follow the writer") {
					t.Fatalf("the writer without its peer is not reported: %q", res.StandbyReleased)
				}
			})
		}
	}
}

// As above, and the peer's region is lost once the writer is back: no reading
// says that the peer does not follow, the loss of its region ends the wait.
func TestPlannedMove_CalledBackAndThePeersRegionLost(t *testing.T) {
	p := policy
	p.GitWriterMoves, p.GitRegion = false, "a"
	for _, at := range []int{1, 2} {
		t.Run(fmt.Sprintf("after commit %d", at), func(t *testing.T) {
			w, g, key := standbyWorld(t, "a", "a", "b")
			rec := moveUntil(t, w, g, "b", at, p)
			w.setDesired("a")
			for i := 0; i < 80 && !w.live[key]["a"].DB.Primary; i++ {
				_, rec = w.tick(g, rec, p)
			}
			if !w.live[key]["a"].DB.Primary || !w.files[key]["a"].Fields.PeerStandby {
				t.Fatalf("a does not write with its wait for the peer: %+v", w.commits)
			}
			w.down["b"], w.standby["a"] = w.now, unreadable
			lost := w.now
			for i := 0; i < 80 && w.files[key]["a"].Fields.PeerStandby; i++ {
				_, rec = w.tick(g, rec, p)
			}
			if d := w.now.Sub(lost); w.files[key]["a"].Fields.PeerStandby || d > p.RegionLoss+30*time.Second {
				t.Fatalf("the writer still waits %s after the loss: %+v", d, w.commits)
			}
			if w.files[key]["a"].Fields.Primary != "a" {
				t.Fatalf("the writer left a: %+v", w.commits)
			}
		})
	}
}

// A planned promotion asks for the peer in its own commit, before the new
// writer has said anything about it: the old writer handed over every write,
// and none is confirmed in one region only. When the peer does not come back as
// a follower, every write waits. That ends at RegionLoss once the new writer
// says so or the peer's region is lost, and is said on the record before. While
// the new writer says nothing at all it does not end, and only the record says
// so.
func TestPlannedMove_ThePeerNeverFollowsTheNewWriter(t *testing.T) {
	p := policy
	p.GitWriterMoves, p.GitRegion = false, "a"
	for name, c := range map[string]struct {
		s    *StandbyStream
		lost bool
		ends bool
		says string
	}{
		"the new writer says so":                     {notStreaming, false, true, "does not follow the writer"},
		"it says nothing and the peer's region goes": {unreadable, true, true, "does not say whether its standbys follow"},
		"it says nothing":                            {unreadable, false, false, "does not say whether its standbys follow"},
	} {
		t.Run(name, func(t *testing.T) {
			w, g, key := standbyWorld(t, "b", "a", "b")
			w.asks(key, "b", false) // the writer outside the Git region never waits
			rec := moveUntil(t, w, g, "a", 2, p)
			if !w.files[key]["a"].Fields.PeerStandby {
				t.Fatalf("the promotion does not ask for the peer: %+v", w.commits)
			}
			w.standby["a"] = c.s
			if c.lost {
				w.down["b"] = w.now
			}
			begin, said, released := w.now, time.Time{}, time.Time{}
			for i := 0; i < 80; i++ {
				var res Result
				res, rec = w.tick(g, rec, p)
				if said.IsZero() && strings.Contains(res.StandbyWaiting, c.says) {
					said = w.now
				}
				if released.IsZero() && !w.files[key]["a"].Fields.PeerStandby {
					released = w.now
				}
			}
			if said.IsZero() || said.Sub(begin) > StandbyHold+30*time.Second {
				t.Errorf("the wait is said after %s", said.Sub(begin))
			}
			if released.IsZero() == c.ends || c.ends && released.Sub(begin) > p.RegionLoss+30*time.Second {
				t.Errorf("released after %s, want an end: %t", released.Sub(begin), c.ends)
			}
		})
	}
}
