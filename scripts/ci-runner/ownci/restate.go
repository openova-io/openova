package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// runRestate posts once more the status of every context that two or more workflows of the
// head's selection share (a job of the same name in each) and that this run has a part of, from
// the results of the run (results.tsv). The watcher of each workflow writes such a status from
// the states the machine it runs on knows; a workflow that ran on another machine
// (light-remote.sh) is not known there, so the last writer could leave a part pending that had
// ended (9553 at 19:59 UTC on 3 December: "pending (test-bootstrap-api success,
// test-provisioning-service pending)" stood 53 minutes after both had ended). run-pr.sh runs it
// before each ci-gate. A part of this run without a result is pending; a part this run does not
// run (a run of some of the head's workflows, started by hand: run-pr.sh <pr> <workflow>) is its
// result of the head's earlier runs (-earlier), error when they give none. A post that failed
// makes it exit 1 after it tried them all (postFailures).
func runRestate(args []string) error {
	fs := flag.NewFlagSet("restate", flag.ContinueOnError)
	selPath := fs.String("select", "", "this run's selection (the workflows it runs)")
	headSel := fs.String("head-select", "", "the head's whole selection (run-pr.sh: selection-head.tsv): a context is shared among all its workflows (default: -select)")
	earlierPath := fs.String("earlier", "", "the results of the head's earlier runs of the workflows this run does not run (ownci earlier)")
	prNum := fs.String("pr", "", "the pull request (0 or none: main's head), for the command a part that is a runner's error names to run its workflow again by hand")
	results := fs.String("results", "", "results.tsv of the run")
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "head commit of the pull request")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *selPath == "" || *results == "" || *sha == "" {
		return fmt.Errorf("usage: ownci restate -select F -results F -sha S [-head-select F -earlier F -pr N]")
	}
	run, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	var head []selJob
	if *headSel != "" {
		if head, err = readSelection(*headSel); err != nil {
			return err
		}
	}
	states, err := restated(run, head, *results, *earlierPath, *prNum)
	if err != nil {
		return err
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	var failed []string
	for _, name := range names {
		if err := p.post(name, states[name][0], states[name][1], ""); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err)
			failed = append(failed, name)
		}
	}
	return postFailures(failed)
}

// restated is the state and description of every context the head's selection shares (head;
// nil: run's) that this run has a part of: each part of this run is its latest try in this run
// (latestResults; pending when that try has no line of it), so restate never raises what a
// watcher wrote; each part this run does not run is its result of the head's earlier runs
// (earlierPath, ownci earlier), and error of the runner when those give none, never success
// and never left out. A context with no part in this run is left as the run that ran its parts
// wrote it.
// A part that is a runner's error (error, or no result) keeps runnerErrorNote and the command
// that runs its workflow again by hand (pr; runnerNote) in the description.
func restated(run, head []selJob, results, earlierPath, pr string) (map[string][2]string, error) {
	if head == nil {
		head = run
	}
	shared := sharedContexts(head)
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
	inRun := workflowsOf(run)
	before := readEarlier(earlierPath)
	for name, wfs := range shared {
		state := map[string]string{}
		mine := false
		for _, f := range wfs {
			k := f + "\t" + name
			if inRun[f] {
				mine = true
				if s, ok := last[k]; ok {
					state[k] = s
				}
				continue
			}
			state[k] = before.state(k)
		}
		if !mine {
			continue
		}
		st, d := aggregate(name, wfs, state)
		if note := runnerNote(name, wfs, state, pr); note != "" {
			// The note names the parts without a result: in the list they are plain error.
			_, parts := aggregateParts(name, wfs, state, "error")
			d = fitShared(st, parts, note)
		}
		out[name] = [2]string{st, d}
	}
	return out, nil
}

// workflowsOf is the set of the workflow files of a selection.
func workflowsOf(sel []selJob) map[string]bool {
	out := map[string]bool{}
	for _, j := range sel {
		out[j.File] = true
	}
	return out
}

// noResult is the state of a part of a shared context that this run does not run and whose
// result the head's earlier runs do not give (no line of it, or no file of them): an error of
// the runner, and the context is never success from the other parts alone.
const noResult = "no result"

// noResultNote names such a part in a shared context's description.
const noResultNote = "error (the runner has no result of it for this head)"

// earlierResults are the results of a head's earlier runs of the workflows a run does not run
// (ownci earlier; run-pr.sh's earlier.tsv), by workflow + "\t" + context: the state of the
// latest try of each.
type earlierResults map[string]string

// readEarlier reads the file of ownci earlier; a file that is not there or cannot be read gives
// no result of any part (nil), and a line of no known state none of its part.
func readEarlier(path string) earlierResults {
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	rs, err := latestResults(path)
	if err != nil {
		return nil
	}
	out := earlierResults{}
	for _, r := range rs {
		switch r.State {
		case "success", "pending", "failure", "error":
			out[r.Workflow+"\t"+r.Context] = r.State
		}
	}
	return out
}

// state is the state of a part (workflow + "\t" + context) in the head's earlier runs, noResult
// when they give none.
func (e earlierResults) state(k string) string {
	if s, ok := e[k]; ok && s != "" {
		return s
	}
	return noResult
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
// pending, then success; a part without a known state is pending, one with noResult error) and a
// description naming each.
func aggregate(name string, wfs []string, state map[string]string) (string, string) {
	agg, parts := aggregateParts(name, wfs, state, noResultNote)
	return agg, fmt.Sprintf("%s (%s)", agg, strings.Join(parts, ", "))
}

// aggregateParts is aggregate's state and its parts, "<name> <label>"; a part with noResult is
// labelled none.
func aggregateParts(name string, wfs []string, state map[string]string, none string) (string, []string) {
	rank := map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}
	agg, parts := "success", []string{}
	for _, f := range wfs {
		s := state[f+"\t"+name]
		label := s
		switch s {
		case "success", "pending", "failure", "error":
		case noResult:
			s, label = "error", none
		default:
			s, label = "pending", "pending"
		}
		if rank[s] > rank[agg] {
			agg = s
		}
		parts = append(parts, strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".yml")+" "+label)
	}
	return agg, parts
}

// runnerNote is the description of the parts of a shared context that are a runner's error (an
// error in results.tsv is only ever the runner's: runnerErr, a full disk; or no result of the
// head): runnerErrorNote, those parts, and the command that runs their workflows again by hand
// (byHandOf). "" when no part is.
func runnerNote(name string, wfs []string, state map[string]string, pr string) string {
	var errs, none, files []string
	for _, f := range wfs {
		n := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".yaml"), ".yml")
		switch state[f+"\t"+name] {
		case "error":
			errs = append(errs, n)
		case noResult:
			none = append(none, n)
		default:
			continue
		}
		files = append(files, f)
	}
	var cause []string
	if len(errs) > 0 {
		cause = append(cause, "in "+strings.Join(errs, ", "))
	}
	if len(none) > 0 {
		cause = append(cause, "no result of "+strings.Join(none, ", ")+" for this head")
	}
	if len(files) == 0 {
		return ""
	}
	return runnerErrorDesc(strings.Join(cause, "; "), byHandOf(pr, "pull_request", "", files...))
}

// runEarlier prints, in the form of results.tsv, what the head's earlier runs recorded of each
// workflow of the head's selection (-head-select) that this run (-select) does not run: the
// lines of that workflow in the results.tsv of the newest other run folder of the head
// (<head>/run-<UTC time>-<pid>, -head) that has a line of it. run-pr.sh writes it as
// earlier.tsv before its workflows start, for ownci watch and ownci restate. Every run of a head
// runs on the head's machine, and light-remote.sh appends each workflow that ran on another
// machine to that run's results.tsv when it ends; each try's lines carry its number
// (latestResults reads the latest). A run started by hand (run-pr.sh <pr> <workflow>, the command
// a runner's error names) once the head's run has ended reads that run's results whole; one
// started while it goes on reads what it has written so far, where a part with no line is pending
// or has no result, never success. A workflow none of them has a line of is not printed, and its
// parts are then error of the runner; a results.tsv that cannot be read ends this with an error,
// and run-pr.sh then writes no file: every such part is error.
func runEarlier(args []string) error {
	fl := flag.NewFlagSet("earlier", flag.ContinueOnError)
	headDir := fl.String("head", "", "the head's folder (/var/lib/ci/<pr>/<sha>)")
	runDir := fl.String("run", "", "this run's folder, not read")
	selPath := fl.String("select", "", "this run's selection")
	headSel := fl.String("head-select", "", "the head's whole selection")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *headDir == "" || *runDir == "" || *selPath == "" || *headSel == "" {
		return fmt.Errorf("usage: ownci earlier -head D -run R -select F -head-select F")
	}
	run, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	head, err := readSelection(*headSel)
	if err != nil {
		return err
	}
	inRun := workflowsOf(run)
	var wfs []string
	for f := range workflowsOf(head) {
		if !inRun[f] {
			wfs = append(wfs, f)
		}
	}
	lines, err := earlierLines(*headDir, *runDir, wfs)
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	return nil
}

// earlierLines are the lines of each workflow of wfs in the newest results.tsv of the head's run
// folders (runDir left out) that has a line of it.
func earlierLines(headDir, runDir string, wfs []string) ([]string, error) {
	want := map[string]bool{}
	for _, f := range wfs {
		want[f] = true
	}
	if len(want) == 0 {
		return nil, nil
	}
	runs, err := filepath.Glob(filepath.Join(headDir, "run-*", "results.tsv"))
	if err != nil {
		return nil, err
	}
	// run-<UTC time>-<pid>: the newest first.
	sort.Sort(sort.Reverse(sort.StringSlice(runs)))
	var out []string
	for _, p := range runs {
		if filepath.Clean(filepath.Dir(p)) == filepath.Clean(runDir) {
			continue
		}
		lines, err := readLines(p)
		if err != nil {
			return nil, fmt.Errorf("the results of the earlier run %s: %w", filepath.Dir(p), err)
		}
		found := map[string]bool{}
		for _, l := range lines {
			if wf, _, _ := strings.Cut(l, "\t"); want[wf] {
				found[wf] = true
				out = append(out, l)
			}
		}
		for wf := range found {
			delete(want, wf)
		}
		if len(want) == 0 {
			break
		}
	}
	return out, nil
}
