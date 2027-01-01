package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ownci push-judge (FND-143) tells run-push.sh, after the check of release-owned lines, one line
// a release workflow of the push (`run <wf>` or `withhold <wf>`), or `again`. It reads the
// check's verdicts (<run>/dispatch/push-check.tsv) and the commits and paths run-push.sh's git
// printed (-range); it runs no git. A refused commit withholds what its own paths select; an
// unanswered one is judged again, never waited for: a spent rate limit records `not-before
// <reset>` (at most 90 minutes) in <ci>/push/<before>/.judged-again, a file kept across restarts,
// and the poller skips the push until then (-due). After -retries judgments the commits not
// judged count as refused. A refused commit that starts no image build and that a person has marked
// (-accept, pushaccept.go) counts no more; when no other is left and every commit of the push has a
// verdict, the answer ends with `accepted`. Verdicts that end early are judged again.

const pushCheckWorkflow = "check-release-owned-lines.yaml"

const (
	rateLimitWaitCap     = 90 * time.Minute
	rateLimitWaitUnknown = time.Hour
)

var (
	pushJudgeNow = time.Now
	// pushJudgeOut is where push-judge writes its answer.
	pushJudgeOut io.Writer = os.Stdout
	// pushJudgeSelect returns the release workflows a push of the paths selects on the checkout.
	pushJudgeSelect = selectPushWorkflows
)

type judgeArgs struct {
	ci, run, before, sha, here, rangeLog string
	retries                              int
	passed, due                          bool
	accept, by, reason                   string
}

func runPushJudge(args []string) error {
	fl := flag.NewFlagSet("push-judge", flag.ContinueOnError)
	var a judgeArgs
	fl.StringVar(&a.ci, "ci", "/var/lib/ci", "the runner's folder (push/)")
	fl.StringVar(&a.run, "run", "", "the run folder of the push (workflows.txt, src/, dispatch/push-check.tsv)")
	fl.StringVar(&a.before, "before", "", "the main the push starts from")
	fl.StringVar(&a.sha, "sha", "", "the commit of the push")
	fl.StringVar(&a.here, "here", "", "the folder of run-push.sh (host-jobs.txt, not-run.txt)")
	fl.StringVar(&a.rangeLog, "range", "", "what `git log --first-parent -m --no-renames --name-only --format='commit %H' <before>..<sha>` printed (default <run>/range.log)")
	fl.IntVar(&a.retries, "retries", envRetries(), "judgments before the commits not judged count as refused (OWNCI_PUSH_RETRIES)")
	fl.BoolVar(&a.passed, "passed", false, "the check passed")
	fl.BoolVar(&a.due, "due", false, "print the time before which the push from -before is not judged again, when it is still to come")
	fl.StringVar(&a.accept, "accept", "", "mark this refused commit, which starts no image build, as judged by a person (with -by and -reason)")
	fl.StringVar(&a.by, "by", "", "with -accept: the name of who judged the commit")
	fl.StringVar(&a.reason, "reason", "", "with -accept: why the commit may be in a release")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if a.accept != "" || a.by != "" || a.reason != "" {
		said, err := acceptCommit(a.ci, a.accept, a.by, a.reason)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(pushJudgeOut, said)
		return err
	}
	if a.due {
		if a.before == "" {
			return fmt.Errorf("usage: ownci push-judge -due -before <sha> [-ci <dir>]")
		}
		at, err := judgeDue(a)
		if err != nil || at == "" {
			return err
		}
		_, err = fmt.Fprintln(pushJudgeOut, at)
		return err
	}
	if a.run == "" || a.before == "" || a.sha == "" || a.here == "" {
		return fmt.Errorf("usage: ownci push-judge -run <run> -before <sha> -sha <sha> -here <dir> [-range <file>] [-ci <dir>] [-retries <n>] [-passed]")
	}
	if a.rangeLog == "" {
		a.rangeLog = filepath.Join(a.run, "range.log")
	}
	lines, err := judgePush(a)
	if err != nil {
		return err
	}
	_, err = io.WriteString(pushJudgeOut, strings.Join(lines, "\n")+"\n")
	return err
}

func envRetries() int {
	if n, err := strconv.Atoi(os.Getenv("OWNCI_PUSH_RETRIES")); err == nil && n > 0 {
		return n
	}
	return 12
}

func logPush(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s run-push: %s\n", pushJudgeNow().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// judgeState is <ci>/push/<before>/.judged-again: the count and the not-before time.
type judgeState struct {
	tries     int
	notBefore time.Time
}

func judgeStatePath(a judgeArgs) string {
	return filepath.Join(a.ci, "push", a.before, ".judged-again")
}

// readJudgeState reads the count, then an optional `not-before <RFC 3339>`; no file is zero.
func readJudgeState(path string) (judgeState, error) {
	var s judgeState
	b, err := os.ReadFile(filepath.Clean(path))
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if s.tries, err = strconv.Atoi(strings.TrimSpace(lines[0])); err != nil {
		return s, fmt.Errorf("%s: the count of judgments %q is not a number", path, lines[0])
	}
	for _, l := range lines[1:] {
		at, ok := strings.CutPrefix(strings.TrimSpace(l), "not-before ")
		if !ok {
			return s, fmt.Errorf("%s: %q is neither the count nor a not-before line", path, l)
		}
		if s.notBefore, err = time.Parse(time.RFC3339, at); err != nil {
			return s, fmt.Errorf("%s: the not-before time %q: %w", path, at, err)
		}
	}
	return s, nil
}

func writeJudgeState(path string, s judgeState) error {
	line := strconv.Itoa(s.tries)
	if !s.notBefore.IsZero() {
		line += "\nnot-before " + s.notBefore.UTC().Format(time.RFC3339)
	}
	return writeLine(path, line)
}

// judgeDue is the not-before time while it is still to come; "" when the push may be judged now.
func judgeDue(a judgeArgs) (string, error) {
	s, err := readJudgeState(judgeStatePath(a))
	if err != nil || !s.notBefore.After(pushJudgeNow()) {
		return "", err
	}
	return s.notBefore.UTC().Format(time.RFC3339), nil
}

func judgePush(a judgeArgs) ([]string, error) {
	wfs, err := readLines(filepath.Join(a.run, "workflows.txt"))
	if err != nil {
		return nil, err
	}
	push := filepath.Join(a.ci, "push", a.sha)
	state := judgeStatePath(a)
	if a.passed {
		return judgedLines(wfs, nil), removeFile(state)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(a.run, "dispatch", "push-check.tsv")))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	verdicts := filepath.Join(a.run, "verdicts.tsv")
	if err := os.WriteFile(verdicts, raw, 0o600); err != nil {
		return nil, err
	}
	var refused, unanswered []string
	why := map[string]string{}
	judged := map[string]bool{}
	wait := time.Duration(-1)
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		judged[f[0]] = f[1] == "pass" || f[1] == "refused" || f[1] == "unanswered"
		if f[1] == "pass" {
			continue
		}
		logPush("  %s %s: %s", f[1], f[0], f[2])
		why[f[0]] = f[1] + ": " + f[2]
		switch f[1] {
		case "refused":
			refused = append(refused, f[0])
		case "unanswered":
			unanswered = append(unanswered, f[0])
			if len(f) > 3 {
				wait = max(wait, rateLimitWait(f[3], pushJudgeNow()))
			}
		}
	}
	rng, rangeErr := readRangeLog(a.rangeLog)
	var unjudged []string
	if named := len(refused) + len(unanswered); named > 0 {
		refused, unanswered = notAccepted(a, refused, rng, rangeErr), notAccepted(a, unanswered, rng, rangeErr)
		for _, c := range rng.commits {
			if !judged[c] {
				unjudged = append(unjudged, c)
			}
		}
		if len(refused)+len(unanswered)+len(unjudged) == 0 {
			logPush("a person has judged every commit of the push of %s that %s refused (%d): every release workflow of the push runs, and nothing is held", a.sha, pushCheckWorkflow, named)
			return append(judgedLines(wfs, nil), "accepted"), removeFile(state)
		}
	}
	if len(unanswered) > 0 || len(refused) == 0 {
		cause := fmt.Sprintf("GitHub's API could not answer for %d commit(s)", len(unanswered))
		if len(unjudged) > 0 {
			cause = fmt.Sprintf("the check left no verdict of %d commit(s), the first %s", len(unjudged), unjudged[0])
		} else if len(unanswered) == 0 {
			cause = "the check left no verdict of a refused or unanswered commit"
		}
		s, err := readJudgeState(state)
		if err != nil {
			return nil, err
		}
		s.tries++
		if s.tries < a.retries {
			s.notBefore = time.Time{}
			if wait >= 0 {
				s.notBefore = pushJudgeNow().Add(wait)
			}
			return []string{"again"}, judgeAgain(a, push, state, s, cause)
		}
		if len(unanswered)+len(unjudged) > 0 {
			refused = append(append(refused, unanswered...), unjudged...)
		} else if rangeErr != nil {
			return nil, rangeErr
		} else {
			refused = rng.commits
		}
		logPush("REFUSED after %d judgments: %s; they count as refused", s.tries, cause)
	}
	if err := removeFile(state); err != nil {
		return nil, err
	}
	if len(why) > 0 && rangeErr == nil { // without a verdict no commit was refused by itself: the next chain judges them all anew
		if err := noteRefusals(a, refused, why, rng); err != nil {
			return nil, err
		}
	}
	withheld := withheldBy(a, refused, wfs, rng, rangeErr)
	out := judgedLines(wfs, withheld)
	if len(withheld) == 0 {
		logPush("REFUSED: %s refused %d commit(s) of the push of %s (it has landed; see %s): their paths select no release workflow, so every release workflow of the push runs", pushCheckWorkflow, len(refused), a.sha, verdicts)
		return out, nil
	}
	names := strings.Join(withheld, " ")
	rerun := filepath.Join(push, "to-rerun")
	logPush("REFUSED: %s refused %d commit(s) of the push of %s (it has landed; see %s): withheld, as their paths select them: %s; the push's other release workflows run; %s runs the withheld ones once a person has judged the commits", pushCheckWorkflow, len(refused), a.sha, verdicts, names, rerun)
	return out, writeLine(rerun, fmt.Sprintf("OWNCI_PUSH_BEFORE=%s sh %s %s %s", a.before, filepath.Join(a.here, "run-push.sh"), a.sha, names))
}

// judgeAgain writes the state, removes .pushed and sets last-main back (or writes to-rerun).
func judgeAgain(a judgeArgs, push, state string, s judgeState, why string) error {
	if err := writeJudgeState(state, s); err != nil {
		return err
	}
	if err := removeFile(filepath.Join(push, ".pushed")); err != nil {
		return err
	}
	when := "at the next poll"
	if !s.notBefore.IsZero() {
		when = "after GitHub's rate limit resets, at " + s.notBefore.UTC().Format(time.RFC3339)
	}
	lastMain := filepath.Join(a.ci, "push", "last-main")
	b, _ := os.ReadFile(filepath.Clean(lastMain))
	if strings.TrimSpace(string(b)) == a.sha {
		if err := writeLine(lastMain, a.before); err != nil {
			return err
		}
		logPush("JUDGED AGAIN %s (%d of %d): %s; none of the push's release workflows runs now", strings.ToUpper(when), s.tries, a.retries, why)
		return nil
	}
	rerun := filepath.Join(push, "to-rerun")
	if err := writeLine(rerun, fmt.Sprintf("OWNCI_PUSH_BEFORE=%s sh %s %s", a.before, filepath.Join(a.here, "run-push.sh"), a.sha)); err != nil {
		return err
	}
	logPush("JUDGED AGAIN (%d of %d): %s; none of the push's release workflows runs now; the poller's last-main is not %s, so %s judges it again (run it %s)", s.tries, a.retries, why, a.sha, rerun, when)
	return nil
}

// rateLimitWait is the time until the reset (one hour when unknown), at most 90 minutes.
func rateLimitWait(reset string, now time.Time) time.Duration {
	d := rateLimitWaitUnknown
	if t, err := time.Parse(time.RFC3339, reset); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), rateLimitWaitCap)
}

// pushRange is the push's first-parent commits, newest first, and the paths each changed.
type pushRange struct {
	commits []string
	paths   map[string][]string
}

func readRangeLog(path string) (pushRange, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return pushRange{}, fmt.Errorf("the commits of the push: %w", err)
	}
	r, err := parseRangeLog(string(b))
	if err != nil {
		return pushRange{}, fmt.Errorf("the commits of the push (%s): %w", path, err)
	}
	return r, nil
}

// parseRangeLog reads `git log --name-only --format='commit %H'`: a `commit <id>` line, then the
// paths that commit changed (a quoted path is unquoted).
func parseRangeLog(text string) (pushRange, error) {
	r := pushRange{paths: map[string][]string{}}
	cur := ""
	for i, l := range strings.Split(text, "\n") {
		if l == "" {
			continue
		}
		if id, ok := strings.CutPrefix(l, "commit "); ok && isCommitID(id) {
			if _, seen := r.paths[id]; seen {
				return pushRange{}, fmt.Errorf("line %d: commit %s twice", i+1, id)
			}
			cur = id
			r.commits = append(r.commits, id)
			r.paths[id] = []string{}
			continue
		}
		if cur == "" {
			return pushRange{}, fmt.Errorf("line %d: %q comes before any `commit <id>` line", i+1, l)
		}
		p := l
		if strings.HasPrefix(l, `"`) {
			var err error
			if p, err = strconv.Unquote(l); err != nil {
				return pushRange{}, fmt.Errorf("line %d: the quoted path %s: %w", i+1, l, err)
			}
		}
		r.paths[cur] = append(r.paths[cur], p)
	}
	return r, nil
}

// isCommitID is a full commit id of git: 40 (SHA-1) or 64 (SHA-256) lower-case hex digits.
func isCommitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// withheldBy is what the refused commits' paths select (every release workflow when unknown).
func withheldBy(a judgeArgs, refused, wfs []string, rng pushRange, rangeErr error) []string {
	var paths []string
	ok := len(refused) > 0 && rangeErr == nil
	if rangeErr != nil {
		logPush("%v", rangeErr)
	}
	for _, c := range refused {
		p, in := rng.paths[c]
		if !in && rangeErr == nil {
			logPush("the refused commit %s is not in the commits of the push", c)
		}
		ok = ok && in
		paths = append(paths, p...)
	}
	selected := map[string]bool{}
	if ok {
		sel, err := pushJudgeSelect(filepath.Join(a.run, "src"), paths, a.here)
		ok = err == nil
		for _, wf := range sel {
			selected[wf] = true
		}
	}
	if !ok {
		logPush("the workflows the refused commits select could not be read: every release workflow of this push is withheld")
	}
	var out []string
	for _, wf := range wfs {
		if wf != pushCheckWorkflow && (!ok || selected[wf]) {
			out = append(out, wf)
		}
	}
	return out
}

// judgedLines is `run <workflow>` or `withhold <workflow>` for each workflow but the check.
func judgedLines(wfs, withheld []string) []string {
	out := []string{}
	for _, wf := range wfs {
		switch {
		case wf == pushCheckWorkflow:
		case contains(withheld, wf):
			out = append(out, "withhold "+wf)
		default:
			out = append(out, "run "+wf)
		}
	}
	return out
}

// selectPushWorkflows is ownci select -event push on the checkout for the paths.
func selectPushWorkflows(repo string, paths []string, here string) ([]string, error) {
	host, err := readHostJobs(filepath.Join(here, "host-jobs.txt"))
	if err != nil {
		return nil, err
	}
	notRun, err := readNotRun(filepath.Join(here, "not-run.txt"))
	if err != nil {
		return nil, err
	}
	eventName = "push"
	pathsNotApplied = map[string]bool{}
	sels, err := selectRepo(repo, paths, "main", "synchronize", host, notRun)
	var out []string
	for _, s := range sels {
		if s.Decision == "run" && !contains(out, s.File) {
			out = append(out, s.File)
		}
	}
	return out, err
}

func writeLine(path, line string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(line+"\n"), 0o600)
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
