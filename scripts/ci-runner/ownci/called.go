package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A job that calls a reusable workflow (uses: at the job level) has no steps of its own. act runs
// the jobs of the called workflow under it, and every line of theirs carries the CALLED job's id;
// only the field job names the caller: "<caller's name>/<called workflow's name>/<called job>".
// No line says that the calling job ended. Read by id alone, a caller whose id is not the id of a
// job it calls has no line at all: every image build of the bootstrap kit ended "act neither
// started nor skipped copy-to-parent-registry" although act had ended with exit code 0 (30
// December). So the watcher reads those lines by their caller, and the caller's result is made
// from the results of the jobs it called.

// workflowCall is the local reusable workflow a selected job calls: its name as act prints it,
// and for each of its jobs the time it may run (0: no limit of its own, the run's limit holds).
type workflowCall struct {
	name   string
	ids    []string
	limits map[string]time.Duration
}

// calledRun is one run of a called job: the job, or one combination of its matrix.
type calledRun struct {
	progress
	id         string
	start, end time.Time
}

// readCalled reads the jobs the callers call (run-workflow.sh writes the file), by the caller's
// id: lines "<caller id>\t<name of the called workflow>\t<called job id>\t<timeout-minutes>". A
// limit that is no number is an expression of the called workflow's inputs.
func readCalled(path string) (map[string]*workflowCall, error) {
	m := map[string]*workflowCall{}
	if path == "" {
		return m, nil
	}
	lines, err := readLines(path)
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("%s: %q is not <caller> <workflow> <job> <minutes>", path, l)
		}
		c := m[f[0]]
		if c == nil {
			c = &workflowCall{name: f[1], limits: map[string]time.Duration{}}
			m[f[0]] = c
		}
		c.ids = append(c.ids, f[2])
		if n, err := strconv.Atoi(f[3]); err == nil && n > 0 {
			c.limits[f[2]] = time.Duration(n) * time.Minute
		}
	}
	return m, nil
}

// callerOf is the selected job under which act runs the job it names job, and the name of the
// called run in that workflow; nil for a job of the workflow itself ("<workflow>/<job>").
func (w *watcher) callerOf(job string) (*selJob, string) {
	for _, j := range w.jobs {
		if j.calls == nil {
			continue
		}
		if run, ok := strings.CutPrefix(job, j.Name+"/"+j.calls.name+"/"); ok {
			return j, strings.TrimSpace(run) // act pads the names to one width
		}
	}
	return nil, ""
}

// handleCalled reads a line of a called job for its caller.
func (w *watcher) handleCalled(j *selJob, run string, l *actLine) {
	e := w.entryOf(j, nil, true)
	if e.result != "" {
		return
	}
	if e.log != nil {
		msg := l.Msg
		if !l.Raw {
			msg = "[act] " + run + ": " + msg
		}
		_, _ = e.log.WriteString(strings.TrimSuffix(msg, "\n") + "\n")
	}
	r := e.called[run]
	if r == nil {
		if e.called == nil {
			e.called = map[string]*calledRun{}
		}
		r = &calledRun{id: l.JobID, start: time.Now()}
		e.called[run] = r
		e.calledOrder = append(e.calledOrder, run)
	}
	res := l.JobResult
	if res != "skipped" {
		res = r.read(l)
		e.started = e.started || r.started
	}
	if res != "" && r.result == "" {
		r.result, r.end = res, time.Now()
	}
}

// uncalled names the jobs of the called workflow act neither started nor skipped, when that is
// all that is missing: no called run failed or is open, and act logged no error of the caller.
func (e *entry) uncalled() []string {
	if e.job.calls == nil || e.result != "" || e.errLine {
		return nil
	}
	seen := map[string]bool{}
	for _, r := range e.called {
		if r.result != "success" && r.result != "skipped" {
			return nil
		}
		seen[r.id] = true
	}
	var out []string
	for _, id := range e.job.calls.ids {
		if !seen[id] {
			out = append(out, e.job.ID+" / "+id)
		}
	}
	return out
}

// settle writes the result of each caller whose called jobs have all ended: failure when one of
// them failed (act itself keeps the last one's result, also a success after a failure), skipped
// when act skipped them all, else success. A caller with an open run, or with a called job act
// neither started nor skipped, or with an error of its own, stays without a result (finish). It is asked only when act is past
// the callers: at a line of a job that needs them, and at act's end.
func (w *watcher) settle(ids []string) {
	for _, id := range ids {
		e := w.entries[id]
		if e == nil || e.job.calls == nil || e.result != "" || e.errLine || len(e.called) == 0 || len(e.uncalled()) > 0 {
			continue
		}
		res, open, last := "skipped", false, e.start
		for _, name := range e.calledOrder {
			r := e.called[name]
			if r.end.After(last) {
				last = r.end
			}
			switch r.result {
			case "":
				open = true
			case "skipped":
			case "success":
				if res == "skipped" {
					res = "success"
				}
			default:
				res = r.result
				// The step of the check itself before one of the runner's making (setupStep): only
				// a caller that failed in nothing else runs once more.
				if step := name + " | " + r.failedStep; e.failedStep == "" || (setupStep(e.failedStep) && !setupStep(step)) {
					e.failedStep = step
				}
			}
		}
		if !open {
			e.ended = last
			w.complete(e, res, "")
		}
	}
}

// late is true for a run past its limit, with that limit. A caller has no timeout-minutes (GitHub
// allows none): each job it calls has its own.
func (w *watcher) late(e *entry) (time.Duration, bool) {
	if e.result != "" {
		return 0, false
	}
	if e.job.calls == nil {
		d := w.limit(e.job.ID)
		return d, time.Since(e.start) > d
	}
	for _, r := range e.called {
		if d := e.job.calls.limits[r.id]; r.result == "" && d > 0 && time.Since(r.start) > d {
			return d, true
		}
	}
	return 0, false
}
