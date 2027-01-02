package transition

import (
	"fmt"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// A promotion without a demotion token is right only while the region of the
// last writer does not answer. A region that was lost can answer again at every
// step of the move away from it, and of the planned move that replaces that one.
// So each promotion without a token is decided on what its own tick saw
// (evaluator.tokenOf), and the regions that were silent then are asked once more
// right before the region file is written (Silent): where the region answers, its
// database is demoted there first and its token is waited for, as in a planned
// move.
//
// The pattern is a fencing token: the demotion token orders the writers, and a
// promotion without it is a guess that only the silence of the last writer
// allows. That silence is measured at each promotion, from the last answer to
// now, and never remembered: a region that answered once since it was lost has
// to be silent for the whole time again. After a restart Continuum counts from
// its start, so such a promotion comes at most that time later: waiting costs
// time, a promotion too early costs what the last writer wrote.
//
// Three limits stay. A region that answers again between that commit and
// Flux applying it is too late: the promotion stands in Git. The same holds for
// one that answers after the second question, while the write is on its way: a
// request that was sent cannot be called back, also where Git completes it late.
// And a region that answers again accepts writes until its own Flux applies its
// file: what it wrote is lost where the new primary was promoted before.

// Silent are the regions to ask once more right before cm is written: where it
// names its own region the primary, those that did not answer in v. The writes of
// the record and of the register lie between that look and the commit. If one
// answers now, cm is not written, and the next tick plans on what it shows. That
// holds with a token too: a third region can run a primary that was lost before.
func Silent(g Group, cm *Commit, v View) (out []string) {
	if cm == nil || cm.Fields.Primary != cm.Region {
		return nil
	}
	for _, m := range g.Members {
		if !m.Stateful || m.Key() != cm.Member {
			continue
		}
		for _, r := range m.Regions {
			if r != cm.Region && !v.Regions[r].Reachable {
				out = append(out, r)
			}
		}
	}
	return out
}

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
	// By is the region whose demotion gave Given.
	By     string `json:"by,omitempty"`
	Before string `json:"before,omitempty"`
	// Prior is never changed in place: copies of a record share it.
	Prior *LastWriter `json:"prior,omitempty"`
	// Shown is the demotion token that the region named the primary after this one
	// showed when it was named: its Before, should it be lost in turn.
	Shown string `json:"shown,omitempty"`
	// Named is the region that was named the primary after this one without a
	// token, was lost, and showed when it answered again that it had not promoted.
	Named string `json:"named,omitempty"`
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

// unapplied says that region r answers and Flux there has not applied the file of
// m yet ("" = it has, or r does not answer). The primary in the file of a region
// that answers is changed only when the change before has arrived there. So at
// most one change is on its way, and what the region shows is the state after the
// newest one: a region that is named, renamed and named again within the delay of
// its Flux would show the state after the first and be taken for done.
func (e evaluator) unapplied(m Member, r string) string {
	f := e.file(m, r)
	ms, rv := e.obs(m, r)
	if !m.Stateful || !f.Exists || !rv.Reachable || !ms.Observed {
		return ""
	}
	if p := f.Fields.Primary; ms.AppliedPrimary != p || ms.DB.Found && ms.DB.Primary && p != r {
		return fmt.Sprintf("waiting: region %s has not applied primary=%s for %s; the next change of its file follows when it has", r, p, m.App)
	}
	return ""
}

// owesIn reports that r still has a member to promote in region, which answers
// and does not show that its database runs as a primary.
func (r *Record) owesIn(g Group, region string, v View) bool {
	for _, m := range g.Members {
		k := m.Key()
		_, owed := r.LastWriters[k]
		if rv := v.Regions[region]; (owed || r.HandOver[k] != "") && rv.Reachable && rv.Members[k].DB.RunningPrimary != True {
			return true
		}
	}
	return false
}

// spent are the members whose database in region, which every file names, has
// used the token of its file and was demoted once more since: it shows the token
// of that demotion and runs no primary. A member that a move in flight has still
// to promote there is not one of them: that move does it.
func spent(g Group, rec *Record, region string, v View) (out []Member) {
	for _, m := range g.Members {
		tok, rv := v.Files[m.Key()][region].Fields.PromotionToken, v.Regions[region]
		db := rv.Members[m.Key()].DB
		if tok != "" && rv.Reachable && db.Found && db.RunningPrimary == False && db.DemotionToken != "" &&
			db.LastPromotionToken == tok && (!rec.InFlight() || rec.did(PhaseDataPrimary, m)) {
			out = append(out, m)
		}
	}
	return out
}

// renew is the newest token that can be read for a promotion of m in region next
// which is to use tok, or which was committed with it and has not run yet; the
// record then holds that one. A demotion is newer than tok when its region had
// promoted with tok before, or is the region of tok itself and shows another one
// by now: CNPG publishes one token per demotion and keeps none of before. It
// happens when a region that was silent applies a file after it answered. CNPG
// refuses the older token for good, in the file it is replaced and nothing else.
func (e evaluator) renew(m Member, next, tok string) string {
	k := m.Key()
	if ms, rv := e.obs(m, next); !rv.Reachable || ms.DB.RunningPrimary != False {
		return tok // whether it promoted with tok is not known, or it did
	}
	of := e.rec.demotedIn(m, tok)
	seen := map[string]bool{tok: true}
	newest := tok
	// Named with tok, next refuses it where its Flux first applied an older file
	// that named it too: it promoted by that one and was demoted again. It shows a
	// token that it did not show when it was named, and that is the newest.
	o, owed := e.rec.LastWriters[k]
	if own, f := e.v.Regions[next].Members[k].DB.DemotionToken, e.file(m, next).Fields; owed && o.Token == tok && f.Primary == next && f.PromotionToken == tok && own != "" && own != o.Shown {
		newest, of = own, next
		seen[own] = true
	}
	for found := true; found; {
		found = false
		for _, r := range m.Regions {
			db := e.v.Regions[r].Members[k].DB
			if db.Primary && (r != next || db.LastPromotionToken != newest) || db.RunningPrimary != False || db.DemotionToken == "" || seen[db.DemotionToken] {
				continue
			}
			if r == of || db.LastPromotionToken == newest {
				newest, of, found = db.DemotionToken, r, true
				seen[newest] = true
			}
		}
	}
	if newest == tok {
		return tok
	}
	if e.rec.Tokens[k] == tok {
		delete(e.rec.Tokens, k)
		if of == e.rec.From {
			e.rec.Tokens[k] = newest
		} else {
			e.rec.setHandOver(m, newest, of)
		}
	}
	if e.rec.HandOver[k] == tok {
		e.rec.setHandOver(m, newest, of)
	}
	if o := e.rec.LastWriters[k]; o.Token == tok {
		o.Token, o.Region = newest, of
		e.rec.setLastWriter(m, o)
	}
	return newest
}

// demotedIn is the region whose demotion gave tok ("" = the record does not say).
func (r *Record) demotedIn(m Member, tok string) string {
	o := r.LastWriters[m.Key()]
	switch tok {
	case "":
		return ""
	case r.Tokens[m.Key()]:
		return r.From
	case r.HandOver[m.Key()]:
		return r.HandOverFrom[m.Key()]
	case o.Token:
		return o.Region
	}
	return ""
}

// outdatedIn is the region that gave tok, when it answers and does not show it
// any more ("" = tok stands). Its Flux applied an older file after the token was
// read: the database was promoted again, and only the token of its next demotion
// is accepted. Where that one was interrupted there is none, and the region has
// to be demoted once more (tokenOf).
func (e evaluator) outdatedIn(m Member, tok string) string {
	r := e.rec.demotedIn(m, tok)
	ms, rv := e.obs(m, r)
	if r == "" || !rv.Reachable || !ms.Observed || !ms.DB.Found || ms.DB.DemotionToken == tok {
		return ""
	}
	return r
}

// takeBack is the region that next has to follow again: next is named the primary
// of m with tok, which is outdated, and there is no newer one to give it, so it
// can never promote; one that shows that it used tok did. Its name is taken back
// before the region that gave tok is named, to be demoted once more: never two
// files that each name their own region.
func (e evaluator) takeBack(m Member, next, tok string) string {
	r := e.outdatedIn(m, tok)
	if ms, rv := e.obs(m, next); r == "" || r == next || e.file(m, next).Fields.PromotionToken != tok || !rv.Reachable || !ms.DB.Found || ms.DB.RunningPrimary != False || ms.DB.LastPromotionToken == tok || e.unapplied(m, next) != "" {
		return ""
	}
	if ms, _ := e.obs(m, r); !ms.DB.standby() || e.unapplied(m, r) != "" {
		return "" // its next demotion is still to come, and with it a token
	}
	return r
}

// namedAgain reports that r itself named region the primary of m again, to
// demote the last writer once more (tokenOf).
func (r *Record) namedAgain(m Member, region string) bool {
	o := r.LastWriters[m.Key()]
	return o.Region == region && o.Demotion.Attempts > 0
}

// seen keeps what a region shows in this very evaluation: it runs the primary of a
// member, so it did promote, whatever its database shows once it was lost and its
// Flux has demoted it. A demotion can end without a token, and then nothing in its
// status tells it from a region that never promoted. It is asked of a region that
// answers again and of the region this move leaves, which an earlier move named.
//
// A region taken for one that never promoted (Named) can still do it: its Flux
// showed the file of before it was named, and applies the one that named it
// next. Then it wrote last after all, as where its promotion had come in time.
func (r *Record) seen(g Group, v View) {
	for _, m := range g.Members {
		o, owed := r.LastWriters[m.Key()]
		if !owed {
			continue
		}
		if f := v.Files[m.Key()][r.From].Fields; o.Region != r.From && f.Primary == r.From && f.PromotionToken == "" && v.Regions[r.From].Members[m.Key()].AppliedPrimary == r.From {
			o = LastWriter{Region: r.From, Unsure: true}
		}
		if late := v.Regions[o.Named].Members[m.Key()]; o.Named != "" && late.AppliedPrimary == o.Named &&
			late.DB.RunningPrimary == True && (o.Token == "" || late.DB.LastPromotionToken != o.Token) {
			o = LastWriter{Region: o.Named}
			delete(r.Tokens, m.Key())
			delete(r.HandOver, m.Key())
			r.setLastWriter(m, o)
		}
		if rv := v.Regions[o.Region]; o.Unsure && rv.Reachable && rv.Members[m.Key()].DB.RunningPrimary == True {
			o.Unsure, o.Given, o.Prior = false, "", nil
			r.setLastWriter(m, o)
		}
	}
}

func (r *Record) setHandOver(m Member, tok, by string) {
	if r.HandOver == nil {
		r.HandOver = map[string]string{}
	}
	if r.HandOverFrom == nil {
		r.HandOverFrom = map[string]string{}
	}
	r.HandOver[m.Key()], r.HandOverFrom[m.Key()] = tok, by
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
	if r := e.outdatedIn(m, e.rec.HandOver[m.Key()]); r != "" {
		delete(e.rec.HandOver, m.Key())
		e.rec.setLastWriter(m, LastWriter{Region: r})
	}
	o, owed := e.rec.owed(m)
	if r := e.outdatedIn(m, o.Token); owed && r != "" {
		o = LastWriter{Region: r}
		e.rec.setLastWriter(m, o)
	}
	if !owed || o.Token != "" || o.Region == next && !o.Unsure {
		return o.Token, true, evalResult{}
	}
	r := o.Region
	f := e.file(m, r)
	ms, rv := e.obs(m, r)
	if r == next {
		// Only a standby whose Flux is up to date shows what became of the
		// promotion: Unknown is neither "it wrote" nor "it did not".
		if !rv.Reachable || !ms.Observed || !ms.DB.standby() || e.unapplied(m, r) != "" {
			return "", false, evalResult{msg: fmt.Sprintf("waiting: %s does not show whether it promoted %s before it was lost", r, m.App)}
		}
		if o.unused(ms.DB) {
			return e.before(m, o, next)
		}
		// It writes, or was demoted by this move after it wrote: from here on it
		// is known to be the last writer. A promotion without a token clears the
		// one its status shows, and would look as if it had never used it.
		e.rec.setLastWriter(m, LastWriter{Region: r})
		return "", true, evalResult{}
	}
	leave := regionfile.TransitionFields{Primary: next}
	if !rv.Reachable {
		if l, _ := lost(e.v, r, e.p); !l || !e.mayLeave(r) {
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
	if why := e.unapplied(m, r); why != "" {
		return "", false, evalResult{msg: fmt.Sprintf("%s (it answers again)", why)}
	}
	if f.Fields.Primary == r {
		return "", false, e.commit(m, r, leave, "demote the last writer, whose region answers again")
	}
	if !db.Found {
		return "", false, evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster of %s not found in %s, which answers again", m.App, r)}
	}
	switch {
	case o.unused(db):
		return e.before(m, o, next)
	case db.standby() && db.DemotionToken != "" && (!o.Unsure || db.DemotionToken != o.Before):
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

// mayLeave reports that a member may be promoted away from region r, which is
// lost, without a demotion token: the policy allows it, or the placement asks for
// it and the right to confirm alone decides (right.go).
func (e evaluator) mayLeave(r string) bool {
	return e.p.mayMoveOnLoss(r) || moveOnLoss(e.g, r, e.v, e.p)
}

// standby reports that the database shows that it runs no primary and is to run
// none. A database that does not show it is no standby.
func (db DBStatus) standby() bool {
	return db.Found && !db.Primary && db.RunningPrimary == False
}

// unused reports that the region was named the primary and shows that it never
// promoted: it did not take the token Given, or, named without one, has published
// no token of a demotion since.
func (o LastWriter) unused(db DBStatus) bool {
	if !o.Unsure || !db.standby() {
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
		p := *o.Prior
		p.Named = o.Region
		e.rec.setLastWriter(m, p)
		return e.tokenOf(m, next)
	}
	e.rec.setHandOver(m, o.Given, o.By)
	delete(e.rec.LastWriters, m.Key())
	if e.outdatedIn(m, o.Given) != "" {
		return e.tokenOf(m, next)
	}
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
		n := LastWriter{Region: from, Unsure: true, Given: f.Fields.PromotionToken, By: e.rec.demotedIn(m, f.Fields.PromotionToken), Before: o.Shown}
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
	if why := e.unapplied(m, next); why != "" {
		return why
	}
	if why := e.primaryBeside(m, next); why != "" {
		return fmt.Sprintf("waiting: the database of %s in %s; it is promoted in %s only when that has ended", m.App, why, next)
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

// primaryBeside says which region other than next answers and has a database of m
// that is, or is to be, a primary, or does not show that it is none ("" = none).
func (e evaluator) primaryBeside(m Member, next string) string {
	for _, r := range m.Regions {
		switch db := e.v.Regions[r].Members[m.Key()].DB; {
		case r == next:
		case db.Primary || db.RunningPrimary == True:
			return r + " still runs as a primary"
		case hidden(m, r, e.v):
			return r + " does not show whether it runs as a primary"
		}
	}
	return ""
}

// hidden reports that region r answers and does not show whether its database of
// m runs as a primary. A region that does not answer is judged by the time it has
// been silent, and one without a Cluster has no database.
func hidden(m Member, r string, v View) bool {
	rv := v.Regions[r]
	db := rv.Members[m.Key()].DB
	return rv.Reachable && (db.Unread || db.Found && db.RunningPrimary == Unknown)
}
