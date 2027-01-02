package transition

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The right to confirm alone.
//
// Two regions that do not reach each other cannot both take writes, and the
// writer lease does not see to that by itself: its holder decides what is
// committed, and a database goes on after the lease has moved. So with a writer
// lease each stateful member has one record at the witness which says who has
// every write confirmed so far:
//
//   - "<writer>+<standby>": the writer waits for its standby, so both have them.
//     Either may go on alone, whichever takes the right first.
//   - "<region>": that region alone. No other one is promoted without a
//     demotion token.
//
// It is a register changed by compare-and-swap on its generation, and only by
// the holder of the writer lease. The right is taken BEFORE the commit that
// needs it: before a writer stops waiting for its standby or is demoted
// (RightNeeds), and before a region is promoted. It is given back only after the
// writer was seen to wait for its standby again (Covered), or to the last writer
// for its demotion, where the region that holds it shows that it was never
// promoted (RightNeed.Unused). Under a partition
// this chooses consistency: a region that cannot take the right does not move.

// RightNeed is a right a plan needs before anything of it is written.
type RightNeed struct {
	Member Member
	// Region is the region that must hold it alone.
	Region string
	// Promotes: Region has no writer yet. Token: it is promoted with the token
	// of a demoted writer, which shows by itself that nothing is missing.
	Promotes, Token bool
	// Unused are the regions that show that they never used the right, where Region
	// is the last writer: a loss move took the right for its new primary at its
	// start, and the lost region answers before that one was promoted. What the
	// last writer confirmed is then still all there is, and it is demoted as in a
	// planned move. Without this neither region could ever go on.
	Unused []string
	// Keeps: Region wrote the member last, and another member of its group goes on
	// now, or the move ends with Region as the writer. A loss move takes the right for
	// the whole group, so it goes back for the whole group: a register that still names
	// the other region when the move is over would make that one the writer as soon as
	// it is silent (Adopt).
	Keeps bool
}

// Has reports that the register says already what n needs.
func (n RightNeed) Has(holds string) bool {
	return holds == n.Region || n.Keeps && (holds == "" || slices.Contains(strings.Split(holds, "+"), n.Region))
}

// RightNeeds lists what res needs. stored is the record as last written.
func RightNeeds(g Group, stored *Record, v View, res Result) []RightNeed {
	var out []RightNeed
	rec := res.Record
	loss := rec != nil && rec.LossMode && rec.InFlight()
	if loss && (stored == nil || !stored.LossMode || stored.ID != rec.ID) {
		// The whole group moves or none of it.
		for _, m := range g.Members {
			if m.Stateful {
				out = append(out, RightNeed{Member: m, Region: rec.To, Promotes: true})
			}
		}
	}
	if stored.InFlight() && rec != nil && !rec.InFlight() {
		// A move ends. One that took the right and was called off before its first
		// commit arrived has nothing else that gives it back, and from here on the
		// files follow the register (Adopt): the move stays open until it agrees.
		for _, m := range g.Members {
			if m.Stateful {
				out = append(out, RightNeed{Member: m, Region: rec.To, Keeps: true, Unused: stored.unusedRight(m, rec.To, v)})
			}
		}
	}
	cm := res.Commit
	if cm == nil {
		return out
	}
	i := slices.IndexFunc(g.Members, func(m Member) bool { return m.Key() == cm.Member })
	if i < 0 || !g.Members[i].Stateful {
		return out
	}
	m, f := g.Members[i], v.Files[cm.Member][cm.Region].Fields
	unused := rec.unusedRight(m, cm.Region, v)
	is, was := cm.Fields.Primary == cm.Region, f.Primary == cm.Region
	tok := cm.Fields.PromotionToken
	switch {
	case is && (!was || tok != "" && tok != f.PromotionToken):
		out = append(out, RightNeed{Member: m, Region: cm.Region, Promotes: true, Token: tok != "", Unused: unused})
	case is && f.PeerStandby && !cm.Fields.PeerStandby:
		out = append(out, RightNeed{Member: m, Region: cm.Region})
	case !is && was && loss && cm.Region == rec.From:
		out = append(out, RightNeed{Member: m, Region: rec.To, Promotes: true})
	case !is && was:
		// The chart stops the wait and demotes in one render; between the two
		// the writer may confirm alone.
		out = append(out, RightNeed{Member: m, Region: cm.Region, Unused: unused})
	}
	if len(out) == 0 || is == was || loss || !rec.InFlight() {
		return out
	}
	for _, o := range g.Members {
		r := rec.writer(o)
		if !o.Stateful || o.Key() == m.Key() {
			continue
		}
		if slices.ContainsFunc(o.Regions, func(x string) bool { return x != r && v.Files[o.Key()][x].Fields.Primary == x }) {
			continue // promoted there already: its own commits say what it needs
		}
		out = append(out, RightNeed{Member: o, Region: r, Keeps: true, Unused: rec.unusedRight(o, r, v)})
	}
	return out
}

// writer is the region that wrote m last by the record of this move.
func (r *Record) writer(m Member) string {
	o, ok := r.LastWriters[m.Key()]
	switch {
	case r.did(PhaseDataPrimary, m):
		return r.To
	case ok:
		return o.Region
	}
	return r.From
}

// unusedRight are the regions of m that show that they did not become its primary
// by this move, where region wrote m last (nil = none, or another region did).
func (r *Record) unusedRight(m Member, region string, v View) (out []string) {
	if !r.InFlight() || r.writer(m) != region {
		return nil
	}
	for _, x := range m.Regions {
		f, rv := v.Files[m.Key()][x], v.Regions[x]
		ms := rv.Members[m.Key()]
		if x != region && f.Fields.Primary != x && rv.Reachable && ms.Observed && ms.AppliedPrimary != x && ms.DB.standby() {
			out = append(out, x)
		}
	}
	return out
}

// Returns reports that the right goes back from the region that holds it and never
// used it.
func (n RightNeed) Returns(holds string) bool {
	return !n.Token && slices.Contains(n.Unused, holds)
}

// Refused says why the right may not be taken from what the register holds now
// ("" = it may). holds is "" when nothing was ever recorded.
func (n RightNeed) Refused(holds string) string {
	switch {
	case n.Token || n.Has(holds) || slices.Contains(strings.Split(holds, "+"), n.Region) || n.Returns(holds):
		return ""
	case holds == "" && !n.Promotes:
		return ""
	case holds == "":
		return fmt.Sprintf("%s: %s is not promoted, because it was never recorded that the writer waits for its standby there: confirmed writes may be missing", n.Member.App, n.Region)
	case n.Promotes:
		return fmt.Sprintf("%s: %s is not promoted, because %s may have confirmed writes that %s does not have. Bring %s back; the runbook tells what to do when it is gone for good", n.Member.App, n.Region, holds, n.Region, holds)
	}
	return fmt.Sprintf("%s: the writer in %s goes on waiting for its standby, because %s was given the right to go on alone", n.Member.App, n.Region, holds)
}

// Ruled reports whether anything shows that the member's writer can wait for its
// peer region. Every other member is planned without a right.
func Ruled(m Member, v View) bool {
	if !m.Stateful {
		return false
	}
	for _, r := range m.Regions {
		if declared(m, r, v) || v.Files[m.Key()][r].Fields.PeerStandby {
			return true
		}
	}
	return false
}

// Covered names the writer and the standby that both have every confirmed write
// by this view: every file names that writer, its file asks for the wait, its
// Cluster applies it and the standby has caught up. ok is false otherwise.
func Covered(m Member, v View) (writer, standby string, ok bool) {
	for _, r := range m.Regions {
		f := v.Files[m.Key()][r]
		if !f.Exists || writer != "" && f.Fields.Primary != writer {
			return "", "", false
		}
		writer = f.Fields.Primary
	}
	standby = standbyRegion(m, writer)
	s := stream(m, writer, v)
	if !m.Stateful || writer == "" || standby == "" || !v.Files[m.Key()][writer].Fields.PeerStandby ||
		!v.Regions[writer].Reachable || !v.Regions[standby].Reachable ||
		s == nil || !s.Pinned || !s.CaughtUp() || otherPrimary(m, writer, v) != "" {
		return "", "", false
	}
	return writer, standby, true
}

// Adopt is the next commit that brings the region files in line with the right,
// or nil. holds is what the register says, self the region that evaluates.
//
// Each region commits to its own Git server. A region promoted while the link was
// cut is the writer by its own files only: when the lease then goes to the other
// region, the files there still name the old writer, and the mirror would carry
// them back over the promotion and its writes. The register is one for both. So
// where it names another region alone, that region is the writer, if it runs as
// one or cannot be asked. The old writer waits for its standby all that time and
// has confirmed nothing since.
//
// A file in which another region names itself and asks for no wait was written by
// a person who gives the lost region up: it stands.
func Adopt(m Member, v View, holds, self string) *Commit {
	if holds == "" || holds == self || !slices.Contains(m.Regions, holds) {
		return nil
	}
	if rv := v.Regions[holds]; rv.Reachable && rv.Members[m.Key()].DB.RunningPrimary != True {
		return nil
	}
	order := []string{holds}
	for _, r := range m.Regions {
		f := v.Files[m.Key()][r]
		if r != holds && f.Fields.Primary == r && !f.Fields.PeerStandby {
			return nil
		}
		if r != holds {
			order = append(order, r)
		}
	}
	for _, r := range order {
		if f := v.Files[m.Key()][r]; f.Exists && f.Fields.Primary != holds {
			return &Commit{Member: m.Key(), App: m.App, Region: r, Fields: regionfile.TransitionFields{Primary: holds},
				Reason: fmt.Sprintf("%s: %s went on as the writer while this Git server did not hear of it", m.App, holds)}
		}
	}
	return nil
}

// Lasted reports that since is at least StandbyHold before now.
func Lasted(since, now time.Time) bool { return lasted(since, now) }

// moveOnLoss reports that a move out of region from, asked for by a changed
// placement, is decided by the right alone: from does not answer, so it can
// give no demotion token, and every database of the group is under the rule.
func moveOnLoss(g Group, from string, v View, p Policy) bool {
	if !p.Fenced || v.Regions[from].Reachable {
		return false
	}
	for _, m := range g.Members {
		if m.Stateful && !Ruled(m, v) {
			return false
		}
	}
	return true
}
