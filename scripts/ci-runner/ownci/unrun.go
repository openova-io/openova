package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// stoppedCode is the exit code of a workflow that was stopped (TERM). Stopped together with its run
// or on this machine (a newer head, relight.sh, stop-installs.sh), whoever stopped it answers for
// its jobs. Stopped on another machine alone, its run goes on and nobody else answers for them:
// light-remote.sh then leaves stoppedThere, whose text is the reason their statuses give.
const stoppedCode = 143

func stoppedThere(run, wf string) string {
	b, err := os.ReadFile(filepath.Join(run, ".stopped-"+stem(wf))) // #nosec G304 -- a file of the run folder
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// runUnrun is called by run-pr.sh after every workflow of a round has ended. A workflow that ends
// without a result for a job it was selected for (it died before act ran, or its results never
// came back from the other machine) left that job's status "pending: queued" for good, and the
// round said "ok". Each such job gets the final state error here, with the reason in the words of
// the workflow's own output, and the command ends unsuccessfully, so that the round's log says
// "failed". A workflow whose every job is judged is left as it is.
func runUnrun(args []string) error {
	fl := flag.NewFlagSet("unrun", flag.ContinueOnError)
	run := fl.String("run", "", "the run folder (selection.tsv, results.tsv, out-<workflow>.txt)")
	wf := fl.String("workflow", "", "file name of the workflow under .github/workflows")
	code := fl.Int("code", 0, "exit code of the workflow's run")
	repo := fl.String("repo", "openova-io/openova", "owner/name")
	sha := fl.String("sha", "", "head commit of the pull request")
	tokenFile := fl.String("token-file", "/root/.config/ownci/token", "file with the token")
	runner := fl.String("runner", machineName(), "name of this machine")
	dry := fl.Bool("dry", false, "print the statuses, do not post them")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *run == "" || *wf == "" || *sha == "" {
		return fmt.Errorf("usage: ownci unrun -run D -workflow W -code N -sha S")
	}
	return unrun(newPoster(*repo, *sha, *tokenFile, *dry).withLedger(), *run, *wf, *runner, *code)
}

func unrun(p *poster, run, wf, runner string, code int) error {
	there := ""
	if code == stoppedCode {
		there = stoppedThere(run, wf)
	}
	if _, err := os.Stat(filepath.Join(run, "stopped")); err == nil || (code == stoppedCode && there == "") {
		return nil
	}
	all, err := readSelection(filepath.Join(run, "selection.tsv"))
	if err != nil {
		return err
	}
	results := filepath.Join(run, "results.tsv")
	rs, unexpanded, err := readResults(results)
	if err != nil {
		return err
	}
	started, try, began, err := triesOf(results, wf)
	if err != nil {
		return err
	}
	type open struct {
		job     selJob
		context string
	}
	var left []open
	judged := append([]result{}, rs...)
	for _, r := range unexpanded {
		if r.State != "pending" {
			judged = append(judged, r)
		}
	}
	for _, j := range unjudged(all, judged, wf) {
		left = append(left, open{j, j.Name})
	}
	// A context an earlier try judged and the latest one did not (latestResults: pending).
	for _, r := range rs {
		if r.Workflow != wf || r.State != "pending" {
			continue
		}
		o := open{selJob{File: wf}, r.Context}
		for _, j := range all {
			if j.File == wf && len(unjudged([]selJob{j}, []result{r}, wf)) == 0 {
				o.job = j
				break
			}
		}
		left = append(left, o)
	}
	if len(left) == 0 {
		return nil
	}
	if began == 0 {
		began = runStart(run)
	}

	out := filepath.Join(run, "out-"+stem(wf)+".txt")
	lines, err := readLines(out)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	desc := "the workflow did not run: " + firstWords(lines, code)
	if started {
		desc = fmt.Sprintf("the workflow ended (exit %d) without judging this job: %s", code, lastWords(lines))
	}
	if there != "" {
		desc = there
	}
	logdir := filepath.Dir(run)
	if err := os.MkdirAll(filepath.Join(logdir, "state"), 0o750); err != nil {
		return err
	}
	w := &watcher{p: p, logdir: logdir, results: results, workflow: wf, runner: runner, shared: sharedContexts(all), try: try, began: began}
	for i := range left {
		o := &left[i]
		e := &entry{job: &o.job, context: o.context, unexpanded: o.job.matrix() && o.context == o.job.Name}
		w.result(o.job.ID, e.row(), "error", 0, out)
		w.report(e, "error", desc)
	}
	return fmt.Errorf("%s: %d job(s) had no final state and got error: %s", wf, len(left), desc)
}

// triesOf says whether act was started for this workflow in this run folder (results.tsv has a
// line of it), the number of its latest try, which the lines written here carry, and when that try
// started (0: not known).
func triesOf(results, wf string) (started bool, try int, began int64, err error) {
	lines, err := readLines(results)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, 0, 0, err
	}
	try = 1
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) < 3 || f[0] != wf {
			continue
		}
		started = true
		if len(f) > 5 {
			if n, err := strconv.Atoi(f[5]); err == nil && n >= try {
				if n > try {
					try, began = n, 0
				}
				if len(f) > 7 {
					began, _ = strconv.ParseInt(f[7], 10, 64)
				}
			}
		}
	}
	return started, try, began, nil
}

// runStart is when the run began (the time in its folder's name, run-<UTC>-<pid>). A workflow that
// never started has no start of its own: its error is as old as its run, so that it never covers
// the result of a run by name that began later.
func runStart(run string) int64 {
	f := strings.Split(filepath.Base(run), "-")
	if len(f) > 1 {
		if t, err := time.Parse("20060102T150405Z", f[1]); err == nil {
			return t.UnixMilli()
		}
	}
	return time.Now().UnixMilli()
}

const (
	lightNote    = "light-remote: "
	lineNote     = "light-run: "
	hostNote     = "host-run: "
	workflowNote = "run-workflow: "
)

// firstWords is why a workflow did not run: the first line of its output that is no note of the
// runner's own scripts (the shell's "yq: Text file busy"), else the last note, else its exit code.
func firstWords(lines []string, code int) string {
	light, note := "", ""
	for _, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case l == "":
		case strings.HasPrefix(l, lightNote), strings.HasPrefix(l, lineNote), strings.HasPrefix(l, hostNote):
			light = l
		case strings.HasPrefix(l, workflowNote):
			note = l
		default:
			return l
		}
	}
	if note != "" {
		return note
	}
	if light != "" {
		return light
	}
	return fmt.Sprintf("no output; exit code %d", code)
}

// lastWords is the last line of the output that is not light-remote.sh's, light-run.sh's or
// host-run.sh's own.
func lastWords(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !strings.HasPrefix(l, lightNote) && !strings.HasPrefix(l, lineNote) && !strings.HasPrefix(l, hostNote) {
			return l
		}
	}
	return "no output"
}
