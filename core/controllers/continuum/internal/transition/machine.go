package transition

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// step is one (phase, member) cell of a transition.
type step struct {
	phase  string
	member Member
}

func (s step) id() string {
	return s.phase + "-" + s.member.Namespace + "-" + s.member.App
}

// steps lists every cell in execution order: traffic stops top-down (reverse
// of the bottom-up member order), state moves bottom-up, peers follow, and
// traffic is verified restored last, bottom-up.
func steps(g Group) []step {
	out := make([]step, 0, 4*len(g.Members))
	for i := len(g.Members) - 1; i >= 0; i-- {
		out = append(out, step{PhaseTrafficOff, g.Members[i]})
	}
	for _, ph := range []string{PhaseDataPrimary, PhasePeers, PhaseTrafficOn} {
		for _, m := range g.Members {
			out = append(out, step{ph, m})
		}
	}
	return out
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func parseTS(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// desiredOf returns the one desired primary a member's files declare, or an
// explanation when they disagree / declare none.
func desiredOf(m Member, v View) (string, string) {
	d := ""
	for _, r := range m.Regions {
		f := v.Files[m.Key()][r]
		if !f.Exists || f.Desired == "" {
			continue
		}
		if d != "" && d != f.Desired {
			return "", fmt.Sprintf("%s: region files declare different desired primaries (%s, %s) — the application-controller is committing a placement change", m.App, d, f.Desired)
		}
		d = f.Desired
	}
	if d == "" {
		return "", fmt.Sprintf("%s: no region file declares a desired primary", m.App)
	}
	return d, ""
}

// committedOf returns the primary every existing file of m names ("" when
// they disagree) and whether any file exists.
func committedOf(m Member, v View) (string, bool) {
	p, any := "", false
	for _, r := range m.Regions {
		f := v.Files[m.Key()][r]
		if !f.Exists {
			continue
		}
		if any && p != f.Fields.Primary {
			return "", true
		}
		p, any = f.Fields.Primary, true
	}
	return p, any
}

func lost(v View, region string, p Policy) (bool, time.Duration) {
	rv, ok := v.Regions[region]
	if !ok || rv.Reachable {
		return false, 0
	}
	if rv.LastSeen.IsZero() {
		return false, 0
	}
	d := v.Now.Sub(rv.LastSeen)
	return d > p.RegionLoss, d
}

// outdated says why rec is a record of an earlier state of the group, or "".
// It is one when the lease was put back to an older state, or when the
// Application was deleted during a move and installed again under its name.
//
// The first step of a move names the new primary in the old primary's file,
// and finished steps are not looked at again. A file that names its own region
// after that step would be a second primary once the move promotes, so the
// record is not followed: Plan starts from the files instead, with a new
// demotion token, or is Blocked when they disagree.
func outdated(g Group, rec *Record, v View) string {
	if rec == nil || !rec.InFlight() && !rec.LossMode {
		return "" // a finished planned move decides nothing
	}
	trafficOff := map[string]bool{}
	for _, a := range rec.Activity {
		trafficOff[a.ID] = a.State == StateSucceeded
	}
	for _, m := range g.Members {
		if !trafficOff[step{PhaseTrafficOff, m}.id()] {
			continue
		}
		for _, r := range m.Regions {
			f := v.Files[m.Key()][r]
			if r == rec.To || !f.Exists {
				continue
			}
			if rec.namedAgain(m, r) {
				continue
			}
			if p := f.Fields.Primary; p == r || r == rec.From && p != rec.To {
				return fmt.Sprintf("it had moved %s off %s, but the file of %s names %q as the primary", m.App, rec.From, r, p)
			}
		}
	}
	return ""
}

// overtaken reports whether the group is already where rec, a planned move in
// flight, would take it, but not by that move: every file names the new
// primary and its databases run as primary there, without the token of rec. A
// person named the running primary to end a Blocked group, for example. The
// move writes its token into the new primary's file before that database can
// promote, so a move that is under way is never overtaken. To follow rec would
// write its token over the one in the file and wait for a promotion with it
// that never comes.
func overtaken(g Group, rec *Record, committed string, v View) bool {
	if !rec.InFlight() || rec.LossMode || rec.From == rec.To || committed != rec.To {
		return false
	}
	other := false
	for _, m := range g.Members {
		if !m.Stateful {
			continue
		}
		db := v.Regions[rec.To].Members[m.Key()].DB
		if !db.Primary || db.RunningPrimary != True {
			return false
		}
		tok := rec.Tokens[m.Key()]
		other = other || tok == "" || tok != v.Files[m.Key()][rec.To].Fields.PromotionToken
	}
	return other
}

// secondPrimary names a database outside region to that runs as a primary, or
// does not show that it runs none. Empty when every other region answers and
// none runs one.
func secondPrimary(g Group, to string, v View) string {
	for _, m := range g.Members {
		if !m.Stateful {
			continue
		}
		for _, r := range m.Regions {
			ms := v.Regions[r].Members[m.Key()]
			switch {
			case r == to || ms.DB.RunningPrimary == False:
			case ms.DB.RunningPrimary == True:
				return fmt.Sprintf("the one of %s in %s runs as a primary too", m.App, r)
			default:
				return fmt.Sprintf("the one of %s in %s does not show whether it runs as a primary", m.App, r)
			}
		}
	}
	return ""
}

// closeSteps ends the steps a closed move did not do. The state is succeeded,
// as for every step with nothing to do; the message says why.
func (r *Record) closeSteps(now time.Time) {
	for i := range r.Activity {
		a := &r.Activity[i]
		if a.State == StateSucceeded {
			continue
		}
		if a.StartedAt == "" {
			a.StartedAt = ts(now)
		}
		a.State, a.FinishedAt = StateSucceeded, ts(now)
		a.Message = fmt.Sprintf("not done by this move, and not needed: %s runs the primary already", r.To)
	}
}

// Plan evaluates one group. rec is the persisted record of the group's
// current or last transition (nil when none was ever started).
func Plan(g Group, rec *Record, v View, p Policy) Result {
	return withStandbys(plan(g, rec, v, p), g, v, p)
}

// PlanBlocked evaluates a group that must not move because of why, which lies
// outside its own files (a neighbour, a file that does not parse): its record
// stands, and the writers' synchronous standbys are judged as in Plan.
func PlanBlocked(g Group, rec *Record, v View, p Policy, why string) Result {
	return withStandbys(Result{Outcome: OutcomeBlocked, Message: why, Record: paused(rec, v, p)}, g, v, p)
}

// withStandbys adds what holds in every state of a group: a writer stops waiting
// for a standby that is gone, and the conditions say what is not protected. A
// commit of the plan itself goes first; the release then follows it.
func withStandbys(res Result, g Group, v View, p Policy) Result {
	if res.Commit == nil {
		if res.Commit = releaseStanding(g, v, p); res.Commit != nil {
			res.Message += "; committed: " + res.Commit.Reason
		}
	}
	res.StandbyReleased, res.StandbyWaiting = standbyReleased(g, v, p), standbyWaiting(g, v, p)
	res.RegionLoss = regionLoss(g, v, p)
	return res
}

func plan(g Group, rec *Record, v View, p Policy) Result {
	res := Result{}
	if len(g.Members) == 0 {
		res.Outcome, res.Message = OutcomeBlocked, "group has no members"
		return res
	}

	// 1. The desired primary — one value across every member.
	desired := ""
	for _, m := range g.Members {
		d, why := desiredOf(m, v)
		if why != "" {
			res.Outcome, res.Message, res.Record = OutcomeBlocked, why, paused(rec, v, p)
			return res
		}
		if desired != "" && d != desired {
			res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
			res.Message = fmt.Sprintf("members of the group declare different primaries (%s wants %s, another member wants %s); a group moves together — set the same Primary on every member", m.App, d, desired)
			return res
		}
		desired = d
	}
	res.Desired = desired

	// 2. The primary the files currently converge on.
	committed, anyFile := "", false
	disagree := false
	for i, m := range g.Members {
		c, ok := committedOf(m, v)
		anyFile = anyFile || ok
		if !ok {
			continue
		}
		if c == "" || (i > 0 && committed != "" && c != committed) {
			disagree = true
		}
		if committed == "" {
			committed = c
		}
	}
	if disagree {
		committed = ""
	}
	res.Committed = committed
	if !anyFile {
		res.Outcome, res.Message, res.Record = OutcomePending, "no region files committed yet — nothing to move", paused(rec, v, p)
		return res
	}

	// 3. Which transition (if any) applies. A record that the files have left
	// behind is none: the files say where the writer is.
	unexplained := "no transition record explains it"
	if rec != nil {
		unexplained = fmt.Sprintf("the last recorded move (%s) is finished and does not explain it", rec.ID)
	}
	if why := outdated(g, rec, v); why != "" {
		unexplained = fmt.Sprintf("the recorded move (%s) is of an earlier state: %s", rec.ID, why)
		rec = nil
	}
	desiredLost, _ := lost(v, desired, p)
	inFlight := rec.InFlight()
	switch {
	case rec != nil && rec.LossMode && desiredLost && rec.To != desired:
		// A region-loss move away from the declared primary stands while
		// that region is still lost; when it returns, the declared
		// placement is converged onto again (a planned move back). A move
		// TO the declared primary says nothing about the loss of that one.
	case committed == desired && overtaken(g, rec, committed, v):
		if second := secondPrimary(g, desired, v); second != "" {
			res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
			res.Message = fmt.Sprintf("two databases may run as the primary: every region file names %s, and its database runs as the primary, but %s. No move is committed, and the recorded move (%s) stays open. Read the database in every region before anything is changed in Git", desired, second, rec.ID)
			return res
		}
		rec = paused(rec, v, p).clone()
		rec.Interruption = nil
		res.Outcome, res.Record = OutcomeConverged, rec
		res.Message = fmt.Sprintf("every region file names %s, and its database runs as the primary, but not by the recorded move (%s): that move is closed", desired, rec.ID)
		rec.closeSteps(v.Now)
		rec.settle(res.Outcome, res.Message, v.Now)
		return res
	case committed == desired && spent(g, rec, desired, v) != nil:
		// A database there was promoted, and demoted again by an older file that
		// arrived late: no step of a finished or half finished move looks at it
		// again. A new move promotes it with the token of that demotion.
		old := rec
		rec = &Record{ID: fmt.Sprintf("%s-to-%s-%d", desired, desired, v.Now.Unix()), From: desired, To: desired, StartedAt: ts(v.Now)}
		rec.HandOver, rec.HandOverFrom = handOver(g, old, desired, v)
		rec.Demotions, rec.LastWriters = unpromoted(g, old, desired, v)
		for _, m := range spent(g, old, desired, v) {
			rec.setHandOver(m, v.Files[m.Key()][desired].Fields.PromotionToken, "")
		}
	case inFlight && rec.To == desired:
		// Continue the recorded transition.
	case committed == desired && inFlight && rec.owesIn(g, desired, v):
		// The Primary was changed and changed back before a file was: every file
		// names the region the recorded move was to leave, and that move had
		// still to promote a member there first. The new one does it.
		old := rec
		rec = &Record{ID: fmt.Sprintf("%s-to-%s-%d", desired, desired, v.Now.Unix()), From: desired, To: desired, StartedAt: ts(v.Now)}
		rec.HandOver, rec.HandOverFrom = handOver(g, old, desired, v)
		rec.Demotions, rec.LastWriters = unpromoted(g, old, desired, v)
	case committed == desired:
		// Steady state — unless the primary's region is lost.
		if l, d := lost(v, desired, p); l {
			if !p.mayMoveOnLoss(desired) {
				res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
				res.Message = fmt.Sprintf("primary region %s unreachable for %s; autoPromoteOnRegionLoss=false and the writer is not promoted away from it — no move is committed (restore the region, promote the writer, or change Primary in placement)", desired, d.Round(time.Second))
				return res
			}
			survivor := ""
			for _, r := range g.Members[0].Regions {
				if r != desired && v.Regions[r].Reachable {
					survivor = r
					break
				}
			}
			if survivor == "" {
				res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
				res.Message = fmt.Sprintf("primary region %s lost and no other region of the placement is reachable", desired)
				return res
			}
			// What the move before it still owed goes with it: the lost region
			// may not have promoted every member yet.
			old := rec
			rec = &Record{ID: fmt.Sprintf("%s-to-%s-%d", desired, survivor, v.Now.Unix()), From: desired, To: survivor, StartedAt: ts(v.Now), LossMode: true}
			rec.HandOver, rec.HandOverFrom = handOver(g, old, desired, v)
			rec.Demotions, rec.LastWriters = unpromoted(g, old, desired, v)
		} else {
			res.Outcome, res.Message, res.Record = OutcomeConverged, "every region file names "+desired, paused(rec, v, p)
			if res.Commit = askStanding(g, desired, v, p); res.Commit != nil {
				res.Message += "; " + res.Commit.Reason
			}
			return res
		}
	default:
		from := committed
		if from == "" && !inFlight {
			// A finished move left every file on one primary, so it does not
			// say where the writer is now: a move it knows nothing of is
			// under way. Taking its From would promote without a token.
			res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
			res.Message = fmt.Sprintf("region files disagree on the primary, and %s. No move is committed. Find the region whose database is the running primary and name it in every region file in Git; the move then starts from there", unexplained)
			return res
		}
		if from == "" {
			// A previous transition was re-targeted mid-way: its data-primary
			// commit decides where the writer is now. A region that is named only
			// to demote it once more has not become the new writer by that.
			from = rec.From
			for _, m := range g.Members {
				if v.Files[m.Key()][rec.To].Fields.Primary == rec.To && !rec.namedAgain(m, rec.To) {
					from = rec.To
					break
				}
			}
		}
		if moveOnLoss(g, from, v, p) && from != desired {
			if l, _ := lost(v, from, p); !l {
				res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
				res.Message = fmt.Sprintf("the move from %s to %s is not begun: %s does not answer; once it is lost, %s takes over without it", from, desired, from, desired)
				return res
			}
			old := rec
			rec = &Record{ID: fmt.Sprintf("%s-to-%s-%d", from, desired, v.Now.Unix()), From: from, To: desired, StartedAt: ts(v.Now), LossMode: true}
			rec.HandOver, rec.HandOverFrom = handOver(g, old, from, v)
			rec.Demotions, rec.LastWriters = unpromoted(g, old, from, v)
			break
		}
		// A planned move demotes the writer first. A target that does not
		// follow the writer could then not promote with its token, and the
		// group would have no writer: such a move is not begun.
		if why := targetNotFollowing(g, from, desired, v); why != "" {
			res.Outcome, res.Record = OutcomeBlocked, paused(rec, v, p)
			res.Message = fmt.Sprintf("the move from %s to %s is not begun: %s", from, desired, why)
			if res.Commit = askStanding(g, from, v, p); res.Commit != nil {
				res.Message += "; " + res.Commit.Reason
			}
			return res
		}
		// from == desired (re-targeted back to where the writer still is):
		// traffic-off is a no-op and the remaining cells re-commit every
		// file to it.
		old := rec
		rec = &Record{ID: fmt.Sprintf("%s-to-%s-%d", from, desired, v.Now.Unix()), From: from, To: desired, StartedAt: ts(v.Now)}
		rec.HandOver, rec.HandOverFrom = handOver(g, old, from, v)
		rec.Demotions, rec.LastWriters = unpromoted(g, old, from, v)
	}
	rec = rec.clone()
	rec.seen(g, v)
	if rec.To == desired && rec.goesOnPlanned(g, v) {
		rec.LossMode = false
	}
	res.Record = rec

	// 4. Walk the cells in order.
	prior := map[string]Activity{}
	for _, a := range rec.Activity {
		prior[a.ID] = a
	}
	all := steps(g)
	acts := make([]Activity, 0, len(all))
	for _, s := range all {
		a, ok := prior[s.id()]
		if !ok {
			a = Activity{ID: s.id(), Phase: s.phase, Member: s.member.App, State: StatePending}
		}
		acts = append(acts, a)
	}
	rec.Activity = acts

	// A move starts only when no step of it has started yet: the reboot gate
	// then also waits for the regions of the move to hold their reboot agent.
	starting := true
	for _, a := range rec.Activity {
		if a.StartedAt != "" {
			starting = false
			break
		}
	}

	ev := evaluator{g: g, rec: rec, v: v, p: p}
	for i, s := range all {
		a := &rec.Activity[i]
		if a.State == StateSucceeded {
			continue // progress is monotonic: a finished cell is never re-run
		}
		waitSince := rec.RebootWaitSince
		wait, in := ev.rebootGate(starting)
		if wait != "" {
			// The step is not evaluated: its state stays as it is and its
			// clock stands still (a step not yet begun does not start it; one
			// that has begun is credited the wait, endGateHold). A step
			// already past its deadline stays Failed while it waits.
			a.Message = wait
			res.Outcome, res.Message = OutcomeTransitioning, fmt.Sprintf("%s %s: %s", s.phase, s.member.App, wait)
			if a.State == StateFailed {
				res.Outcome = OutcomeFailed
			}
			rec.settle(res.Outcome, res.Message, v.Now)
			rec.Interruption, res.Interruption = in, in
			return res
		}
		ev.endGateHold(*a, waitSince)
		r := ev.eval(s)
		if r.interruption != nil {
			in = r.interruption
		}
		rec.Interruption, res.Interruption = in, in
		switch {
		case r.commit != nil:
			if a.StartedAt == "" {
				a.StartedAt = ts(v.Now)
			}
			a.State, a.Message = StateRunning, r.msg
			res.Commit = r.commit
			res.Outcome, res.Message = OutcomeTransitioning, fmt.Sprintf("%s %s: %s", s.phase, s.member.App, r.msg)
			rec.settle(res.Outcome, res.Message, v.Now)
			return res
		case r.done:
			if a.StartedAt == "" {
				a.StartedAt = ts(v.Now)
			}
			a.State, a.FinishedAt, a.Message = StateSucceeded, ts(v.Now), r.msg
		default:
			if a.StartedAt == "" {
				a.StartedAt = ts(v.Now)
			}
			started, _ := parseTS(a.StartedAt)
			// The time the reboot gate held the step does not count.
			if p.PhaseTimeout > 0 && v.Now.Sub(started)-ev.gateHeld(*a, started) > p.PhaseTimeout {
				a.State = StateFailed
				a.Message = fmt.Sprintf("not reached within %s: %s", p.PhaseTimeout, r.msg)
				res.Outcome = OutcomeFailed
			} else {
				a.State, a.Message = StateRunning, r.msg
				res.Outcome = OutcomeTransitioning
			}
			res.Message = fmt.Sprintf("%s %s: %s", s.phase, s.member.App, a.Message)
			rec.settle(res.Outcome, res.Message, v.Now)
			return res
		}
	}
	res.Outcome = OutcomeConverged
	res.Message = fmt.Sprintf("moved from %s to %s", rec.From, rec.To)
	if rec.LossMode {
		res.Message += fmt.Sprintf(" (region %s lost; promoted without a demotion token)", rec.From)
	}
	rec.settle(res.Outcome, res.Message, v.Now)
	rec.Interruption, rec.RebootWaitSince, res.Interruption = nil, "", nil
	return res
}

// settle records the outcome of one evaluation. FailedSince is when the move
// was first reported Failed; it is cleared when the move is not.
func (r *Record) settle(outcome, msg string, now time.Time) {
	r.Outcome, r.Message = outcome, msg
	switch {
	case outcome != OutcomeFailed:
		r.FailedSince = ""
	case r.FailedSince == "":
		r.FailedSince = ts(now)
	}
}

// paused is the record Plan returns when it does not walk rec this
// evaluation (the group is Blocked or Pending, or the move was re-targeted
// back). A wait for the reboot agent ends here: it is credited to the step it
// held, and RebootWaitSince and the wait's Interruption are cleared. The lease
// keeps an in-flight record, so the move can be resumed later; its next wait
// then counts its bound from when it begins, not from a wait of before.
func paused(rec *Record, v View, p Policy) *Record {
	if rec == nil || rec.RebootWaitSince == "" {
		return rec
	}
	c := rec.clone()
	since := c.RebootWaitSince
	c.RebootWaitSince, c.Interruption = "", nil
	ev := evaluator{rec: c, v: v, p: p}
	for _, a := range c.Activity {
		if a.State != StateSucceeded {
			ev.endGateHold(a, since)
			break
		}
	}
	return c
}

// handOver is what a move out of region from takes over from old, the move it
// replaces. A group moves member by member: when old is called back, some
// members already write in from, and others are demoted in old's region and not
// promoted in from yet, whether from's file says so already or not. Promoting
// those without the token of that demotion could lose the last writes of their
// old writer. by is the region that gave each token.
func handOver(g Group, old *Record, from string, v View) (out, by map[string]string) {
	if old == nil {
		return nil, nil
	}
	tokens := old.HandOver
	if old.From != from {
		tokens = old.Tokens
	}
	for _, m := range g.Members {
		tok, f := tokens[m.Key()], v.Files[m.Key()][from].Fields
		if tok == "" {
			tok = old.HandOver[m.Key()] // never promoted where old left from
		}
		if !m.Stateful || tok == "" || f.Primary == from && f.PromotionToken != tok {
			continue
		}
		if out == nil {
			out, by = map[string]string{}, map[string]string{}
		}
		out[m.Key()], by[m.Key()] = tok, old.demotedIn(m, tok)
	}
	return out, by
}

// unpromoted are the members that old, a move to region from because the other
// one was lost, had not promoted there when it was replaced: its file in from may
// name from already while Flux there has not applied it. They are promoted in
// from first, as old would have done, with the token where old knew one
// (handOver): a demotion token in their Cluster's status is of an earlier move.
// Where old knew none the region that wrote them last goes with them, and is
// asked again before that promotion (tokenOf). When old, a move out of from too,
// is replaced before it promoted those in from, they are promoted there first
// still.
func unpromoted(g Group, old *Record, from string, v View) (map[string]Demotion, map[string]LastWriter) {
	if old == nil {
		return nil, nil
	}
	out, last := map[string]Demotion{}, map[string]LastWriter{}
	for _, m := range g.Members {
		k := m.Key()
		f := v.Files[k][from]
		if !m.Stateful || !f.Exists {
			continue
		}
		o, owed := owes(m, old, from, v)
		switch {
		case old.From == from:
			if !owed && (!old.Demotions[k].Restoring || old.LossMode) {
				continue
			}
		case old.To != from || f.Fields.Primary == from && old.did(PhaseDataPrimary, m) || !owed && !old.LossMode:
			continue
		}
		out[k] = Demotion{Restoring: true}
		if owed {
			last[k] = o
		}
	}
	if len(out) == 0 {
		out = nil
	}
	if len(last) == 0 {
		last = nil
	}
	return out, last
}

// did says whether the step phase of m has succeeded in r.
func (r *Record) did(phase string, m Member) bool {
	id := step{phase, m}.id()
	for _, a := range r.Activity {
		if a.ID == id {
			return a.State == StateSucceeded
		}
	}
	return false
}

func (r *Record) clone() *Record {
	c := *r
	c.HandOver, c.HandOverFrom, c.LastWriters = maps.Clone(r.HandOver), maps.Clone(r.HandOverFrom), maps.Clone(r.LastWriters)
	c.Activity = append([]Activity(nil), r.Activity...)
	if r.GateHeld != nil {
		c.GateHeld = map[string]int64{}
		for k, v := range r.GateHeld {
			c.GateHeld[k] = v
		}
	}
	c.Tokens = map[string]string{}
	for k, v := range r.Tokens {
		c.Tokens[k] = v
	}
	if r.Demotions != nil {
		c.Demotions = map[string]Demotion{}
		for k, v := range r.Demotions {
			c.Demotions[k] = v
		}
	}
	if r.Interruption != nil {
		in := *r.Interruption
		c.Interruption = &in
	}
	return &c
}

type evalResult struct {
	commit *Commit
	done   bool
	msg    string
	// interruption names what outside the transition holds this step up.
	interruption *Interruption
}

type evaluator struct {
	g   Group
	rec *Record
	v   View
	p   Policy
}

func (e evaluator) file(m Member, region string) FileView {
	return e.v.Files[m.Key()][region]
}

func (e evaluator) obs(m Member, region string) (MemberStatus, RegionView) {
	rv := e.v.Regions[region]
	return rv.Members[m.Key()], rv
}

func (e evaluator) commit(m Member, region string, f regionfile.TransitionFields, why string) evalResult {
	return evalResult{
		commit: &Commit{Member: m.Key(), App: m.App, Region: region, Fields: f, Reason: why},
		msg:    fmt.Sprintf("committing primary=%s to %s's file (%s)", f.Primary, region, why),
	}
}

func (e evaluator) eval(s step) evalResult {
	from, to := e.rec.From, e.rec.To
	m := s.member
	switch s.phase {
	case PhaseTrafficOff:
		if from == to {
			return evalResult{done: true, msg: "writer already in " + to}
		}
		f := e.file(m, from)
		if !f.Exists {
			return evalResult{done: true, msg: "no file in " + from}
		}
		ms, rv := e.obs(m, from)
		// The old primary's file names the new primary, unless its Cluster has
		// to run a primary first: because the demotion is issued again, or
		// because the move this one replaced had not promoted it there yet.
		// Until then a demotion token in its status is of an earlier demotion:
		// CNPG keeps it until the Cluster is primary again, and promotes with
		// the newest one only.
		d, last := e.rec.Demotions[m.Key()], e.rec.HandOver[m.Key()]
		o, owed := e.rec.LastWriters[m.Key()]
		if last == "" {
			last = o.Token
		}
		restoring := !e.rec.LossMode && (d.Restoring || last != "" || owed)
		fields, why := regionfile.TransitionFields{Primary: to}, "stop traffic and demote in the old primary"
		var note *Interruption
		switch {
		case !restoring:
		case d.Attempts > 0:
			fields.Primary, why = from, fmt.Sprintf("restore the old primary, so that CNPG can demote a running primary (the demotion is issued again, attempt %d of %d)", d.Attempts, ReissueAttempts)
			note = e.reissued(m, from, d)
		default:
			fields, why = regionfile.TransitionFields{Primary: from, PromotionToken: last}, "promote it here first: the move that was replaced had not done so yet, and only a running primary can be demoted"
		}
		want := fields.Primary
		// The writer is demoted only when every other region has read back as
		// demoted. A region that comes back from a loss still runs its primary
		// until its Flux has applied the files: given the token of this
		// demotion before that, it records the token, never follows, and every
		// write made here since is lost while the move reads as done. The same
		// holds where the file already names a third region, for a move that was
		// replaced before that region promoted.
		if m.Stateful && !e.rec.LossMode && (want == to && f.Fields.Primary != to || restoring && rv.Reachable && f.Fields.Primary == from) {
			if why := notDemoted(m, from, to, e.v); why != "" {
				return evalResult{msg: fmt.Sprintf("waiting: the database of %s is demoted in %s only when no other region runs a primary: %s", m.App, from, why), interruption: note}
			}
			// One that answers and whose Flux is behind its file shows a state of
			// before: what it applies next can still make it a primary.
			for _, r := range m.Regions {
				if why := e.unapplied(m, r); r != from && why != "" {
					return evalResult{msg: why, interruption: note}
				}
			}
		}
		if restoring && last != "" && f.Fields.Primary == from {
			// Named with the token already: it stays the newest one until the
			// database has used it.
			if last = e.renew(m, from, last); last != f.Fields.PromotionToken && ms.DB.RunningPrimary == False {
				fields.PromotionToken = last
				r := e.commit(m, from, fields, "promote with the token of the newest demotion")
				r.interruption = note
				return r
			}
			if r := e.takeBack(m, from, last); r != "" {
				res := e.commit(m, from, regionfile.TransitionFields{Primary: r}, "its demotion token is outdated: follow that region again until it is demoted once more")
				res.interruption = note
				return res
			}
		}
		// A region that does not answer is never named the primary.
		if f.Fields.Primary != want && (!restoring || rv.Reachable) {
			if why := e.unapplied(m, from); why != "" {
				return evalResult{msg: why, interruption: note}
			}
			if want == to {
				e.lostHere(m, from, f)
			} else {
				if d.Attempts == 0 && (last == "" || e.outdatedIn(m, last) != "") {
					tok, ok, wait := e.tokenOf(m, from)
					if !ok {
						return wait
					}
					fields.PromotionToken = tok
				}
				if why := e.notYet(m, from, fields.PromotionToken); why != "" {
					return evalResult{msg: why, interruption: note}
				}
			}
			r := e.commit(m, from, fields, why)
			r.interruption = note
			return r
		}
		if e.rec.LossMode {
			return evalResult{done: true, msg: fmt.Sprintf("region %s lost — demotion skipped; it rejoins as a replica from Git when it returns", from)}
		}
		if !rv.Reachable {
			if l, dur := lost(e.v, from, e.p); l {
				if e.mayLeave(from) {
					e.rec.LossMode = true
					if f.Fields.Primary != to {
						// Never promote elsewhere while the lost region's
						// file names another primary: naming itself, it
						// would come back a second writer; naming a third
						// region (a move there was replaced before it
						// promoted), its files would disagree when it is
						// back, and the group would stand Blocked without a
						// writer. Name the new primary there first.
						e.lostHere(m, from, f)
						return e.commit(m, from, regionfile.TransitionFields{Primary: to}, "the old primary's region was lost before its demotion; its file names the new primary again before the promotion")
					}
					return evalResult{done: true, msg: fmt.Sprintf("region %s unreachable for %s — promoting without a demotion token (autoPromoteOnRegionLoss, or the writer promoted away from it)", from, dur.Round(time.Second))}
				}
				return evalResult{msg: fmt.Sprintf("region %s unreachable for %s; autoPromoteOnRegionLoss=false — waiting for the region", from, dur.Round(time.Second)), interruption: note}
			}
			return evalResult{msg: fmt.Sprintf("waiting: region %s not reachable", from), interruption: note}
		}
		if !ms.Observed {
			return evalResult{msg: fmt.Sprintf("waiting: HelmRelease of %s not observed in %s", m.App, from), interruption: note}
		}
		if ms.AppliedPrimary != want {
			return evalResult{msg: fmt.Sprintf("waiting: Flux has not applied primary=%s in %s (live HelmRelease says %q)", want, from, ms.AppliedPrimary), interruption: note}
		}
		if restoring {
			// The demotion is committed only when the old primary's Cluster
			// runs a primary: only a running primary's demotion yields a
			// token, and only then is the token of an earlier one gone. It
			// needs no Cluster whose every instance runs (Ready), also when it
			// is issued again: a group leaves a region where one instance is
			// gone for good.
			if !ms.DB.Found || !ms.DB.Primary || ms.DB.RunningPrimary != True || ms.DB.Switching ||
				ms.DB.DemotionToken != "" || last != "" && ms.DB.LastPromotionToken != last {
				return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster %s in %s to run a primary before its demotion is committed (phase %q)", ms.DB.Cluster, from, ms.DB.Phase), interruption: note}
			}
			if d.Restoring {
				d.Restoring = false
				e.setDemotion(m, d)
			}
			delete(e.rec.HandOver, m.Key()) // handed over
			delete(e.rec.LastWriters, m.Key())
			why := "stop traffic and demote in the old primary"
			if d.Attempts > 0 {
				why += fmt.Sprintf(" (issued again, attempt %d of %d)", d.Attempts, ReissueAttempts)
			}
			r := e.commit(m, from, regionfile.TransitionFields{Primary: to}, why)
			r.interruption = note
			return r
		}
		if m.Stateful {
			if !ms.DB.Found {
				return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster of %s not found in %s", m.App, from)}
			}
			if ms.DB.DemotionToken == "" {
				return e.demotionPending(m, from, ms, d, func(d Demotion) { e.setDemotion(m, d) })
			}
			e.rec.Tokens[m.Key()] = ms.DB.DemotionToken
			msg := fmt.Sprintf("CNPG Cluster %s demoted in %s; demotion token published", ms.DB.Cluster, from)
			if d.Attempts > 0 {
				msg += fmt.Sprintf(" (the demotion was issued %d more time(s))", d.Attempts)
			}
			if d.LostSince != "" || d.Exhausted {
				d.LostSince, d.Exhausted = "", false
				e.setDemotion(m, d)
			}
			return evalResult{done: true, msg: msg}
		}
		if !ms.ReleaseReady {
			return evalResult{msg: fmt.Sprintf("waiting: HelmRelease in %s not Ready: %s", from, ms.ReleaseMessage)}
		}
		return evalResult{done: true, msg: "traffic off in " + from}

	case PhaseDataPrimary:
		f := e.file(m, to)
		if !f.Exists {
			return evalResult{msg: fmt.Sprintf("waiting: no region file for %s in %s (the application-controller commits it from placement)", m.App, to)}
		}
		tok, named := "", f.Fields.Primary == to
		if m.Stateful {
			if from != to {
				tok = e.rec.Tokens[m.Key()]
			}
			if tok == "" {
				tok = e.rec.HandOver[m.Key()]
			}
			if named && tok == "" {
				// Named without a token while the last writer did not answer:
				// that stands, also when it answers now.
				tok = e.rec.LastWriters[m.Key()].Token
			}
			if tok != "" {
				tok = e.renew(m, to, tok)
			}
			if r := e.takeBack(m, to, tok); named && r != "" {
				return e.commit(m, to, regionfile.TransitionFields{Primary: r}, "its demotion token is outdated: follow that region again until it is demoted once more")
			}
			if !named {
				if r := e.outdatedIn(m, tok); r != "" {
					delete(e.rec.Tokens, m.Key()) // the last writer is owed again (tokenOf)
					tok = ""
				}
				if tok == "" {
					t, ok, wait := e.tokenOf(m, to)
					if !ok {
						return wait
					}
					tok = t
				}
				if why := e.notYet(m, to, tok); why != "" {
					return evalResult{msg: why}
				}
			}
		}
		// A writer promoted because its peer region is lost must not wait for
		// a standby there: that is part of the promotion's own commit. The
		// steady state takes it back when the peer follows (standbyFence).
		_, gone := e.standbyGone(m, to)
		want := regionfile.TransitionFields{Primary: to, PromotionToken: tok, PeerStandby: declared(m, to, e.v) && !gone}
		if f.Fields.Primary != to || (tok != "" && f.Fields.PromotionToken != tok) {
			return e.commit(m, to, want, "promote in the new primary")
		}
		ms, rv := e.obs(m, to)
		if !rv.Reachable {
			return evalResult{msg: fmt.Sprintf("waiting: region %s not reachable", to)}
		}
		if !ms.Observed || ms.AppliedPrimary != to {
			return evalResult{msg: fmt.Sprintf("waiting: Flux has not applied primary=%s in %s", to, to)}
		}
		if m.Stateful {
			if !ms.DB.Found {
				return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster of %s not found in %s", m.App, to)}
			}
			if tok != "" && ms.DB.LastPromotionToken != tok {
				return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster %s in %s has not promoted with the demotion token yet (phase %q)", ms.DB.Cluster, to, ms.DB.Phase)}
			}
			// A running primary is enough: the members above it have no writer
			// until this step ends, and an instance that is gone for good
			// would keep the Cluster from ever being Ready. traffic-on asks
			// for Ready.
			if !ms.DB.Primary || !ms.DB.Ready && ms.DB.RunningPrimary != True {
				return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster %s in %s runs no primary yet (phase %q)", ms.DB.Cluster, to, ms.DB.Phase)}
			}
		}
		if !ms.ReleaseReady {
			return evalResult{msg: fmt.Sprintf("waiting: HelmRelease in %s not Ready: %s", to, ms.ReleaseMessage)}
		}
		e.rec.promoted(m)
		return evalResult{done: true, msg: "primary in " + to}

	case PhasePeers:
		var pending []string
		for _, r := range m.Regions {
			if r == from || r == to {
				continue
			}
			f := e.file(m, r)
			if !f.Exists {
				continue
			}
			if f.Fields.Primary != to {
				if why := e.unapplied(m, r); why != "" {
					return evalResult{msg: why}
				}
				return e.commit(m, r, regionfile.TransitionFields{Primary: to}, "peer follows the new primary")
			}
			ms, rv := e.obs(m, r)
			if rv.Reachable && (!ms.Observed || ms.AppliedPrimary != to) {
				pending = append(pending, r)
			}
		}
		if len(pending) > 0 {
			return evalResult{msg: "waiting: Flux has not applied the new primary in " + strings.Join(pending, ", ")}
		}
		return evalResult{done: true, msg: "every peer names " + to}

	case PhaseTrafficOn:
		ms, rv := e.obs(m, to)
		if !rv.Reachable {
			return evalResult{msg: fmt.Sprintf("waiting: region %s not reachable", to)}
		}
		if !ms.ReleaseReady {
			return evalResult{msg: fmt.Sprintf("waiting: HelmRelease in %s not Ready: %s", to, ms.ReleaseMessage)}
		}
		if m.Stateful && (!ms.DB.Primary || !ms.DB.Ready) {
			return evalResult{msg: fmt.Sprintf("waiting: CNPG Cluster %s in %s not a Ready primary", ms.DB.Cluster, to)}
		}
		switch ms.Serving {
		case False:
			return evalResult{msg: fmt.Sprintf("waiting: Application Serving=False in %s", to)}
		case True:
			return evalResult{done: true, msg: "serving in " + to}
		}
		// Unknown because nothing is declared or observable does not hold the
		// move. Unknown because the gateway took no connection does: traffic
		// would go to a region that cannot take it. PhaseTimeout bounds it.
		if ms.ServingReason == serving.ReasonGatewayUnreachable {
			return evalResult{msg: fmt.Sprintf("waiting: no connection to the gateway in %s (Serving=Unknown, %s)", to, ms.ServingReason)}
		}
		return evalResult{done: true, msg: fmt.Sprintf("HelmRelease Ready in %s (Serving not observable from %s's region)", to, to)}
	}
	return evalResult{msg: "unknown phase " + s.phase}
}
