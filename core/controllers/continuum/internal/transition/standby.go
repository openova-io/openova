package transition

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// The synchronous standby of a stateful member lies in its peer region
// (ADR-0004), so the writer confirms no commit while that standby does not
// follow. That is the promise while it is only away. Once it is gone for longer
// than Policy.RegionLoss the writer must take writes again (ADR-0027 R1).
//
// Continuum asks for that standby in the WRITER's region file
// (database.topology.peerStandby) and takes the request back there. Without it
// the chart renders the standby from the writer's own region, so nothing waits
// for a peer that no Continuum watches. It is asked for only
//   - on a member whose chart declares that it knows the field
//     (DBStatus.PeerRule); every other member is planned without this file;
//   - while the request could still be taken back with the peer's region gone
//     (Policy.notReleasable);
//   - after StandbyHold of readings in which the peer was caught up.
//
// "Follows" is read from the present primary's own list of connections
// (StandbyStream), never from the peer Cluster's Ready condition: a replica
// whose WAL position the primary has recycled, or an old writer that came back
// with a WAL end of its own, is Ready and will never follow. A pin on such an
// old writer even confirms writes it does not have, until the writer's WAL
// reaches that end, and stops every write from there on.
//
// The request is taken back after more than RegionLoss of a lost region, or of
// readings in which the peer never followed for StandbyHold: with the bound
// above this keeps the field from flapping, and settingWaits does where two
// regions judge the standby differently or it comes and goes all day. A reading
// that says nothing (StandbyStream.Streams Unknown) counts for neither. Whatever
// makes the writer wait and is not released is said on the record (writesWait).
//
// It is not taken back while the database of another region runs as a primary
// too (otherPrimary): the writer would then confirm alone beside a second one.
// A person decides which of the two stays. A region that does not answer says
// nothing of the kind and does not hold the release up.
//
// Taking it back is part of every evaluation, also of a group that is Blocked
// or whose move hangs (withStandbys): what holds a group up may belong to
// somebody else and may last, and the writer would wait as long.
//
// With a writer lease the request is made and kept also while the holder lies
// beside the standby. That region cannot tell the writer to stop waiting once it
// is gone or cut off, so writes wait until the writer's own region holds the
// lease. To let them go on would be wrong: the holder can promote its copy, and
// then both regions confirm. Neither goes on alone without the right (right.go).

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
	// Streams — True: the primary has a connection of the peer whose flushed
	// position lies in the primary's own history. False: the primary answered
	// and has none. Unknown: there is no usable answer; Detail says why.
	Streams Tri `json:"streams"`
	// LagBytes is the WAL the peer has not flushed yet, ApplyLagBytes the WAL
	// it has not applied yet (Streams True).
	LagBytes      int64 `json:"lagBytes,omitempty"`
	ApplyLagBytes int64 `json:"applyLagBytes,omitempty"`
	// AheadBytes is the WAL the peer has flushed and the primary does not have
	// (Streams False): the peer then holds writes that exist nowhere else.
	AheadBytes int64 `json:"aheadBytes,omitempty"`
	// Pinned: the writer's Cluster names the peer in its synchronous list, so a
	// write waits for it.
	Pinned bool `json:"pinned,omitempty"`
	// LocalMissing are the instances of the writer's own region a write may be
	// waiting for: they do not follow it within CaughtUpLagBytes. Of a pinned
	// writer the operator names one and the exporter does not say which, so
	// each counts; without the pin any one instance is enough, so they are
	// named only when all of them are missing.
	LocalMissing []string `json:"localMissing,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

// CaughtUp reports that the peer streams from the present primary and is
// within CaughtUpLagBytes of it.
func (s *StandbyStream) CaughtUp() bool {
	return s != nil && s.Streams == True && s.LagBytes <= CaughtUpLagBytes
}

// writesWait says what a write in the writer's region may be waiting for,
// or what the last reading cannot rule out ("" = nothing).
func (s *StandbyStream) writesWait() string {
	var out []string
	switch {
	case s == nil:
		return ""
	case s.Streams == Unknown && !s.Pinned:
		return "" // the Cluster itself names no peer, so none is waited for
	case s.Streams == Unknown:
		return "the writer does not say whether its standbys follow (" + s.Detail + ")"
	case !s.Pinned:
	case s.Streams == False:
		out = append(out, "the standby "+s.Peer+" in the peer region does not follow the writer")
	case !s.CaughtUp():
		out = append(out, fmt.Sprintf("the standby %s in the peer region is %d bytes behind", s.Peer, s.LagBytes))
	}
	if len(s.LocalMissing) > 0 {
		out = append(out, "in the writer's own region "+strings.Join(s.LocalMissing, ", ")+
			" does not follow the writer (the database operator names another instance once it sees that one gone; it runs with one replica, and while it is away nobody does)")
	}
	return strings.Join(out, " and ")
}

// notApplied says that the peer keeps the writer's WAL and does not apply it:
// no write waits for that, but a promotion there would.
func (s *StandbyStream) notApplied() bool {
	return s != nil && s.Streams == True && s.ApplyLagBytes > CaughtUpLagBytes
}

// StandbyClock says since when the readings of one writer have agreed. The
// evaluating Continuum keeps it in memory: a restart begins it anew, so a
// restart only ever makes a decision later.
type StandbyClock struct {
	// CaughtUpSince: every reading since then was caught up (zero = the last
	// one was not).
	CaughtUpSince time.Time
	// StreamsSince: every reading since then was Streams=True.
	StreamsSince time.Time
	// NotStreamingSince: a reading then was Streams=False, and the peer has not
	// followed for StandbyHold since. One reading of a peer that comes and goes
	// does not begin the time anew.
	NotStreamingSince time.Time
	// WaitingSince: in every reading since then a write may have been waiting.
	WaitingSince time.Time
	// NotAppliedSince: in every reading since then the peer had WAL it does
	// not apply.
	NotAppliedSince time.Time
}

// hold is since while on, now when on begins, and zero otherwise.
func hold(since time.Time, on bool, now time.Time) time.Time {
	switch {
	case !on:
		return time.Time{}
	case since.IsZero():
		return now
	}
	return since
}

// lasted reports that since is at least StandbyHold ago.
func lasted(since, now time.Time) bool {
	return !since.IsZero() && now.Sub(since) >= StandbyHold
}

// Next is the clock after the reading of member in the writer region's view. A
// region that answers and holds no writer of the member has no clock.
func (c StandbyClock) Next(rv RegionView, member string, now time.Time) StandbyClock {
	s := rv.Members[member].DB.Standby
	if rv.Reachable && s == nil {
		return StandbyClock{}
	}
	c.CaughtUpSince = hold(c.CaughtUpSince, s.CaughtUp(), now)
	c.StreamsSince = hold(c.StreamsSince, s != nil && s.Streams == True, now)
	c.WaitingSince = hold(c.WaitingSince, s.writesWait() != "", now)
	c.NotAppliedSince = hold(c.NotAppliedSince, s.notApplied(), now)
	switch {
	case lasted(c.StreamsSince, now):
		c.NotStreamingSince = time.Time{}
	case s != nil && s.Streams == False:
		c.NotStreamingSince = hold(c.NotStreamingSince, true, now)
	}
	return c
}

// ClockOf is the clock of member m's writer in region r after the view v. While
// another region runs a primary too, the time the peer has not followed does not
// count: with that region gone the whole bound begins.
func ClockOf(c StandbyClock, m Member, r string, v View) StandbyClock {
	c = c.Next(v.Regions[r], m.Key(), v.Now)
	if otherPrimary(m, r, v) != "" {
		c.NotStreamingSince = time.Time{}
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

// declared reports that the member's chart in region r knows
// database.topology.peerStandby.
func declared(m Member, r string, v View) bool {
	return v.Regions[r].Members[m.Key()].DB.PeerRule
}

// notCovered reports that the member's Cluster in region r is there and its
// chart does not know the field: Continuum leaves such a member alone. A
// Cluster that cannot be read says nothing.
func notCovered(m Member, r string, v View) bool {
	db := v.Regions[r].Members[m.Key()].DB
	return db.Found && !db.PeerRule
}

// notReleasable says why a writer must not wait for a standby in sr: with sr
// gone nobody could take the request back ("" = somebody could).
func (p Policy) notReleasable(sr string) string {
	switch {
	case p.GitRegion == "":
		return "Continuum was not told in which region its Git server lies, so it cannot promise to stop waiting for the standby in " + sr + " once that region is gone"
	case len(p.SovereignRegions) > 0 && !slices.Contains(p.SovereignRegions, p.GitRegion):
		return "the region Continuum was told its Git server lies in, " + p.GitRegion + ", is none of this Sovereign's (" + strings.Join(p.SovereignRegions, ", ") + "), so it cannot promise to stop waiting for the standby in " + sr + " once that region is gone"
	case p.GitRegion == sr && !p.Fenced:
		return "the Git server that Continuum writes to lies in " + sr + ", so with that region gone nobody could tell the writer to stop waiting for its standby there; no write waits for it"
	}
	return ""
}

// standbyGone reports whether the writer must stop waiting for its standby in
// sr, and why. A region that does not answer Continuum while its database
// still streams has lost nothing.
func standbyGone(m Member, writer, sr string, v View, p Policy) (string, bool) {
	if p.GitUnknown != "" {
		return "", false
	}
	if why := p.notReleasable(sr); why != "" {
		return why, true
	}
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
	return fmt.Sprintf("the standby in %s has not followed the writer for %s", sr, d.Round(time.Second)), d > p.RegionLoss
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

// otherPrimary is a region other than writer whose database of m runs as a
// primary ("" = none says so).
func otherPrimary(m Member, writer string, v View) string {
	for _, r := range m.Regions {
		if r != writer && v.Regions[r].Members[m.Key()].DB.RunningPrimary == True {
			return r
		}
	}
	return ""
}

// notDemoted says which region other than from may still run a primary of m (""
// = none). It is read from the Clusters, never assumed from the files: the spec
// names a primary there, or an instance runs as one. The region the move goes to
// has to show that it runs none, because it is given the token, and so has a third
// region that answers: the promotion would wait for it with no writer left. One
// that does not answer holds no move up.
func notDemoted(m Member, from, to string, v View) string {
	for _, r := range m.Regions {
		if r == from {
			continue
		}
		db := v.Regions[r].Members[m.Key()].DB
		switch {
		case db.Primary || db.RunningPrimary == True:
			return fmt.Sprintf("the one in %s has not been demoted yet", r)
		case r == to && db.RunningPrimary != False || hidden(m, r, v):
			return fmt.Sprintf("%s does not show whether it runs one", r)
		}
	}
	return ""
}

// askStanding is the next commit that makes a writer in region writer wait for
// a standby that follows it and has caught up, or nil. It is asked for only
// while nothing moves.
func askStanding(g Group, writer string, v View, p Policy) *Commit {
	for _, m := range g.Members {
		f := v.Files[m.Key()][writer]
		sr := standbyRegion(m, writer)
		if m.Stateful && f.Exists && sr != "" && !f.Fields.PeerStandby && declared(m, writer, v) && waitsFor(m, writer, sr, v, p) == "" {
			return fenceCommit(m, writer, f, true, fmt.Sprintf("the standby in %s follows the writer and has caught up", sr))
		}
	}
	return nil
}

// releaseStanding is the next commit that makes a writer stop waiting for a
// standby that is gone, or nil. Every member is judged on its own writer, the
// region whose file names itself: members that disagree, a move that hangs or a
// neighbour that cannot be planned stop a move, and none of them brings the
// standby back.
func releaseStanding(g Group, v View, p Policy) *Commit {
	for _, m := range g.Members {
		for _, r := range m.Regions {
			f, sr := v.Files[m.Key()][r], standbyRegion(m, r)
			if !m.Stateful || !f.Exists || f.Fields.Primary != r || !f.Fields.PeerStandby || sr == "" || notCovered(m, r, v) {
				continue
			}
			if why, gone := standbyGone(m, r, sr, v, p); gone && otherPrimary(m, r, v) == "" {
				return fenceCommit(m, r, f, false, why)
			}
		}
	}
	return nil
}

func fenceCommit(m Member, writer string, f FileView, peerStandby bool, why string) *Commit {
	fields := f.Fields
	fields.PeerStandby = peerStandby
	return &Commit{Member: m.Key(), App: m.App, Region: writer, Fields: fields,
		Reason: fmt.Sprintf("%s: %s; database.topology.peerStandby=%t for the writer in %s", m.App, why, peerStandby, writer)}
}

// waitsFor says what is missing before the writer waits for its standby in sr
// ("" = nothing).
func waitsFor(m Member, writer, sr string, v View, p Policy) string {
	rv := v.Regions[sr]
	ms := rv.Members[m.Key()]
	s := stream(m, writer, v)
	switch {
	case p.GitUnknown != "":
		return p.GitUnknown
	case s != nil && s.AheadBytes > 0:
		return s.aheadIn(sr)
	case p.notReleasable(sr) != "":
		return p.notReleasable(sr)
	case !rv.Reachable:
		return "region " + sr + " does not answer"
	case !ms.Observed || ms.AppliedPrimary != writer:
		return fmt.Sprintf("%s has not applied primary=%s", sr, writer)
	case !ms.DB.Found || ms.DB.Primary:
		return "the database in " + sr + " is not a replica"
	case s == nil || s.Streams == Unknown:
		return "the writer does not say whether the standby in " + sr + " follows"
	case s.Streams == False:
		return "the standby in " + sr + " does not follow the writer; before anything is done to it, see in the runbook how to tell which side has more"
	case !s.CaughtUp():
		return "the standby in " + sr + " is catching up"
	}
	if !lasted(v.Standbys[m.Key()][writer].CaughtUpSince, v.Now) {
		return fmt.Sprintf("the standby in %s has caught up for less than %s", sr, StandbyHold)
	}
	return settingWaits(m, writer, v)
}

// aheadIn says that the peer in sr is ahead and what must not be done to it.
func (s *StandbyStream) aheadIn(sr string) string {
	return fmt.Sprintf("the peer region holds writes the local region lacks (%d bytes in %s): do not clone the database in %s again, it is the source; a sovereign-admin decides whether the writer moves there (the runbook tells how)", s.AheadBytes, sr, sr)
}

// notApplying reports that the writer's file asks for its standby and the
// writer's Cluster does not name it (the change is on its way, or it failed):
// no write waits for the peer yet.
func (s *StandbyStream) notApplying(asked bool) bool {
	return asked && s != nil && !s.Pinned
}

// standbyReleased names every writer that does not wait for its peer, with what
// is missing before it does.
func standbyReleased(g Group, v View, p Policy) string {
	var out []string
	for _, m := range g.Members {
		for _, r := range m.Regions {
			if why := unprotected(m, r, v, p); why != "" {
				out = append(out, m.App+": "+why)
			}
		}
	}
	return strings.Join(out, "; ")
}

// unprotected says why the member's writer in r does not wait for its peer (""
// = it does, or nothing can be said of it).
func unprotected(m Member, r string, v View, p Policy) string {
	f := v.Files[m.Key()][r].Fields
	unpinned := stream(m, r, v).notApplying(f.PeerStandby)
	sr := standbyRegion(m, r)
	if !m.Stateful || sr == "" || f.Primary != r || f.PeerStandby && !unpinned || !declared(m, r, v) {
		return ""
	}
	why := waitsFor(m, r, sr, v, p)
	switch {
	case unpinned:
		why = "the writer's file asks for the standby in " + sr + " and the writer's Cluster does not name it yet"
	case why == "":
		why = "the standby in " + sr + " has caught up"
	}
	return fmt.Sprintf("not yet protected against the loss of region %s, a write confirmed there may not be in %s: %s", r, sr, why)
}

// standbyWaiting names every writer whose writes may have waited for longer
// than StandbyHold, with what for, and every writer whose peer keeps its WAL
// without applying it.
func standbyWaiting(g Group, v View, p Policy) string {
	var out []string
	for _, m := range g.Members {
		for _, r := range m.Regions {
			f, s, c := v.Files[m.Key()][r].Fields, stream(m, r, v), v.Standbys[m.Key()][r]
			sr := standbyRegion(m, r)
			if !m.Stateful || f.Primary != r || sr == "" || !declared(m, r, v) {
				continue
			}
			if why := s.writesWait(); why != "" && lasted(c.WaitingSince, v.Now) {
				if second := otherPrimary(m, r, v); second != "" {
					why += fmt.Sprintf("; this wait is not ended, because the database in %s runs as a primary too: a sovereign-admin decides which one stays", second)
				} else if p.GitUnknown != "" {
					why += "; this wait is not ended now, because " + p.GitUnknown
				}
				out = append(out, fmt.Sprintf("%s: writes in %s may be waiting: %s", m.App, r, why))
			}
			if s.notApplied() && lasted(c.NotAppliedSince, v.Now) {
				out = append(out, fmt.Sprintf("%s: the standby in %s has every confirmed write and does not apply them (%d bytes behind); no write waits for that, a promotion there would", m.App, sr, s.ApplyLagBytes))
			}
		}
	}
	return strings.Join(out, "; ")
}

// targetNotFollowing says why a planned move from the writer in from to
// desired must not begin ("" = nothing speaks against it). It needs the same
// proof as the writer's wait: readings that were caught up for StandbyHold. A
// writer without a reading (its Cluster names no peer, or its chart does not
// know peerStandby) is not held.
func targetNotFollowing(g Group, from, desired string, v View) string {
	for _, m := range g.Members {
		s := stream(m, from, v)
		if !m.Stateful || v.Files[m.Key()][from].Fields.Primary != from || standbyRegion(m, from) != desired ||
			s == nil || !declared(m, from, v) {
			continue
		}
		switch {
		case s.Streams == Unknown:
			return fmt.Sprintf("%s: the writer does not say whether the standby in %s follows (%s)", m.App, desired, s.Detail)
		case s.Streams == False:
			return fmt.Sprintf("%s: the standby in %s does not follow the writer", m.App, desired)
		case !s.CaughtUp():
			return fmt.Sprintf("%s: the standby in %s has not caught up with the writer", m.App, desired)
		case s.notApplied():
			return fmt.Sprintf("%s: the standby in %s has not applied what it received", m.App, desired)
		case !lasted(v.Standbys[m.Key()][from].CaughtUpSince, v.Now):
			return fmt.Sprintf("%s: the standby in %s has caught up for less than %s", m.App, desired, StandbyHold)
		}
	}
	return ""
}
