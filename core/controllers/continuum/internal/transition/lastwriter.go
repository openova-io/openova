package transition

import (
	"fmt"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// A promotion without a demotion token is right only while the region of the
// last writer does not answer. A region that was lost can answer again at every
// step of the move away from it, and of the planned move that replaces that one.
// So each promotion without a token asks again, right before its commit
// (evaluator.tokenOf): where the region answers, its database is demoted there
// first and its token is waited for, as in a planned move.
//
// The pattern is a fencing token: the demotion token orders the writers, and a
// promotion without it is a guess that only the silence of the last writer
// allows. That silence is measured at each promotion, from the last answer to
// now, and never remembered: a region that answered once since it was lost has
// to be silent for the whole time again. After a restart Continuum counts from
// its start, so such a promotion comes at most that time later: waiting costs
// time, a promotion too early costs what the last writer wrote.
//
// Two limits are by design. A region that answers again between that commit and
// Flux applying it is too late: the promotion stands in Git. And a region that
// answers again accepts writes until its own Flux applies its file: what it wrote
// is lost where the new primary was promoted before.

// LastWriter is the region that wrote a member last, for a member that a move
// away from that region has not promoted anywhere yet.
type LastWriter struct {
	Region string `json:"region"`
	// Token of its demotion, once it was read.
	Token string `json:"token,omitempty"`
	// Unsure — the region was named the primary and was lost before it showed
	// that it promoted. Given is the token it was named with, or Prior the writer
	// before it where it was named without one, and Before the demotion token its
	// status showed until then: with them it is seen, when the region answers
	// again, whether it did.
	Unsure bool   `json:"unsure,omitempty"`
	Given  string `json:"given,omitempty"`
	Before string `json:"before,omitempty"`
	// Prior is never changed in place: copies of a record share it.
	Prior *LastWriter `json:"prior,omitempty"`
	// Shown is the demotion token that the region named the primary after this one
	// showed when it was named: its Before, should it be lost in turn.
	Shown string `json:"shown,omitempty"`
	// Demotion is its demotion issued again.
	Demotion Demotion `json:"demotion,omitzero"`
}

// owed is the last writer of m where r has not promoted m with a token: the one
// on the record, or the region r moves away from. ok is false where nothing is
// owed.
func (r *Record) owed(m Member) (LastWriter, bool) {
	k := m.Key()
	if o, ok := r.LastWriters[k]; ok {
		return o, true
	}
	if !m.Stateful || r.From == r.To || r.Tokens[k] != "" || r.HandOver[k] != "" {
		return LastWriter{}, false
	}
	return LastWriter{Region: r.From}, true
}

// tokenOutdated reports that the region this move leaves answers and does not
// show the token read there any more. Its Flux applied an older file after the
// token was read: the database was promoted again, and only the token of its next
// demotion is accepted.
func (e evaluator) tokenOutdated(m Member) bool {
	tok := e.rec.Tokens[m.Key()]
	ms, rv := e.obs(m, e.rec.From)
	return tok != "" && rv.Reachable && ms.Observed && ms.DB.Found && ms.DB.DemotionToken != tok
}

func (r *Record) setLastWriter(m Member, o LastWriter) {
	if r.LastWriters == nil {
		r.LastWriters = map[string]LastWriter{}
	}
	r.LastWriters[m.Key()] = o
}

// goesOnPlanned reports that the region r moved away from answers again before
// r has named every member's new primary: r goes on as a planned move.
func (r *Record) goesOnPlanned(g Group, v View) bool {
	if !r.LossMode || !r.InFlight() || !v.Regions[r.From].Reachable {
		return false
	}
	for _, m := range g.Members {
		if f := v.Files[m.Key()][r.To]; m.Stateful && f.Exists && f.Fields.Primary != r.To && !r.did(PhaseDataPrimary, m) {
			return true
		}
	}
	return false
}

// tokenOf is the token with which region next is to be named the primary of m.
// ok = name it now; an empty token then says that the last writer's region is
// lost by now, or that it is next itself. Otherwise wait says what for, or holds
// the commit that has to go first.
func (e evaluator) tokenOf(m Member, next string) (token string, ok bool, wait evalResult) {
	o, owed := e.rec.owed(m)
	if !owed || o.Token != "" || o.Region == next && !o.Unsure {
		return o.Token, true, evalResult{}
	}
	r := o.Region
	f := e.file(m, r)
	ms, rv := e.obs(m, r)
	if r == next {
		if !rv.Reachable || !ms.Observed || !ms.DB.Found {
			return "", false, evalResult{msg: fmt.Sprintf("waiting: %s does not show whether it promoted %s before it was lost", r, m.App)}
		}
		if o.unused(ms.DB) {
			return e.before(m, o, next)
		}
		// It writes, or was demoted by this move after it wrote: from here on it
		// is known to be the last writer. A promotion without a token clears the
		// one its status shows, and would look as if it had never used it.
		e.rec.setLastWriter(m, LastWriter{Region: r, Shown: o.Shown})
		return "", true, evalResult{}
	}
	leave := regionfile.TransitionFields{Primary: next}
	if !rv.Reachable {
		if l, _ := lost(e.v, r, e.p); !l || !e.p.mayMoveOnLoss(r) {
			return "", false, evalResult{msg: fmt.Sprintf("waiting: region %s, the last writer of %s, does not answer; without its demotion token %s is promoted only once that region is lost and the policy allows it", r, m.App, m.App)}
		}
		if r == e.rec.From {
			e.rec.LossMode = true
		}
		if f.Exists && f.Fields.Primary == r {
			return "", false, e.commit(m, r, leave, "the last writer's region was lost before its demotion; its file names the new primary before the promotion")
		}
		return "", true, evalResult{}
	}
	if !f.Exists {
		return "", true, evalResult{} // not installed there any more: nothing to demote
	}
	if !ms.Observed {
		return "", false, evalResult{msg: fmt.Sprintf("waiting: HelmRelease of %s not observed in %s, which answers again", m.App, r)}
	}
	db := ms.DB
	if o.Demotion.Restoring {
		note := e.reissued(m, r, o.Demotion)
		if f.Fields.Primary != r {
			res := e.nameAgain(m, r, o.Demotion)
			res.interruption = note
			return "", false, res
		}
		if ms.AppliedPrimary != r || !db.Primary || db.RunningPrimary != True || db.Switching || db.DemotionToken != "" {
			return "", false, evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster %s in %s to run a primary before its demotion is committed again (phase %q)", db.Cluster, r, db.Phase), interruption: note}
		}
		o.Demotion.Restoring, o.Unsure = false, false
		e.rec.setLastWriter(m, o)
		res := e.commit(m, r, leave, fmt.Sprintf("demote the last writer (issued again, attempt %d of %d)", o.Demotion.Attempts, ReissueAttempts))
		res.interruption = note
		return "", false, res
	}
	if f.Fields.Primary == r {
		return "", false, e.commit(m, r, leave, "demote the last writer, whose region answers again")
	}
	if ms.AppliedPrimary == r {
		return "", false, evalResult{msg: fmt.Sprintf("waiting: region %s answers again; Flux there has not applied primary=%s for %s", r, f.Fields.Primary, m.App)}
	}
	if !db.Found {
		return "", false, evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster of %s not found in %s, which answers again", m.App, r)}
	}
	standby := !db.Primary && db.RunningPrimary != True
	switch {
	case o.unused(db):
		return e.before(m, o, next)
	case standby && db.DemotionToken != "" && (!o.Unsure || db.DemotionToken != o.Before):
		o.Token = db.DemotionToken
	default:
		// The token of an earlier demotion, or none.
		ms.DB.DemotionToken = ""
		return "", false, e.demotionPending(m, r, ms, o.Demotion, func(d Demotion) {
			o.Demotion = d
			e.rec.setLastWriter(m, o)
		})
	}
	if r == e.rec.From {
		e.rec.Tokens[m.Key()] = o.Token
	}
	o.Unsure, o.Demotion = false, Demotion{}
	e.rec.setLastWriter(m, o)
	return o.Token, true, evalResult{}
}

// unused reports that the region was named the primary and shows that it never
// promoted: it did not take the token Given, or, named without one, has published
// no token of a demotion since.
func (o LastWriter) unused(db DBStatus) bool {
	if !o.Unsure || db.Primary || db.RunningPrimary != False {
		return false
	}
	if o.Given != "" {
		return db.LastPromotionToken != o.Given
	}
	return o.Prior != nil && db.DemotionToken == o.Before
}

// before goes back from a region that never promoted m to the writer before it:
// the token it did not use is still the newest one, and without one the region of
// that writer is asked.
func (e evaluator) before(m Member, o LastWriter, next string) (token string, ok bool, wait evalResult) {
	if o.Given == "" {
		e.rec.setLastWriter(m, *o.Prior)
		return e.tokenOf(m, next)
	}
	if e.rec.HandOver == nil {
		e.rec.HandOver = map[string]string{}
	}
	e.rec.HandOver[m.Key()] = o.Given
	delete(e.rec.LastWriters, m.Key())
	return o.Given, true, evalResult{}
}

// lostHere is called when region from, which this move leaves, is lost before
// its database of m was demoted. Where from was never named the primary of m, the
// last writer is still the one of before, and its token still the newest. Where
// it was, it may have promoted without showing it: a token it was given is not
// kept to be used a second time, CNPG refuses that for good.
func (e evaluator) lostHere(m Member, from string, f FileView) {
	k := m.Key()
	d := e.rec.Demotions[k]
	o, owed := e.rec.LastWriters[k]
	first := owed || e.rec.HandOver[k] != "" || d.Restoring && d.Attempts == 0
	if d.Restoring {
		d.Restoring = false
		e.setDemotion(m, d)
	}
	if !first || f.Fields.Primary != from {
		return
	}
	if o.Region != from {
		n := LastWriter{Region: from, Unsure: true, Given: f.Fields.PromotionToken, Before: o.Shown}
		if n.Given == "" && owed {
			n.Prior = &o
		}
		e.rec.setLastWriter(m, n)
	}
	delete(e.rec.HandOver, k)
}

// promoted ends what was owed for m: its new primary runs.
func (r *Record) promoted(m Member) {
	k := m.Key()
	delete(r.LastWriters, k)
	if d, ok := r.Demotions[k]; ok && d.Restoring {
		d.Restoring = false
		r.Demotions[k] = d
	}
}

// owes is what a move out of region from takes over from old, the move it
// replaces, for the members without a writer of their own in from: their last
// writer. A token that from's file no longer carries is not taken over with it.
func owes(m Member, old *Record, from string, v View) (LastWriter, bool) {
	o, ok := old.owed(m)
	if !ok || o.Region == from && !o.Unsure {
		return LastWriter{}, false
	}
	if f := v.Files[m.Key()][from].Fields; f.Primary == from && f.PromotionToken != o.Token {
		o.Token = ""
	}
	return o, true
}

// notYet says why next is not named the primary of m with tok yet ("" = it can
// be): the last look before each promotion commit.
func (e evaluator) notYet(m Member, next, tok string) string {
	if r := e.primaryBeside(m, next); r != "" {
		return fmt.Sprintf("waiting: the database of %s in %s still runs as a primary; it is promoted in %s only when that has ended", m.App, r, next)
	}
	o, owed := e.rec.owed(m)
	if !owed && tok == "" {
		return ""
	}
	ms, rv := e.obs(m, next)
	db := ms.DB
	if tok != "" && (db.Primary || db.RunningPrimary == True) && db.LastPromotionToken != tok {
		// Only a standby takes a token: here Flux has not applied yet that
		// another region became the primary, and wrote after this one.
		return fmt.Sprintf("waiting: the database of %s in %s still runs as the primary of before; it can take the demotion token only as a standby", m.App, next)
	}
	if !rv.Reachable && (tok != "" || o.Region != next) {
		return fmt.Sprintf("waiting: region %s not reachable; it is named the primary of %s when it answers", next, m.App)
	}
	if owed {
		o.Shown = db.DemotionToken
		e.rec.setLastWriter(m, o)
	}
	return ""
}

// primaryBeside is a region other than next that answers and whose database of m
// is, or is to be, a primary ("" = none).
func (e evaluator) primaryBeside(m Member, next string) string {
	for _, r := range m.Regions {
		if db := e.v.Regions[r].Members[m.Key()].DB; r != next && (db.Primary || db.RunningPrimary == True) {
			return r
		}
	}
	return ""
}
