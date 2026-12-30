package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// runRestate brings the statuses of the commit to what the run's results say. The pattern is
// level-triggered reconciliation: it compares the statuses that stand at the commit with the
// results and posts the difference, so a posting that failed is repeated whichever machine it
// failed on, and nobody has to remember the failure.
//
// It also posts once more the status of every context that two or more selected workflows
// share (a job of the same name in each), from the results of the run (results.tsv). The watcher
// of each workflow writes such a status from the states the machine it runs on knows; a workflow
// that ran on another machine (light-remote.sh) is not known there, so the last writer could
// leave a part pending that had ended (9553 at 19:59 UTC on 3 December: "pending
// (test-bootstrap-api success, test-provisioning-service pending)" stood 53 minutes after both
// had ended). run-pr.sh runs it before each ci-gate. A part without a result is pending.
func runRestate(args []string) error {
	fs := flag.NewFlagSet("restate", flag.ContinueOnError)
	selPath := fs.String("select", "", "output of ownci select")
	results := fs.String("results", "", "results.tsv of the run")
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "head commit of the pull request")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *selPath == "" || *results == "" || *sha == "" {
		return fmt.Errorf("usage: ownci restate -select F -results F -sha S")
	}
	all, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	return restate(newPoster(*repo, *sha, *tokenFile, *dry).withLedger(), all, *results)
}

// restate posts what runRestate says, from the ledger, or without one from this run's results.
func restate(p *poster, all []selJob, results string) error {
	states, err := restated(all, results)
	if err != nil {
		return err
	}
	if restateNewest(p, all, results) {
		return settleMarks(p, all, results, p.refused.Load() == 0)
	}
	rs, err := postedResults(all, results)
	if err != nil {
		return err
	}
	starts := map[string][]int64{}
	for _, r := range rs {
		starts[r.Context] = append(starts[r.Context], r.Start)
	}
	at := p.standing()
	for c, st := range states {
		if s, stands := at[c]; at == nil && !p.dry || !mayShare(s, stands, st[0], starts[c]) {
			delete(states, c)
		}
	}
	for c, s := range lostResults(rs, sharedContexts(all), at) {
		states[c] = s
	}
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := p.post(name, states[name][0], states[name][1], ""); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err)
		}
	}
	return settleMarks(p, all, results, false)
}

// standing is the state that stands at the commit for each context; nil when that cannot be read
// (then nothing is known to be missing) and in dry mode, where nothing was posted.
func (p *poster) standing() map[string]commitStatus {
	if p.dry {
		return nil
	}
	all, err := p.latest()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownci: a posting that failed is not looked for:", err)
		return nil
	}
	out := make(map[string]commitStatus, len(all))
	for _, s := range all {
		out[s.Context] = s
	}
	return out
}

// mayCover says whether the result of a try that began at start may be posted over s, what stands
// at the commit. A result that was posted after the try began is left: it may be the newer one of
// another run of the head, and one that did not reach the ledger is known at the commit only. A
// pending status names its try (tryMark): it gives way to that try's own result and to a newer
// one's, never to an older one's. One that names none is left as a result is.
func mayCover(s commitStatus, stands bool, start int64) bool {
	if try := tryOf(s); try > 0 {
		return try <= start
	}
	posted, err := time.Parse(time.RFC3339, s.Updated)
	return !stands || err == nil && posted.UnixMilli() < start
}

// severalParts is the beginning of a description made from two parts or more (contextState,
// aggregate): "pending (a success, b pending)".
var severalParts = regexp.MustCompile(`^(success|pending|failure|error) \([^ ,()]+ (success|pending|failure|error), `)

// lostResults is, for a run without a ledger, the state and description of every result of a
// context of one workflow that the commit does not show and that may be posted (mayCover); of
// several results of one context the worst. A status made from the parts of several workflows is
// left when this result is no red: a run of one of them by name does not know the others.
func lostResults(rs []result, shared map[string][]string, at map[string]commitStatus) map[string][2]string {
	out := map[string][2]string{}
	if at == nil {
		return out
	}
	worst := map[string]result{}
	for _, r := range rs {
		if w, ok := worst[r.Context]; !ok || stateRank[r.State] > stateRank[w.State] {
			worst[r.Context] = r
		}
	}
	for _, r := range worst {
		s, stands := at[r.Context]
		if len(shared[r.Context]) > 0 || r.State == "pending" || stands && s.State == r.State {
			continue
		}
		if stateRank[r.State] < stateRank["failure"] && severalParts.MatchString(s.Description) {
			continue
		}
		if mayCover(s, stands, r.Start) {
			out[r.Context] = [2]string{r.State, r.State + " (posted again at the end of the run); log " + filepath.Base(r.Log)}
		}
	}
	return out
}

// postedResults is every result of the run that has a status at the commit, under the name of that
// status: the rows (latestResults), and a matrix job that was never expanded, whose status stands
// under the template of its name.
func postedResults(all []selJob, results string) ([]result, error) {
	rs, unexpanded, err := readResults(results)
	if err != nil {
		return nil, err
	}
	for _, r := range unexpanded {
		for _, j := range all {
			if j.File == r.Workflow && j.ID == r.Job {
				r.Context = j.Name
				rs = append(rs, r)
				break
			}
		}
	}
	return rs, nil
}

// restateNewest records every result of the run in the commit's ledger (a watcher on a machine
// that does not reach the ledger could not) and posts from it the contexts this run may have left
// wrong: the shared ones, those of which another run of the head has the newer result, and those
// whose status is not what the ledger says, because a posting failed. A result that stands and is
// neither in the ledger nor this run's own is another run's that did not reach the ledger: it is
// left when it was posted after the newest try the ledger knows began (mayCover). A green is never
// left when the newest result in the ledger is no green, whichever run has that: which of the two
// is the newer cannot be known, and only a red is safe to be wrong about (settleMarks relies on it:
// after this no green stands that the ledger does not have). A pending of a try newer than
// every one the ledger knows is always left, also of a shared context: that try still runs.
func restateNewest(p *poster, all []selJob, results string) bool {
	if p.led == nil {
		return false
	}
	rs, err := postedResults(all, results)
	if err != nil {
		return false
	}
	shared := sharedContexts(all)
	own := map[string]int64{}
	said := map[string]bool{} // context + "\t" + state: this run's own results
	var mine []share
	for _, r := range rs {
		if r.Start == 0 {
			continue
		}
		desc := ""
		if r.State == "pending" {
			desc = withTry("no result yet", r.Start)
		}
		mine = append(mine, share{r.Context, r.Workflow, r.Start, r.State, desc})
		own[r.Context+"\t"+r.Workflow] = r.Start
		said[r.Context+"\t"+r.State] = true
	}
	others := func(c string) map[string]string {
		out := map[string]string{}
		for _, f := range shared[c] {
			out[f] = ""
		}
		return out
	}
	standing := sync.OnceValue(func() map[string]commitStatus {
		at := p.standing()
		if at == nil && !p.dry {
			p.refused.Add(1) // an older green may stand and is not seen: the marks stay
		}
		return at
	})
	return p.postNewest(mine, others, func(c string, parts []share) bool {
		at := standing()
		s, stands := at[c]
		overtaken, newest := false, int64(0)
		for _, e := range parts {
			newest = max(newest, e.Start)
		}
		if tryOf(s) > newest {
			return false
		}
		if len(shared[c]) > 0 {
			return true
		}
		for _, e := range parts {
			if start, ok := own[c+"\t"+e.Workflow]; !ok || e.Start != start {
				overtaken = true
			}
		}
		state, _ := contextState(parts, nil, "")
		switch {
		case at == nil || s.State == state:
			return overtaken
		case len(parts) != 1 || overtaken && said[c+"\t"+s.State]:
			return true
		case s.State == "success":
			return true
		default:
			return mayCover(s, stands, parts[0].Start)
		}
	})
}

// restated is the state and description of every shared context, from the latest try of each of
// its parts (latestResults): a part with no line of that try is pending, so restate never raises
// what a watcher wrote.
func restated(all []selJob, results string) (map[string][2]string, error) {
	shared := sharedContexts(all)
	out := map[string][2]string{}
	if len(shared) == 0 {
		return out, nil
	}
	rs, err := latestResults(results)
	if err != nil {
		return nil, err
	}
	last := map[string]string{} // workflow + "\t" + context -> its state in the latest try
	for _, r := range rs {
		last[r.Workflow+"\t"+r.Context] = r.State
	}
	for name, wfs := range shared {
		st, d := aggregate(name, wfs, last)
		out[name] = [2]string{st, d}
	}
	return out, nil
}

// sharedContexts maps each job name that two or more selected workflows have (a context they
// share; matrix jobs, whose names hold values, are left out) to those workflow files.
func sharedContexts(all []selJob) map[string][]string {
	files := map[string]map[string]bool{}
	for _, j := range all {
		if len(j.MatrixKeys) > 0 || strings.Contains(j.Name, "${{") {
			continue
		}
		if files[j.Name] == nil {
			files[j.Name] = map[string]bool{}
		}
		files[j.Name][j.File] = true
	}
	out := map[string][]string{}
	for n, fs := range files {
		if len(fs) < 2 {
			continue
		}
		for f := range fs {
			out[n] = append(out[n], f)
		}
		sort.Strings(out[n])
	}
	return out
}

// stateRank orders the states of a status from good to bad.
var stateRank = map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}

// aggregate is the state of a shared context: the worst of its parts (failure or error, then
// pending, then success; a part without a state is pending) and a description naming each.
func aggregate(name string, wfs []string, state map[string]string) (string, string) {
	agg, parts := "success", []string{}
	for _, f := range wfs {
		s := state[f+"\t"+name]
		if s == "" {
			s = "pending"
		}
		if stateRank[s] > stateRank[agg] {
			agg = s
		}
		parts = append(parts, strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".yml")+" "+s)
	}
	return agg, fmt.Sprintf("%s (%s)", agg, strings.Join(parts, ", "))
}
