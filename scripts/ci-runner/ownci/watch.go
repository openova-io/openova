package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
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
	// calls is the local reusable workflow the job calls (called.go); nil for a job with steps.
	calls *workflowCall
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
	Job       string         `json:"job"` // "<workflow>/<job>", of a called job "<caller>/<workflow>/<job>"
	Matrix    map[string]any `json:"matrix"`
	Msg       string         `json:"msg"`
	Raw       bool           `json:"raw_output"`
	JobResult string         `json:"jobResult"`
	Level     string         `json:"level"`
	Stage     string         `json:"stage"`
	Step      string         `json:"step"`
}

// progress is what act's lines have said of one run.
type progress struct {
	result     string // success, failure, cancelled, skipped, timedout, ended; "" while it runs
	failedStep string
	// started: act printed this run's "⭐ Run Set up job"; errLine: act logged an error of
	// this run (level error with its job and matrix: the error that fails it, setJobError).
	started     bool
	errLine     bool
	softFailure bool // act printed "Failed but continue next step": its next Failure line is that step's
}

// entry is one run of a job: the job, or one combination of its matrix.
type entry struct {
	progress
	job     *selJob
	context string
	log     *os.File
	logPath string
	start   time.Time
	seconds int
	// called holds the runs of the jobs a caller calls, calledOrder their names as they came,
	// ended the end of the last one once all have ended (settle in called.go).
	called      map[string]*calledRun
	calledOrder []string
	ended       time.Time
	// needsFailed names the jobs it needs that failed, when that is why it did not run.
	needsFailed string
	// unexpanded: a matrix job judged as a whole, before act made its combinations; its context
	// is the template of a name.
	unexpanded bool
}

// row is the context the entry's line of results.tsv carries: none for a matrix job that was
// never expanded. The template of a name is no job a later try could judge (readResults).
func (e *entry) row() string {
	if e.unexpanded {
		return ""
	}
	return e.context
}

// matrix is true for a job that act expands into combinations.
func (j *selJob) matrix() bool { return len(j.MatrixKeys) > 0 || matrixExpr.MatchString(j.Name) }

// queued is true for a job whose check has a name before it runs: ownci queue posts it pending.
func (j *selJob) queued() bool { return len(j.MatrixKeys) == 0 && !strings.Contains(j.Name, "${{") }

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
	endedBy  string // why the run was ended when it is no time limit (checkFolder); "" otherwise
	stopAct  func()
	// shared maps a context two or more selected workflows share to those workflow files.
	shared map[string][]string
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
	// began is when this try started (Unix milliseconds): the ledger's order of the results.
	began int64
	// alone: a report of this try did not reach the ledger (reportedAlone).
	alone bool
	// minFree (GB) and free: a job that ends unsuccessfully while the machine's disk has less
	// than minFree GB left is no failure of the story ("no space left on device" on ci-runner-1,
	// 3 December): its status is error "runner disk full" and the workflow is queued again.
	minFree  float64
	free     func() float64
	diskFull []string
	// tag names the run and this machine in the name of every log it writes (attemptTag).
	tag string
	// background: the statuses are posted one after another beside the reader of act's output
	// (inOrder); posted is closed when the last one handed over has been posted.
	background bool
	posted     chan struct{}
}

// exitRunAgain is the exit code of ownci watch that asks run-workflow.sh to run the workflow
// once more: a job failed in a step of the runner's making (setupStep), no failure was written.
const exitRunAgain = 75

// exitDiskFull is the exit code of ownci watch that asks run-workflow.sh to free space and queue
// the workflow again: a job ended while the machine's disk was full (minFree).
const exitDiskFull = 76

// freeGB is the space left on the file system of path in GB, or -1 when it cannot be read.
func freeGB(path string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
}

var setupStepRe = regexp.MustCompile(`(?i)^([^|]*\| )?(post |set ?up |install |actions/checkout|actions/setup-|[^ ]*/setup-[^ ]*@|docker pull|pull |download |fetch )`)

// setupStep is true for a step of the runner's making rather than the check itself: a
// checkout, a setup-* action, a "Set up ..." or "Install ..." step, a "Post ..." step, an image
// pull, a download or act's fetch of an action. Under load these fail on the machine, not on
// the code (pull request 9482: actions/checkout@v4 twice; 9474: Post Set up kind; 11003:
// github.com answered 503 to the fetch of actions/setup-go@v5).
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
	called := fs.String("called", "", "file of the jobs the workflow's callers call, lines '<caller id>\t<called workflow's name>\t<job id>\t<timeout-minutes>'")
	attempt := fs.Int("attempt", 2, "1 for a first run that may be run again (run-workflow.sh); 2 (default) writes every failure")
	try := fs.Int("try", 0, "the number of this run of the workflow in the run folder, higher for each later one (default: -attempt)")
	minFree := fs.Float64("min-free-gb", 5, "a job that ends unsuccessfully with less free space on / is written error 'runner disk full' and the workflow is queued again (exit 76)")
	folder := fs.String("folder", "", "the folder of this run on the machine (job-folder.sh)")
	folderMax := fs.Float64("folder-gb", 60, "the run is ended when -folder holds more than this")
	runID := fs.String("run", "", "the run, named in every log's name with this machine (default: the run folder of -results, run-<time>-<pid>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 || *selPath == "" || *wfFile == "" || *logdir == "" || *sha == "" {
		return fmt.Errorf("usage: ownci watch -select F -workflow W -logdir D -sha S -- <act command>")
	}
	all, err := readSelection(*selPath)
	if err != nil {
		return err
	}
	calls, err := readCalled(*called)
	if err != nil {
		return err
	}
	if *results == "" {
		*results = filepath.Join(*logdir, "results.tsv")
	}
	if r := filepath.Base(filepath.Dir(*results)); *runID == "" && strings.HasPrefix(r, "run-") {
		*runID = r
	}
	w := &watcher{p: newPoster(*repo, *sha, *tokenFile, *dry).withLedger(), logdir: *logdir, results: *results, workflow: *wfFile, runner: *runner,
		jobs: map[string]*selJob{}, dupNames: map[string]bool{}, entries: map[string]*entry{}, limits: readLimits(*timeouts), attempt: *attempt, try: *try, began: time.Now().UnixMilli(),
		minFree: *minFree, free: func() float64 { return freeGB("/") }, tag: attemptTag(*runID, *runner), background: true}
	defer w.waitPosted()
	files := map[string]map[string]bool{}
	for i := range all {
		j := &all[i]
		if files[j.Name] == nil {
			files[j.Name] = map[string]bool{}
		}
		files[j.Name][j.File] = true
		if j.File == *wfFile {
			w.jobs[j.ID] = j
			j.calls = calls[j.ID]
		}
	}
	for n, fs := range files {
		if len(fs) > 1 {
			w.dupNames[n] = true
		}
	}
	w.shared = sharedContexts(all)
	if len(w.jobs) == 0 {
		return fmt.Errorf("no selected job of %s in %s", *wfFile, *selPath)
	}
	if err := os.MkdirAll(filepath.Join(*logdir, "state"), 0o750); err != nil {
		return err
	}
	raw, rawPath, err := createAttempt(*logdir, "act-"+stem(*wfFile), w.tag, ".jsonl")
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

	// The port of act's artifact server: the kernel's, held until act has ended (port.go).
	cmdArgs, port, release, err := reserveArtifactPort(cmdArgs)
	if err != nil {
		return err
	}
	defer release()
	if port != 0 {
		fmt.Fprintf(os.Stderr, "ownci: act's artifact server gets the port %d, reserved until act ends\n", port)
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
	measure := make(chan struct{})
	go w.checkLimits(stopCheck, 30*time.Second, measure)
	if *folder != "" {
		go w.checkFolder(stopCheck, measure, func() float64 { return folderGB(*folder) }, *folderMax)
	}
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
// At every fourth look it asks checkFolder to measure, and never waits for it: a slow measure
// holds no time limit up.
func (w *watcher) checkLimits(stop chan struct{}, every time.Duration, measure chan<- struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if n%4 == 0 {
			select {
			case measure <- struct{}{}:
			default: // the last measure still runs, or the run has no folder
			}
		}
		w.em.Lock()
		var late *entry
		var limit time.Duration
		for _, k := range w.order {
			if d, is := w.late(w.entries[k]); is {
				late, limit = w.entries[k], d
				break
			}
		}
		if late != nil && w.timedOut == "" {
			w.timedOut = late.context
			w.complete(late, "timedout", fmt.Sprintf(" (its limit is %s: timeout-minutes, or 90 min when none is set)", limit))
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
// step and waits for the run again, or waits itself for such a job (needs form no circle).
func (w *watcher) inRetry(ids []string) bool {
	for _, id := range ids {
		if w.inRetry(w.failedNeeds(w.jobs[id])) {
			return true
		}
	}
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
	e := &entry{job: j, context: ctx, start: time.Now(), unexpanded: len(matrix) == 0 && j.matrix()}
	name := fileName(ctx)
	if w.dupNames[j.Name] {
		name += "--" + fileName(stem(w.workflow))
	}
	f, path, err := createAttempt(w.logdir, logName(name), w.tag, ".log")
	e.logPath = path
	if err == nil {
		e.log = f
	}
	w.entries[key] = e
	w.order = append(w.order, key)
	if announce {
		post := w.p.post
		if w.try == 1 && j.queued() {
			post = w.p.postNote // ownci queue has posted this check pending; publish leaves it at that when the ledger says so
		}
		w.reportBy(post, e, "pending", fmt.Sprintf("running on %s since %s UTC (act, %s)", w.runner, time.Now().UTC().Format("15:04"), j.Mode))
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
	if caller, run := w.callerOf(l.Job); caller != nil {
		w.handleCalled(caller, run, &l)
		return
	}
	j := w.jobs[l.JobID]
	if j == nil {
		return
	}
	w.settle(j.Needs)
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
	if res := e.read(&l); res != "" && e.result == "" {
		w.complete(e, res, "")
	}
}

// read takes what a line of the run says into p, and is the run's result when the line is its end.
func (p *progress) read(l *actLine) string {
	// An annotation (::error:: prints an error-level line "❗  ::error::...") fails nothing, and
	// neither does a step allowed to fail (continue-on-error: act prints "Failed but continue
	// next step", then the step's "❌  Failure - " line).
	if !l.Raw && (l.Level == "error" || l.Level == "fatal") && !strings.HasPrefix(strings.TrimSpace(l.Msg), "❗") {
		p.errLine = true
	}
	if !l.Raw && strings.Contains(l.Msg, "Failed but continue next step") {
		p.softFailure = true
	}
	if !l.Raw && strings.Contains(l.Msg, "⭐ Run Set up job") {
		p.started = true
	}
	if !l.Raw && strings.Contains(l.Msg, "❌  Failure - ") && p.softFailure {
		p.softFailure = false
	} else if !l.Raw && strings.Contains(l.Msg, "❌  Failure - ") && p.failedStep == "" {
		s := strings.TrimSpace(l.Msg[strings.Index(l.Msg, "❌  Failure - ")+len("❌  Failure - "):])
		if i := strings.LastIndex(s, " ["); i > 0 {
			s = s[:i]
		}
		p.failedStep = strings.TrimPrefix(s, "Main ")
	}
	// act fetches an action before its step runs (stage "Pre"); a failed fetch prints an error
	// line of that step and no "❌  Failure - " line (pull request 11003: "failed to fetch
	// \"https://github.com/actions/setup-go\" version \"v5\": ... status code: 503").
	if !l.Raw && l.Level == "error" && l.Stage == "Pre" && strings.HasPrefix(l.Msg, "failed to fetch ") && p.failedStep == "" {
		p.failedStep = "fetch " + l.Step
	}
	// act keeps one result for all combinations of a matrix, and its end message follows
	// it: a combination that passed after another failed ends "🏁  Job failed" too. What
	// fails a combination is logged as an error of that combination (setJobError), or as a
	// "❌  Failure - " step. A combination with neither, whose own start ("⭐ Run Set up
	// job") and end act printed, passed; any other is a failure.
	if len(l.Matrix) > 0 && l.JobResult == "failure" && p.failedStep == "" && !p.errLine && p.started {
		return "success"
	}
	return l.JobResult
}

func (w *watcher) complete(e *entry, res, note string) {
	e.result = res
	if e.ended.IsZero() {
		e.ended = time.Now()
	}
	e.seconds = int(e.ended.Sub(e.start).Seconds())
	if res != "success" && res != "skipped" && w.endedBy == "" && w.free != nil {
		if gb := w.free(); gb >= 0 && gb < w.minFree {
			if e.log != nil {
				_, _ = fmt.Fprintf(e.log, "[ownci] %s after %ds with %.1f GB free on the runner's disk: no result of the story; the workflow is queued again\n", res, e.seconds, gb)
				_ = e.log.Close()
				e.log = nil
			}
			w.diskFull = append(w.diskFull, e.context)
			w.result(e.job.ID, e.row(), "error", e.seconds, e.logPath)
			if e.unexpanded {
				return // the run again posts under the names of the combinations, never this one
			}
			w.report(e, "error", fmt.Sprintf("runner disk full: %.1f GB free on %s when the job ended; queued again; log %s", gb, w.runner, filepath.Base(e.logPath)))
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
			w.result(e.job.ID, e.row(), "pending", e.seconds, e.logPath)
			w.report(e, "pending", fmt.Sprintf("failed in the setup step %s: runs once more on %s", e.failedStep, w.runner))
			return
		}
		note = " (failed twice in " + e.failedStep + ")" + note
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
	case "overfull":
		state = "error"
		d = w.endedBy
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
	// The log by its name in the head folder (/var/lib/ci/<pr>/<sha>/, known from the pull
	// request and the head): the whole path cut the name off at GitHub's 140 characters.
	d += "; log " + filepath.Base(e.logPath)
	w.result(e.job.ID, e.row(), state, e.seconds, e.logPath)
	w.report(e, state, d)
}

// finish decides the jobs act never started and the runs it never ended. A job is written
// skipped only on evidence: act's own line that it skipped it (keep, handle), or, when act ended
// with exit code 0, a job it needs that ended skipped. A job act neither started nor skipped has
// no such evidence (act stops a workflow's later stages when it cannot evaluate an if, build a
// job or remove a job's container): the workflow runs once more, and then the job is written
// error "did not run" with act's exit code and its last error.
func (w *watcher) finish(code int, rawPath string) error {
	w.em.Lock()
	defer w.em.Unlock()
	ids := make([]string, 0, len(w.jobs))
	for id := range w.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	w.settle(ids)
	if len(w.diskFull) > 0 {
		fmt.Fprintf(os.Stderr, "ownci: %s: %s ended while the runner's disk was full: the workflow is queued again\n", w.workflow, strings.Join(w.diskFull, ", "))
		w.giveUp()
		return errDiskFull
	}
	if w.attempt < 2 && len(w.retry) > 0 {
		// The jobs that did not end, or never ran, are judged by the run again.
		fmt.Fprintf(os.Stderr, "ownci: %s failed in a setup step (%s): the workflow runs once more\n", w.workflow, strings.Join(w.retry, ", "))
		w.giveUp()
		return errRunAgain
	}
	// done: the outcome of each job act started or skipped: failure when a run of it (a
	// combination of its matrix) failed or did not end, skipped when act skipped every run of
	// it, else success.
	done := map[string]string{}
	seen := map[string]bool{}
	for _, k := range w.order {
		e := w.entries[k]
		id := e.job.ID
		seen[id] = true
		r := "failure"
		if e.result == "success" || e.result == "skipped" {
			r = e.result
		}
		switch {
		case r == "failure" || done[id] == "failure":
			done[id] = "failure"
		case r == "success" || done[id] == "success":
			done[id] = "success"
		default:
			done[id] = "skipped"
		}
	}
	var unknown []string
	for _, id := range ids {
		if seen[id] {
			if e := w.entries[id]; e != nil {
				unknown = append(unknown, e.uncalled()...)
			}
		} else if w.outcome(id, done, seen, map[string]bool{}, code) == "unknown" {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 && w.attempt < 2 && w.timedOut == "" {
		fmt.Fprintf(os.Stderr, "ownci: %s: act neither started nor skipped %s (exit code %d%s): the workflow runs once more\n",
			w.workflow, strings.Join(unknown, ", "), code, w.errNote())
		w.giveUp()
		return errRunAgain
	}
	failed := false
	for _, k := range w.order {
		e := w.entries[k]
		if e.result == "" {
			if w.timedOut != "" {
				w.complete(e, "ended", " (the run was ended: "+w.why()+")")
			} else if missing := e.uncalled(); len(missing) > 0 {
				w.complete(e, "notrun", fmt.Sprintf(" (act exit code %d; act neither started nor skipped %s%s)", code, strings.Join(missing, ", "), w.errNote()))
			} else {
				w.complete(e, "failure", fmt.Sprintf(" (act ended with exit code %d before the job ended%s)", code, w.errNote()))
			}
		}
		if e.result != "success" && e.result != "skipped" {
			failed = true
		}
	}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		j := w.jobs[id]
		// The status of a matrix job that never ran keeps the expression in its name, as GitHub
		// shows it; results.tsv gets no such name (row).
		e := &entry{job: j, context: j.Name, start: time.Now(), logPath: rawPath, unexpanded: j.matrix()}
		var bad []string
		for _, n := range j.Needs {
			if w.outcome(n, done, seen, map[string]bool{}, code) == "failure" {
				bad = append(bad, n)
			}
		}
		e.needsFailed = strings.Join(bad, ", ")
		switch o := w.outcome(id, done, seen, map[string]bool{}, code); {
		case w.timedOut != "":
			failed = true
			w.complete(e, "ended", " (not run: the run was ended, "+w.why()+")")
		case len(bad) > 0:
			failed = true
			w.complete(e, "needsfailed", "")
		case o == "skipped":
			w.complete(e, "skipped", " (not run: a job it needs was skipped)")
		default:
			failed = true
			w.complete(e, "notrun", fmt.Sprintf(" (act exit code %d; act neither started nor skipped it%s)", code, w.errNote()))
		}
	}
	if len(w.diskFull) > 0 {
		fmt.Fprintf(os.Stderr, "ownci: %s: %s ended while the runner's disk was full: the workflow is queued again\n", w.workflow, strings.Join(w.diskFull, ", "))
		w.giveUp()
		return errDiskFull
	}
	if failed || code != 0 {
		return fmt.Errorf("%s: a job failed or did not run (act exit code %d)", w.workflow, code)
	}
	// The evidence that this try judged every job and all passed: a matrix may be smaller in it
	// than in the try before, and only this line makes that try's combinations history.
	if !w.p.cancelled.Load() {
		w.result("", "", "end", 0, rawPath)
	}
	return nil
}

// giveUp writes the result error, and posts nothing, for every job and combination that started and
// has no end, before the workflow runs again. The run again judges it (a later try's result takes
// the place of this one), but its matrix may leave the combination out, because this try did part
// of its work: then nobody would say that it never ended.
func (w *watcher) giveUp() {
	for _, k := range w.order {
		if e := w.entries[k]; e.started && e.result == "" {
			w.result(e.job.ID, e.row(), "error", int(time.Since(e.start).Seconds()), e.logPath)
		}
	}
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
func (w *watcher) report(e *entry, state, desc string) { w.reportBy(w.p.post, e, state, desc) }

// reportBy is report with the way the status is posted: post, or postNote.
func (w *watcher) reportBy(post postFunc, e *entry, state, desc string) {
	w.inOrder(func() { w.publish(post, e.context, state, desc) })
}

// inOrder runs f after every f given before it. A status can wait an hour for GitHub's budget
// (budgetWait); in the background it holds up neither the reader of act's output nor the time
// limits of the jobs, which would else count the wait as the job's own time.
func (w *watcher) inOrder(f func()) {
	if !w.background {
		f()
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	before, done := w.posted, make(chan struct{})
	w.posted = done
	go func() {
		defer close(done)
		if before != nil {
			<-before
		}
		f()
	}()
}

// waitPosted returns when every status handed over so far has been posted or refused.
func (w *watcher) waitPosted() {
	w.mu.Lock()
	last := w.posted
	w.mu.Unlock()
	if last != nil {
		<-last
	}
}

// ofThisRun says whether a try that began at start is of this run: its queue entry (ownci queue), or a
// try of this workflow, this one or an earlier one.
func (w *watcher) ofThisRun(start int64) bool {
	if start == w.began || start == runStart(filepath.Dir(w.results)) {
		return true
	}
	ls, _ := readLines(w.results) // unreadable: not known, and the status is posted
	for _, l := range ls {
		f := strings.Split(l, "\t")
		if len(f) > 7 && f[0] == w.workflow && f[2] == "start" && f[7] == strconv.FormatInt(start, 10) {
			return true
		}
	}
	return false
}

// publish records this workflow's part of a context and posts what the context then is; a pending
// where one of this run stands is recorded only (postNewestBy).
func (w *watcher) publish(post postFunc, context, state, desc string) {
	dir := filepath.Join(w.logdir, "state")
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the lock of this head's own log folder
	if err == nil {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); _ = lock.Close() }()
	}
	base := fileName(context)
	if state == "pending" {
		desc = withTry(desc, w.began)
	}
	w.keepState(context, state, desc)
	mine := []share{{context, w.workflow, w.began, state, desc}}
	if w.p.postNewestBy(post, mine, w.localParts, nil, w.ofThisRun) {
		return
	}
	// Without the ledger the commit alone says which try works: that status is never left out.
	w.reportedAlone()
	matches, _ := filepath.Glob(filepath.Join(dir, base+"@*"))
	agg, others := state, []string{}
	// A part this machine has no state of (its workflow ran on another machine) is pending here:
	// a shared status is never success from one part alone. ownci restate writes it from the
	// run's results before each ci-gate.
	var missing []string
	if parts := w.shared[context]; len(parts) > 1 {
		have := map[string]bool{}
		for _, m := range matches {
			have[strings.SplitN(filepath.Base(m), "@", 2)[1]] = true
		}
		for _, f := range parts {
			if s := fileName(stem(f)); !have[s] {
				missing = append(missing, s)
			}
		}
	}
	if len(matches) > 1 || len(missing) > 0 {
		rank := map[string]int{"success": 0, "pending": 1, "failure": 2, "error": 2}
		agg = "success"
		try := int64(0)
		for _, m := range matches {
			b, _ := os.ReadFile(m) //nolint:gosec // G304: a state file of this head's own log folder
			s, d, _ := strings.Cut(strings.TrimSpace(string(b)), "\t")
			if s == "pending" {
				try = max(try, tryIn(d))
			}
			if rank[s] > rank[agg] {
				agg = s
			}
			others = append(others, strings.SplitN(filepath.Base(m), "@", 2)[1]+" "+s)
		}
		for _, s := range missing {
			if rank["pending"] > rank[agg] {
				agg = "pending"
			}
			others = append(others, s+" pending")
		}
		desc = fmt.Sprintf("%s (%s); %s", agg, strings.Join(others, ", "), desc)
		if agg == "pending" {
			desc = waitsFor(desc, try)
		}
	}
	if err := w.p.post(context, agg, desc, ""); err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
	}
}

// keepState writes this workflow's part of a context for the other watchers of this machine.
func (w *watcher) keepState(context, state, desc string) {
	f := filepath.Join(w.logdir, "state", fileName(context)+"@"+fileName(stem(w.workflow)))
	if err := os.WriteFile(f, []byte(state+"\t"+desc+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
	}
}

// localParts names the parts of a context this machine knows, with their states ("": it knows
// only that the part exists), for a part the ledger does not have.
func (w *watcher) localParts(context string) map[string]string {
	out := map[string]string{}
	for _, f := range w.shared[context] {
		out[fileName(stem(f))] = ""
	}
	base := fileName(context)
	matches, _ := filepath.Glob(filepath.Join(w.logdir, "state", base+"@*"))
	for _, m := range matches {
		b, _ := os.ReadFile(m) //nolint:gosec // G304: a state file of this head's own log folder
		out[strings.TrimPrefix(filepath.Base(m), base+"@")] = strings.SplitN(strings.TrimSpace(string(b)), "\t", 2)[0]
	}
	return out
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
	p, run := newPoster(*repo, *sha, *tokenFile, *dry).withLedger(), filepath.Dir(*selPath)
	queueAll(p, all, *logdir, *runner, runStart(run))
	return queueRefused(p, *selPath, run, *runner)
}

// queueRefused ends the checks of every refused workflow (select.go) as an error with the reason, as those
// of a workflow that did not run (unrun): nothing starts it, so nothing else would end them.
func queueRefused(p *poster, selection, run, runner string) error {
	lines, err := readLines(selection)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) < 8 || f[3] != modeRefused || seen[f[1]] {
			continue
		}
		seen[f[1]] = true
		if err := os.WriteFile(filepath.Join(run, "out-"+stem(f[1])+".txt"), []byte(f[7]+"\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "ownci:", err) // the check ends without its reason
		}
		// Its error says that the workflow has not run, which is so.
		fmt.Fprintln(os.Stderr, "ownci:", unrun(p, run, f[1], runner, 1))
	}
	return nil
}

// queueAll records every named job as pending in one exchange with the ledger and posts them. An
// entry is as old as its run (began, the selection lies in the run's folder), not as this call:
// the error of a workflow that never started has the run's time (ownci unrun) and must end it. The
// machine named is the one that holds the round: a light workflow waits for any machine with room
// (light-run.sh), and its running status names the one that took it.
func queueAll(p *poster, all []selJob, logdir, runner string, began int64) {
	now := time.Now().UTC()
	var ws []*watcher
	var parts []share
	var texts []string
	for i := range all {
		j := &all[i]
		if !j.queued() {
			continue
		}
		w := &watcher{p: p, logdir: logdir, workflow: j.File, runner: runner, began: began}
		e := share{j.Name, j.File, w.began, "pending", fmt.Sprintf("queued since %s UTC, round on %s (%s)", now.Format("15:04"), runner, j.File)}
		ws, texts = append(ws, w), append(texts, e.Desc)
		e.Desc = withTry(e.Desc, w.began)
		w.keepState(e.Context, e.State, e.Desc)
		parts = append(parts, e)
	}
	if p.postNewest(parts, (&watcher{logdir: logdir}).localParts, nil) {
		return
	}
	for i, w := range ws {
		w.report(&entry{context: parts[i].Context}, parts[i].State, texts[i])
	}
}

// result appends one line to results.tsv: workflow, context, state, seconds, log, try and the
// job's id (a matrix combination's line names the id of its job; the start line and the end
// line have none; a matrix job that was never expanded has its id and no context), and when the
// try started.
func (w *watcher) result(job, ctx, state string, secs int, logPath string) {
	f, err := os.OpenFile(w.results, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: the results file the caller names
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	if _, err := fmt.Fprintf(f, "%s\t%s\t%s\t%d\t%s\t%d\t%s\t%d\n", w.workflow, ctx, state, secs, logPath, w.try, job, w.began); err != nil {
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

// outcome is what is known of a job: success, failure or skipped for a job act started or
// skipped (done); for one it did not, failure when a job it needs failed, skipped when one it
// needs was skipped and act ended with exit code 0, and unknown otherwise: no evidence.
func (w *watcher) outcome(id string, done map[string]string, seen, visiting map[string]bool, code int) string {
	if seen[id] {
		return done[id]
	}
	j := w.jobs[id]
	if j == nil || visiting[id] {
		return "unknown"
	}
	visiting[id] = true
	skipped := false
	for _, n := range j.Needs {
		switch w.outcome(n, done, seen, visiting, code) {
		case "failure":
			return "failure"
		case "skipped":
			skipped = true
		}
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

// createAttempt creates the log of one attempt, <dir>/<name>.<tag>.<n><ext> (<dir>/<name>.<n><ext>
// without a tag) with n one more than the last attempt of that name and tag there, and points the
// link <dir>/<name><ext> at it: a run again of a job never overwrites the log of an earlier one (a
// second install of pull request 9492's head overwrote the first one's log). The tag names the run
// and the machine (attemptTag): n alone was chosen per machine, and on 19 December two runs of
// head fe62044d1e of pull request 11011 both wrote <job>.1.log, one on ci-runner-1 and one on
// ci-runner-3, which the copies between the machines then put over each other.
func createAttempt(dir, name, tag, ext string) (*os.File, string, error) {
	prefix := name + "."
	if tag != "" {
		prefix += tag + "."
	}
	n := 1
	if m, _ := filepath.Glob(filepath.Join(dir, prefix+"*"+ext)); len(m) > 0 {
		for _, p := range m {
			mid := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), prefix), ext)
			if k, err := strconv.Atoi(mid); err == nil && k >= n {
				n = k + 1
			}
		}
	}
	for ; n < 10000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("%s%d%s", prefix, n, ext))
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

// attemptTag is the part of a log's name that names its run (the run folder run-<time>-<pid>,
// without "run-") and the machine that writes it, so that no two runs and no two machines write
// one file: <job>.20261219T125357Z-3176779.ci-runner-3.1.log.
func attemptTag(run, machine string) string {
	var parts []string
	for _, p := range []string{strings.TrimPrefix(run, "run-"), machine} {
		if p != "" {
			parts = append(parts, fileName(p))
		}
	}
	return strings.Join(parts, ".")
}

// maxLogName is the most characters of a job's part of a log's name: with the run, the machine
// and the try, the name stays short enough for the status to name it whole.
const maxLogName = 40

// logName is a job's part of its log's name: the name itself, or a longer one's first characters
// and a short hash of it (two long names with the same start still differ).
func logName(name string) string {
	if len(name) <= maxLogName {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:maxLogName-8] + "-" + hex.EncodeToString(sum[:])[:7]
}
