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
// others. Every change of it is one atomic step there, under an exclusive lock of the head's lock
// file: the first claim is created only if none exists (a hard link that fails when it does), and
// every later one replaces exactly the content that was read (a compare-and-swap, by one rename).
// run-pr.sh claims the head of a whole run (no workflow list) before it posts anything:
//   - started by the poll (OWNCI_STARTED_BY=poll), it yields to a run that holds the head and is
//     alive: it does not run (exit 3, and the head counts as run); when the holder's machine
//     cannot tell, it does not run either (exit 1: the poll queues the head again);
//   - started any other way (by hand: a deliberate run again), it supersedes: the claim names it
//     and the earlier run it ends, the earlier run is ended on its machine (its unit by its exact
//     name, or the process tree of a run outside systemd), and it runs once that one has ended
//     and the claim names it alone. If the earlier run cannot be ended, the claim goes back to it
//     and this run does not run. While a run again ends its predecessor, any other start does
//     not run (exit 1; the poll queues the head again).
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
	// Start is when the process Pid started, in clock ticks after the boot (/proc/<pid>/stat,
	// field 22): with Boot it names that one process, not another that got its pid later.
	Start uint64
	// Ending is the earlier run a run again is ending while it holds the claim: until that one
	// has ended, no other start supersedes or runs (two runs again close together left the first
	// holder alive beside the second run again).
	Ending *holder
}

func (h holder) same(o holder) bool { return h.Machine == o.Machine && h.Run == o.Run }

// sameUnit: o ran in the unit h runs in, on h's machine. A unit runs one run at a time, so o
// has ended.
func (h holder) sameUnit(o holder) bool {
	return o.Unit != "" && o.Unit == h.Unit && o.Machine == h.Machine
}

func (h holder) String() string {
	by := h.Unit
	if by == "" {
		by = "pid " + strconv.Itoa(h.Pid)
	}
	return fmt.Sprintf("%s on %s (%s, since %s UTC)", h.Run, h.Machine, by, time.Unix(h.Since, 0).UTC().Format("15:04:05"))
}

func (h holder) fields() []string {
	return []string{h.Run, h.Machine, dash(h.Unit), strconv.Itoa(h.Pid), dash(h.Boot), strconv.FormatInt(h.Since, 10), strconv.FormatUint(h.Start, 10)}
}

// holderFields is the number of fields of one run in a claim's line; a claim written by the
// release before the start time was recorded has holderFieldsBefore (no start time).
const (
	holderFields       = 7
	holderFieldsBefore = 6
)

// line is the content of a claim: the holder, then the run it is ending, if any.
func (h holder) line() string {
	f := h.fields()
	if h.Ending != nil {
		f = append(f, h.Ending.fields()...)
	}
	return strings.Join(f, "\t") + "\n"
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

func holderOf(f []string) holder {
	h := holder{Run: f[0], Machine: f[1], Unit: undash(f[2]), Boot: undash(f[4])}
	h.Pid, _ = strconv.Atoi(f[3])
	h.Since, _ = strconv.ParseInt(f[5], 10, 64)
	if len(f) > 6 {
		h.Start, _ = strconv.ParseUint(f[6], 10, 64)
	}
	return h
}

// readClaimRaw is a claim's content as it is on disk ("" when there is none) and its holder.
func readClaimRaw(path string) (string, holder, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a claim file of the claims folder
	if err != nil {
		return "", holder{}, false
	}
	f := strings.Split(strings.TrimSpace(string(b)), "\t")
	// A run's fields: 7, or 6 in a claim of the earlier release (6 or 12 fields in all).
	width := holderFields
	if len(f) == holderFieldsBefore || len(f) == 2*holderFieldsBefore {
		width = holderFieldsBefore
	}
	if len(f) < width {
		return string(b), holder{}, false
	}
	h := holderOf(f[:width])
	if len(f) >= 2*width {
		e := holderOf(f[width : 2*width])
		h.Ending = &e
	}
	return string(b), h, h.Run != "" && h.Machine != ""
}

func readClaim(path string) (holder, bool) {
	_, h, ok := readClaimRaw(path)
	return h, ok
}

// createClaim puts the first claim of a head in place, complete, by a hard link that fails when
// a claim exists: create if absent.
func createClaim(path string, h holder) (bool, error) {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(h.line()), 0o644); err != nil { //nolint:gosec // G306: a claim names a run, no secret
		return false, err
	}
	err := os.Link(tmp, path)
	_ = os.Remove(tmp)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// swapClaim replaces the claim by next (nil: removes it) only while its content is still want:
// a compare-and-swap, made under the head's lock and put in place by one rename.
func swapClaim(path, want string, next *holder) (bool, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a claim file of the claims folder
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if string(b) != want {
		return false, nil
	}
	if next == nil {
		return true, os.Remove(path)
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(next.line()), 0o644); err != nil { //nolint:gosec // G306: a claim names a run, no secret
		return false, err
	}
	return true, os.Rename(tmp, path)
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
// not run) or claimSuperseded (and the earlier run, now ended). An error: me must not run.
//
// Each change of the claim is one atomic step on the keeping machine: the first claim is created
// only if there is none (createClaim), and every later one replaces exactly the content that was
// read (swapClaim). A run again first writes itself with the run it ends (Ending), ends that run,
// and only then writes itself alone; a start that finds a run again still ending does not run.
func takeClaim(dir, key string, me holder, mode string, m claimMachines) (string, *holder, error) {
	me.Ending = nil
	unlock, err := lockHead(dir, key)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, key)
	raw, cur, ok := readClaimRaw(path)
	if raw == "" {
		created, err := createClaim(path, me)
		unlock()
		if err != nil || !created {
			return "", nil, fmt.Errorf("the claim of %s could not be created (%v)", key, err)
		}
		return claimTaken, nil, nil
	}
	// h: the run that may hold the head besides me; nil when none.
	var h *holder
	alive, aerr := false, error(nil)
	switch {
	case !ok:
		// An unreadable claim names no run.
	case cur.same(me) || me.sameUnit(cur):
		h = cur.Ending
	default:
		alive, aerr = m.alive(cur)
		if aerr != nil || alive {
			if cur.Ending != nil {
				unlock()
				return "", &cur, fmt.Errorf("the run again %s is ending the run %s: this run does not start (the poll queues the head again)", cur, *cur.Ending)
			}
			h = &cur
		} else {
			// The holder is gone; a run again that is gone while it ended its predecessor leaves
			// that predecessor, which may still run.
			h = cur.Ending
			if h == nil {
				h = &cur
			}
		}
	}
	if h != nil && h != &cur {
		alive, aerr = m.alive(*h)
	}
	if h == nil || (aerr == nil && !alive) {
		swapped, err := swapClaim(path, raw, &me)
		unlock()
		if err != nil || !swapped {
			return "", nil, fmt.Errorf("the claim of %s changed while it was taken (%v)", key, err)
		}
		if h != nil {
			return claimTaken, h, nil
		}
		return claimTaken, nil, nil
	}
	if mode != claimRerun {
		unlock()
		if aerr != nil {
			// Not run, and not counted as run: the poll queues the head again.
			return "", h, fmt.Errorf("the run %s holds this head and its machine cannot tell whether it is alive (%v): this run does not start", *h, aerr)
		}
		return claimHeld, h, nil
	}
	// A run again: the claim names it and the run it ends; a start of the poll yields to it, and
	// another run again does not run while it ends that one.
	prev := *h
	prev.Ending = nil
	ending := me
	ending.Ending = &prev
	swapped, err := swapClaim(path, raw, &ending)
	unlock()
	if err != nil || !swapped {
		return "", &prev, fmt.Errorf("the claim of %s changed while it was taken (%v)", key, err)
	}
	serr := m.stop(prev)
	unlock, err = lockHead(dir, key)
	if err != nil {
		return "", &prev, err
	}
	defer unlock()
	if serr != nil {
		// The claim goes back to the earlier run, which goes on; this run does not start.
		_, _ = swapClaim(path, ending.line(), &prev)
		return "", &prev, fmt.Errorf("the run %s holds this head and could not be ended (%v): this run does not start", prev, serr)
	}
	if done, err := swapClaim(path, ending.line(), &me); err != nil || !done {
		return "", &prev, fmt.Errorf("the claim of %s changed while this run ended %s (%v): this run does not start", key, prev, err)
	}
	return claimSuperseded, &prev, nil
}

// releaseClaim removes the claim of a head when the run me holds it (a run that ended).
func releaseClaim(dir, key string, me holder) error {
	unlock, err := lockHead(dir, key)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, key)
	if raw, cur, ok := readClaimRaw(path); ok && cur.same(me) && cur.Ending == nil {
		_, err := swapClaim(path, raw, nil)
		return err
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
	if raw, cur, ok := readClaimRaw(path); ok && cur.Machine == machine {
		_, err := swapClaim(path, raw, nil)
		return err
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
	args := append(append(append([]string{}, s.ssh[1:]...), "root@"+addr, "/usr/local/bin/ownci"), holderArgs(op, h)...)
	cmd := exec.Command(s.ssh[0], args...) //nolint:gosec // G204: ssh to a machine of the machines file
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s (%s): %v", h.Machine, op, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// holderArgs is the command (after the program) that asks the machine of the run h: alive or
// stop. runClaim on that machine reads it back into h.
func holderArgs(op string, h holder) []string {
	return []string{"claim", "-holder", op, "-run", h.Run, "-unit", dash(h.Unit), "-pid", strconv.Itoa(h.Pid),
		"-boot", dash(h.Boot), "-start", strconv.FormatUint(h.Start, 10)}
}

// homeArgs is the command (after the program) that passes the claim of the run me on to the home
// machine. runClaim there reads it back into me.
func homeArgs(pr, sha, mode string, me holder) []string {
	return []string{"claim", "-here", "-pr", pr, "-sha", sha, "-run", dash(me.Run), "-mode", mode, "-machine", me.Machine,
		"-unit", dash(me.Unit), "-pid", strconv.Itoa(me.Pid), "-boot", dash(me.Boot), "-start", strconv.FormatUint(me.Start, 10)}
}

// holderOp answers on the machine of a run: alive or gone, or ends the run.
func holderOp(op string, h holder) (string, error) {
	switch op {
	case "alive":
		if runAlive(hostProcs{}, h) {
			return "alive", nil
		}
		return "gone", nil
	case "stop":
		return "stopped", stopRun(hostProcs{}, h)
	}
	return "", fmt.Errorf("unknown -holder %q (alive or stop)", op)
}

// procView is what a machine tells of its runs: its boot, when a process started, whether a
// unit is active. hostProcs reads this machine; a test gives its own.
type procView interface {
	boot() string
	startTime(pid int) (uint64, bool)
	cmdline(pid int) (string, bool)
	unitActive(unit string) bool
}

// procControl is a machine whose runs stopRun ends: what it tells of its processes, the process
// tree of a pid, a SIGTERM, the wait until processes end, the stop of a unit. hostProcs is this
// machine; a test gives its own.
type procControl interface {
	procView
	tree(pid int) []int
	term(pid int)
	wait(pids []int, limit time.Duration)
	stopUnit(unit string) error
}

type hostProcs struct{}

func (hostProcs) boot() string { return bootID() }

func (hostProcs) tree(pid int) []int { return processTree(pid) }

func (hostProcs) term(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }

func (hostProcs) wait(pids []int, limit time.Duration) { waitExit(pids, limit) }

func (hostProcs) stopUnit(unit string) error {
	if out, err := exec.Command("systemctl", "stop", unit).CombinedOutput(); err != nil { //nolint:gosec // G204: a unit name of a claim
		return fmt.Errorf("systemctl stop %s: %v: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (hostProcs) cmdline(pid int) (string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return string(b), err == nil
}

func (hostProcs) startTime(pid int) (uint64, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	return startTimeOfStat(string(b))
}

func (hostProcs) unitActive(unit string) bool {
	out, _ := exec.Command("systemctl", "is-active", unit).Output() //nolint:gosec // G204: a unit name of a claim
	switch strings.TrimSpace(string(out)) {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

// startTimeOfStat is field 22 of a /proc/<pid>/stat line, the start of the process in clock
// ticks after the boot; the fields are counted after the last ")", which closes the command's
// name (a name may hold spaces and parentheses). A process in the state Z (it ended and its
// parent has not reaped it) or X (dead) has no start time: it is no run, whatever its stat says.
func startTimeOfStat(stat string) (uint64, bool) {
	i := strings.LastIndex(stat, ")")
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:]) // field 3 (state) first
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return 0, false
	}
	n, err := strconv.ParseUint(f[19], 10, 64)
	return n, err == nil && n > 0
}

// runAlive tells whether the run of a claim goes on: its unit is active, or, for a run outside
// systemd, the process of its pid is the one it recorded: same boot, same start time. The
// command line named the run before (contains "run-pr.sh"), which also took a later process
// that got the pid for the run (another run-pr.sh, a grep of it), and which reads empty while a
// process is still being executed: a test that read it at once failed 86 of 100 times.
func runAlive(v procView, h holder) bool {
	if h.Unit != "" {
		return v.unitActive(h.Unit)
	}
	if h.Boot == "" || h.Boot != v.boot() {
		return false
	}
	if h.Start == 0 {
		// A claim of the earlier release (no start time; ci-runner-1 holds such claims): judged
		// as that release judged it, by the command line, until its run ends.
		c, ok := v.cmdline(h.Pid)
		return ok && strings.Contains(c, "run-pr.sh")
	}
	st, ok := v.startTime(h.Pid)
	return ok && st == h.Start
}

// stopRun ends a run on this machine: its unit by its exact name (KillMode=control-group ends
// its whole tree; systemctl waits for it), or the process tree of a run outside systemd as
// stop-runs.sh ends one: run-workflow.sh first (their trap removes the job containers of their
// run), then the rest. A pid that is no longer the run's process is not signalled.
func stopRun(c procControl, h holder) error {
	if h.Unit != "" {
		return c.stopUnit(h.Unit)
	}
	if !runAlive(c, h) {
		return nil
	}
	tree := c.tree(h.Pid)
	var rw []int
	for _, p := range tree {
		if cl, ok := c.cmdline(p); ok && strings.Contains(cl, "run-workflow.sh") {
			rw = append(rw, p)
		}
	}
	for _, p := range rw {
		c.term(p)
	}
	c.wait(rw, 60*time.Second)
	for _, p := range tree {
		c.term(p)
	}
	// The whole tree, not run-pr.sh alone: its job containers go with run-workflow.sh's trap.
	c.wait(tree, 60*time.Second)
	if runAlive(c, h) {
		return fmt.Errorf("run-pr.sh %d did not end", h.Pid)
	}
	return nil
}

// sysPidfdOpen is pidfd_open(2), the same number on amd64 and arm64 (Linux 5.3 and later).
const sysPidfdOpen = 434

// waitExit waits until every process of pids has ended, or until limit has passed, without
// polling: a process's pidfd becomes readable when it ends, and epoll waits for that with the
// time that is left. A process already gone has no pidfd.
func waitExit(pids []int, limit time.Duration) {
	end := time.Now().Add(limit)
	for _, p := range pids {
		fd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(p), 0, 0)
		if errno != 0 {
			continue
		}
		waitReadable(int(fd), end)
		_ = syscall.Close(int(fd))
	}
}

// waitReadable waits until fd is readable or the time end has come; a signal that cuts the wait
// short resumes it with the time left.
func waitReadable(fd int, end time.Time) {
	ep, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return
	}
	defer func() { _ = syscall.Close(ep) }()
	if err := syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}); err != nil { //nolint:gosec // G115: a file descriptor fits in int32
		return
	}
	events := make([]syscall.EpollEvent, 1)
	for left := time.Until(end); left > 0; left = time.Until(end) {
		n, err := syscall.EpollWait(ep, events, int(left.Milliseconds())+1)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n > 0 {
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

// claimFlags are the flags of ownci claim.
type claimFlags struct {
	pr, sha, run, mode, machine, unit, boot, dir, machines, key, op string
	pid                                                             int
	start                                                           uint64
	here                                                            bool
}

func parseClaim(args []string) (claimFlags, error) {
	var c claimFlags
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	fs.StringVar(&c.pr, "pr", "", "pull request number")
	fs.StringVar(&c.sha, "sha", "", "head commit")
	fs.StringVar(&c.run, "run", "", "the run folder's name, run-<time>-<pid>")
	fs.StringVar(&c.mode, "mode", claimYield, "yield (a start of the poll: no run while another run holds the head), rerun (a deliberate run again: the earlier run is ended), release (the run ended: its own claim goes), drop (the poll lost -machine: a claim of a run there goes)")
	fs.StringVar(&c.machine, "machine", machineName(), "the machine of the run")
	fs.StringVar(&c.unit, "unit", "auto", "the systemd unit of the run (auto: the unit this program runs in; - none)")
	fs.IntVar(&c.pid, "pid", os.Getppid(), "the pid of run-pr.sh")
	fs.StringVar(&c.boot, "boot", "", "the boot id of the run's machine (default: this machine's)")
	fs.Uint64Var(&c.start, "start", 0, "when the process -pid started, in clock ticks after the boot (default: read here from /proc/<pid>/stat)")
	fs.StringVar(&c.dir, "dir", "/var/lib/ci/claims", "the claims folder of the home machine")
	fs.StringVar(&c.machines, "machines", "/etc/ownci/machines", "the machines file (its first machine holds the claims)")
	fs.StringVar(&c.key, "key", "/root/.ssh/ownci_workers", "the key that reaches the other machines")
	fs.BoolVar(&c.here, "here", false, "this machine holds the claims (a claim passed on to the home machine)")
	fs.StringVar(&c.op, "holder", "", "alive or stop: asked on the machine of a run that holds a claim")
	err := fs.Parse(args)
	return c, err
}

// opHolder is the run a -holder call asks about: a run on this machine.
func (c claimFlags) opHolder() holder {
	return holder{Run: c.run, Machine: machineName(), Unit: undash(c.unit), Pid: c.pid, Boot: undash(c.boot), Start: c.start}
}

// startToRecord is the start time a claim records for its run (unit: its unit, "" none): the one
// given; for a run outside systemd that starts (yield or rerun) on this machine, the start time
// of its pid, read here, and no claim when it cannot be read; none for a run in a unit, a release
// or a drop, or a claim passed on (-here) from the run's machine, which read it.
func startToRecord(v procView, c claimFlags, unit string) (uint64, error) {
	if c.start != 0 || unit != "" || c.here || (c.mode != claimYield && c.mode != claimRerun) {
		return c.start, nil
	}
	st, ok := v.startTime(c.pid)
	if !ok {
		return 0, fmt.Errorf("the start time of the run's process %d cannot be read: this run does not start", c.pid)
	}
	return st, nil
}

func runClaim(args []string) error {
	c, err := parseClaim(args)
	if err != nil {
		return err
	}
	if c.op != "" {
		out, err := holderOp(c.op, c.opHolder())
		if out != "" {
			fmt.Println(out)
		}
		return err
	}
	if c.pr == "" || c.sha == "" {
		return fmt.Errorf("usage: ownci claim -pr N -sha S -run R -mode yield|rerun|release|drop")
	}
	u := undash(c.unit)
	if c.unit == "auto" {
		b, _ := os.ReadFile("/proc/self/cgroup")
		u = unitOfCgroup(string(b))
	}
	if c.boot == "" {
		c.boot = bootID()
	}
	// A run outside systemd is known by its process: this boot and the start time of its pid.
	start, err := startToRecord(hostProcs{}, c, u)
	if err != nil {
		return err
	}
	me := holder{Run: c.run, Machine: c.machine, Unit: u, Pid: c.pid, Boot: undash(c.boot), Since: time.Now().Unix(), Start: start}
	list, _ := os.ReadFile(c.machines) //nolint:gosec // G304: the machines file; missing: this machine alone
	homeName, homeAddr := homeOf(string(list))
	if !c.here && homeName != "" && homeName != machineName() {
		if homeAddr == "" || homeAddr == "local" {
			return fmt.Errorf("no address of the home machine %s in %s", homeName, c.machines)
		}
		ssh := sshCommand(c.key)
		a := append(append(append([]string{}, ssh[1:]...), "root@"+homeAddr, "/usr/local/bin/ownci"), homeArgs(c.pr, c.sha, c.mode, me)...)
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
	key2 := c.pr + "-" + c.sha
	switch c.mode {
	case claimYield, claimRerun:
		if me.Run == "" {
			return fmt.Errorf("claim -mode %s needs -run", c.mode)
		}
		r, prev, err := takeClaim(c.dir, key2, me, c.mode, sshMachines{me: machineName(), addrs: addrsOf(string(list)), ssh: sshCommand(c.key)})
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
		return releaseClaim(c.dir, key2, me)
	case "drop":
		return dropClaim(c.dir, key2, c.machine)
	}
	return fmt.Errorf("unknown -mode %q", c.mode)
}
