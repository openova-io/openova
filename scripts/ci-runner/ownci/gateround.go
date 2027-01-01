package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The gate judges the round, not the page: GitHub's list of statuses says what was written, never
// what is missing. A check whose first pending was refused has no status there, or the green of an
// earlier round. So the gate takes the jobs that were selected for the head from the run's own
// folder and is success only when each of them ended green, in the results of this machine and in
// its status. Both are files and one read of the statuses that is made anyway: no call more. The one
// exception is a job the run recorded as skipped (skip.go).

// waitLimit is how long a try may be without a result: longer than a workflow may take together
// with its wait for a machine.
const waitLimit = 12 * time.Hour

// headRound is what this machine knows of the checks of one head.
type headRound struct {
	jobs []selJob // every job selected for the head
	runs []ranRun // the runs of the head on this machine, the newest first
}

// ranRun is one run folder: the workflows it took on, those it skipped, and the results it has so far.
type ranRun struct {
	files   map[string]bool
	skipped map[string]bool
	results []result
	lost    bool // began before the limit: what has no result there gets none any more
}

// readRound reads the round of a head from the selection of one of its runs (run-pr.sh:
// selection-all.tsv, the whole selection, also in the folder of a run of named workflows) and from
// the run folders beside it. A workflow of the head may have run in another folder than the one that
// asks: a held install and relight.sh have a run of their own. Runs that began before the limit
// (Unix milliseconds) are over, whatever they lack.
func readRound(selection string, limit int64) (*headRound, error) {
	jobs, err := readSelection(selection)
	if err != nil {
		return nil, err
	}
	folders, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(selection)), "run-*"))
	if err != nil {
		return nil, err
	}
	slices.Sort(folders) // the names carry the time
	slices.Reverse(folders)
	rd := &headRound{jobs: jobs}
	for _, f := range folders {
		// run-pr.sh writes the event directly before it posts and runs anything: a folder without one
		// only listed the selection (OWNCI_SELECT_ONLY), or died before it took a check on.
		if _, err := os.Stat(filepath.Join(f, "event.json")); errors.Is(err, os.ErrNotExist) {
			continue
		}
		own, err := readSelection(filepath.Join(f, "selection.tsv"))
		if err != nil {
			return nil, err
		}
		rs, err := postedResults(own, filepath.Join(f, "results.tsv"))
		if err != nil {
			return nil, err
		}
		skipped, err := skippedIn(f)
		if err != nil {
			return nil, err
		}
		r := ranRun{files: map[string]bool{}, skipped: skipped, results: rs, lost: runStart(f) < limit}
		for _, j := range own {
			r.files[j.File] = true
		}
		rd.runs = append(rd.runs, r)
	}
	return rd, nil
}

// results are the results of a job in the newest run that took its workflow on; none when that run
// has none yet, whatever an older one has, and when no run here took it on. A run that is lost is
// passed over where it has no result, as its wait is in the ledger (settle). skipped: the newest run
// that says anything of the workflow skipped it, so nothing is to be waited for; a run that took it on
// did not skip it, whatever else it recorded.
func (rd *headRound) results(j selJob) (out []result, skipped bool) {
	for _, run := range rd.runs {
		if !run.files[j.File] {
			if run.skipped[j.File] {
				return nil, true
			}
			continue
		}
		out = nil
		open := false
		for _, r := range run.results {
			if j.has(r) {
				out = append(out, r)
				open = open || r.State == "pending"
			}
		}
		if run.lost && (open || len(out) == 0) {
			continue
		}
		return out, false
	}
	return nil, false
}

// leftOut are the contexts that are not judged: the skipped jobs and the marks of their workflows. One
// that a judged job has too is judged.
func (rd *headRound) leftOut() map[string]bool {
	out := map[string]bool{}
	var judged []string
	for _, j := range rd.jobs {
		if _, skipped := rd.results(j); skipped {
			out[j.Name], out[markContext(j.File)] = true, true
		} else {
			judged = append(judged, j.Name)
		}
	}
	for _, n := range judged {
		delete(out, n)
	}
	return out
}

// verdict judges the round by the statuses of the head. A selected job without a status or without a
// result is pending, one whose status or result is red is red. A status of no selected job counts for
// nothing and is named when it is no success, but for those the runner writes about the head itself
// ("ownci secret-leak", the marks of unrecorded.go): they say that a green cannot be believed.
func (rd *headRound) verdict(self string, all []commitStatus) (string, string) {
	left := rd.leftOut()
	at := map[string]string{}
	for _, s := range all {
		at[s.Context] = s.State
	}
	t := tally{states: map[string]string{}}
	for _, j := range rd.jobs {
		rs, skipped := rd.results(j)
		if skipped {
			continue
		}
		if len(rs) == 0 {
			t.add(j.Name, "pending")
			t.add(j.Name, at[j.Name])
		}
		for _, r := range rs {
			t.add(r.Context, r.State)
			t.add(r.Context, at[r.Context])
		}
	}
	for _, s := range all {
		_, judged := t.states[s.Context]
		switch {
		case s.Context == self || judged:
		case left[s.Context]:
			t.side = append(t.side, s.Context+" "+s.State)
		case strings.HasPrefix(s.Context, "ownci "):
			t.add(s.Context, s.State)
		case s.State != "success":
			t.strange = append(t.strange, s.Context+" "+s.State)
		}
	}
	return t.verdict()
}

// unknownRound judges a head whose selection the gate does not have: a run of an older run-pr.sh, or
// end-run.sh. A red is a red, but nobody can say that no check is missing: never success.
func unknownRound(self string, all []commitStatus) (string, string) {
	state, desc := gateVerdict(self, all)
	if state == "success" {
		return "pending", "the round's selection is not known, a check may be missing: run this head again"
	}
	return state, desc
}

// judgeOf is the verdict of a gate that was given this selection.
func judgeOf(selection, self string, limit int64) func([]commitStatus) (string, string) {
	return func(all []commitStatus) (string, string) {
		if selection == "" {
			return unknownRound(self, all)
		}
		rd, err := readRound(selection, limit)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ownci: the round of the head cannot be read:", err)
			return unknownRound(self, all)
		}
		return rd.verdict(self, all)
	}
}
