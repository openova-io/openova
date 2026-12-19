package main

// ownci claim: one run of a pull-request head at a time, across the machines.
//
// Each machine counted a head as run once its own /var/lib/ci/<pr>/<sha>/.started existed, so a
// start on another machine ran the head a second time, at once: on 19 December the poll started
// head fe62044d1e of pull request 11011 on ci-runner-1 (12:53:56 UTC) and a start by hand ran it
// on ci-runner-2 (unit ownci-run-11011-hand-125403, 12:54:03 UTC); the two runs copied each
// other's live logs over their own and wrote their statuses over each other.
//
// The claim of a head lives on ONE machine, the home machine (the first machine of
// /etc/ownci/machines, a file every machine has the same copy of), in /var/lib/ci/claims/<pr>-<sha>;
// another machine reaches it there over ssh with the workers' key, as the poll reaches the
// others. It is read and written under an exclusive lock of the head's lock file there, and a new
// claim is put in place by one rename. run-pr.sh claims the head of a whole run (no workflow list)
// before it posts anything:
//   - started by the poll (OWNCI_STARTED_BY=poll), it yields to a run that holds the head and is
//     alive: it does not run (exit 3, and the head counts as run); when the holder's machine
//     cannot tell, it does not run either (exit 1: the poll queues the head again);
//   - started any other way (by hand: a deliberate run again), it supersedes: the claim is its
//     own from then on, the earlier run is ended on its machine (its unit by its exact name, or
//     the process tree of a run outside systemd), and it runs once that one has ended. If the
//     earlier run cannot be ended, the claim goes back to it and this run does not run.
// Never two alive. A claim whose run is gone (its unit is not active, its process is gone) is
// taken by the next start. A run releases its own claim when it ends, and only its own; the poll
// drops the claim of a machine it lost (the run is queued again).

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	claimTaken      = "claimed"
	claimHeld       = "held"
	claimSuperseded = "superseded"
	claimYield      = "yield"
	claimRerun      = "rerun"
)

// exitClaimHeld: another run holds the head (ownci claim -mode yield).
const exitClaimHeld = 3

var errClaimHeld = errors.New("another run holds the head")

// holder is the run that holds a claim.
type holder struct {
	Run     string // the run folder's name, run-<time>-<pid>
	Machine string
	Unit    string // the systemd unit the run is in; "" for a run outside systemd
	Pid     int    // run-pr.sh
	Boot    string // the boot id of its machine: a pid names that run during that boot only
	Since   int64  // when it claimed the head (unix seconds)
}

func (h holder) same(o holder) bool { return h.Machine == o.Machine && h.Run == o.Run }

func (h holder) String() string {
	by := h.Unit
	if by == "" {
		by = "pid " + strconv.Itoa(h.Pid)
	}
	return fmt.Sprintf("%s on %s (%s, since %s UTC)", h.Run, h.Machine, by, time.Unix(h.Since, 0).UTC().Format("15:04:05"))
}

func (h holder) line() string {
	return strings.Join([]string{h.Run, h.Machine, dash(h.Unit), strconv.Itoa(h.Pid), dash(h.Boot), strconv.FormatInt(h.Since, 10)}, "\t") + "\n"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func undash(s string) string {
	if s == "-" {
		return ""
	}
	return s
}

func readClaim(path string) (holder, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a claim file of the claims folder
	if err != nil {
		return holder{}, false
	}
	f := strings.Split(strings.TrimSpace(string(b)), "\t")
	if len(f) < 6 {
		return holder{}, false
	}
	h := holder{Run: f[0], Machine: f[1], Unit: undash(f[2]), Boot: undash(f[4])}
	h.Pid, _ = strconv.Atoi(f[3])
	h.Since, _ = strconv.ParseInt(f[5], 10, 64)
	return h, h.Run != "" && h.Machine != ""
}

// writeClaim puts a claim in place by one rename (the caller holds the head's lock).
func writeClaim(path string, h holder) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(h.line()), 0o644); err != nil { //nolint:gosec // G306: a claim names a run, no secret
		return err
	}
	return os.Rename(tmp, path)
}

// lockHead takes the exclusive lock of a head's claim; the function it returns releases it.
func lockHead(dir, key string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: the claims folder holds no secret
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, key+".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the lock of a claim of the claims folder
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

// claimMachines asks the machine of a run that holds a claim whether the run is alive, and ends
// it.
type claimMachines interface {
	alive(h holder) (bool, error) // an error: the machine cannot tell (it does not answer)
	stop(h holder) error
}

// takeClaim claims the head key for the run me (mode claimYield or claimRerun). It returns
// claimTaken (with the earlier holder when that one was gone), claimHeld (and the holder: me must
// not run) or claimSuperseded (and the earlier run, now ended).
func takeClaim(dir, key string, me holder, mode string, m claimMachines) (string, *holder, error) {
	unlock, err := lockHead(dir, key)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, key)
	cur, ok := readClaim(path)
	// A unit runs one run at a time: a claim of the unit me runs in is of a run of it that ended.
	sameUnit := ok && cur.Unit != "" && cur.Unit == me.Unit && cur.Machine == me.Machine
	if ok && !cur.same(me) && !sameUnit {
		alive, aerr := m.alive(cur)
		if aerr != nil || alive {
			if mode != claimRerun {
				unlock()
				if aerr != nil {
					// Not run, and not counted as run: the poll queues the head again.
					return "", &cur, fmt.Errorf("the run %s holds this head and its machine cannot tell whether it is alive (%v): this run does not start", cur, aerr)
				}
				return claimHeld, &cur, nil
			}
			// A run again: the claim is this run's from now on (a start of the poll yields to it);
			// the earlier run is ended outside the lock, so that its exit can release (nothing).
			if err := writeClaim(path, me); err != nil {
				unlock()
				return "", nil, err
			}
			unlock()
			if serr := m.stop(cur); serr != nil {
				if unlock2, lerr := lockHead(dir, key); lerr == nil {
					if now, ok := readClaim(path); ok && now.same(me) {
						_ = writeClaim(path, cur)
					}
					unlock2()
				}
				return "", &cur, fmt.Errorf("the run %s holds this head and could not be ended (%v): this run does not start", cur, serr)
			}
			return claimSuperseded, &cur, nil
		}
	}
	err = writeClaim(path, me)
	unlock()
	if err != nil {
		return "", nil, err
	}
	if ok && !cur.same(me) {
		return claimTaken, &cur, nil
	}
	return claimTaken, nil, nil
}

// releaseClaim removes the claim of a head when the run me holds it (a run that ended).
func releaseClaim(dir, key string, me holder) error {
	unlock, err := lockHead(dir, key)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, key)
	if cur, ok := readClaim(path); ok && cur.same(me) {
		return os.Remove(path)
	}
	return nil
}

// dropClaim removes the claim of a head when a run on machine holds it (the poll lost that
// machine and queues the head again).
func dropClaim(dir, key, machine string) error {
	unlock, err := lockHead(dir, key)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, key)
	if cur, ok := readClaim(path); ok && cur.Machine == machine {
		return os.Remove(path)
	}
	return nil
}

// unitOfCgroup is the systemd service a process runs in, from its /proc/<pid>/cgroup; "" outside
// a service (a shell of a session).
func unitOfCgroup(s string) string {
	for _, l := range strings.Split(s, "\n") {
		i := strings.LastIndex(l, "/")
		if i < 0 {
			continue
		}
		if last := l[i+1:]; strings.HasSuffix(last, ".service") {
			return strings.TrimSuffix(last, ".service")
		}
	}
	return ""
}

// homeOf is the home machine of the claims: the first machine of /etc/ownci/machines (lines
// "<name> <address> [light]"); "" without one.
func homeOf(machines string) (name, addr string) {
	for _, l := range strings.Split(machines, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			return f[0], f[1]
		}
	}
	return "", ""
}

func addrsOf(machines string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(machines, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			out[f[0]] = f[1]
		}
	}
	return out
}

func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

func sshCommand(key string) []string {
	return []string{"ssh", "-i", key, "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10"}
}

// sshMachines reaches the machine of a claim's run: this one directly, another over ssh, where
// `ownci claim -holder alive|stop` answers.
type sshMachines struct {
	me    string
	addrs map[string]string
	ssh   []string
}

func (s sshMachines) alive(h holder) (bool, error) {
	out, err := s.on(h, "alive")
	if err != nil {
		return false, err
	}
	switch out {
	case "alive":
		return true, nil
	case "gone":
		return false, nil
	}
	return false, fmt.Errorf("%s answered %q", h.Machine, out)
}

func (s sshMachines) stop(h holder) error {
	_, err := s.on(h, "stop")
	return err
}

func (s sshMachines) on(h holder, op string) (string, error) {
	if h.Machine == s.me {
		return holderOp(op, h)
	}
	addr := s.addrs[h.Machine]
	if addr == "" || addr == "local" {
		return "", fmt.Errorf("no address of %s in the machines file", h.Machine)
	}
	args := append(append([]string{}, s.ssh[1:]...), "root@"+addr, "/usr/local/bin/ownci", "claim", "-holder", op,
		"-run", h.Run, "-unit", dash(h.Unit), "-pid", strconv.Itoa(h.Pid), "-boot", dash(h.Boot))
	cmd := exec.Command(s.ssh[0], args...) //nolint:gosec // G204: ssh to a machine of the machines file
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s (%s): %v", h.Machine, op, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// holderOp answers on the machine of a run: alive or gone, or ends the run.
func holderOp(op string, h holder) (string, error) {
	switch op {
	case "alive":
		if runAlive(h) {
			return "alive", nil
		}
		return "gone", nil
	case "stop":
		return "stopped", stopRun(h)
	}
	return "", fmt.Errorf("unknown -holder %q (alive or stop)", op)
}

func runAlive(h holder) bool {
	if h.Unit != "" {
		out, _ := exec.Command("systemctl", "is-active", h.Unit).Output() //nolint:gosec // G204: a unit name of a claim
		switch strings.TrimSpace(string(out)) {
		case "active", "activating", "deactivating", "reloading":
			return true
		}
		return false
	}
	return pidIsRunPR(h.Pid) && h.Boot == bootID()
}

func pidIsRunPR(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && strings.Contains(string(b), "run-pr.sh")
}

// stopRun ends a run on this machine: its unit by its exact name (KillMode=control-group ends
// its whole tree; systemctl waits for it), or the process tree of a run outside systemd as
// stop-runs.sh ends one: run-workflow.sh first (their trap removes the job containers of their
// run), then the rest.
func stopRun(h holder) error {
	if h.Unit != "" {
		if out, err := exec.Command("systemctl", "stop", h.Unit).CombinedOutput(); err != nil { //nolint:gosec // G204: a unit name of a claim
			return fmt.Errorf("systemctl stop %s: %v: %s", h.Unit, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if !runAlive(h) {
		return nil
	}
	tree := processTree(h.Pid)
	var rw []int
	for _, p := range tree {
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p)); err == nil && strings.Contains(string(b), "run-workflow.sh") {
			rw = append(rw, p)
		}
	}
	for _, p := range rw {
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	waitGone(rw, 60*time.Second)
	for _, p := range tree {
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	waitGone([]int{h.Pid}, 60*time.Second)
	if runAlive(h) {
		return fmt.Errorf("run-pr.sh %d did not end", h.Pid)
	}
	return nil
}

func waitGone(pids []int, limit time.Duration) {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(2 * time.Second) {
		alive := false
		for _, p := range pids {
			if syscall.Kill(p, 0) == nil {
				alive = true
			}
		}
		if !alive {
			return
		}
	}
}

// processTree is pid and its descendants, from /proc/<pid>/stat.
func processTree(pid int) []int {
	children := map[int][]int{}
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		p, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p))
		if err != nil {
			continue
		}
		s := string(b)
		i := strings.LastIndex(s, ")")
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			continue
		}
		if pp, err := strconv.Atoi(f[1]); err == nil {
			children[pp] = append(children[pp], p)
		}
	}
	out := []int{pid}
	for i := 0; i < len(out); i++ {
		out = append(out, children[out[i]]...)
	}
	return out
}

func runClaim(args []string) error {
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	pr := fs.String("pr", "", "pull request number")
	sha := fs.String("sha", "", "head commit")
	run := fs.String("run", "", "the run folder's name, run-<time>-<pid>")
	mode := fs.String("mode", claimYield, "yield (a start of the poll: no run while another run holds the head), rerun (a deliberate run again: the earlier run is ended), release (the run ended: its own claim goes), drop (the poll lost -machine: a claim of a run there goes)")
	machine := fs.String("machine", machineName(), "the machine of the run")
	unit := fs.String("unit", "auto", "the systemd unit of the run (auto: the unit this program runs in; - none)")
	pid := fs.Int("pid", os.Getppid(), "the pid of run-pr.sh")
	boot := fs.String("boot", "", "the boot id of the run's machine (default: this machine's)")
	dir := fs.String("dir", "/var/lib/ci/claims", "the claims folder of the home machine")
	machines := fs.String("machines", "/etc/ownci/machines", "the machines file (its first machine holds the claims)")
	key := fs.String("key", "/root/.ssh/ownci_workers", "the key that reaches the other machines")
	here := fs.Bool("here", false, "this machine holds the claims (a claim passed on to the home machine)")
	op := fs.String("holder", "", "alive or stop: asked on the machine of a run that holds a claim")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *op != "" {
		out, err := holderOp(*op, holder{Run: *run, Machine: machineName(), Unit: undash(*unit), Pid: *pid, Boot: undash(*boot)})
		if out != "" {
			fmt.Println(out)
		}
		return err
	}
	if *pr == "" || *sha == "" {
		return fmt.Errorf("usage: ownci claim -pr N -sha S -run R -mode yield|rerun|release|drop")
	}
	u := undash(*unit)
	if *unit == "auto" {
		b, _ := os.ReadFile("/proc/self/cgroup")
		u = unitOfCgroup(string(b))
	}
	if *boot == "" {
		*boot = bootID()
	}
	me := holder{Run: *run, Machine: *machine, Unit: u, Pid: *pid, Boot: undash(*boot), Since: time.Now().Unix()}
	list, _ := os.ReadFile(*machines) //nolint:gosec // G304: the machines file; missing: this machine alone
	homeName, homeAddr := homeOf(string(list))
	if !*here && homeName != "" && homeName != machineName() {
		if homeAddr == "" || homeAddr == "local" {
			return fmt.Errorf("no address of the home machine %s in %s", homeName, *machines)
		}
		ssh := sshCommand(*key)
		a := append(append([]string{}, ssh[1:]...), "root@"+homeAddr, "/usr/local/bin/ownci", "claim", "-here",
			"-pr", *pr, "-sha", *sha, "-run", dash(me.Run), "-mode", *mode, "-machine", me.Machine, "-unit", dash(me.Unit),
			"-pid", strconv.Itoa(me.Pid), "-boot", dash(me.Boot))
		cmd := exec.Command(ssh[0], a...) //nolint:gosec // G204: ssh to the home machine of the machines file
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == exitClaimHeld {
			return errClaimHeld
		}
		if err != nil {
			return fmt.Errorf("the claim on the home machine %s: %v", homeName, err)
		}
		return nil
	}
	me.Run = undash(me.Run)
	key2 := *pr + "-" + *sha
	switch *mode {
	case claimYield, claimRerun:
		if me.Run == "" {
			return fmt.Errorf("claim -mode %s needs -run", *mode)
		}
		r, prev, err := takeClaim(*dir, key2, me, *mode, sshMachines{me: machineName(), addrs: addrsOf(string(list)), ssh: sshCommand(*key)})
		if err != nil {
			return err
		}
		switch {
		case r == claimHeld:
			fmt.Printf("held: the head is run by %s\n", prev)
			return errClaimHeld
		case r == claimSuperseded:
			fmt.Printf("claimed: the earlier run %s was ended\n", prev)
		case prev != nil:
			fmt.Printf("claimed (the run %s that held it is gone)\n", prev)
		default:
			fmt.Println("claimed")
		}
		return nil
	case "release":
		return releaseClaim(*dir, key2, me)
	case "drop":
		return dropClaim(*dir, key2, *machine)
	}
	return fmt.Errorf("unknown -mode %q", *mode)
}
