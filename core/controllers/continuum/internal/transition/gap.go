package transition

import (
	"fmt"
	"strings"
	"time"
)

// StandbyGap is a time in which a writer confirmed writes without waiting for
// its peer region. If the peer is promoted out of it, writes may be missing
// there; the record says so for good (LeaseFile.Promotions).
//
// The exporter gives how far the peer is behind or ahead of the primary, not
// the two positions themselves, so that difference is what is kept.
type StandbyGap struct {
	Member string `json:"member"`
	// Writer is the region whose writes did not wait, Peer the one they did not
	// wait for.
	Writer string `json:"writer"`
	Peer   string `json:"peer"`
	// ReleasedAt is since when, Why for what reason.
	ReleasedAt string `json:"releasedAt"`
	Why        string `json:"why,omitempty"`
	// SeenAt is when the writer last said how far the peer had come ("" = it
	// never did in this gap); the bytes are what it said.
	SeenAt      string `json:"seenAt,omitempty"`
	BehindBytes int64  `json:"behindBytes,omitempty"`
	AheadBytes  int64  `json:"aheadBytes,omitempty"`
	// HandOver is the demotion token of a planned move away from Writer: with
	// it every write of Writer goes to the region that is promoted with it. It
	// is kept here because the next move replaces the record that holds it.
	HandOver string `json:"handOver,omitempty"`
	// PromotedAt is when region PromotedIn was seen as the new writer.
	PromotedAt string `json:"promotedAt,omitempty"`
	PromotedIn string `json:"promotedIn,omitempty"`
}

// Position says in words how far the peer was known to have come.
func (g StandbyGap) Position() string {
	switch {
	case g.SeenAt == "":
		return fmt.Sprintf("how far %s had come after that is not known", g.Peer)
	case g.AheadBytes > 0:
		return fmt.Sprintf("at %s %s had %d bytes that %s lacked", g.SeenAt, g.Peer, g.AheadBytes, g.Writer)
	}
	return fmt.Sprintf("at %s %s was %d bytes behind %s", g.SeenAt, g.Peer, g.BehindBytes, g.Writer)
}

// PromotedMessage is the sentence a sovereign-admin reads after a promotion out
// of a gap.
func (g StandbyGap) PromotedMessage() string {
	return fmt.Sprintf("%s: region %s became the writer (seen %s) while writes in %s had not waited for %s since %s; %s; writes confirmed in %s after that may be missing",
		g.Member, g.PromotedIn, g.PromotedAt, g.Writer, g.Peer, g.ReleasedAt, g.Position(), g.Writer)
}

// PromotedWhileBehind is the text of every promotion of member on the record
// ("" = none).
func PromotedWhileBehind(ps []StandbyGap, member string) string {
	var out []string
	for _, p := range ps {
		if p.Member == member {
			out = append(out, p.PromotedMessage())
		}
	}
	return strings.Join(out, "; ")
}

// NextGaps carries the open gaps and the promotions of the lease file on by one
// view and the commit about to be made. changed says that a gap opened or
// closed or a promotion was added, which must be written before anything else
// happens; a new reading alone is kept with the next write.
//
// It belongs beside the transition record and not in it: that record is
// replaced by the next move, and Promotions is never shortened.
func NextGaps(gaps map[string]StandbyGap, promotions []StandbyGap, g Group, rec *Record, v View, c *Commit) (map[string]StandbyGap, []StandbyGap, bool) {
	next, changed := map[string]StandbyGap{}, false
	for k, gap := range gaps {
		next[k] = gap
	}
	promotions = append([]StandbyGap(nil), promotions...)
	for _, m := range g.Members {
		if !m.Stateful {
			continue
		}
		k := m.Key()
		gap, open := next[k]
		if open && rec != nil && rec.Outcome != OutcomeConverged {
			if o := rec.LastWriters[k]; rec.From == gap.Writer && rec.Tokens[k] != "" {
				gap.HandOver = rec.Tokens[k]
			} else if o.Region == gap.Writer && o.Token != "" {
				gap.HandOver = o.Token
			}
			next[k] = gap
		}
		w := writerOf(m, gap.Writer, v)
		if w == "" {
			continue
		}
		if open && w != gap.Writer {
			// Handed over is what was promoted with the token of the old
			// writer's demotion. The record does not say it: a move may be on
			// it while a person names the new writer, and a move called back
			// is on it no more.
			if tok := v.Files[k][w].Fields.PromotionToken; tok == "" || tok != gap.HandOver {
				gap.PromotedAt, gap.PromotedIn, gap.HandOver = ts(v.Now), w, ""
				promotions = append(promotions, gap)
			}
			delete(next, k)
			open, changed = false, true
		}
		s, sr := stream(m, w, v), standbyRegion(m, w)
		if sr == "" || !declared(m, w, v) {
			continue
		}
		asked := v.Files[k][w].Fields.PeerStandby
		why := "writes were not yet waiting for it"
		if s.notApplying(asked) {
			asked, why = false, "the writer's Cluster does not name the standby its file asks for"
		}
		if c != nil && c.Member == k && c.Region == w && c.Fields.Primary == w && !c.Fields.PeerStandby {
			asked, why = false, c.Reason
		}
		switch {
		case !asked && !open:
			gap = StandbyGap{Member: k, Writer: w, Peer: sr, ReleasedAt: ts(v.Now), Why: why}
			open, changed = true, true
		case open && asked && s.CaughtUp():
			delete(next, k)
			open, changed = false, true
		}
		if !open {
			continue
		}
		if s != nil && (s.Streams == True || s.AheadBytes > 0) {
			gap.SeenAt, gap.BehindBytes, gap.AheadBytes = ts(v.Now), s.LagBytes, s.AheadBytes
		}
		next[k] = gap
	}
	if len(next) == 0 {
		next = nil
	}
	return next, promotions, changed
}

// writerOf is the region whose file names itself the writer of m; of two (a
// move is under way) the one that is not old. "" = none.
func writerOf(m Member, old string, v View) string {
	w := ""
	for _, r := range m.Regions {
		if f := v.Files[m.Key()][r]; f.Exists && f.Fields.Primary == r && (w == "" || r != old) {
			w = r
		}
	}
	return w
}

// gapWriteEvery is how often a new position alone is written: each write is a
// commit. The regions that see the writer hold the later ones in memory, and a
// promotion writes them.
const gapWriteEvery = 6 * time.Hour

// RememberGaps is the stored gaps with the later positions this controller has
// seen since they were written.
func RememberGaps(stored, seen map[string]StandbyGap) map[string]StandbyGap {
	out := map[string]StandbyGap{}
	for k, g := range stored {
		s := seen[k]
		if s.Writer == g.Writer && s.ReleasedAt == g.ReleasedAt && s.SeenAt > g.SeenAt {
			g.SeenAt, g.BehindBytes, g.AheadBytes = s.SeenAt, s.BehindBytes, s.AheadBytes
		}
		out[k] = g
	}
	return out
}

// GapsDue reports that a position is worth a write of its own: the first of a
// gap, or another one than was written gapWriteEvery ago.
func GapsDue(stored, next map[string]StandbyGap, now time.Time) bool {
	for k, n := range next {
		s := stored[k]
		if n.SeenAt == "" || (s.SeenAt != "" && s.BehindBytes == n.BehindBytes && s.AheadBytes == n.AheadBytes) {
			continue
		}
		if at, err := time.Parse(time.RFC3339, s.SeenAt); err != nil || now.Sub(at) >= gapWriteEvery {
			return true
		}
	}
	return false
}
