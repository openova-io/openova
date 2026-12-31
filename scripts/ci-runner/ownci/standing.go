package main

// ownci standing: one standing installation follows the releases of main in place.
//
// After each cut run-push.sh writes the candidate it staged and signed into <ci>/push/staged. The
// poller asks `ownci standing due` and starts `ownci standing follow`, which takes the newest of
// them: it dispatches foundation-gate-standing.yaml once to update the installation and twice to
// run the gate with its user walks there. Nothing else is ever dispatched: this program can
// neither create nor wipe an installation.
//
// It changes a running installation without a person, so:
//
//   - one writer: whoever acts holds an exclusive lock on <ci>/standing/lock, and the processes it
//     starts hold it with him. run-push.sh takes the same lock for a dispatch by hand;
//   - the record goes first: <ci>/standing/standing.json names the step before the step starts. A
//     record that says a step runs while nobody holds the lock is a run that died: it becomes
//     `stopped`, and the step is never started again by itself. A record that cannot be written starts
//     nothing, and run-workflow.sh never plays this workflow a second time;
//   - a step that is not green in both the chain's exit code and its results stops everything, and
//     no later candidate is taken until a person says what the installation stands on (resume);
//   - what it stands on moves only when the update to it is green;
//   - every commit on the way is read with the text of its pull request: one that names a step for
//     a person holds the update until that person says it is done. What cannot be read holds it too.
//
// The record for a person is <ci>/standing/STANDING.md, its history <ci>/standing/history.log.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const standingWorkflow = "foundation-gate-standing.yaml"

// standingRunLogins is the folder in memory, beside the flight store, with the run's own copies of
// the installation's logins. Each job shreds them; this program does it again after every step and
// when it finds a run that died.
const standingRunLogins = "standing-run"

// The exit codes of ownci standing.
const (
	standingOK      = 0 // done; for due: follow has something to do
	standingStopped = 1 // the following stands stopped
	standingNoGo    = 2 // wrong usage, or the record cannot be read or written: nothing was started
	standingIdle    = 3 // nothing to do now, or another run holds the lock
)

// The states of the record. No record at all: nobody has begun, and nothing happens.
const (
	stFollowing = "following" // it stands on stands_on and takes the next candidate by itself
	stUpdating  = "updating"  // the update to target runs
	stGating    = "gating"    // it stands on target, and the gate runs
	stHeld      = "held"      // target needs a person first; a newer candidate is judged anew
	stStopped   = "stopped"   // a step failed or a person stopped it: only resume goes on
)

// standingSteps are the steps of one candidate, in their order, with the input step of each.
var standingSteps = []struct{ name, input string }{{"update", "update"}, {"gate 1", "gate"}, {"gate 2", "gate"}}

var (
	candidateRE = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)
	envLabelRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
	commitRE    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// standingRecord is standing.json.
type standingRecord struct {
	State    string            `json:"state"`
	Env      string            `json:"env"`
	StandsOn string            `json:"stands_on"` // the candidate of the last green update
	Commit   string            `json:"commit"`
	Since    string            `json:"since"`
	Target   string            `json:"target,omitempty"`
	Step     string            `json:"step,omitempty"`
	Reason   string            `json:"reason"`
	Next     string            `json:"next,omitempty"` // what a person does, when one must
	Log      string            `json:"log,omitempty"`
	At       string            `json:"at"`
	Done     map[string]string `json:"hand_steps_done,omitempty"` // commit: the note of who did it
	Tasks    *standingTasks    `json:"tasks,omitempty"`
}

// standing is one call: the runner's folder and the ways out of the program, which tests replace.
type standing struct {
	ci       string
	memory   string // the folder of the logins (/dev/shm/ownci-train)
	now      func() time.Time
	dispatch func(args []string, log string, lock *os.File) error
	pullText func(number string) (string, error)
	out      io.Writer
}

func (s *standing) path(p ...string) string {
	return filepath.Join(append([]string{s.ci, "standing"}, p...)...)
}

func (s *standing) say(format string, a ...any) {
	_, _ = fmt.Fprintf(s.out, s.now().UTC().Format("15:04:05")+" standing: "+format+"\n", a...)
}

func (s *standing) stamp() string { return s.now().UTC().Format(time.RFC3339) }

// git reads the runner's bare copy of the repository, which run-push.sh fetches.
func (s *standing) git(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", filepath.Join(s.ci, "repo.git")}, args...)...) //nolint:gosec // G204: git with arguments of this program
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func (s *standing) commitOf(candidate string) (string, error) {
	out, err := s.git("rev-parse", "--verify", "--quiet", "refs/heads/rc/"+candidate+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("the candidate rc/%s is not in the repository", candidate)
	}
	return strings.TrimSpace(out), nil
}

// errLocked: another process holds the lock.
var errLocked = errors.New("another run holds the lock of the standing installation")

// lock takes the lock without waiting. The file is handed to every process a step starts, so the
// lock stands as long as any of them lives, also when this program is killed.
func (s *standing) lock() (*os.File, error) {
	if err := os.MkdirAll(s.path("log"), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.path("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: a file descriptor
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return f, nil
}

// load reads the record; nil when nobody has begun.
func (s *standing) load() (*standingRecord, error) {
	b, err := os.ReadFile(s.path("standing.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := &standingRecord{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path("standing.json"), err)
	}
	return r, nil
}

// writeWhole replaces a file by one rename, after its bytes are on the disk, and has the rename on
// the disk too before it says so: after a power cut the older file would come back.
func writeWhole(path string, b []byte) error {
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // G304: a file of the runner's folder
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path)) //nolint:gosec // G304: the runner's folder
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// save writes the record, its text and one line of history. Only the holder of the lock calls it.
// One that fails is a stop: every caller returns with its error, and no step starts after it. What
// is on the disk then names a step nobody works on (settle), or the time before any step.
func (s *standing) save(r *standingRecord) error {
	if err := s.write(r); err != nil {
		s.say("STOP: the record (%s) cannot be written, so no step is started: %v", r.State, err)
		return fmt.Errorf("STOP, the record cannot be written and no step is started: %w", err)
	}
	return nil
}

func (s *standing) write(r *standingRecord) error {
	r.At = s.stamp()
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := writeWhole(s.path("standing.json"), append(b, '\n')); err != nil {
		return err
	}
	if err := writeWhole(s.path("STANDING.md"), []byte(r.text())); err != nil {
		return err
	}
	h, err := os.OpenFile(s.path("history.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(h, "%s %s stands-on=%s commit=%s target=%s step=%q reason=%q\n",
		r.At, r.State, r.StandsOn, r.Commit, r.Target, r.Step, r.Reason)
	return errors.Join(err, h.Sync(), h.Close())
}

// text is the record for a person.
func (r *standingRecord) text() string {
	var b strings.Builder
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "- %s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&b, "# The standing installation %s: %s\n\n", r.Env, r.State)
	line("stands on", fmt.Sprintf("rc/%s, commit %s, since %s", r.StandsOn, r.Commit, r.Since))
	line("candidate at hand", r.Target)
	line("step", r.Step)
	line("why", r.Reason)
	line("what a person does", r.Next)
	line("log", r.Log)
	line("written", r.At)
	if r.Tasks != nil {
		b.WriteString("\n" + r.Tasks.text())
	}
	return b.String()
}

const nextResume = "read the log and the installation, then: ownci standing resume -stands-on <the candidate it runs> -reason <why it may go on>"

func (r *standingRecord) stop(reason string) {
	r.State, r.Reason, r.Next = stStopped, reason, nextResume
}

// settle brings a record nobody is working on to its true state: a run that died, a request to
// stop. The caller holds the lock.
func (s *standing) settle(r *standingRecord) error {
	if r.State == stUpdating || r.State == stGating {
		if err := s.shredRunLogins(); err != nil {
			return err
		}
		r.stop(fmt.Sprintf("the run of the step %q for rc/%s ended without a verdict (killed, or the machine restarted). "+
			"Its Job on the parent may still work: look there first", r.Step, r.Target))
		if err := s.save(r); err != nil {
			return err
		}
	}
	return s.takeStopRequest(r)
}

// takeStopRequest obeys a stop that a person asked for while a step ran.
func (s *standing) takeStopRequest(r *standingRecord) error {
	b, err := os.ReadFile(s.path("stop-request"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.State != stStopped {
		r.stop("a person stopped it: " + strings.TrimSpace(string(b)))
		if err := s.save(r); err != nil {
			return err
		}
	}
	return os.Remove(s.path("stop-request"))
}

// newestStaged is the newest candidate the runner has staged and signed: the ids begin with their
// time, so they sort by it. "" when there is none.
func (s *standing) newestStaged() (string, error) {
	lines, err := readLines(filepath.Join(s.ci, "push", "staged"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	newest := ""
	for _, l := range lines {
		if candidateRE.MatchString(l) && l > newest {
			newest = l
		}
	}
	return newest, nil
}

// wanted is the candidate follow would look at now, "" when there is nothing to do.
func (s *standing) wanted(r *standingRecord) (string, error) {
	newest, err := s.newestStaged()
	if err != nil || newest <= r.StandsOn {
		return "", err
	}
	if r.State == stFollowing || (r.State == stHeld && newest != r.Target) {
		return newest, nil
	}
	return "", nil
}

var pullRE = regexp.MustCompile(`(?:\(#([0-9]+)\)$|^Merge pull request #([0-9]+) )`)

// errNoAnswer: GitHub did not give the text of a pull request; the next poll asks again.
var errNoAnswer = errors.New("a pull request could not be read")

// hold says why the update to the candidate needs a person first, and what he does; "" when it
// does not. An error is errNoAnswer or a fault of the repository's copy.
func (s *standing) hold(r *standingRecord, candidate string) (reason, next string, err error) {
	const person = "a person looks at it: ownci standing stop -reason <why>, then resume with the candidate the installation runs"
	to, err := s.commitOf(candidate)
	if err != nil {
		return err.Error(), person, nil
	}
	if _, err := s.git("cat-file", "-e", r.Commit+"^{commit}"); err != nil {
		return "the commit it stands on, " + r.Commit + ", is not in the repository, so nobody can say what lies between", person, nil
	}
	if _, err := s.git("merge-base", "--is-ancestor", r.Commit, to); err != nil {
		return fmt.Sprintf("rc/%s does not contain the commit it stands on, %s: it would take work back", candidate, r.Commit), person, nil
	}
	out, err := s.git("log", "-z", "--reverse", "--format=%H%n%B", r.Commit+".."+to)
	if err != nil {
		return "", "", err
	}
	var open, commits []string
	for _, entry := range strings.Split(out, "\x00") {
		sha, message, _ := strings.Cut(strings.TrimSpace(entry), "\n")
		if sha == "" || r.Done[sha] != "" {
			continue
		}
		said := message
		subject, _, _ := strings.Cut(message, "\n")
		if m := pullRE.FindStringSubmatch(strings.TrimSpace(subject)); m != nil {
			text, err := s.pullText(m[1] + m[2])
			if err != nil {
				return "", "", fmt.Errorf("%w: %s%s: %v", errNoAnswer, m[1], m[2], err)
			}
			said += "\n\n" + text
		}
		if steps := handSteps(said); len(steps) > 0 {
			open = append(open, fmt.Sprintf("%s (%s): %s", sha, strings.TrimSpace(subject), strings.Join(steps, " / ")))
			commits = append(commits, sha)
		}
	}
	if len(open) == 0 {
		return "", "", nil
	}
	return "a person has a step to do first. " + strings.Join(open, "; "),
		"do each step, then: ownci standing done -note <what was done> -commit " + strings.Join(commits, " -commit "), nil
}

// follow takes the newest candidate through its steps, or records why not.
func (s *standing) follow(lock *os.File) (int, error) {
	r, err := s.load()
	if err != nil {
		return standingNoGo, err
	}
	if r == nil {
		s.say("nobody has begun (ownci standing begin): nothing follows main")
		return standingIdle, nil
	}
	if err := s.settle(r); err != nil {
		return standingNoGo, err
	}
	if r.State == stStopped {
		s.say("stopped: %s", r.Reason)
		return standingStopped, nil
	}
	candidate, err := s.wanted(r)
	if err != nil {
		return standingNoGo, err
	}
	if candidate == "" {
		s.say("%s: nothing newer to take than rc/%s", r.State, r.StandsOn)
		return standingIdle, nil
	}
	reason, next, err := s.hold(r, candidate)
	if errors.Is(err, errNoAnswer) {
		s.say("rc/%s is judged at the next poll: %v", candidate, err)
		return standingIdle, nil
	}
	if err != nil {
		return standingNoGo, err
	}
	r.Target, r.Step, r.Log = candidate, "", ""
	if reason != "" {
		r.State, r.Reason, r.Next = stHeld, reason, next
		s.say("held before rc/%s: %s", candidate, reason)
		return standingIdle, s.save(r)
	}
	commit, err := s.commitOf(candidate)
	if err != nil {
		return standingNoGo, err
	}
	for i, step := range standingSteps {
		if err := s.takeStopRequest(r); err != nil {
			return standingNoGo, err
		}
		if r.State == stStopped {
			s.say("stopped before %s: %s", step.name, r.Reason)
			return standingStopped, nil
		}
		r.State = stGating
		if i == 0 {
			r.State = stUpdating
		}
		r.Step, r.Next = step.name, ""
		r.Reason = "the step " + step.name + " runs"
		r.Log = s.path("log", candidate+"-"+strings.ReplaceAll(step.name, " ", "-")+"-"+s.now().UTC().Format("20060102T150405Z")+".log")
		if err := s.save(r); err != nil { // no record, no step
			return standingNoGo, err
		}
		s.say("%s for rc/%s, log %s", step.name, candidate, r.Log)
		if why := s.run(r, step.input, lock); why != "" {
			r.stop(fmt.Sprintf("the step %s for rc/%s is not green: %s", step.name, candidate, why))
			if i == 0 {
				r.Reason += ". The update may have moved a region or rolled it back: the log says which"
			}
			s.say("%s", r.Reason)
			return standingStopped, s.save(r)
		}
		if i == 0 {
			r.StandsOn, r.Commit, r.Since = candidate, commit, s.stamp()
		}
	}
	r.State, r.Target, r.Step, r.Next = stFollowing, "", "", ""
	r.Reason = "the update and both gate runs of rc/" + candidate + " are green"
	s.count(r)
	s.say("%s", r.Reason)
	return standingOK, s.save(r)
}

// run dispatches one step and judges it: "" only when the chain ended with exit 0 and every job of
// the workflow has a green result.
func (s *standing) run(r *standingRecord, step string, lock *os.File) string {
	args := []string{"-dispatch", standingWorkflow, "candidate_id=" + r.Target, "env=" + r.Env, "execution=parent", "step=" + step}
	runErr := s.dispatch(args, r.Log, lock)
	if err := s.shredRunLogins(); err != nil {
		return err.Error()
	}
	code, why, err := judgeChain(r.Log, standingWorkflow)
	switch {
	case err != nil:
		return err.Error()
	case code != chainGreen:
		return strings.Join(why, "; ")
	case runErr != nil:
		return "the chain ended with " + runErr.Error()
	}
	return ""
}

// shredRunLogins leaves no copy of a login behind. The caller holds the lock, so no run uses them.
func (s *standing) shredRunLogins() error {
	fail := func(err error) error {
		return fmt.Errorf("the logins of the run in %s are not shredded: %w", filepath.Join(s.memory, standingRunLogins), err)
	}
	dir, err := os.OpenRoot(filepath.Join(s.memory, standingRunLogins))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fail(err)
	}
	defer func() { _ = dir.Close() }()
	err = fs.WalkDir(dir.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		// One that ownci flight expire shreds in the same moment is gone too.
		if err := shredFact(dir, name); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	return nil
}

// due tells the poller whether to start follow. It brings the record up to date on the way.
func (s *standing) due() (int, error) {
	r, err := s.load()
	if err != nil {
		return standingNoGo, err
	}
	if r == nil {
		return standingIdle, nil
	}
	if err := s.settle(r); err != nil {
		return standingNoGo, err
	}
	candidate, err := s.wanted(r)
	if err != nil {
		return standingNoGo, err
	}
	if candidate == "" {
		return standingIdle, nil
	}
	s.say("rc/%s is staged and signed; the installation stands on rc/%s", candidate, r.StandsOn)
	return standingOK, nil
}

// standOn records, on a person's word, the candidate the installation runs.
func (s *standing) standOn(r *standingRecord, candidate, reason string) error {
	if !candidateRE.MatchString(candidate) {
		return fmt.Errorf("%q is not the id of a candidate", candidate)
	}
	commit, err := s.commitOf(candidate)
	if err != nil {
		return err
	}
	if r.StandsOn != candidate || r.Since == "" {
		r.Since = s.stamp()
	}
	r.StandsOn, r.Commit = candidate, commit
	r.State, r.Target, r.Step, r.Next, r.Log = stFollowing, "", "", "", ""
	r.Reason = reason
	s.count(r)
	return s.save(r)
}

type commitList []string

func (l *commitList) String() string     { return strings.Join(*l, " ") }
func (l *commitList) Set(v string) error { *l = append(*l, v); return nil }

// person is a verb of a person: begin, resume, done. It holds the lock.
func (s *standing) person(verb, env, candidate, reason string, commits []string) error {
	r, err := s.load()
	if err != nil {
		return err
	}
	if r != nil {
		if err := s.settle(r); err != nil {
			return err
		}
	}
	switch verb {
	case "begin":
		if !envLabelRE.MatchString(env) {
			return errors.New("begin needs -env <label> and -candidate <id>")
		}
		if r != nil && r.State != stStopped {
			return fmt.Errorf("the installation %s is %s already: stop it first", r.Env, r.State)
		}
		return s.standOn(&standingRecord{Env: env}, candidate, "a person began it")
	case "resume":
		if r == nil || (r.State != stStopped && r.State != stHeld) {
			return errors.New("nothing is stopped")
		}
		if reason == "" {
			return errors.New("resume needs -reason <why it may go on>")
		}
		return s.standOn(r, candidate, "a person resumed it: "+reason)
	}
	// done
	if r == nil || reason == "" || len(commits) == 0 {
		return errors.New("done needs a begun installation, -commit <the commit that names the step> and -note <what was done>")
	}
	for _, c := range commits {
		if !commitRE.MatchString(c) {
			return fmt.Errorf("%q is not a whole commit id", c)
		}
		if _, err := s.git("cat-file", "-e", c+"^{commit}"); err != nil {
			return err
		}
		if r.Done == nil {
			r.Done = map[string]string{}
		}
		r.Done[c] = s.stamp() + " " + reason
	}
	if r.State == stHeld { // judged anew: whatever is still open holds it again
		r.State, r.Target, r.Next = stFollowing, "", ""
		r.Reason = "a person did a step: " + reason
	}
	return s.save(r)
}

// stopIt stops the following: at once when nothing runs, else after the step that runs.
func (s *standing) stopIt(reason string) error {
	if reason == "" {
		return errors.New("stop needs -reason <why>")
	}
	if err := writeWhole(s.path("stop-request"), []byte(reason+"\n")); err != nil {
		return err
	}
	lock, err := s.lock()
	if errors.Is(err, errLocked) {
		s.say("a step runs: nothing after it is started")
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	r, err := s.load()
	if err != nil {
		return err
	}
	if r == nil {
		return errors.Join(errors.New("nobody has begun"), os.Remove(s.path("stop-request")))
	}
	return s.settle(r)
}

// readPull reads the text of a pull request from GitHub.
func readPull(repo, tokenFile string) func(string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	return func(number string) (string, error) {
		tok, err := os.ReadFile(tokenFile) //nolint:gosec // G304: the runner's own token file
		if err != nil {
			return "", err
		}
		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/"+repo+"/pulls/"+number, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "ownci")
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		rememberBudget(resp.Header)
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var pull struct {
			Body string `json:"body"`
		}
		err = json.NewDecoder(resp.Body).Decode(&pull)
		return pull.Body, err
	}
}

// runPush starts run-push.sh beside a release chain that may run (OWNCI_PUSH_BESIDE), with the
// lock of this program (OWNCI_STANDING_LOCKED), its output in log.
func runPush(here string) func([]string, string, *os.File) error {
	return func(args []string, log string, lock *os.File) error {
		f, err := os.OpenFile(log, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: a log of the runner's folder
		if err != nil {
			return err
		}
		cmd := exec.Command("sh", append([]string{filepath.Join(here, "run-push.sh")}, args...)...) //nolint:gosec // G204: the runner's own script
		cmd.Env = append(os.Environ(), "OWNCI_PUSH_BESIDE=1", "OWNCI_STANDING_LOCKED=1")
		cmd.Stdout, cmd.Stderr = f, f
		cmd.ExtraFiles = []*os.File{lock}
		return errors.Join(cmd.Run(), f.Close())
	}
}

const standingUsage = `usage: ownci standing due|follow|show
       ownci standing begin -env <label> -candidate <id>
       ownci standing stop -reason <why>
       ownci standing resume -stands-on <id> -reason <why>
       ownci standing done -commit <sha> [-commit <sha>] -note <what was done>`

// runStanding: ownci standing <verb>. It runs on the machine of the release chains.
func runStanding(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("standing", flag.ContinueOnError)
	fl.SetOutput(stderr)
	ci := fl.String("ci", "/var/lib/ci", "the runner's folder")
	here := fl.String("here", "/opt/ownci/src", "the folder of run-push.sh")
	repo := fl.String("repo", "openova-io/openova", "the repository")
	token := fl.String("token-file", "/root/.config/ownci/token", "the runner's API token")
	env := fl.String("env", "", "the label of the installation")
	candidate := fl.String("candidate", "", "the candidate the installation runs")
	fl.StringVar(candidate, "stands-on", "", "the candidate the installation runs")
	reason := fl.String("reason", "", "why")
	fl.StringVar(reason, "note", "", "what was done")
	var commits commitList
	fl.Var(&commits, "commit", "the commit that names the step")
	usage := func() int {
		_, _ = fmt.Fprintln(stderr, standingUsage)
		return standingNoGo
	}
	if len(args) == 0 {
		return usage()
	}
	verb := args[0]
	if err := fl.Parse(args[1:]); err != nil || fl.NArg() > 0 {
		return usage()
	}
	s := &standing{ci: *ci, memory: filepath.Dir(defaultFlightStore), now: time.Now, dispatch: runPush(*here), pullText: readPull(*repo, *token), out: stdout}
	code, err := s.verb(verb, *env, *candidate, *reason, commits)
	if errors.Is(err, errLocked) {
		if verb == "due" {
			return standingIdle
		}
		_, _ = fmt.Fprintln(stderr, "ownci standing:", err)
		return standingIdle
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci standing:", err)
		if code == standingOK {
			code = standingNoGo
		}
	}
	return code
}

func (s *standing) verb(verb, env, candidate, reason string, commits []string) (int, error) {
	switch verb {
	case "show":
		b, err := os.ReadFile(s.path("STANDING.md"))
		if errors.Is(err, os.ErrNotExist) {
			s.say("nobody has begun (ownci standing begin): nothing follows main")
			return standingIdle, nil
		}
		_, _ = s.out.Write(b)
		return standingOK, err
	case "stop":
		if err := os.MkdirAll(s.path("log"), 0o750); err != nil {
			return standingNoGo, err
		}
		return standingOK, s.stopIt(reason)
	case "due", "follow", "begin", "resume", "done":
	default:
		return standingNoGo, errors.New(standingUsage)
	}
	lock, err := s.lock()
	if err != nil {
		return standingNoGo, err
	}
	defer func() { _ = lock.Close() }()
	switch verb {
	case "due":
		return s.due()
	case "follow":
		return s.follow(lock)
	}
	return standingOK, s.person(verb, env, candidate, reason, commits)
}
