package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// runRestate posts once more the status of every context that two or more selected workflows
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
	states, err := restated(all, *results)
	if err != nil {
		return err
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry).withLedger()
	if restateNewest(p, all, *results) {
		return nil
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
	return nil
}

// restateNewest records every result of the run in the commit's ledger (a watcher on a machine
// that does not reach the ledger could not) and posts from it the contexts this run may have left
// wrong: the shared ones, and those of which another run of the head has the newer result.
func restateNewest(p *poster, all []selJob, results string) bool {
	if p.led == nil {
		return false
	}
	rs, unexpanded, err := readResults(results)
	if err != nil {
		return false
	}
	// A matrix job that was never expanded has its status under the template of its name.
	for _, r := range unexpanded {
		for _, j := range all {
			if j.File == r.Workflow && j.ID == r.Job {
				r.Context = j.Name
				rs = append(rs, r)
				break
			}
		}
	}
	shared := sharedContexts(all)
	own := map[string]int64{}
	var mine []share
	for _, r := range rs {
		if r.Start == 0 {
			continue
		}
		mine = append(mine, share{r.Context, r.Workflow, r.Start, r.State, ""})
		own[r.Context+"\t"+r.Workflow] = r.Start
	}
	others := func(c string) map[string]string {
		out := map[string]string{}
		for _, f := range shared[c] {
			out[f] = ""
		}
		return out
	}
	return p.postNewest(mine, others, func(c string, parts []share) bool {
		for _, e := range parts {
			if s, ok := own[c+"\t"+e.Workflow]; !ok || e.Start != s {
				return true
			}
		}
		return len(shared[c]) > 0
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

// aggregate is the state of a shared context: the worst of its parts (failure or error, then
// pending, then success; a part without a state is pending) and a description naming each.
func aggregate(name string, wfs []string, state map[string]string) (string, string) {
	rank := map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}
	agg, parts := "success", []string{}
	for _, f := range wfs {
		s := state[f+"\t"+name]
		if s == "" {
			s = "pending"
		}
		if rank[s] > rank[agg] {
			agg = s
		}
		parts = append(parts, strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".yml")+" "+s)
	}
	return agg, fmt.Sprintf("%s (%s)", agg, strings.Join(parts, ", "))
}
