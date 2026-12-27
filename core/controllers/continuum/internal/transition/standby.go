package transition

import (
	"fmt"
	"time"
)

// The synchronous standby of a stateful member lies in its peer region
// (ADR-0004), so the writer confirms no commit while that region does not
// answer. That is the promise while the region is only away. Once it is LOST
// (longer than Policy.RegionLoss) the survivor must take writes again
// (ADR-0027 R1): Continuum records it in the WRITER's region file
// (database.topology.peerLost) and the chart takes the standby from the
// writer's own region until the other one is back.
//
// Only the holder of the writer lease commits, and no other region is promoted
// while the lease is held, so the requirement is never dropped by a writer that
// another region is about to replace.

// standbyRegion is the region whose member the writer's chart names as its
// synchronous standby: the first region of the placement that is not the
// writer's (openova.topology.peers keeps the order of the placement).
func standbyRegion(m Member, writer string) string {
	for _, r := range m.Regions {
		if r != writer {
			return r
		}
	}
	return ""
}

// standbyLost reports whether the writer promoted in region to would wait for
// a standby in a lost region.
func (e evaluator) standbyLost(m Member, to string) bool {
	if !m.Stateful {
		return false
	}
	sr := standbyRegion(m, to)
	if sr == "" {
		return false
	}
	if e.rec.LossMode && sr == e.rec.From {
		return true
	}
	l, _ := lost(e.v, sr, e.p)
	return l
}

// standbyFence keeps peerLost of the writer's files true to the state of the
// standby's region while nothing moves. It returns the next commit, or nil.
//
// Lost region: set. Region back: cleared only when its database follows the
// writer again and is Ready; until then every write would wait for the clone.
// A region that answers but whose database is broken is not a lost region: the
// requirement stays.
func standbyFence(g Group, writer string, v View, p Policy) *Commit {
	for _, m := range g.Members {
		f := v.Files[m.Key()][writer]
		sr := standbyRegion(m, writer)
		if !m.Stateful || !f.Exists || sr == "" {
			continue
		}
		fields, why := f.Fields, ""
		if fields.PeerLost {
			rv := v.Regions[sr]
			ms := rv.Members[m.Key()]
			if !rv.Reachable || !ms.Observed || ms.AppliedPrimary != writer || !ms.DB.Found || ms.DB.Primary || !ms.DB.Ready {
				continue
			}
			fields.PeerLost = false
			why = fmt.Sprintf("%s: the standby in %s follows again; a write waits for it from now on", m.App, sr)
		} else {
			l, d := lost(v, sr, p)
			if !l {
				continue
			}
			fields.PeerLost = true
			why = fmt.Sprintf("%s: region %s lost for %s; the writer in %s stops waiting for its standby there", m.App, sr, d.Round(time.Second), writer)
		}
		return &Commit{Member: m.Key(), App: m.App, Region: writer, Fields: fields, Reason: why}
	}
	return nil
}
