package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The gaps the review of pull request 11171 found: each test below fails on one of its
// surviving mutants. The machine is given (fakeProcs, fakeControl), never read.

// The call that asks the machine of a run whether the run goes on, or ends it, carries the run
// whole: read back on that machine it is the same run, its start time with it. Without -start
// there, every run outside systemd reads as a claim of the earlier release, judged by its
// command line.
func TestTheHolderCallCarriesTheRunWhole(t *testing.T) {
	for _, h := range []holder{
		{Run: "run-1", Machine: machineName(), Pid: 136759, Boot: "boot-now", Start: 81234567},
		{Run: "run-2", Machine: machineName(), Unit: "ownci-run-11011-hand-125403", Pid: 4242, Boot: "boot-now", Start: 99},
		{Run: "run-3", Machine: machineName(), Pid: 7},
	} {
		for _, op := range []string{"alive", "stop"} {
			args := holderArgs(op, h)
			if args[0] != "claim" {
				t.Fatalf("the call %q is not ownci claim", args)
			}
			c, err := parseClaim(args[1:])
			if err != nil || c.op != op || c.opHolder() != h {
				t.Errorf("%s of %+v: the machine reads %q as %+v (op %q, %v)", op, h, args, c.opHolder(), c.op, err)
			}
		}
	}
}

// A claim passed on to the home machine carries the run whole; the home machine records the
// start time it was given and reads none of its own for a pid of another machine.
func TestAClaimPassedOnHomeCarriesTheRunWhole(t *testing.T) {
	for _, me := range []holder{
		{Run: "run-1", Machine: "m2", Pid: 136759, Boot: "boot-now", Start: 81234567},
		{Run: "run-2", Machine: "m3", Unit: "ownci-run-11011-hand-125403", Pid: 4242, Boot: "boot-now", Start: 99},
	} {
		args := homeArgs("11011", "fe62044d1e89", claimRerun, me)
		if args[0] != "claim" {
			t.Fatalf("the call %q is not ownci claim", args)
		}
		c, err := parseClaim(args[1:])
		if err != nil || !c.here || c.pr != "11011" || c.sha != "fe62044d1e89" || c.mode != claimRerun || undash(c.run) != me.Run ||
			c.machine != me.Machine || undash(c.unit) != me.Unit || c.pid != me.Pid || undash(c.boot) != me.Boot || c.start != me.Start {
			t.Errorf("%+v: the home machine reads %q as %+v (%v)", me, args, c, err)
			continue
		}
		// The home machine has no process of the pid: it keeps what it was given.
		if st, err := startToRecord(fakeProcs{bootID: "boot-home"}, c, undash(c.unit)); err != nil || st != me.Start {
			t.Errorf("%+v: the home machine records the start %d (%v)", me, st, err)
		}
	}
}

// The start time a claim records: read on the run's own machine for a run outside systemd that
// starts, never on the home machine for a claim passed on, and no claim when it cannot be read
// (a claim without it would be judged by the command line, which a later process can match).
func TestTheStartAClaimRecords(t *testing.T) {
	v := fakeProcs{bootID: "boot-now", starts: map[int]uint64{136759: 81234567, 4242: 99}}
	for _, c := range []struct {
		name  string
		flags claimFlags
		unit  string
		start uint64
		fails bool
	}{
		{"a start of the poll outside systemd", claimFlags{mode: claimYield, pid: 136759}, "", 81234567, false},
		{"a run again outside systemd", claimFlags{mode: claimRerun, pid: 136759}, "", 81234567, false},
		{"the start given", claimFlags{mode: claimYield, pid: 136759, start: 42}, "", 42, false},
		{"a run in a unit", claimFlags{mode: claimYield, pid: 136759}, "ownci-run-11011-hand-125403", 0, false},
		{"a claim passed on from the run's machine", claimFlags{mode: claimYield, pid: 4242, here: true}, "", 0, false},
		{"a release", claimFlags{mode: "release", pid: 136759}, "", 0, false},
		{"a drop", claimFlags{mode: "drop", pid: 136759}, "", 0, false},
		{"no start time of the pid", claimFlags{mode: claimYield, pid: 7}, "", 0, true},
	} {
		st, err := startToRecord(v, c.flags, c.unit)
		if (err != nil) != c.fails || st != c.start {
			t.Errorf("%s: start %d (%v), want %d (fails %v)", c.name, st, err, c.start, c.fails)
		}
	}
}

// fakeControl is a machine whose runs a test ends: a process tree per pid; a SIGTERM ends the
// process when ends holds, and is recorded.
type fakeControl struct {
	fakeProcs
	trees   map[int][]int
	ends    bool
	terms   []int
	waits   [][]int
	stopped []string
}

func (f *fakeControl) tree(pid int) []int { return append([]int{}, f.trees[pid]...) }

func (f *fakeControl) term(pid int) {
	f.terms = append(f.terms, pid)
	if f.ends {
		delete(f.starts, pid)
	}
}

func (f *fakeControl) wait(pids []int, _ time.Duration) {
	f.waits = append(f.waits, append([]int{}, pids...))
}

func (f *fakeControl) stopUnit(unit string) error {
	f.stopped = append(f.stopped, unit)
	return nil
}

// The stop of a run signals only the run's own process tree: a pid that another process got
// later, or a pid of an earlier boot, is left alone; a run that goes on ends run-workflow.sh
// first, then its whole tree; a run that does not end is an error.
func TestTheStopOfARunSignalsOnlyItsOwnProcess(t *testing.T) {
	run := holder{Run: "run-1", Machine: "m1", Pid: 10, Boot: "boot-now", Start: 81234567}
	machine := func(ends bool) *fakeControl {
		return &fakeControl{fakeProcs: fakeProcs{bootID: "boot-now", starts: map[int]uint64{10: 81234567, 11: 5, 12: 6},
			cmdlines: map[int]string{10: "/bin/sh\x00run-pr.sh\x00", 11: "bash\x00run-workflow.sh\x00", 12: "podman\x00"}},
			trees: map[int][]int{10: {10, 11, 12}}, ends: ends}
	}
	for _, c := range []struct {
		name   string
		h      func(holder) holder
		ends   bool
		terms  []int
		waits  [][]int
		failed bool
	}{
		{"another process got the pid later", func(h holder) holder { h.Start = 81239999; return h }, true, nil, nil, false},
		{"the machine rebooted", func(h holder) holder { h.Boot = "boot-before"; return h }, true, nil, nil, false},
		{"no process has the pid", func(h holder) holder { h.Pid = 7; return h }, true, nil, nil, false},
		{"the run goes on and ends", func(h holder) holder { return h }, true, []int{11, 10, 11, 12}, [][]int{{11}, {10, 11, 12}}, false},
		{"the run does not end", func(h holder) holder { return h }, false, []int{11, 10, 11, 12}, [][]int{{11}, {10, 11, 12}}, true},
	} {
		m := machine(c.ends)
		err := stopRun(m, c.h(run))
		if (err != nil) != c.failed || !slices.Equal(m.terms, c.terms) || len(m.waits) != len(c.waits) {
			t.Errorf("%s: signalled %v, waited %v (%v); want %v, %v, failed %v", c.name, m.terms, m.waits, err, c.terms, c.waits, c.failed)
			continue
		}
		for i := range c.waits {
			if !slices.Equal(m.waits[i], c.waits[i]) {
				t.Errorf("%s: waited %v, want %v", c.name, m.waits, c.waits)
			}
		}
		if c.failed && !strings.Contains(err.Error(), "did not end") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A run in a unit is stopped by its unit, no process signalled.
	m := machine(true)
	u := run
	u.Unit = "ownci-run-11011-hand-125403"
	if err := stopRun(m, u); err != nil || !slices.Equal(m.stopped, []string{u.Unit}) || len(m.terms) != 0 {
		t.Errorf("a run in a unit: stopped %v, signalled %v (%v)", m.stopped, m.terms, err)
	}
}

// A claim without a boot id is no run, also on a machine whose boot id cannot be read: an empty
// boot id equals an empty one, and a process of the pid would be taken for the run.
func TestAClaimWithoutABootIsNoRun(t *testing.T) {
	v := fakeProcs{starts: map[int]uint64{136759: 81234567}, cmdlines: map[int]string{136759: "/bin/sh\x00run-pr.sh\x00"}}
	for _, h := range []holder{
		{Run: "run-1", Pid: 136759, Start: 81234567},
		{Run: "run-1", Pid: 136759},
	} {
		if runAlive(v, h) {
			t.Errorf("%+v on a machine without a boot id: alive", h)
		}
	}
}

// A stat line without a start time, or of a process that ended (Z: not reaped yet; X: dead),
// gives no start time: an ended run-pr.sh whose parent does not reap it held its head, and its
// stop answered "did not end".
func TestAnEndedProcessOrAZeroStartHasNoStartTime(t *testing.T) {
	line := func(state, start string) string {
		return "136759 (run-pr.sh) " + state + " 1 136759 136759 0 -1 4194560 120 0 0 0 0 0 0 0 20 0 1 0 " + start + " 2793472 230 18446744073709551615"
	}
	for _, c := range []struct {
		stat  string
		start uint64
		ok    bool
	}{
		{line("S", "81234567"), 81234567, true},
		{line("R", "81234567"), 81234567, true},
		{line("D", "81234567"), 81234567, true},
		{line("T", "81234567"), 81234567, true},
		{line("Z", "81234567"), 0, false},
		{line("X", "81234567"), 0, false},
		{line("S", "0"), 0, false},
	} {
		if st, ok := startTimeOfStat(c.stat); ok != c.ok || (ok && st != c.start) {
			t.Errorf("%q: %d %v, want %d %v", c.stat, st, ok, c.start, c.ok)
		}
	}
}
