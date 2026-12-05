package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// selJob is one selected job, read back from the output of `ownci select`.
type selJob struct {
	File, ID, Mode, Name string
	MatrixKeys           []string
	Needs                []string
}

func readSelection(path string) ([]selJob, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, err
	}
	var out []selJob
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) < 8 || f[0] != "run" {
			continue
		}
		j := selJob{File: f[1], ID: f[2], Mode: f[3], Name: f[4]}
		if f[5] != "-" {
			j.MatrixKeys = strings.Split(f[5], ",")
		}
		if f[6] != "-" {
			j.Needs = strings.Split(f[6], ",")
		}
		out = append(out, j)
	}
	return out, nil
}

// actLine is one line of `act --json`.
type actLine struct {
	JobID     string         `json:"jobID"`
	Matrix    map[string]any `json:"matrix"`
	Msg       string         `json:"msg"`
	Raw       bool           `json:"raw_output"`
	JobResult string         `json:"jobResult"`
	Level     string         `json:"level"`
	Stage     string         `json:"stage"`
	Step      string         `json:"step"`
	// An output a step set (act logs each write to GITHUB_OUTPUT as command set-output): its
	// step's id, the output's name and value.
	Command string   `json:"command"`
	Name    string   `json:"name"`
	Arg     string   `json:"arg"`
	StepID  []string `json:"stepID"`
}

// entry is one run of a job: the job, or one combination of its matrix.
type entry struct {
	job        *selJob
	context    string
	log        *os.File
	logPath    string
	start      time.Time
	result     string // success, failure, cancelled, skipped, timedout, ended; "" while it runs
	failedStep string
	seconds    int
	// started: act printed this run's "⭐ Run Set up job"; errLine: act logged an error of
	// this run (level error with its job and matrix: the error that fails it, setJobError).
	started     bool
	errLine     bool
	softFailure bool // act printed "Failed but continue next step": its next Failure line is that step's
	// needsFailed names the jobs it needs that failed, when that is why it did not run.
	needsFailed string
	// matrix: a run of one combination of a matrix. outputs: the outputs its steps set, by step
	// id (one id, not a step of a composite action), the last value of each name.
	matrix  bool
	outputs map[string]map[string]string
	// cleanupErr: act could not remove the job's container after its steps ("failed to remove
	// container ... context deadline exceeded", "Error while stop job container"): no error of
	// the job. collision: its Set up job met a container or volume of its name that Docker was
	// still removing ("removal of container ... is already in progress", "volume is in use").
	cleanupErr bool
	collision  bool
}

type watcher struct {
	p        *poster
	logdir   string
	results  string // file the result line of every job is appended to
	workflow string // file name of the workflow
	runner   string
	jobs     map[string]*selJob
	dupNames map[string]bool
	entries  map[string]*entry
	order    []string
	mu       sync.Mutex
	// em guards entries and order: the reader of act's output and the timeout check use them.
	em sync.Mutex
	// limits is the time a job may run, by job id (its timeout-minutes, or defaultLimit).
	limits   map[string]time.Duration
	timedOut string // the context of the job that ran past its limit; "" while none did
	stopAct  func()
	// shared maps a context two or more workflows of the head's selection share to those
	// workflow files. runWfs are the workflows of this run (-select; nil: all of them), and
	// before the head's earlier results of the others (-earlier): in a run of some of a head's
	// workflows (run-pr.sh <pr> <workflow>, started by hand) a part this run does not run is its
	// earlier result.
	shared map[string][]string
	runWfs map[string]bool
	before earlierResults
	// actErr is the last error act logged (level error or fatal): what a job that did not run
	// is written with.
	actErr string
	// attempt is 1 for the first run of the workflow, 2 for the run again after a job failed
	// in a setup or teardown step (retry lists those jobs; finish asks for the run again).
	attempt int
	retry   []string
	// try numbers this run of the workflow among all runs of it in the run folder (run-workflow.sh:
	// its full-disk requeues and the run again); every line it writes to results.tsv carries it,
	// and the readers of results.tsv judge the latest try only (latestResults).
	try int
	// minFree (GB) and free: a job that ends unsuccessfully while the machine's disk has less
	// than minFree GB left is no failure of the story ("no space left on device" on ci-runner-1,
	// 3 December): its status is error "runner disk full" and the workflow is queued again.
	minFree  float64
	free     func() float64
	diskFull []string
	// event is the event act plays and wfRaw reads the workflow file it runs (yq -o=json): the
	// if of a job act never reached is judged on them (cond.go), and whether a success can be
	// kept (keep.go). defs caches the jobs read.
	event string
	wfRaw func() ([]byte, error)
	defs  map[string]*jobDef
	// keptPath is the run's kept-<workflow>.jsonl: a job that succeeds is added to it, and the
	// jobs in it when the watcher starts are not runs of this try (act runs their stubs).
	keptPath string
	kept     map[string]keptJob
	// cleanupStop: act exited after it failed to clean a job up and nothing else ("Error
	// occurred running finally ... (original error: <nil>)"): it stopped before its later jobs,
	// none of its jobs failed by it.
	cleanupStop bool
	// runnerErrs lists the contexts written error of the runner, not a result of the change
	// (runnerErr): final for the run, and the watcher exits exitRunnerError. pr is the pull
	// request (-pr; "" or "0" in a run of main), for the command that starts the workflow again
	// by hand (againByHand).
	runnerErrs []string
	pr         string
	// unposted holds the contexts whose last post failed (report; a later post that succeeds
	// takes it out): their status on GitHub is not the one written, and the watcher then exits 1
	// whatever its jobs did (posted), so that no caller goes on as if it were.
	unposted map[string]bool
}

// exitRunAgain is the exit code of ownci watch that asks run-workflow.sh to run the workflow
// once more: a job failed in a step of the runner's making (setupStep), no failure was written.
const exitRunAgain = 75

// exitDiskFull is the exit code of ownci watch that asks run-workflow.sh to free space and queue
// the workflow again: a job ended while the machine's disk was full (minFree).
const exitDiskFull = 76

// exitRunnerError is the exit code of ownci watch that tells run-workflow.sh a job's status is an
// error of the runner, not a result of the change (act stopped in its container cleanup before
// the job, the job met a container Docker was still removing, or the runner could not clear the
// containers of the earlier try or run it on a full disk), and every status was posted. It is
// final for the run: nothing starts the workflow again by itself; the status names the command
// that does, by hand.
const exitRunnerError = 77

// cleanupOnly is true for act's last error when act failed only to clean a job up: act runs a
// job's cleanup "finally", and names the job's own error as the original one, here none.
func cleanupOnly(actErr string) bool {
	return strings.Contains(actErr, "Error occurred running finally") && strings.Contains(actErr, "(original error: <nil>)")
}

// freeGB is the space left on the file system of path in GB, or -1 when it cannot be read.
func freeGB(path string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
}

var setupStepRe = regexp.MustCompile(`(?i)^([^|]*\| )?(post |set ?up |install |actions/checkout|actions/setup-|[^ ]*/setup-[^ ]*@|docker pull|pull |download )`)

// setupStep is true for a step of the runner's making rather than the check itself: a
// checkout, a setup-* action, a "Set up ..." or "Install ..." step, a "Post ..." step, an image
// pull or a download. Under load these fail on the machine, not on the code (pull request
// 9482: actions/checkout@v4 twice; 9474: Post Set up kind).
func setupStep(step string) bool {
	return step != "" && setupStepRe.MatchString(step)
}

// defaultLimit is the time a job may run on this machine when its workflow sets no
// timeout-minutes for it (or sets an expression).
const defaultLimit = 90 * time.Minute

var matrixExpr = regexp.MustCompile(`\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}`)

// contextName is the name GitHub gives the check of a job: its name with the matrix values
// in it, or, when the name holds no matrix value, the name followed by the values in brackets.
func contextName(template string, keys []string, matrix map[string]any) string {
	if len(matrix) == 0 {
		return template
	}
	if matrixExpr.MatchString(template) {
		return matrixExpr.ReplaceAllStringFunc(template, func(m string) string {
			k := matrixExpr.FindStringSubmatch(m)[1]
			return fmtValue(matrix[k])
		})
	}
	if len(keys) == 0 {
		keys = sortedKeys(matrix)
	}
	var vals []string
	for _, k := range keys {
		if v, ok := matrix[k]; ok {
			vals = append(vals, fmtValue(v))
		}
	}
	return template + " (" + strings.Join(vals, ", ") + ")"
}

func fmtValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%f", x), "0"), ".")
	case bool:
		return fmt.Sprint(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func fileName(s string) string {
	s = strings.Trim(unsafeChars.ReplaceAllString(s, "_"), "_")
	if len(s) > 120 {
		s = s[:120]
	}
	if s == "" {
		s = "job"
	}
	return s
}

func stem(file string) string {
	return strings.TrimSuffix(strings.TrimSuffix(file, ".yaml"), ".yml")
}

func runWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	selPath := fs.String("select", "", "output of ownci select")
	wfFile := fs.String("workflow", "", "file name of the workflow under .github/workflows")
	logdir := fs.String("logdir", "", "folder of the logs of this head")
	results := fs.String("results", "", "file to append one line per job result to (default <logdir>/results.tsv)")
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "head commit of the pull request")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	runner := fs.String("runner", machineName(), "name of this machine in the descriptions")
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	timeouts := fs.String("timeouts", "", "file of lines '<job id> <timeout-minutes>' (missing or not a number: 90)")
	attempt := fs.Int("attempt", 2, "1 for a first run that may be run again (run-workflow.sh); 2 (default) writes every failure")
	try := fs.Int("try", 0, "the number of this run of the workflow in the run folder, higher for each later one (default: -attempt)")
	minFree := fs.Float64("min-free-gb", 5, "a job that ends unsuccessfully with less free space on / is written error 'runner disk full' and the workflow is queued again (exit 76)")
	event := fs.String("event", "pull_request", "the event act plays (a job act never reached is judged by its if on it)")
	file := fs.String("file", "", "the workflow file act runs (its jobs' if, needs and outputs); none: no if is judged, no success is kept")
	keptPath := fs.String("kept", "", "kept-<workflow>.jsonl of the run: a job that succeeds is added; the jobs in it are not runs of this try (ownci keep)")
	prNum := fs.String("pr", "", "the pull request (0 or none: a run of main), for the command a runner's error names to start the workflow again by hand")
	runnerError := fs.String("runner-error", "", "act is not run: every job of the workflow with no result is written error of the runner with this cause (exit 77)")
	headSel := fs.String("head-select", "", "the head's whole selection (run-pr.sh: selection-head.tsv): a context is shared among all its workflows, also those this run does not run (default: -select)")
	earlierPath := fs.String("earlier", "", "with -head-select: the head's earlier results of the workflows this run does not run (ownci earlier); none: their parts are error")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmdArgs := fs.Args()
	if (len(cmdArgs) == 0 && *runnerError == "") || *selPath == "" || *wfFile == "" || *logdir == "" || *sha == "" {
		return fmt.Errorf("usage: ownci watch -select F -workflow W -logdir D -sha S -- <act command>")
	}
	all, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	if *results == "" {
		*results = filepath.Join(*logdir, "results.tsv")
	}
	w := &watcher{p: newPoster(*repo, *sha, *tokenFile, *dry), logdir: *logdir, results: *results, workflow: *wfFile, runner: *runner,
		jobs: map[string]*selJob{}, dupNames: map[string]bool{}, entries: map[string]*entry{}, limits: readLimits(*timeouts), attempt: *attempt, try: *try,
		minFree: *minFree, free: func() float64 { return freeGB("/") }, event: *event, keptPath: *keptPath, pr: *prNum}
	if *file != "" {
		path := *file
		w.wfRaw = func() ([]byte, error) { return yqJSON(path) }
	}
	for i := range all {
		if j := &all[i]; j.File == *wfFile {
			w.jobs[j.ID] = j
		}
	}
	if err := w.setHead(all, *headSel, *earlierPath); err != nil {
		return err
	}
	if len(w.jobs) == 0 {
		return fmt.Errorf("no selected job of %s in %s", *wfFile, *selPath)
	}
	if err := os.MkdirAll(filepath.Join(*logdir, "state"), 0o750); err != nil {
		return err
	}
	raw, rawPath, err := createAttempt(*logdir, "act-"+stem(*wfFile), ".jsonl")
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	if w.try == 0 {
		w.try = w.attempt
	}
	// The start of this try: from now on every job of the workflow is judged by this try's line,
	// and pending until it has one (latestResults).
	w.result("", "", "start", 0, rawPath)
	if err := w.loadKept(); err != nil {
		return err
	}
	if *runnerError != "" {
		return w.notStarted(*runnerError, rawPath)
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...) //nolint:gosec // G204: the command is the caller's (run-workflow.sh runs act)
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	// A stop (SIGTERM, SIGINT) reaches act too, from the process group: act ends its jobs and
	// removes their containers. This program keeps reading act's output until act ends, so that
	// act is never cut off by a closed pipe, and posts nothing more.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigs
		w.p.cancelled.Store(true)
		fmt.Fprintln(os.Stderr, "ownci: stopped; nothing more is posted for "+*wfFile)
	}()
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = pw.Close()
	w.stopAct = func() { _ = cmd.Process.Signal(syscall.SIGTERM) }
	stopCheck := make(chan struct{})
	go w.checkLimits(stopCheck)
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !w.keep(line) {
			continue
		}
		_, _ = raw.Write(line)
		_, _ = raw.Write([]byte("\n"))
		w.handle(line)
	}
	waitErr := cmd.Wait()
	close(stopCheck)
	code := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	fmt.Fprintf(os.Stderr, "act ended for %s with exit code %d after %s\n", *wfFile, code, time.Since(t0).Round(time.Second))
	return w.finish(code, rawPath)
}

// setHead sets what the watcher knows of the head beyond its own workflow: the contexts its
// workflows share (shared, dupNames) among the head's whole selection (headSel; "": this run's,
// all), and, in a run of some of them (started by hand), this run's workflows (runWfs) and the
// head's earlier results of the others (earlierPath). A run that combined a shared context from
// its own workflows posted success from one part alone while another had failed (second review
// of pull request 9653, finding 1).
func (w *watcher) setHead(all []selJob, headSel, earlierPath string) error {
	head := all
	if headSel != "" {
		var err error
		if head, err = readSelection(headSel); err != nil {
			return err
		}
		w.runWfs = workflowsOf(all)
		w.before = readEarlier(earlierPath)
	}
	files := map[string]map[string]bool{}
	for _, j := range head {
		if files[j.Name] == nil {
			files[j.Name] = map[string]bool{}
		}
		files[j.Name][j.File] = true
	}
	for n, fs := range files {
		if len(fs) > 1 {
			w.dupNames[n] = true
		}
	}
	w.shared = sharedContexts(head)
	return nil
}

// readLimits reads the timeout-minutes of the jobs (run-workflow.sh writes the file).
func readLimits(path string) map[string]time.Duration {
	m := map[string]time.Duration{}
	if path == "" {
		return m
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the caller's file
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if n, err := strconv.Atoi(f[1]); err == nil && n > 0 {
			m[f[0]] = time.Duration(n) * time.Minute
		}
	}
	return m
}

func (w *watcher) limit(id string) time.Duration {
	if d, ok := w.limits[id]; ok {
		return d
	}
	return defaultLimit
}

// checkLimits ends the run when a job runs longer than its limit: the job gets the status
// error "timed out on the runner", act is stopped (it ends the other jobs and removes their
// containers), and the jobs that had not ended get error too (finish). The logs stay.
func (w *watcher) checkLimits(stop chan struct{}) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		w.em.Lock()
		var late *entry
		for _, k := range w.order {
			e := w.entries[k]
			if e.result == "" && time.Since(e.start) > w.limit(e.job.ID) {
				late = e
				break
			}
		}
		if late != nil && w.timedOut == "" {
			w.timedOut = late.context
			w.complete(late, "timedout", fmt.Sprintf(" (its limit is %s: timeout-minutes, or 90 min when none is set)", w.limit(late.job.ID)))
		}
		w.em.Unlock()
		if late != nil {
			fmt.Fprintf(os.Stderr, "ownci: %s ran past its limit: the run of %s is ended\n", late.context, w.workflow)
			if w.stopAct != nil {
				w.stopAct()
			}
			return
		}
	}
}

// keep is false for a line of act's debug log (act runs with --verbose) other than the one that
// says act skipped a job: act logs that decision only at debug level, and it is the only evidence
// that a job without a run was skipped. The rest of the debug log is neither kept nor read. act's
// own error (an error line of no job, or its last words "Error: ...") is kept as actErr; an error
// of a job is that job's, and is never quoted for another.
func (w *watcher) keep(b []byte) bool {
	var l actLine
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &l) != nil {
		if t := strings.TrimSpace(string(b)); strings.HasPrefix(t, "Error: ") {
			w.em.Lock()
			w.actErr = strings.TrimPrefix(t, "Error: ")
			w.em.Unlock()
		}
		return true
	}
	switch l.Level {
	case "debug", "trace":
		return l.JobResult == "skipped"
	case "error", "fatal":
		if l.JobID == "" {
			w.em.Lock()
			w.actErr = strings.TrimSpace(l.Msg)
			w.em.Unlock()
		}
	}
	return true
}

// inRetry is true when one of the jobs named has a run (a combination) that failed in a setup
// step and waits for the run again.
func (w *watcher) inRetry(ids []string) bool {
	for _, k := range w.order {
		e := w.entries[k]
		for _, id := range ids {
			if e.job.ID != id {
				continue
			}
			for _, c := range w.retry {
				if c == e.context {
					return true
				}
			}
		}
	}
	return false
}

// failedNeeds names the jobs j needs that did not end as success or skipped (a run of one, a
// combination of its matrix, failed, did not end, or never had a line).
func (w *watcher) failedNeeds(j *selJob) []string {
	var bad []string
	for _, n := range j.Needs {
		if w.jobs[n] == nil {
			continue
		}
		ok, any := true, false
		for _, k := range w.order {
			e := w.entries[k]
			if e.job.ID != n {
				continue
			}
			any = true
			if e.result != "success" && e.result != "skipped" {
				ok = false
			}
		}
		if !ok || !any {
			bad = append(bad, n)
		}
	}
	return bad
}

// entryOf is the entry of a job, or of one combination of its matrix, made at its first line;
// announce posts it pending.
func (w *watcher) entryOf(j *selJob, matrix map[string]any, announce bool) *entry {
	key := j.ID
	if len(matrix) > 0 {
		mb, _ := json.Marshal(matrix) // keys sorted by encoding/json
		key += " " + string(mb)
	}
	if e := w.entries[key]; e != nil {
		return e
	}
	ctx := contextName(j.Name, j.MatrixKeys, matrix)
	e := &entry{job: j, context: ctx, start: time.Now(), matrix: len(matrix) > 0}
	name := fileName(ctx)
	if w.dupNames[j.Name] {
		name += "--" + fileName(stem(w.workflow))
	}
	f, path, err := createAttempt(w.logdir, name, ".log")
	e.logPath = path
	if err == nil {
		e.log = f
	}
	w.entries[key] = e
	w.order = append(w.order, key)
	if announce {
		w.report(e, "pending", fmt.Sprintf("running on %s since %s UTC (act, %s)", w.runner, time.Now().UTC().Format("15:04"), j.Mode))
	}
	return e
}

func (w *watcher) handle(b []byte) {
	var l actLine
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &l) != nil || l.JobID == "" {
		return
	}
	w.em.Lock()
	defer w.em.Unlock()
	j := w.jobs[l.JobID]
	if j == nil {
		return
	}
	// A kept job (its success of an earlier try stands): act runs its stub, whose lines are no
	// run of the job. A stub that does not succeed could not hand that success on: the runner's
	// error.
	if _, ok := w.kept[l.JobID]; ok {
		if e := w.entries[l.JobID]; e != nil && e.result == "success" && l.JobResult != "" && l.JobResult != "success" {
			w.runnerErr(e, "the stub of its kept success ended "+l.JobResult)
		}
		return
	}
	// act's own decision that it skipped the job: the one evidence on which a job is written
	// skipped. act skips a job whose needed job failed the same way (its implicit if success()
	// is false): such a job is written error "not run, needs X which failed", never success.
	if l.JobResult == "skipped" {
		e := w.entryOf(j, l.Matrix, false)
		if e.result == "" {
			if e.log != nil {
				_, _ = e.log.WriteString("[act] " + strings.TrimSpace(l.Msg) + "\n")
			}
			if bad := w.failedNeeds(j); len(bad) > 0 {
				// A need that failed in a setup step on the first attempt is waiting for the run
				// again: the job is judged there, not now (no status, no line).
				if w.attempt < 2 && w.inRetry(bad) {
					return
				}
				e.needsFailed = strings.Join(bad, ", ")
				w.complete(e, "needsfailed", " (act: "+strings.TrimSpace(l.Msg)+")")
			} else {
				w.complete(e, "skipped", " (act: "+strings.TrimSpace(l.Msg)+")")
			}
		}
		return
	}
	e := w.entryOf(j, l.Matrix, true)
	if e.log != nil {
		msg := l.Msg
		if !l.Raw {
			msg = "[act] " + msg
		}
		if !strings.HasSuffix(msg, "\n") {
			msg += "\n"
		}
		_, _ = e.log.WriteString(msg)
	}
	// An annotation (::error:: prints an error-level line "❗  ::error::...") fails nothing, and
	// neither does a step allowed to fail (continue-on-error: act prints "Failed but continue
	// next step", then the step's "❌  Failure - " line).
	// act's cleanup of the job's container ("failed to remove container", "Error while stop job
	// container") is no error of the job: its steps had ended. A container or volume of the
	// job's name that Docker was still removing when act set the job up is the runner's.
	msg := strings.TrimSpace(l.Msg)
	cleanup := !l.Raw && (strings.HasPrefix(msg, "failed to remove container") || strings.HasPrefix(msg, "Error while stop job container"))
	if cleanup {
		e.cleanupErr = true
	}
	if !l.Raw && (strings.Contains(msg, "is already in progress") || strings.Contains(msg, "volume is in use")) {
		e.collision = true
	}
	if !l.Raw && (l.Level == "error" || l.Level == "fatal") && !strings.HasPrefix(msg, "❗") && !cleanup {
		e.errLine = true
	}
	if !l.Raw && l.Command == "set-output" && len(l.StepID) == 1 && l.StepID[0] != "" && l.Name != "" {
		if e.outputs == nil {
			e.outputs = map[string]map[string]string{}
		}
		if e.outputs[l.StepID[0]] == nil {
			e.outputs[l.StepID[0]] = map[string]string{}
		}
		e.outputs[l.StepID[0]][l.Name] = l.Arg
	}
	if !l.Raw && strings.Contains(l.Msg, "Failed but continue next step") {
		e.softFailure = true
	}
	if !l.Raw && strings.Contains(l.Msg, "⭐ Run Set up job") {
		e.started = true
	}
	if !l.Raw && strings.Contains(l.Msg, "❌  Failure - ") && e.softFailure {
		e.softFailure = false
	} else if !l.Raw && strings.Contains(l.Msg, "❌  Failure - ") && e.failedStep == "" {
		s := strings.TrimSpace(l.Msg[strings.Index(l.Msg, "❌  Failure - ")+len("❌  Failure - "):])
		if i := strings.LastIndex(s, " ["); i > 0 {
			s = s[:i]
		}
		e.failedStep = strings.TrimPrefix(s, "Main ")
	}
	if l.JobResult != "" && e.result == "" {
		res := l.JobResult
		// act keeps one result for all combinations of a matrix, and its end message follows
		// it: a combination that passed after another failed ends "🏁  Job failed" too. What
		// fails a combination is logged as an error of that combination (setJobError), or as a
		// "❌  Failure - " step. A combination with neither, whose own start ("⭐ Run Set up
		// job") and end act printed, passed; any other is a failure.
		if len(l.Matrix) > 0 && res == "failure" && e.failedStep == "" && !e.errLine && e.started {
			res = "success"
		}
		w.complete(e, res, "")
	}
}

func (w *watcher) complete(e *entry, res, note string) {
	e.result = res
	e.seconds = int(time.Since(e.start).Seconds())
	if res != "success" && res != "skipped" && w.free != nil {
		if gb := w.free(); gb >= 0 && gb < w.minFree {
			if e.log != nil {
				_, _ = fmt.Fprintf(e.log, "[ownci] %s after %ds with %.1f GB free on the runner's disk: no result of the story; the workflow is queued again\n", res, e.seconds, gb)
				_ = e.log.Close()
				e.log = nil
			}
			w.diskFull = append(w.diskFull, e.context)
			w.result(e.job.ID, e.context, "error", e.seconds, e.logPath)
			w.report(e, "error", fmt.Sprintf("runner disk full: %.1f GB free on %s when the job ended; queued again; log %s", gb, w.runner, e.logPath))
			return
		}
	}
	if res == "failure" && setupStep(e.failedStep) {
		if w.attempt < 2 {
			// No failure is written: the workflow runs once more (exitRunAgain).
			if e.log != nil {
				_, _ = fmt.Fprintf(e.log, "[ownci] failed in the setup step %q after %ds: the workflow runs once more\n", e.failedStep, e.seconds)
				_ = e.log.Close()
				e.log = nil
			}
			w.retry = append(w.retry, e.context)
			w.result(e.job.ID, e.context, "pending", e.seconds, e.logPath)
			w.report(e, "pending", fmt.Sprintf("failed in the setup step %s: runs once more on %s", e.failedStep, w.runner))
			return
		}
		if e.collision {
			// Docker was still removing a container or volume of the job's name (an earlier
			// try's): the job did not start, and no step of the change ran.
			w.runnerErr(e, "Set up job met its container still being removed")
			return
		}
		note = " (failed twice in " + e.failedStep + ")" + note
	}
	// A job that succeeded is kept for a later try of the workflow (keep.go), when its success
	// can be handed on.
	if res == "success" && !e.matrix && w.keptPath != "" && keepable(w.def(e.job.ID)) {
		if err := appendKept(w.keptPath, keptJob{Job: e.job.ID, Context: e.context, Seconds: e.seconds, Log: e.logPath, Try: w.try, Outputs: e.outputs}); err != nil {
			fmt.Fprintln(os.Stderr, "ownci: the success of", e.context, "is not kept:", err)
		}
	}
	if res == "success" && e.cleanupErr && e.log != nil {
		_, _ = fmt.Fprintln(e.log, "[ownci] its steps passed; act could not remove its container in time: the runner removes it by its name (leftovers.sh)")
	}
	if e.log != nil {
		_, _ = fmt.Fprintf(e.log, "[ownci] result %s after %ds%s\n", res, e.seconds, note)
		_ = e.log.Close()
		e.log = nil
	}
	state := "failure"
	if res == "success" || res == "skipped" {
		state = "success"
	}
	d := fmt.Sprintf("%s in %s", res, (time.Duration(e.seconds) * time.Second).String())
	switch res {
	case "timedout":
		state = "error"
		d = fmt.Sprintf("timed out on the runner after %s", (time.Duration(e.seconds) * time.Second).String())
	case "ended":
		state = "error"
		d = fmt.Sprintf("ended after %s", (time.Duration(e.seconds) * time.Second).String())
	case "notrun":
		state = "error"
		d = "did not run"
	case "needsfailed":
		state = "error"
		d = "not run, needs " + e.needsFailed + " which failed"
	}
	if e.failedStep != "" && state == "failure" {
		fs := e.failedStep
		if r := []rune(fs); len(r) > 48 {
			fs = string(r[:47]) + "…"
		}
		d += ": " + fs
	}
	if note != "" {
		d += note
	}
	d += "; log " + e.logPath
	w.result(e.job.ID, e.context, state, e.seconds, e.logPath)
	w.report(e, state, d)
}

// finish decides the jobs act never started and the runs it never ended. A job is written
// skipped only on evidence: act's own line that it skipped it (keep, handle), or, when act ended
// with exit code 0, a job it needs that ended skipped, or, when act stopped only because it could
// not clean a job up (cleanupStop), its if read as false with certainty on the event and the
// results of this run (ifFalse). A job act neither started nor skipped has no such evidence (act
// stops a workflow's later stages when it cannot evaluate an if, build a job or remove a job's
// container): the workflow runs once more (a job that succeeded is kept: not started again),
// and then the job is written error "did not run" with act's exit code and its last error, an
// error of the runner when act stopped in its cleanup (final for the run). A status that could not
// be posted ends it with an error whatever the jobs did (posted).
func (w *watcher) finish(code int, rawPath string) error {
	return w.posted(w.judge(code, rawPath))
}

// judge is finish without the check of the posts.
func (w *watcher) judge(code int, rawPath string) error {
	w.em.Lock()
	defer w.em.Unlock()
	if len(w.diskFull) > 0 {
		fmt.Fprintf(os.Stderr, "ownci: %s: %s ended while the runner's disk was full: the workflow is queued again\n", w.workflow, strings.Join(w.diskFull, ", "))
		return errDiskFull
	}
	if w.attempt < 2 && len(w.retry) > 0 {
		// The jobs that did not end, or never ran, are judged by the run again.
		fmt.Fprintf(os.Stderr, "ownci: %s failed in a setup step (%s): the workflow runs once more\n", w.workflow, strings.Join(w.retry, ", "))
		return errRunAgain
	}
	w.cleanupStop = code != 0 && cleanupOnly(w.actErr)
	// done: the outcome of each job act started or skipped: failure when a run of it (a
	// combination of its matrix) failed or did not end, runner when one met an error of the
	// runner, skipped when act skipped every run of it, else success.
	done := map[string]string{}
	seen := map[string]bool{}
	for _, k := range w.order {
		e := w.entries[k]
		id := e.job.ID
		seen[id] = true
		r := "failure"
		if e.result == "success" || e.result == "skipped" || e.result == "runner" {
			r = e.result
		}
		switch {
		case r == "failure" || done[id] == "failure":
			done[id] = "failure"
		case r == "runner" || done[id] == "runner":
			done[id] = "runner"
		case r == "success" || done[id] == "success":
			done[id] = "success"
		default:
			done[id] = "skipped"
		}
	}
	ids := make([]string, 0, len(w.jobs))
	for id := range w.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// The jobs after act's cleanup stop whose if is false with certainty: skipped, as act would
	// have skipped them (in the order of their needs: a job so skipped is a need of the next).
	evaluated := map[string]string{}
	for changed := w.cleanupStop; changed; {
		changed = false
		for _, id := range ids {
			d := w.def(id)
			if seen[id] || d == nil || len(w.needsOutcome(w.jobs[id], "failure", done, seen, code)) > 0 {
				continue
			}
			if why, ok := ifFalse(d, w.event, done, seen); ok {
				seen[id], done[id], evaluated[id] = true, "skipped", why
				changed = true
			}
		}
	}
	var unknown []string
	for _, id := range ids {
		if !seen[id] && w.outcome(id, done, seen, map[string]bool{}, code) == "unknown" {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 && w.attempt < 2 && w.timedOut == "" {
		fmt.Fprintf(os.Stderr, "ownci: %s: act neither started nor skipped %s (exit code %d%s): the workflow runs once more\n",
			w.workflow, strings.Join(unknown, ", "), code, w.errNote())
		return errRunAgain
	}
	failed := false
	for _, k := range w.order {
		e := w.entries[k]
		if e.result == "" {
			if w.timedOut != "" {
				w.complete(e, "ended", " (the run was ended: "+w.timedOut+" timed out on the runner)")
			} else {
				w.complete(e, "failure", fmt.Sprintf(" (act ended with exit code %d before the job ended%s)", code, w.errNote()))
			}
		}
		if e.result != "success" && e.result != "skipped" && e.result != "runner" {
			failed = true
		}
	}
	for _, id := range ids {
		if seen[id] && evaluated[id] == "" {
			continue
		}
		j := w.jobs[id]
		// A matrix job that never ran keeps the expression in its name, as GitHub shows it.
		e := &entry{job: j, context: j.Name, start: time.Now(), logPath: rawPath}
		if why := evaluated[id]; why != "" {
			w.complete(e, "skipped", fmt.Sprintf(" (its if is false on %s: %s; read by the runner, act had stopped in a container cleanup)", w.event, why))
			continue
		}
		bad := w.needsOutcome(j, "failure", done, seen, code)
		e.needsFailed = strings.Join(bad, ", ")
		switch o := w.outcome(id, done, seen, map[string]bool{}, code); {
		case w.timedOut != "":
			failed = true
			w.complete(e, "ended", " (not run: the run was ended, "+w.timedOut+" timed out on the runner)")
		case len(bad) > 0:
			failed = true
			w.complete(e, "needsfailed", "")
		case o == "runner":
			w.runnerErr(e, "not run, needs "+strings.Join(w.needsOutcome(j, "runner", done, seen, code), ", ")+" (a runner error)")
		case o == "skipped":
			w.complete(e, "skipped", " (not run: a job it needs was skipped)")
		case w.cleanupStop:
			w.runnerErr(e, "act stopped in a container cleanup before it")
		default:
			failed = true
			w.complete(e, "notrun", fmt.Sprintf(" (act exit code %d; act neither started nor skipped it%s)", code, w.errNote()))
		}
	}
	if len(w.diskFull) > 0 {
		fmt.Fprintf(os.Stderr, "ownci: %s: %s ended while the runner's disk was full: the workflow is queued again\n", w.workflow, strings.Join(w.diskFull, ", "))
		return errDiskFull
	}
	if len(w.runnerErrs) > 0 {
		fmt.Fprintf(os.Stderr, "ownci: %s: %s: error of the runner, not of the change; nothing starts it again by itself: %s\n", w.workflow, strings.Join(w.runnerErrs, ", "), w.againByHand())
		return errRunnerError
	}
	// act's exit code after a cleanup stop is no failure of a job: every job above has its own.
	if failed || (code != 0 && !w.cleanupStop) {
		return fmt.Errorf("%s: a job failed or did not run (act exit code %d)", w.workflow, code)
	}
	return nil
}

// needsOutcome lists the jobs j needs whose outcome is want (failure or runner).
func (w *watcher) needsOutcome(j *selJob, want string, done map[string]string, seen map[string]bool, code int) []string {
	var out []string
	for _, n := range j.Needs {
		if w.outcome(n, done, seen, map[string]bool{}, code) == want {
			out = append(out, n)
		}
	}
	return out
}

// def is the job of the workflow file act runs (nil when the file is not known or not read).
func (w *watcher) def(id string) *jobDef {
	if w.defs == nil && w.wfRaw != nil {
		w.defs = map[string]*jobDef{}
		raw, err := w.wfRaw()
		if err == nil {
			var d map[string]*jobDef
			if d, err = parseDefs(raw); err == nil {
				w.defs = d
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ownci: the workflow file is not read, no if is judged and no success kept:", err)
		}
	}
	return w.defs[id]
}

// runnerErr writes a job's status, once, as an error of the runner, not a result of the change:
// "runner error, not the change's: <cause>; by hand: <command>" (runnerErrorDesc). It is final for
// the run: ownci gate counts it red, and nothing starts the workflow again by itself; the command
// does, by hand, and a run so started writes the context again with its real result.
func (w *watcher) runnerErr(e *entry, why string) {
	e.result = "runner"
	e.seconds = int(time.Since(e.start).Seconds())
	desc := runnerErrorDesc(why, w.againByHand())
	if e.log != nil {
		_, _ = fmt.Fprintf(e.log, "[ownci] after %ds: %s\n", e.seconds, desc)
		_ = e.log.Close()
		e.log = nil
	}
	w.runnerErrs = append(w.runnerErrs, e.context)
	w.result(e.job.ID, e.context, "error", e.seconds, e.logPath)
	w.report(e, "error", desc)
}

// runnerErrorNote begins the description of every status that is an error of the runner, not a
// result of the change.
const runnerErrorNote = "runner error, not the change's:"

// againByHand is the command that starts the workflow again by hand, on the machine of the head:
// run-pr.sh for a pull request, run-main.sh for main's head (a pull_request event with PR 0),
// run-push.sh for a release (push, workflow_dispatch).
func (w *watcher) againByHand() string {
	return byHandOf(w.pr, w.event, w.p.sha, w.workflow)
}

// byHandOf is the command that starts the workflows wfs again by hand (againByHand), for a part of
// a shared context too (ownci restate, partOf).
func byHandOf(pr, event, sha string, wfs ...string) string {
	names := strings.Join(wfs, " ")
	switch {
	case pr != "" && pr != "0":
		return "sh /opt/ownci/src/run-pr.sh " + pr + " " + names
	case event == "pull_request" || event == "":
		return "sh /opt/ownci/src/run-main.sh " + names
	default:
		return "sh /opt/ownci/src/run-push.sh " + sha + " " + names
	}
}

// sharedDesc is the description of a context two or more workflows share: its state (agg) and
// parts ("<name> <label>", list), then this part's own description; when a part is a runner's
// error, that error's description (this part's own first, else the first part's that has one)
// in place of it, so the context keeps runnerErrorNote and the by-hand command whatever part
// wrote it last.
func sharedDesc(agg string, list []string, own string, parts []sharedPart) string {
	note := own
	if !strings.HasPrefix(own, runnerErrorNote) {
		for _, p := range parts {
			if strings.HasPrefix(p.note, runnerErrorNote) {
				note = p.note
				break
			}
		}
	}
	return fitShared(agg, list, note)
}

// fitShared is "<agg> (<list>); <note>" within the 140 characters GitHub keeps. post cuts from
// the end, so a runner's error (runnerErrorDesc) is fitted here, and runnerErrorNote and the
// by-hand command stay whole (fourth review of pull request 9653, I1: they were cut, the command
// first): the cause is shortened, to 20 characters at the least, while the list of parts fits;
// else the parts that are success are counted, not named, the cause is shortened further, and
// last the list.
func fitShared(agg string, list []string, note string) string {
	d := agg + " (" + strings.Join(list, ", ") + "); " + note
	cause, again, ok := strings.Cut(strings.TrimPrefix(note, runnerErrorNote+" "), "; by hand: ")
	if len([]rune(d)) <= 140 || !ok || !strings.HasPrefix(note, runnerErrorNote+" ") {
		return d
	}
	room := 140 - len([]rune("; "+runnerErrorNote+" ; by hand: "+again))
	s, c := []rune(agg+" ("+strings.Join(list, ", ")+")"), []rune(cause)
	if len(s)+min(len(c), 20) <= room {
		return string(s) + "; " + runnerErrorNote + " " + string(shorten(c, room-len(s))) + "; by hand: " + again
	}
	var named []string
	n := 0
	for _, p := range list {
		if strings.HasSuffix(p, " success") {
			n++
			continue
		}
		named = append(named, p)
	}
	if n > 0 {
		named = append(named, fmt.Sprintf("%d success", n))
	}
	s = []rune(agg + " (" + strings.Join(named, ", ") + ")")
	if len(s)+len(c) > room {
		c = shorten(c, max(1, room-len(s)))
	}
	if len(s)+len(c) > room {
		s = shorten(s, max(1, room-len(c)))
	}
	return string(s) + "; " + runnerErrorNote + " " + string(c) + "; by hand: " + again
}

// shorten is r cut to n characters, the last one "…".
func shorten(r []rune, n int) []rune {
	if len(r) <= n {
		return r
	}
	if n < 1 {
		return nil
	}
	return append(append([]rune{}, r[:n-1]...), '…')
}

// runnerErrorDesc is the description of a runner's error: runnerErrorNote, the cause, and the
// command that starts the workflow again by hand. GitHub keeps 140 characters (post cuts the
// rest), so the cause is shortened to fit and the command stays whole.
func runnerErrorDesc(cause, again string) string {
	head, tail := runnerErrorNote+" ", "; by hand: "+again
	room := 140 - len([]rune(head)) - len([]rune(tail))
	if c := []rune(cause); len(c) > room && room > 1 {
		cause = string(c[:room-1]) + "…"
	}
	return head + cause + tail
}

// loadKept reads the run's kept jobs of this workflow (keptPath): each one's success of the
// earlier try stands for this try (its line in results.tsv, its status unchanged), and act's
// lines of its stub are not read as a run of it.
func (w *watcher) loadKept() error {
	kept, err := readKept(w.keptPath)
	if err != nil {
		return err
	}
	w.kept = map[string]keptJob{}
	ids := make([]string, 0, len(kept))
	for id := range kept {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		j, k := w.jobs[id], kept[id]
		if j == nil {
			continue
		}
		w.kept[id] = k
		w.entries[id] = &entry{job: j, context: k.Context, start: time.Now(), result: "success", seconds: k.Seconds, logPath: k.Log}
		w.order = append(w.order, id)
		w.result(id, k.Context, "success", k.Seconds, k.Log)
	}
	return nil
}

// notStarted judges the workflow without act (run-workflow.sh: the containers of the earlier try
// did not go away in time, or a job ended on a full disk and the workflow is not queued again):
// a job that is kept keeps its success (loadKept); a context whose last line of an earlier try is
// success or failure keeps that result, which the change's own run gave (its line again for this
// try, its status as posted then); every other context of a job is the runner's error, with the
// cause why. A job's contexts are those of its lines of earlier tries (a matrix job's
// combinations), or its name. A status that could not be posted ends it with an error (posted).
func (w *watcher) notStarted(why, rawPath string) error {
	return w.posted(w.judgeNotStarted(why, rawPath))
}

// judgeNotStarted is notStarted without the check of the posts.
func (w *watcher) judgeNotStarted(why, rawPath string) error {
	w.em.Lock()
	defer w.em.Unlock()
	ctxs := map[string][]string{}
	last := map[string][]string{}
	lines, _ := readLines(w.results)
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) > 6 && f[0] == w.workflow && f[1] != "" && f[6] != "" {
			if !contains(ctxs[f[6]], f[1]) {
				ctxs[f[6]] = append(ctxs[f[6]], f[1])
			}
			last[f[1]] = f
		}
	}
	failed := false
	ids := make([]string, 0, len(w.jobs))
	for id := range w.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, ok := w.kept[id]; ok {
			continue
		}
		cs := ctxs[id]
		if len(cs) == 0 {
			cs = []string{w.jobs[id].Name}
		}
		for _, c := range cs {
			if f := last[c]; f != nil && (f[2] == "success" || f[2] == "failure") {
				secs, _ := strconv.Atoi(f[3])
				w.result(id, c, f[2], secs, f[4])
				failed = failed || f[2] == "failure"
				continue
			}
			w.runnerErr(&entry{job: w.jobs[id], context: c, start: time.Now(), logPath: rawPath}, why)
		}
	}
	switch {
	case len(w.runnerErrs) > 0:
		fmt.Fprintf(os.Stderr, "ownci: %s: %s: error of the runner, not of the change (%s); nothing starts it again by itself: %s\n", w.workflow, strings.Join(w.runnerErrs, ", "), why, w.againByHand())
		return errRunnerError
	case failed:
		return fmt.Errorf("%s: a job failed in an earlier try", w.workflow)
	}
	return nil
}

// posted is err, or, when the last post of a context of this watcher failed (unposted), an error
// that names those contexts: ownci watch then exits 1 whatever its jobs did (not 75, 76 or 77), so
// run-workflow.sh neither runs the workflow again nor reads its exit as a judged result, and its
// caller does not go on as if the statuses were on GitHub (the fourth review of pull request 9653,
// B1: a post that failed while the command ended 0 left ci-gate pending for ever).
func (w *watcher) posted(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.unposted) == 0 {
		return err
	}
	return fmt.Errorf("%s: the statuses of %s could not be posted (the jobs: %v)", w.workflow, strings.Join(w.unpostedContexts(), ", "), err)
}

// unpostedContexts lists the contexts of unposted, sorted.
func (w *watcher) unpostedContexts() []string {
	out := make([]string, 0, len(w.unposted))
	for c := range w.unposted {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// errNote is act's last error for a description, or "".
func (w *watcher) errNote() string {
	if w.actErr == "" {
		return ""
	}
	r := []rune(w.actErr)
	if len(r) > 90 {
		r = append(r[:89], '…')
	}
	return "; act: " + string(r)
}

// report posts the status of a context. Two workflows can have a job of the same name; their
// statuses share the context, so it is the worst of both: failure, then pending, then success.
func (w *watcher) report(e *entry, state, desc string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	dir := filepath.Join(w.logdir, "state")
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the lock of this head's own log folder
	if err == nil {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); _ = lock.Close() }()
	}
	base := fileName(e.context)
	if err := os.WriteFile(filepath.Join(dir, base+"@"+fileName(stem(w.workflow))), []byte(state+"\t"+desc+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, base+"@*"))
	agg := state
	// A shared context is combined from every part the head's selection names: a part of this
	// run is its state on this machine, pending when this machine has none (its workflow runs on
	// another machine); a part this run does not run is its earlier result (w.before), error
	// when there is none. A shared status is never success from one part alone; ownci restate
	// writes it from the run's results before each ci-gate.
	var parts []sharedPart
	if fs := w.shared[e.context]; len(fs) > 1 {
		for _, f := range fs {
			if f == w.workflow {
				// Its own part as it is now, not as its state file reads (a write that failed).
				parts = append(parts, sharedPart{name: fileName(stem(f)), state: state, label: state, note: desc})
				continue
			}
			parts = append(parts, w.partOf(dir, e.context, f))
		}
	} else if len(matches) > 1 {
		for _, m := range matches {
			parts = append(parts, readPart(m, strings.SplitN(filepath.Base(m), "@", 2)[1]))
		}
	}
	if len(parts) > 0 {
		rank := map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}
		agg = "success"
		others := []string{}
		for _, p := range parts {
			if rank[p.state] > rank[agg] {
				agg = p.state
			}
			others = append(others, p.name+" "+p.label)
		}
		desc = sharedDesc(agg, others, desc, parts)
	}
	if err := w.p.post(e.context, agg, desc, ""); err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
		if w.unposted == nil {
			w.unposted = map[string]bool{}
		}
		w.unposted[e.context] = true
	} else {
		delete(w.unposted, e.context)
	}
}

// sharedPart is one part of a shared context: its workflow's name in the description, its state,
// how the description names it, and its own description (note; a runner's error keeps it in the
// shared one, sharedDesc).
type sharedPart struct{ name, state, label, note string }

// partOf is the part of workflow f in the shared context ctx (report). A part this run does not
// run that is a runner's error (an earlier one, or no result) names the command that runs f.
func (w *watcher) partOf(dir, ctx, f string) sharedPart {
	name := fileName(stem(f))
	if w.runWfs != nil && !w.runWfs[f] {
		again := byHandOf(w.pr, w.event, w.p.sha, f)
		switch s := w.before.state(f + "\t" + ctx); s {
		case noResult:
			return sharedPart{name: name, state: "error", label: "error", note: runnerErrorDesc("no result of "+name+" for this head", again)}
		case "error":
			return sharedPart{name: name, state: s, label: s, note: runnerErrorDesc("in "+name+" (its log has the cause)", again)}
		default:
			return sharedPart{name: name, state: s, label: s}
		}
	}
	return readPart(filepath.Join(dir, fileName(ctx)+"@"+name), name)
}

// readPart is a part from its state file of this machine; pending when there is none, or when it
// holds no state.
func readPart(path, name string) sharedPart {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a state file of this head's own log folder
	s, d, _ := strings.Cut(strings.TrimSpace(string(b)), "\t")
	if err != nil || (s != "success" && s != "pending" && s != "failure" && s != "error") {
		return sharedPart{name: name, state: "pending", label: "pending"}
	}
	return sharedPart{name: name, state: s, label: s, note: d}
}

// runQueue posts pending for every selected job whose name is known before it runs (a matrix
// job's name is known only when act expands its matrix), so that no check of the head looks
// green or absent while it waits for a free slot of the machine.
func runQueue(args []string) error {
	fs := flag.NewFlagSet("queue", flag.ContinueOnError)
	selPath := fs.String("select", "", "output of ownci select")
	logdir := fs.String("logdir", "", "folder of the logs of this head")
	repo := fs.String("repo", "openova-io/openova", "owner/name")
	sha := fs.String("sha", "", "head commit of the pull request")
	tokenFile := fs.String("token-file", "/root/.config/ownci/token", "file with the token")
	runner := fs.String("runner", machineName(), "name of this machine in the descriptions")
	dry := fs.Bool("dry", false, "print the statuses, do not post them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	all, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(*logdir, "state"), 0o750); err != nil {
		return err
	}
	p := newPoster(*repo, *sha, *tokenFile, *dry)
	var failed []string
	for i := range all {
		j := &all[i]
		if len(j.MatrixKeys) > 0 || strings.Contains(j.Name, "${{") {
			continue
		}
		w := &watcher{p: p, logdir: *logdir, workflow: j.File, runner: *runner}
		w.report(&entry{job: j, context: j.Name}, "pending", fmt.Sprintf("queued on %s since %s UTC (%s)", *runner, time.Now().UTC().Format("15:04"), j.File))
		failed = append(failed, w.unpostedContexts()...)
	}
	return postFailures(failed)
}

// result appends one line to results.tsv: workflow, context, state, seconds, log, try and the
// job's id (a matrix combination's line names the id of its job; the start line has none).
func (w *watcher) result(job, ctx, state string, secs int, logPath string) {
	f, err := os.OpenFile(w.results, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: the results file the caller names
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	if _, err := fmt.Fprintf(f, "%s\t%s\t%s\t%d\t%s\t%d\t%s\n", w.workflow, ctx, state, secs, logPath, w.try, job); err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// machineName is the name of this machine in the descriptions (its host name).
func machineName() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "ci-runner"
}

// outcome is what is known of a job: success, failure, runner or skipped for a job act started
// or skipped (done); for one it did not, failure when a job it needs failed, runner when one it
// needs met an error of the runner, skipped when one it needs was skipped and act ended with exit
// code 0, and unknown otherwise: no evidence.
func (w *watcher) outcome(id string, done map[string]string, seen, visiting map[string]bool, code int) string {
	if seen[id] {
		return done[id]
	}
	j := w.jobs[id]
	if j == nil || visiting[id] {
		return "unknown"
	}
	visiting[id] = true
	skipped, runner := false, false
	for _, n := range j.Needs {
		switch w.outcome(n, done, seen, visiting, code) {
		case "failure":
			return "failure"
		case "runner":
			runner = true
		case "skipped":
			skipped = true
		}
	}
	if runner {
		return "runner"
	}
	if skipped && code == 0 {
		return "skipped"
	}
	return "unknown"
}

// errRunAgain makes ownci watch exit with exitRunAgain.
var errRunAgain = errors.New("a job failed in a setup step: run the workflow once more")

// errDiskFull makes ownci watch exit with exitDiskFull.
var errDiskFull = errors.New("a job ended while the runner's disk was full: queue the workflow again")

// errRunnerError makes ownci watch exit with exitRunnerError.
var errRunnerError = errors.New("a job met an error of the runner, not of the change")

// createAttempt creates the log of one attempt, <dir>/<name>.<n><ext> with n one more than
// the last attempt there, and points the link <dir>/<name><ext> at it: a run again of a job
// never overwrites the log of an earlier one (a second install of pull request 9492's head
// overwrote the first one's log).
func createAttempt(dir, name, ext string) (*os.File, string, error) {
	n := 1
	if m, _ := filepath.Glob(filepath.Join(dir, name+".*"+ext)); len(m) > 0 {
		for _, p := range m {
			mid := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), name+"."), ext)
			if k, err := strconv.Atoi(mid); err == nil && k >= n {
				n = k + 1
			}
		}
	}
	for ; n < 10000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("%s.%d%s", name, n, ext))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // G304: the log folder is the caller's, the name is made here
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, path, err
		}
		link := filepath.Join(dir, name+ext)
		tmp := link + ".new"
		_ = os.Remove(tmp)
		if err := os.Symlink(filepath.Base(path), tmp); err == nil {
			_ = os.Rename(tmp, link)
		}
		return f, path, nil
	}
	return nil, "", fmt.Errorf("no free attempt number for %s", name)
}
