package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// A run that reports without the ledger posts onto a last-writer-wins register and nobody can say
// afterwards whether an older run's green lies over its red. So the fact itself is a status of the
// commit, one for each workflow, under a context of its own that no job posts to:
//
//	ownci ledger (<workflow file>)   pending   a try reports without the ledger and goes on
//	                                 error     the run ended and the ledger still lacks its results
//	                                 success   the results are in the ledger, and were posted from it
//
// The gate counts it as it counts every status: it cannot be success while a result is unknown. The
// description carries the start of the try (tryMark), the same version the ledger orders by. A mark
// is ended only by a try that began at the same time or later and whose results the ledger has: the
// run's own end when the ledger answers then, else a run again of that workflow. It is one for each
// workflow because a run again may be of one workflow: that says nothing about the others.
//
// A mark is read and then written, which is not one step: two runs of one head that both lose the
// ledger and post their marks within the same second may leave the older mark.

// unrecorded is the state of the line in results.tsv of a try that reported without the ledger. It
// names no context and no job, as the lines "start" and "end", so it is no row (readResults). The
// end of the run knows by it what is not in the ledger, also when the mark itself was refused.
const unrecorded = "unrecorded"

func markContext(workflow string) string { return ledgerMark + " (" + workflow + ")" }

// The runner's own marks: what it writes about the head itself and not as the result of a job.
const (
	ledgerMark = "ownci ledger"
	leakMark   = "ownci secret-leak" // leak-check.sh
)

// markLike is the mark that the name of a job begins like; "" when it begins like none. A job of such a
// name would write over the mark: its green would end a leak that was found. GitHub holds two contexts
// that differ in upper and lower case for one. Of a name with an expression only the text before it is
// known here; where that is the beginning of a mark, the values may complete it.
func markLike(name string) string {
	fixed, _, open := strings.Cut(strings.ToLower(name), "${{")
	for _, m := range []string{ledgerMark, leakMark} {
		if strings.HasPrefix(fixed, m) || open && strings.HasPrefix(m, fixed) {
			return m
		}
	}
	return ""
}

// mark posts that a try of the workflow reports without the ledger. It looks at the commit at every
// such report: the end of a newer run may have ended the mark while this one works, and this one may
// be killed before its own end. The mark of a try that began later is left (outlasts): what ends
// that one ends this one too. A failure is repeated at the next report.
func (p *poster) mark(workflow string, start int64) {
	p.markMu.Lock()
	defer p.markMu.Unlock()
	if p.dry || p.cancelled.Load() {
		return
	}
	at := p.standing()
	if at == nil {
		return
	}
	c := markContext(workflow)
	if s, ok := at[c]; !ok || s.State == "success" || tryIn(s.Description) != start && !outlasts(s, start) {
		if err := p.post(c, "pending", withTry("this run does not reach the ledger: its results are not safe from an older run's until it ends", start), ""); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err)
		}
	}
}

// outlasts says that s, a mark that is open, is not ended or replaced by a try that began at start:
// it is of a newer try, or it names none (end-run.sh made it an error) and was posted after start.
func outlasts(s commitStatus, start int64) bool {
	if try := tryIn(s.Description); try > 0 {
		return try > start
	}
	return !mayCover(s, true, start)
}

// reportedAlone says that a report of this watcher did not reach the ledger: at the commit (mark)
// and in the run's results.
func (w *watcher) reportedAlone() {
	if w.p.dry {
		return
	}
	if !w.alone {
		w.alone = true
		w.result("", "", unrecorded, 0, "")
	}
	w.p.mark(w.workflow, w.began)
}

// settleMarks ends, at the end of a run, the marks of its workflows that have a result of every
// job; one that still runs keeps its mark. recorded: the ledger has every result of the run and
// no posting from it was refused. Then no green stands that the ledger does not have
// (restateNewest), and every mark of this try or an older one ends. Else a workflow that reported
// without the ledger, or has such a mark, is an error.
func settleMarks(p *poster, all []selJob, results string, recorded bool) error {
	if p.dry {
		return nil
	}
	rs, err := postedResults(all, results)
	if err != nil {
		return err
	}
	lines, err := readLines(results)
	if err != nil {
		return err
	}
	alone := map[string]bool{}
	for _, l := range lines {
		if f := strings.Split(l, "\t"); len(f) > 2 && f[2] == unrecorded {
			alone[f[0]] = true
		}
	}
	start, runs := map[string]int64{}, map[string]bool{}
	var files []string
	for _, r := range rs {
		if _, ok := start[r.Workflow]; !ok {
			files = append(files, r.Workflow)
		}
		start[r.Workflow] = max(start[r.Workflow], r.Start)
		if r.State == "pending" {
			runs[r.Workflow] = true
		}
	}
	slices.Sort(files)
	at := p.standing()
	for _, f := range files {
		if start[f] == 0 || runs[f] || len(unjudged(all, rs, f)) > 0 {
			continue
		}
		c := markContext(f)
		s, stands := at[c]
		open := stands && s.State != "success"
		if open && outlasts(s, start[f]) {
			continue
		}
		state, desc := "", ""
		switch {
		case recorded && open:
			state, desc = "success", "the results are in the ledger"
		case !recorded && (open || alone[f]) && (s.State != "error" || tryIn(s.Description) != start[f]):
			state, desc = "error", "results of this run are not in the ledger, an older green may stand over a red: run this workflow again"
		default:
			continue
		}
		if err := p.post(c, state, withTry(desc, start[f]), ""); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err)
		}
	}
	return nil
}

// mayShare says whether a run without the ledger may post state, made from its own parts that
// began at starts, over s, what stands at the commit for a context several workflows share. A red
// is always posted. Anything else leaves a pending that is of no try of this run and newer than one
// of its parts, and a red that was posted after one of its parts began (mayCover): it may be a newer
// run's.
func mayShare(s commitStatus, stands bool, state string, starts []int64) bool {
	if !stands || stateRank[state] == stateRank["failure"] || len(starts) == 0 {
		return true
	}
	if try := tryOf(s); try > 0 {
		return slices.Contains(starts, try) || try <= slices.Min(starts)
	}
	return stateRank[s.State] != stateRank["failure"] || mayCover(s, stands, slices.Min(starts))
}
