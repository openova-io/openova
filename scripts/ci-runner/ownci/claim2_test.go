package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The review's probe (pull request 11059): P holds the head; run again A begins to end P; run
// again B arrives while A ends P; then A's end of P fails (P's machine does not answer). B must
// not run, A must not run, P goes on and holds the claim: never two alive.
func TestTwoRunsAgainCloseTogetherNeverLeaveTwoAlive(t *testing.T) {
	dir := t.TempDir()
	p := runOn("run-P", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	a := runOn("run-A", "ci-runner-2", "ownci-run-11011-hand-125403")
	b := runOn("run-B", "ci-runner-3", "ownci-run-11011-hand-125410")
	m := &fakeMachines{live: map[string]bool{}, gate: map[string]chan error{p.Run: make(chan error)}, stopping: make(chan string, 1)}
	m.start(p)
	if r, _, err := takeClaim(dir, testHead, p, claimYield, m); err != nil || r != claimTaken {
		t.Fatalf("P: %q %v", r, err)
	}
	m.start(a)
	type out struct {
		r   string
		err error
	}
	aDone := make(chan out)
	go func() {
		r, _, err := takeClaim(dir, testHead, a, claimRerun, m)
		aDone <- out{r, err}
	}()
	<-m.stopping // A is ending P
	m.start(b)
	rb, prevB, errB := takeClaim(dir, testHead, b, claimRerun, m)
	m.gate[p.Run] <- errors.New("ssh: connect to host ci-runner-1: timed out")
	ra := <-aDone
	if errB == nil || rb == claimSuperseded || rb == claimTaken {
		t.Errorf("B ran while A was ending P: %q prev=%v err=%v", rb, prevB, errB)
	}
	if ra.err == nil || ra.r == claimSuperseded {
		t.Errorf("A ran though P could not be ended: %q %v", ra.r, ra.err)
	}
	if alive, _ := m.alive(p); !alive {
		t.Error("P was ended")
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(p) || h.Ending != nil {
		t.Errorf("the claim after it all: %v %v (want P alone)", h, ok)
	}
	if t.Failed() {
		return
	}
	// While A ends P, a start of the poll does not run either; once A has ended P, A holds alone.
	m.gate[p.Run] = make(chan error)
	go func() {
		r, _, err := takeClaim(dir, testHead, a, claimRerun, m)
		aDone <- out{r, err}
	}()
	<-m.stopping
	poll := runOn("run-poll", "ci-runner-1", "ownci-run-11011-fe62044d1e89x")
	m.start(poll)
	if r, _, err := takeClaim(dir, testHead, poll, claimYield, m); err == nil || r == claimTaken {
		t.Errorf("a start of the poll ran while A was ending P: %q %v", r, err)
	}
	m.gate[p.Run] <- nil
	if ra := <-aDone; ra.err != nil || ra.r != claimSuperseded {
		t.Fatalf("A after P ended: %q %v", ra.r, ra.err)
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(a) || h.Ending != nil {
		t.Errorf("the claim after A ended P: %v %v (want A alone)", h, ok)
	}
}

// A run again that is gone while it ended its predecessor (its machine rebooted) leaves the
// predecessor, which may still run: the next run again ends THAT one, and a start of the poll
// yields to it.
func TestARunAgainGoneWhileEndingLeavesItsPredecessorToEnd(t *testing.T) {
	dir := t.TempDir()
	m := &fakeMachines{live: map[string]bool{}}
	p := runOn("run-P", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	x := runOn("run-X", "ci-runner-2", "ownci-run-11011-hand-1")
	pp := p
	x.Ending = &pp
	if err := os.WriteFile(filepath.Join(dir, testHead), []byte(x.line()), 0o600); err != nil {
		t.Fatal(err)
	}
	m.start(p) // P runs, X is gone
	poll := runOn("run-poll", "ci-runner-3", "ownci-run-11011-fe62044d1e89")
	m.start(poll)
	if r, prev, _ := takeClaim(dir, testHead, poll, claimYield, m); r != claimHeld || prev == nil || !prev.same(p) {
		t.Fatalf("a start of the poll: %q %v (want held by P)", r, prev)
	}
	c := runOn("run-C", "ci-runner-3", "ownci-run-11011-hand-2")
	m.start(c)
	r, prev, err := takeClaim(dir, testHead, c, claimRerun, m)
	if err != nil || r != claimSuperseded || prev == nil || !prev.same(p) || len(m.stopped) != 1 || m.stopped[0] != p.Run {
		t.Fatalf("the run again: %q %v %v, stopped %q (want P ended)", r, prev, err, m.stopped)
	}
}

// A run of the poll that starts again in the unit of an earlier run on its machine (the head was
// queued again): the unit is active because this run runs in it, and the earlier run of it has
// ended, so the claim is this run's.
func TestARunInTheUnitOfAnEndedRunTakesTheClaim(t *testing.T) {
	dir := t.TempDir()
	m := &fakeMachines{live: map[string]bool{}}
	before := runOn("run-1", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	m.start(before)
	_, _, _ = takeClaim(dir, testHead, before, claimYield, m)
	// The unit is active (alive answers by unit: run-1's unit runs run-2 now).
	now := runOn("run-2", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	m.start(now)
	if r, _, err := takeClaim(dir, testHead, now, claimYield, m); err != nil || r != claimTaken {
		t.Fatalf("a run in the unit of the ended run: %q %v (want claimed)", r, err)
	}
	if h, _ := readClaim(filepath.Join(dir, testHead)); !h.same(now) {
		t.Fatalf("the claim: %v", h)
	}
}

// fakeProcs is a machine's processes as a test gives them: its boot id, the start time of each
// pid, the active units.
type fakeProcs struct {
	bootID   string
	starts   map[int]uint64
	cmdlines map[int]string
	units    map[string]bool
}

func (f fakeProcs) boot() string { return f.bootID }

func (f fakeProcs) cmdline(pid int) (string, bool) {
	c, ok := f.cmdlines[pid]
	return c, ok
}

func (f fakeProcs) startTime(pid int) (uint64, bool) {
	s, ok := f.starts[pid]
	return s, ok
}

func (f fakeProcs) unitActive(unit string) bool { return f.units[unit] }

// A run outside systemd is its process: the pid it recorded, in the boot it recorded, started
// when it recorded. The check read /proc/<pid>/cmdline for "run-pr.sh" before: on ci-runner-1
// (20 December) the test that started a process and read it at once found it empty (the process
// was still being executed: 290 of 300 reads on another host), and a later process that got the
// pid with "run-pr.sh" in its command line was taken for the run. The machine is given here,
// not read.
func TestARunOutsideSystemdIsItsProcessOfItsBoot(t *testing.T) {
	v := fakeProcs{bootID: "boot-now", starts: map[int]uint64{136759: 81234567, 4242: 99},
		cmdlines: map[int]string{136759: "/bin/sh\x00/opt/ownci/src/run-pr.sh\x0011011\x00", 4242: "grep\x00x\x00"},
		units:    map[string]bool{"ownci-run-11011-hand-125403": true}}
	run := holder{Run: "run-1", Machine: "ci-runner-1", Pid: 136759, Boot: "boot-now", Start: 81234567}
	for _, c := range []struct {
		name  string
		h     func(holder) holder
		alive bool
	}{
		{"its process", func(h holder) holder { return h }, true},
		{"another process got the pid later", func(h holder) holder { h.Start = 81239999; return h }, false},
		{"the machine rebooted", func(h holder) holder { h.Boot = "boot-before"; return h }, false},
		{"no process has the pid", func(h holder) holder { h.Pid = 7; return h }, false},
		{"a claim of the earlier release (no start time), its run-pr.sh", func(h holder) holder { h.Start = 0; return h }, true},
		{"a claim of the earlier release, the pid is another program", func(h holder) holder { h.Start = 0; h.Pid = 4242; return h }, false},
		{"a claim of the earlier release, no process", func(h holder) holder { h.Start = 0; h.Pid = 7; return h }, false},
		{"no boot recorded", func(h holder) holder { h.Boot = ""; return h }, false},
		{"its unit is active", func(h holder) holder { h.Unit = "ownci-run-11011-hand-125403"; h.Start = 1; return h }, true},
		{"its unit is not active", func(h holder) holder { h.Unit = "ownci-run-11011-fe62044d1e89"; return h }, false},
	} {
		if got := runAlive(v, c.h(run)); got != c.alive {
			t.Errorf("%s: alive %v, want %v", c.name, got, c.alive)
		}
	}
}

// The start time is field 22 of /proc/<pid>/stat, counted after the ")" that ends the command's
// name, which may hold spaces and parentheses.
func TestTheStartTimeOfAProcessFromItsStat(t *testing.T) {
	rest := " S 1 136759 136759 0 -1 4194560 120 0 0 0 0 0 0 0 20 0 1 0 81234567 2793472 230 18446744073709551615"
	for _, comm := range []string{"(sh)", "(run-pr.sh)", "(a b) (c))"} {
		if got, ok := startTimeOfStat("136759 " + comm + rest); !ok || got != 81234567 {
			t.Errorf("%s: %d %v", comm, got, ok)
		}
	}
	for _, bad := range []string{"", "136759 (sh", "136759 (sh) S 1 2"} {
		if _, ok := startTimeOfStat(bad); ok {
			t.Errorf("%q gave a start time", bad)
		}
	}
}

// A claim keeps the start time of its run and of the run it ends.
func TestAClaimKeepsTheStartTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), testHead)
	p := holder{Run: "run-P", Machine: "ci-runner-1", Pid: 11, Boot: "b", Since: 5, Start: 81234567}
	a := holder{Run: "run-A", Machine: "ci-runner-2", Pid: 12, Boot: "c", Since: 6, Start: 42, Ending: &p}
	if err := os.WriteFile(path, []byte(a.line()), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := readClaim(path)
	if !ok || got.Start != 42 || got.Ending == nil || got.Ending.Start != 81234567 || !got.Ending.same(p) {
		t.Fatalf("%+v %v (ending %+v)", got, ok, got.Ending)
	}
	// A claim the earlier release wrote (six fields a run, no start time) is still read.
	before := "run-A\tci-runner-2\townci-run-11011-hand-125403\t12\tc\t6\trun-P\tci-runner-1\t-\t11\tb\t5\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok = readClaim(path)
	if !ok || !got.same(a) || got.Unit != "ownci-run-11011-hand-125403" || got.Start != 0 || got.Ending == nil || !got.Ending.same(p) || got.Ending.Pid != 11 {
		t.Fatalf("a claim of the earlier release: %+v %v (ending %+v)", got, ok, got.Ending)
	}
}
