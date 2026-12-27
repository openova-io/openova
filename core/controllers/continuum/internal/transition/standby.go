package transition

import (
	"fmt"
	"strings"
	"time"
)

// The synchronous standby of a stateful member lies in its peer region
// (ADR-0004), so the writer confirms no commit while that standby does not
// follow. That is the promise while it is only away. Once it is gone for longer
// than Policy.RegionLoss the writer must take writes again (ADR-0027 R1):
// Continuum records it in the WRITER's region file (database.topology.peerLost)
// and the chart takes the standby from the writer's own region until the other
// one follows again.
//
// "Follows" is read from the present primary's own list of connections
// (StandbyStream), never from the peer Cluster's Ready condition: a replica
// whose WAL position the primary has recycled, or an old writer that came back
// with a WAL end of its own, is Ready and will never follow. A pin on it stops
// every write for ever.
//
// The two bounds, which together keep the field from flapping:
//   - released after more than RegionLoss of a lost region, or of readings
//     without a connection of the peer;
//   - taken back after StandbyHold of readings that are all caught up.
//
// A reading that says nothing (StandbyStream.Streams Unknown) counts for
// neither.
//
// Only the holder of the writer lease commits, and no other region is promoted
// while the lease is held, so the requirement is never dropped by a writer that
// another region is about to replace.

// CaughtUpLagBytes is how far a streaming standby may be behind the writer and
// still count as caught up: one WAL segment.
const CaughtUpLagBytes = 16 << 20

// StandbyHold is how long every reading must be caught up before the writer
// waits for the peer again. An instance renews its metrics every 30 s, so this
// spans more than one of them.
const StandbyHold = time.Minute

// StandbyStream is one reading of pg_stat_replication on the present primary,
// for the peer region's Cluster.
type StandbyStream struct {
	// Peer is the application_name looked for: the name of the peer's Cluster
	// (spec.replica.source of the writer's Cluster).
	Peer string `json:"peer"`
	// Streams — True: the primary has a connection of the peer that reports a
	// flushed position. False: the primary answered and has none. Unknown:
	// there is no usable answer; Detail says why.
	Streams Tri `json:"streams"`
	// LagBytes is the WAL the peer has not flushed yet (Streams True).
	LagBytes int64  `json:"lagBytes,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// CaughtUp reports that the peer streams from the present primary and is
// within CaughtUpLagBytes of it.
func (s *StandbyStream) CaughtUp() bool {
	return s != nil && s.Streams == True && s.LagBytes <= CaughtUpLagBytes
}

// StandbyClock says since when the readings of one writer have agreed. The
// evaluating Continuum keeps it in memory: a restart begins it anew, so a
// restart only ever makes a decision later.
type StandbyClock struct {
	// CaughtUpSince: every reading since then was caught up (zero = the last
	// one was not).
	CaughtUpSince time.Time
	// NotStreamingSince: a reading then was Streams=False and none since was
	// True (zero = the last known reading streams, or there is none).
	NotStreamingSince time.Time
}

// Next is the clock after the reading of member in the writer region's view. A
// region that answers and holds no writer of the member has no clock.
func (c StandbyClock) Next(rv RegionView, member string, now time.Time) StandbyClock {
	s := rv.Members[member].DB.Standby
	if rv.Reachable && s == nil {
		return StandbyClock{}
	}
	switch {
	case !s.CaughtUp():
		c.CaughtUpSince = time.Time{}
	case c.CaughtUpSince.IsZero():
		c.CaughtUpSince = now
	}
	switch {
	case s == nil || s.Streams == Unknown:
	case s.Streams == True:
		c.NotStreamingSince = time.Time{}
	case c.NotStreamingSince.IsZero():
		c.NotStreamingSince = now
	}
	return c
}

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

// stream is the present reading of the writer's standby (nil = none).
func stream(m Member, writer string, v View) *StandbyStream {
	return v.Regions[writer].Members[m.Key()].DB.Standby
}

// standbyGone reports whether the writer must stop waiting for its standby in
// sr, and why. A region that does not answer Continuum while its database
// still streams has lost nothing.
func standbyGone(m Member, writer, sr string, v View, p Policy) (string, bool) {
	s := stream(m, writer, v)
	if s != nil && s.Streams == True {
		return "", false
	}
	if l, d := lost(v, sr, p); l {
		return fmt.Sprintf("region %s lost for %s", sr, d.Round(time.Second)), true
	}
	since := v.Standbys[m.Key()][writer].NotStreamingSince
	if s == nil || s.Streams != False || since.IsZero() {
		return "", false
	}
	d := v.Now.Sub(since)
	return fmt.Sprintf("the standby in %s has not streamed from the writer for %s", sr, d.Round(time.Second)), d > p.RegionLoss
}

// standbyGone is the same for a writer this transition promotes in region to:
// a region-loss move leaves the lost region behind at once.
func (e evaluator) standbyGone(m Member, to string) (string, bool) {
	sr := standbyRegion(m, to)
	if !m.Stateful || sr == "" {
		return "", false
	}
	if e.rec.LossMode && sr == e.rec.From {
		return fmt.Sprintf("region %s is lost", sr), true
	}
	return standbyGone(m, to, sr, e.v, e.p)
}

// releasePromoted is the commit that releases a writer already promoted in
// region to whose standby is gone, or nil.
func (e evaluator) releasePromoted(to string) *Commit {
	for _, m := range e.g.Members {
		f := e.file(m, to)
		if !f.Exists || f.Fields.Primary != to || f.Fields.PeerLost {
			continue
		}
		if why, gone := e.standbyGone(m, to); gone {
			return fenceCommit(m, to, f, true, why)
		}
	}
	return nil
}

// standbyFence keeps peerLost of the writer's files true to what the standby
// does while nothing moves. It returns the next commit, or nil.
func standbyFence(g Group, writer string, v View, p Policy) *Commit {
	for _, m := range g.Members {
		f := v.Files[m.Key()][writer]
		sr := standbyRegion(m, writer)
		if !m.Stateful || !f.Exists || sr == "" {
			continue
		}
		if f.Fields.PeerLost {
			if waitsFor(m, writer, sr, v) == "" {
				return fenceCommit(m, writer, f, false, fmt.Sprintf("the standby in %s streams from the writer and has caught up", sr))
			}
			continue
		}
		if why, gone := standbyGone(m, writer, sr, v, p); gone {
			return fenceCommit(m, writer, f, true, why)
		}
	}
	return nil
}

func fenceCommit(m Member, writer string, f FileView, peerLost bool, why string) *Commit {
	fields := f.Fields
	fields.PeerLost = peerLost
	return &Commit{Member: m.Key(), App: m.App, Region: writer, Fields: fields,
		Reason: fmt.Sprintf("%s: %s; database.topology.peerLost=%t for the writer in %s", m.App, why, peerLost, writer)}
}

// waitsFor says what is missing before the writer waits for its standby in sr
// again ("" = nothing).
func waitsFor(m Member, writer, sr string, v View) string {
	rv := v.Regions[sr]
	ms := rv.Members[m.Key()]
	s := stream(m, writer, v)
	switch {
	case !rv.Reachable:
		return "region " + sr + " does not answer"
	case !ms.Observed || ms.AppliedPrimary != writer:
		return fmt.Sprintf("%s has not applied primary=%s", sr, writer)
	case !ms.DB.Found || ms.DB.Primary:
		return "the database in " + sr + " is not a replica"
	case s == nil || s.Streams == Unknown:
		return "the writer does not say whether the standby in " + sr + " follows"
	case s.Streams == False:
		return "the standby in " + sr + " does not stream from the writer; if that lasts, clone it again (the runbook tells how)"
	case !s.CaughtUp():
		return "the standby in " + sr + " is catching up"
	}
	if since := v.Standbys[m.Key()][writer].CaughtUpSince; since.IsZero() || v.Now.Sub(since) < StandbyHold {
		return fmt.Sprintf("the standby in %s has caught up for less than %s", sr, StandbyHold)
	}
	return ""
}

// standbyReleased names every writer whose file carries peerLost, with what is
// missing before it waits for its peer again.
func standbyReleased(g Group, v View) string {
	var out []string
	for _, m := range g.Members {
		for _, r := range m.Regions {
			f := v.Files[m.Key()][r].Fields
			if sr := standbyRegion(m, r); m.Stateful && f.Primary == r && f.PeerLost {
				why := waitsFor(m, r, sr, v)
				if why == "" {
					why = "the standby in " + sr + " has caught up"
				}
				out = append(out, fmt.Sprintf("%s: a write confirmed in %s is not yet in %s: %s", m.App, r, sr, why))
			}
		}
	}
	return strings.Join(out, "; ")
}

// targetNotFollowing says why a planned move from the writer in from to
// desired must not begin ("" = nothing speaks against it). It needs the
// writer's own word that the target does not follow; no reading does not stop
// a move.
func targetNotFollowing(g Group, from, desired string, v View) string {
	for _, m := range g.Members {
		s := stream(m, from, v)
		if !m.Stateful || v.Files[m.Key()][from].Fields.Primary != from || standbyRegion(m, from) != desired ||
			s == nil || s.Streams == Unknown || s.CaughtUp() {
			continue
		}
		if s.Streams == False {
			return fmt.Sprintf("%s: the standby in %s does not stream from the writer", m.App, desired)
		}
		return fmt.Sprintf("%s: the standby in %s has not caught up with the writer", m.App, desired)
	}
	return ""
}
