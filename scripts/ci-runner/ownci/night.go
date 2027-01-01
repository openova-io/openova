package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ownci night: every night one installation is made from zero with the newest release candidate,
// goes through its cutover, is judged by the gate and is removed again.
//
// The pattern: a persisted state machine (one record, one writer at a time under a file lock) that
// poll.sh advances; its steps are dispatches of workflows (release-flight.yaml, release-gate.yaml,
// release-night-end.yaml), which report back into the record. What a step did not report is read as
// not done, and never as harmless: once the fire may have been sent, only a removal that was read
// at the mothership ends the night.
//
//	started     the flight is dispatched; nothing is made yet
//	firing      the create request may have been sent
//	installing  the mothership gave the deployment's id
//	installed   ready, the gate has its facts
//	judging     the gate is dispatched; part one of it when the flight asked for a pause
//	paused      part one is sealed; part two waits for the end of the pause (nightparts.go)
//	judging-two part two is dispatched
//	judged      the gate's record is on main; the red tests are counted
//	removing    release-night-end.yaml is dispatched
//	released    its cutover ended the parent's hold on it: its owner removes it (docs/RUNBOOKS.md 0.10)
//	failed      something above did not end: it stands until a person has read its first-boot log
//
// The record holds the duty to remove what the night made; the configuration only starts nights. Taking
// it away starts no new one, and every poll goes on with the record that is there.
//
// As long as the record is there, no other night starts. It goes to the history as removed or as
// not-installed. The mark is the night's own id, 48 random bits, as the orgName of the deployment:
// a removal compares the mark the mothership holds with the record, whole, and takes no other
// deployment (nightlive.go).
const (
	nightStarted    = "started"
	nightFiring     = "firing"
	nightInstalling = "installing"
	nightInstalled  = "installed"
	nightJudging    = "judging"
	nightJudged     = "judged"
	nightRemoving   = "removing"
	nightReleased   = "released"
	nightFailed     = "failed"
	// Only in the history.
	nightRemoved      = "removed"
	nightNotInstalled = "not-installed"
)

const nightMarkPrefix = "nightly-"

// nightUnknown is the verdict of a night in which no required test ran, whatever the gate's record
// says: it is no PASS, so nothing that reads a verdict takes it for a green night.
const nightUnknown = "UNKNOWN"

// nightHold is the longest a red installation stands after its night began, with or without the
// configuration. It is far below loginLife (flight.go), after which the key its removal needs is shredded.
const nightHold = 24 * time.Hour

type nightRecord struct {
	ID           string    `json:"id"`
	Mark         string    `json:"mark"`
	State        string    `json:"state"`
	Why          string    `json:"why,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	Candidate    string    `json:"candidate"`
	Previous     string    `json:"previous_deployment_id"`
	FQDN         string    `json:"fqdn,omitempty"`
	DeploymentID string    `json:"deployment_id,omitempty"`
	Gate         []string  `json:"gate,omitempty"`
	// ReadyAt is when the flight handed over. PartTwo counts the parts two that ended without a record.
	ReadyAt     time.Time `json:"ready_at,omitzero"`
	PartTwoFrom time.Time `json:"part_two_from,omitzero"`
	PartTwo     int       `json:"part_two_without_record,omitempty"`
	JudgedAt    time.Time `json:"judged_at,omitzero"`
	// HasFailed stays when the state moves on: no removal without LogReadBy after it.
	HasFailed bool   `json:"has_failed,omitempty"`
	LogReadBy string `json:"log_read_by,omitempty"`
	Released  bool   `json:"released,omitempty"`
	// OwnerDone names who said that the owner took a released installation down.
	OwnerDone string      `json:"owner_done_by,omitempty"`
	Verdict   string      `json:"verdict,omitempty"`
	Count     *nightCount `json:"count,omitempty"`
	EndedAt   time.Time   `json:"ended_at,omitzero"`
}

// nightConf is the machine's file /etc/ownci/night. Without it no night starts; one that runs is ended.
type nightConf struct {
	hour       int      // the hour (UTC) from which a night of the day may start
	numberFrom int      // the least number of an installation's name
	domains    []string // the parent domains the nights take in turn
	standing   []string // the installations that stand beside the nights, by their whole name
	keep       []string // the public addresses the pre-flight leaves out
}

type nights struct {
	dir, ci, conf, keys, runner string
	now                         func() time.Time
	command                     func(name string, args ...string) ([]byte, error)
	out                         io.Writer
}

var (
	nightIDRE     = regexp.MustCompile(`^n[0-9]{8}-[0-9a-f]{12}$`)
	deploymentRE  = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	domainRE      = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
	candidateRefs = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)
)

func readNightConf(path string) (*nightConf, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the runner's own configuration
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := &nightConf{hour: -1}
	for i, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := fmt.Errorf("%s line %d: %q is not one of: hour <0-23>, number-from <n>, domain <parent domain>, standing <whole name>, keep-address <address>", path, i+1, l)
		if len(f) != 2 {
			return nil, bad
		}
		n, nerr := strconv.Atoi(f[1])
		switch {
		case f[0] == "hour" && nerr == nil && n >= 0 && n < 24:
			c.hour = n
		case f[0] == "number-from" && nerr == nil && n > 0:
			c.numberFrom = n
		case f[0] == "domain" && domainRE.MatchString(f[1]):
			c.domains = append(c.domains, f[1])
		case f[0] == "standing" && domainRE.MatchString(f[1]):
			c.standing = append(c.standing, f[1])
		case f[0] == "keep-address":
			c.keep = append(c.keep, f[1])
		default:
			return nil, bad
		}
	}
	if c.hour < 0 || len(c.domains) == 0 {
		return nil, fmt.Errorf("%s names no hour or no domain", path)
	}
	return c, nil
}

func (n *nights) path(name ...string) string {
	return filepath.Join(append([]string{n.dir}, name...)...)
}

// lock makes the state folder and holds its lock until the returned function is called.
func (n *nights) lock() (func(), error) {
	if err := os.MkdirAll(n.path("history"), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(n.path("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: a file descriptor
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// current is the record of the night that has not ended, nil when there is none. A record that
// cannot be read is an error: nothing starts beside it.
func (n *nights) current() (*nightRecord, error) { return readNight(n.path("current.json")) }

func readNight(path string) (*nightRecord, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the state folder
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := &nightRecord{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s is no record of a night: %w", path, err)
	}
	if !nightIDRE.MatchString(r.ID) || r.Mark != nightMarkPrefix+r.ID || r.State == "" {
		return nil, fmt.Errorf("%s is no record of a night: id %q, mark %q, state %q", path, r.ID, r.Mark, r.State)
	}
	return r, nil
}

func (n *nights) save(r *nightRecord) error { return writeNight(n.path("current.json"), r) }

func writeNight(path string, r *nightRecord) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeWhole(path, append(b, '\n'))
}

// end moves the record to the history: only then may another night start.
func (n *nights) end(r *nightRecord, state, why string) error {
	n.endFlight(r)
	r.State, r.Why, r.EndedAt = state, why, n.now().UTC()
	if err := writeNight(n.path("history", r.ID+".json"), r); err != nil {
		return err
	}
	for _, f := range []string{"vars.sealed", "owner", "current.json"} { // current.json last
		if err := os.Remove(n.path(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (n *nights) history() ([]*nightRecord, error) {
	files, err := filepath.Glob(n.path("history", "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	out := make([]*nightRecord, 0, len(files))
	for _, f := range files {
		r, err := readNight(f)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// lastRemoved is the deployment removed last, whose variables document the next fire's sweep reads.
func (n *nights) lastRemoved() (string, error) {
	b, err := os.ReadFile(n.path("last", "id"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if !deploymentRE.MatchString(id) || !filled(n.path("last", "vars.sealed")) {
		return "", fmt.Errorf("%s names no deployment or holds no variables document", n.path("last"))
	}
	return id, nil
}

func (n *nights) setLast(id, vars string) error {
	b, err := os.ReadFile(vars) //nolint:gosec // G304: a sealed document given by the workflow or a person
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return fmt.Errorf("%s is empty", vars)
	}
	if err := os.MkdirAll(n.path("last"), 0o700); err != nil {
		return err
	}
	// Without the id the pair counts as absent, so the two are never of different deployments.
	if err := os.Remove(n.path("last", "id")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeWhole(n.path("last", "vars.sealed"), b); err != nil {
		return err
	}
	return writeWhole(n.path("last", "id"), []byte(id+"\n"))
}

func filled(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

func (n *nights) say(format string, a ...any) { _, _ = fmt.Fprintf(n.out, "night: "+format+"\n", a...) }

// due says whether the night of today may start: from its hour on, and not twice on one date.
func (c *nightConf) due(now, last time.Time) bool {
	now, last = now.UTC(), last.UTC()
	return now.Hour() >= c.hour && now.Format(time.DateOnly) != last.Format(time.DateOnly)
}

// poll is the one step of a poll: it reads what the running step reported, and starts the next.
func (n *nights) poll() error {
	r, err := n.current()
	if err != nil {
		return err
	}
	conf, err := readNightConf(n.conf)
	if err != nil {
		if r != nil {
			return fmt.Errorf("%s has not ended and does not go on, as the file that names the standing installations cannot be read: %w", r.ID, err)
		}
		return err
	}
	if conf == nil && r == nil {
		return nil
	}
	b, err := n.command("systemctl", "list-units", "ownci-night-*", "--state=active,activating", "--no-legend", "--plain")
	if err != nil {
		return fmt.Errorf("the units of the nights cannot be read: %w", err)
	}
	if strings.TrimSpace(string(b)) != "" {
		return nil // a step runs and reports by itself
	}
	if r != nil {
		if r, err = n.ended(r); err != nil {
			return err
		}
	}
	if r == nil {
		if conf == nil {
			return nil
		}
		return n.start(conf)
	}
	return n.next(conf, r)
}

// ended reads the state of a night whose step's unit is gone.
func (n *nights) ended(r *nightRecord) (*nightRecord, error) {
	fail := func(why string) (*nightRecord, error) {
		r.State, r.Why, r.HasFailed, r.LogReadBy = nightFailed, why, true, ""
		return r, n.save(r)
	}
	switch r.State {
	case nightStarted:
		n.say("%s ended before its fire: nothing was installed (its log: %s)", r.ID, n.path("log"))
		return nil, n.end(r, nightNotInstalled, "the flight ended before its fire")
	case nightFiring:
		return fail("the flight ended while it fired, and no deployment id was reported")
	case nightInstalling:
		return fail("the installation did not become ready")
	case nightRemoving:
		if r.Released {
			r.State, r.OwnerDone, r.Why = nightReleased, "", "the sweep after its owner removed it did not end clean"
			return r, n.save(r)
		}
		return fail("the removal did not end")
	case nightPaused:
		if why := n.pause(r); why != "" {
			return fail(why)
		}
	case nightJudging, nightJudgingTwo:
		rec, err := n.gateRecord(r)
		if err != nil {
			return nil, err
		}
		if rec == nil && r.inTwoParts() {
			if why := n.pause(r); why != "" {
				return fail(why)
			}
			return r, n.save(r)
		}
		if rec == nil {
			return fail("the gate ended without a record on main")
		}
		if r.Count, err = n.count(r, rec); err != nil {
			return nil, err
		}
		r.State, r.Verdict, r.Why, r.JudgedAt = nightJudged, rec.Result, "", n.now().UTC()
		said := fmt.Sprintf("%d red tests, %d of them left out by a round of a pull request: %s", len(r.Count.Red), len(r.Count.LeftOut), strings.Join(r.Count.names(), " "))
		if r.Count.Ran == 0 {
			r.Verdict, r.Why = nightUnknown, fmt.Sprintf("no required test ran, and the gate's record says %q", rec.Result)
			said = r.Why
		}
		n.say("%s judged %s: %s; %d required tests did not run: %s", r.ID, r.Verdict, said, len(r.Count.NotRun), strings.Join(r.Count.NotRun, " "))
		return r, n.save(r)
	}
	return r, nil
}

// holdEnd is when a red installation is removed: once the next night is due, and at the latest after
// nightHold, which needs no configuration. One that was judged in two parts can be a day old by
// then: its time counts from its judgment.
func (r *nightRecord) holdEnd(conf *nightConf) time.Time {
	begin := r.CreatedAt.UTC()
	if r.inTwoParts() && !r.JudgedAt.IsZero() {
		begin = r.JudgedAt.UTC()
	}
	end := begin.Add(nightHold)
	if conf != nil {
		if due := time.Date(begin.Year(), begin.Month(), begin.Day()+1, conf.hour, 0, 0, 0, time.UTC); due.Before(end) {
			return due
		}
	}
	return end
}

// next starts the step after the state r is in, or says what it waits for.
func (n *nights) next(conf *nightConf, r *nightRecord) error {
	switch {
	case r.State == nightInstalled:
		keys := []string{"parent-kubeconfig"}
		if r.inTwoParts() {
			keys = append(keys, "owner-mailbox")
		}
		return n.dispatch(r, nightJudging, keys, append([]string{"release-gate.yaml"}, r.Gate...)...)
	case r.State == nightPaused && n.now().Before(r.PartTwoFrom):
		n.say("%s pauses before its release: part two of its gate starts from %s UTC on (docs/RUNBOOKS.md 0.9)", r.ID, r.PartTwoFrom.Format(time.DateTime))
		return nil
	case r.State == nightPaused:
		return n.dispatch(r, nightJudgingTwo, []string{"owner-mailbox"}, r.partTwo()...)
	case r.State == nightReleased && r.OwnerDone == "":
		n.say("%s stands and no other night starts: %s. Its owner removes it, then: ownci night owner-removed -night %s -by <name> (docs/RUNBOOKS.md 0.10)", r.ID, r.Why, r.ID)
		return nil
	case r.State == nightFailed && r.LogReadBy == "":
		n.say("%s stands and no other night starts: %s. Read its first-boot log, then: ownci night log-read -night %s -by <name> (docs/RUNBOOKS.md 0.10)", r.ID, r.Why, r.ID)
		return nil
	case r.State == nightJudged && r.Verdict != "PASS" && n.now().Before(r.holdEnd(conf)):
		n.say("%s is not green (%s): its installation stands for whoever repairs what is red until %s UTC, and is then removed (docs/RUNBOOKS.md 0.10)",
			r.ID, r.Verdict, r.holdEnd(conf).Format(time.DateTime))
		return nil
	case r.State == nightJudged || r.State == nightFailed || r.State == nightReleased:
		return n.dispatch(r, nightRemoving, []string{"mothership-key"}, "release-night-end.yaml", "night="+r.ID)
	}
	return fmt.Errorf("the record of %s holds the state %q: nothing starts", r.ID, r.State)
}

// start makes the record of a new night and dispatches its flight.
func (n *nights) start(conf *nightConf) error {
	past, err := n.history()
	if err != nil {
		return err
	}
	var last time.Time
	if len(past) > 0 {
		last = past[len(past)-1].CreatedAt
	}
	if !conf.due(n.now(), last) {
		return nil
	}
	prev, err := n.lastRemoved()
	if err != nil {
		return err
	}
	if prev == "" {
		n.say("no night: the first one needs the deployment removed last (ownci night seed, docs/RUNBOOKS.md 0.10)")
		return nil
	}
	if err := n.fetch(); err != nil {
		return fmt.Errorf("the release candidates cannot be fetched: %w", err)
	}
	b, err := n.git("for-each-ref", "--format=%(refname:lstrip=3)", "refs/heads/rc/*")
	if err != nil {
		return fmt.Errorf("the release candidates cannot be read: %w", err)
	}
	newest := ""
	for _, c := range strings.Fields(string(b)) {
		if candidateRefs.MatchString(c) && c > newest {
			newest = c
		}
	}
	if newest == "" {
		n.say("no night: there is no release candidate")
		return nil
	}
	if _, err := os.Stat(filepath.Join(n.keys, "flight")); !errors.Is(err, os.ErrNotExist) {
		n.say("no night yet: the flight store of another flight is there")
		return nil
	}
	x := make([]byte, 6)
	if _, err := rand.Read(x); err != nil {
		return err
	}
	id := "n" + n.now().UTC().Format("20060102") + "-" + hex.EncodeToString(x)
	r := &nightRecord{ID: id, Mark: nightMarkPrefix + id, CreatedAt: n.now().UTC(), Candidate: newest, Previous: prev}
	return n.dispatch(r, nightStarted, []string{"mothership-key", "parent-kubeconfig", "owner-mailbox"}, "release-flight.yaml", "night="+id,
		"resume=true", "wipe_existing="+prev, "confirm_wipe="+prev, "candidate_id="+newest)
}

// dispatch moves the record to the state and starts the workflow as poll.sh starts a release chain. The
// record is written first: a machine that dies between the two leaves a state whose unit is gone.
func (n *nights) dispatch(r *nightRecord, state string, keys []string, workflow ...string) error {
	for _, k := range keys {
		if !filled(filepath.Join(n.keys, k)) {
			n.say("%s waits: %s is not laid (docs/RUNBOOKS.md 0.10)", workflow[0], filepath.Join(n.keys, k))
			return nil
		}
	}
	b, err := n.command("systemctl", "list-units", "ownci-push-*", "--state=active,activating", "--no-legend", "--plain")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(b)) != "" {
		n.say("%s waits for the release chain that runs", workflow[0])
		return nil
	}
	before := *r
	r.State = state
	if err := n.save(r); err != nil {
		return err
	}
	unit := "ownci-night-" + strings.TrimPrefix(r.ID, "n") + "-" + state
	args := []string{"--quiet", "--unit=" + unit, "--collect", "--property=TimeoutStopSec=180", "--property=KillMode=control-group",
		"--property=StandardOutput=append:" + n.path("log"), "--property=StandardError=append:" + n.path("log"),
		"--setenv=HOME=/root", "--setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin",
		"/bin/sh", filepath.Join(n.runner, "run-push.sh"), "-dispatch"}
	if _, err := n.command("systemd-run", append(args, workflow...)...); err != nil {
		if before.State == "" {
			_ = os.Remove(n.path("current.json"))
		} else {
			_ = n.save(&before)
		}
		return fmt.Errorf("%s could not be started: %w", unit, err)
	}
	n.say("%s: %s started (%s)", r.ID, workflow[0], unit)
	return nil
}

// of is the record of the night named, in one of the states.
func (n *nights) of(id string, states ...string) (*nightRecord, error) {
	r, err := n.current()
	if err != nil {
		return nil, err
	}
	if r == nil || r.ID != id {
		return nil, fmt.Errorf("there is no night %q: the record is of %s", id, nightName(r))
	}
	if !slices.Contains(states, r.State) {
		return nil, fmt.Errorf("%s is %s, not %s", id, r.State, strings.Join(states, " or "))
	}
	return r, nil
}

func nightName(r *nightRecord) string {
	if r == nil {
		return "none"
	}
	return r.ID
}

// removed ends a night whose installation is gone: only the report of a sweep that listed the
// cloud and found nothing says so.
func (n *nights) removed(id, report string) error {
	r, err := n.of(id, nightRemoving)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(report) //nolint:gosec // G304: the sweep's report, named by the workflow
	if err != nil {
		return err
	}
	var s struct {
		Left *int `json:"leftoverCount"`
	}
	if err := json.Unmarshal(b, &s); err != nil || s.Left == nil || *s.Left != 0 {
		return fmt.Errorf("the sweep of %s does not say that nothing is left: the night stays", r.DeploymentID)
	}
	if err := n.setLast(r.DeploymentID, n.path("vars.sealed")); err != nil {
		return err
	}
	return n.end(r, nightRemoved, "")
}

const nightUsage = `usage: ownci night poll -runner <folder>               the step of a poll (poll.sh)
       ownci night show | counts                       the record; the red tests of each night, by name
       ownci night seed -deployment <id> -from <sealed variables document>    before the first night
       ownci night log-read -night <id> -by <name>     the first-boot log of a failed night was read: it may be removed
       ownci night owner-removed -night <id> -by <name>    the owner of a released installation removed it: it is swept
       ownci night target|firing|unfired|fired|ready|owner|may-remove|released|removed|keep-vars -night <id> ...   (the workflows)`

func runNight(args []string, stdout, stderr io.Writer) int {
	fault := func(code int, err error) int {
		_, _ = fmt.Fprintf(stderr, "ownci night: %v\n", err)
		return code
	}
	if len(args) == 0 {
		return fault(2, errors.New(nightUsage))
	}
	n := &nights{now: time.Now, out: stdout, command: func(name string, args ...string) ([]byte, error) {
		cmd := exec.Command(name, args...) //nolint:gosec // G204: systemctl, systemd-run and git, with the runner's own arguments
		cmd.Stderr = stderr
		return cmd.Output()
	}}
	fl := flag.NewFlagSet("night "+args[0], flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.StringVar(&n.dir, "dir", "/var/lib/ci/night", "the state folder")
	fl.StringVar(&n.ci, "ci", "/var/lib/ci", "the runner's folder")
	fl.StringVar(&n.conf, "conf", "/etc/ownci/night", "the machine's configuration; without it no night starts")
	fl.StringVar(&n.keys, "keys", "/dev/shm/ownci-train", "the folder of the keys of a flight")
	fl.StringVar(&n.runner, "runner", "/opt/ownci/src", "poll: the folder of run-push.sh")
	id := fl.String("night", "", "the id of the night")
	by := fl.String("by", "", "log-read, owner-removed: who did it")
	deployment := fl.String("deployment", "", "fired, seed: the deployment's id")
	from := fl.String("from", "", "seed, keep-vars, removed: the file to read")
	api := fl.String("api", "", "target, may-remove: the address of the mothership's deployments")
	key := fl.String("key", os.Getenv("CATALYST_MOTHERSHIP_KEY"), "target, may-remove: the file of the mothership's key")
	if err := fl.Parse(args[1:]); err != nil {
		return 2
	}
	if fl.NArg() != 0 && args[0] != "ready" {
		return fault(2, errors.New(nightUsage))
	}
	unlock, err := n.lock()
	if err != nil {
		return fault(1, err)
	}
	defer unlock()
	live := &nightAPI{url: *api, key: *key, owner: os.Getenv("SOVEREIGN_OWNER_EMAIL"), now: n.now}
	var r *nightRecord
	switch args[0] {
	case "poll":
		err = n.poll()
	case "show":
		if r, err = n.current(); err == nil {
			err = json.NewEncoder(stdout).Encode(r)
		}
	case "counts":
		err = n.counts()
	case "seed":
		err = n.seed(*deployment, *from)
	case "log-read":
		if r, err = n.of(*id, nightFailed); err == nil {
			if r.LogReadBy = strings.TrimSpace(*by); r.LogReadBy == "" {
				return fault(2, errors.New("log-read needs -by: who read the first-boot log"))
			}
			err = n.save(r)
		}
	case "owner-removed":
		if r, err = n.of(*id, nightReleased); err == nil {
			if r.OwnerDone = strings.TrimSpace(*by); r.OwnerDone == "" {
				return fault(2, errors.New("owner-removed needs -by: who removed the installation"))
			}
			err = n.save(r)
		}
	case "target":
		err = n.target(*id, live)
	case "firing":
		if r, err = n.of(*id, nightStarted); err == nil {
			if r.FQDN == "" {
				return fault(1, errors.New("the night has no name of an installation: target did not run"))
			}
			r.State = nightFiring
			err = n.save(r)
		}
	case "unfired": // the fire was refused before its request was sent
		if r, err = n.of(*id, nightFiring); err == nil {
			err = n.end(r, nightNotInstalled, "the fire was refused before its request")
		}
	case "fired":
		if !deploymentRE.MatchString(*deployment) {
			return fault(2, fmt.Errorf("fired: -deployment %q is no deployment id", *deployment))
		}
		if r, err = n.of(*id, nightFiring); err == nil {
			r.State, r.DeploymentID = nightInstalling, *deployment
			err = n.save(r)
		}
	case "keep-vars":
		if _, err = n.of(*id, nightInstalling, nightFailed); err == nil {
			var b []byte
			if b, err = os.ReadFile(*from); err == nil {
				err = writeWhole(n.path("vars.sealed"), b)
			}
		}
	case "ready":
		if r, err = n.of(*id, nightInstalling); err == nil {
			r.State, r.Gate, r.ReadyAt = nightInstalled, fl.Args(), n.now().UTC()
			err = n.save(r)
		}
	case "owner":
		if _, err = n.of(*id, nightRemoving); err == nil {
			var b []byte
			if b, err = os.ReadFile(n.path("owner")); err == nil {
				_, err = stdout.Write(b)
			}
		}
	case "may-remove":
		err = n.mayRemove(*id, live)
	case "released":
		if r, err = n.of(*id, nightRemoving); err == nil {
			r.State, r.Released, r.OwnerDone, r.Why = nightReleased, true, "", "its cutover ended: the parent holds no credential of it"
			err = n.save(r)
		}
	case "removed":
		err = n.removed(*id, *from)
	default:
		return fault(2, errors.New(nightUsage))
	}
	if err != nil {
		return fault(1, err)
	}
	return 0
}

// seed names the deployment removed last, before the first night.
func (n *nights) seed(id, vars string) error {
	if !deploymentRE.MatchString(id) {
		return fmt.Errorf("seed: -deployment %q is no deployment id", id)
	}
	if r, err := n.current(); err != nil || r != nil {
		return fmt.Errorf("a night has not ended (%s): nothing is changed (%v)", nightName(r), err)
	}
	return n.setLast(id, vars)
}

// counts prints one line per night that was judged: when, the candidate, the verdict, how many tests
// were red, how many of those a round had left out, how many did not run, the names of those left out and
// the names of those that did not run. Where no test ran, the first three numbers are not known: "-".
func (n *nights) counts() error {
	past, err := n.history()
	if err != nil {
		return err
	}
	r, err := n.current()
	if err != nil {
		return err
	}
	if r != nil {
		past = append(past, r)
	}
	w := bufio.NewWriter(n.out)
	for _, r := range past {
		if r.Count == nil {
			continue
		}
		red, out, unknown := strconv.Itoa(len(r.Count.Red)), strconv.Itoa(len(r.Count.LeftOut)), strconv.Itoa(len(r.Count.Unknown))
		if r.Count.Ran == 0 {
			red, out, unknown = "-", "-", "-"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\tred=%s\tleft-out=%s\tunknown=%s\tnot-run=%d\t%s\t%s\n", r.CreatedAt.Format(time.DateOnly), r.Candidate, r.Verdict,
			red, out, unknown, len(r.Count.NotRun), strings.Join(r.Count.names(), " "), strings.Join(r.Count.NotRun, " "))
	}
	return w.Flush()
}
