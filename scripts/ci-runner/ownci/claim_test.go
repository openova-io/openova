package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeMachines stands for the machines a claim asks: alive answers from the runs it knows to be
// alive, stop ends one (or fails, or the machine does not answer).
type fakeMachines struct {
	mu         sync.Mutex
	live       map[string]bool // run -> alive
	stopped    []string
	stopErr    error
	cannotTell bool
	// gate: the end of a run waits for its answer (nil: it ends); stopping tells that it began.
	gate     map[string]chan error
	stopping chan string
}

func (f *fakeMachines) alive(h holder) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cannotTell {
		return false, errors.New("the machine does not answer")
	}
	return f.live[h.Run], nil
}

func (f *fakeMachines) stop(h holder) error {
	f.mu.Lock()
	g := f.gate[h.Run]
	f.mu.Unlock()
	if g != nil {
		f.stopping <- h.Run
		if err := <-g; err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopErr != nil {
		return f.stopErr
	}
	f.stopped = append(f.stopped, h.Run)
	f.live[h.Run] = false
	return nil
}

func (f *fakeMachines) start(h holder) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[h.Run] = true
}

const testHead = "11011-fe62044d1e89bb69176bf1e09868f6ce1e3d1b30"

func runOn(run, machine, unit string) holder {
	return holder{Run: run, Machine: machine, Unit: unit, Pid: 4242, Boot: "b1", Since: 1}
}

// 19 December, pull request 11011, head fe62044d1e: the head was started on ci-runner-1 (the
// poll, 12:53:56 UTC) and on ci-runner-2 (unit ownci-run-11011-hand-125403, 12:54:03 UTC); each
// machine looked only at its own /var/lib/ci/<pr>/<sha>/.started, so both ran, at once, and each
// copied the other's live logs over its own. Two starts of one head, at the same moment, on two
// machines: exactly one claims the head, the other does not run.
func TestTwoStartsRacingForOneHeadRunOnce(t *testing.T) {
	for round := 0; round < 40; round++ {
		dir := t.TempDir()
		m := &fakeMachines{live: map[string]bool{}}
		got := make([]string, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, name := range []string{"ci-runner-1", "ci-runner-2"} {
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()
				me := runOn(fmt.Sprintf("run-20261219T12540%dZ-%d", i, 100+i), name, "ownci-run-11011-fe62044d1e89")
				m.start(me)
				<-start
				r, _, err := takeClaim(dir, testHead, me, claimYield, m)
				if err != nil {
					t.Errorf("round %d, %s: %v", round, name, err)
				}
				got[i] = r
			}(i, name)
		}
		close(start)
		wg.Wait()
		claimed, held := 0, 0
		for _, r := range got {
			switch r {
			case claimTaken:
				claimed++
			case claimHeld:
				held++
			}
		}
		if claimed != 1 || held != 1 {
			t.Fatalf("round %d: two starts of one head gave %q: one must run, the other must not", round, got)
		}
	}
}

// A deliberate run again of a head (a start by hand) supersedes the run that holds it: the
// earlier one is ended before the later one runs, and a start of the poll then finds the later.
func TestALaterRunAgainEndsTheEarlierRun(t *testing.T) {
	dir := t.TempDir()
	m := &fakeMachines{live: map[string]bool{}}
	poll := runOn("run-20261219T125357Z-3176779", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	hand := runOn("run-20261219T125403Z-3764390", "ci-runner-2", "ownci-run-11011-hand-125403")
	m.start(poll)
	if r, _, err := takeClaim(dir, testHead, poll, claimYield, m); err != nil || r != claimTaken {
		t.Fatalf("the first start: %q %v", r, err)
	}
	m.start(hand)
	r, prev, err := takeClaim(dir, testHead, hand, claimRerun, m)
	if err != nil || r != claimSuperseded || prev == nil || prev.Run != poll.Run {
		t.Fatalf("the run again: %q %v %v", r, prev, err)
	}
	if len(m.stopped) != 1 || m.stopped[0] != poll.Run {
		t.Fatalf("the earlier run was not ended: stopped %q", m.stopped)
	}
	// The ended run's exit releases only its own claim: the later run keeps the head.
	if err := releaseClaim(dir, testHead, poll); err != nil {
		t.Fatal(err)
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(hand) {
		t.Fatalf("the claim after the earlier run's exit: %v %v", h, ok)
	}
	// A start of the poll now does not run.
	again := runOn("run-20261219T125600Z-3199999", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	m.start(again)
	if r, prev, _ := takeClaim(dir, testHead, again, claimYield, m); r != claimHeld || prev == nil || prev.Run != hand.Run {
		t.Fatalf("a start of the poll while the run again runs: %q %v", r, prev)
	}
	// Once the run again ends, it releases the head.
	if err := releaseClaim(dir, testHead, hand); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, testHead)); !os.IsNotExist(err) {
		t.Fatalf("the claim stays after its run released it: %v", err)
	}
}

// A claim whose run is gone (its unit ended without its exit trap, or the machine rebooted) is
// taken by the next start; while its machine cannot tell, a start of the poll does not run (an
// error: the poll queues the head again) and the claim stays.
func TestAClaimOfARunThatIsGoneIsTaken(t *testing.T) {
	dir := t.TempDir()
	m := &fakeMachines{live: map[string]bool{}}
	gone := runOn("run-1", "ci-runner-2", "ownci-run-11011-fe62044d1e89")
	m.start(gone)
	if r, _, _ := takeClaim(dir, testHead, gone, claimYield, m); r != claimTaken {
		t.Fatalf("first: %q", r)
	}
	m.cannotTell = true
	next := runOn("run-2", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	if r, _, err := takeClaim(dir, testHead, next, claimYield, m); err == nil || r == claimTaken {
		t.Fatalf("a start of the poll ran while the holder's machine does not answer: %q %v", r, err)
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(gone) {
		t.Fatalf("the claim while the holder's machine does not answer: %v %v", h, ok)
	}
	m.cannotTell = false
	m.live[gone.Run] = false
	if r, prev, _ := takeClaim(dir, testHead, next, claimYield, m); r != claimTaken || prev == nil || prev.Run != gone.Run {
		t.Fatalf("a holder that is gone: %q %v", r, prev)
	}
	// The poll drops the claim of a machine it lost (the run is queued again), only that one.
	if err := dropClaim(dir, testHead, "ci-runner-2"); err != nil {
		t.Fatal(err)
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(next) {
		t.Fatalf("a drop for another machine removed the claim: %v %v", h, ok)
	}
	if err := dropClaim(dir, testHead, "ci-runner-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := readClaim(filepath.Join(dir, testHead)); ok {
		t.Fatal("the claim of the lost machine stays")
	}
}

// A run again whose earlier run cannot be ended does not run, and the earlier keeps the claim:
// never two alive.
func TestARunAgainThatCannotEndTheEarlierDoesNotRun(t *testing.T) {
	dir := t.TempDir()
	m := &fakeMachines{live: map[string]bool{}}
	first := runOn("run-1", "ci-runner-1", "ownci-run-11011-fe62044d1e89")
	m.start(first)
	_, _, _ = takeClaim(dir, testHead, first, claimYield, m)
	m.stopErr = errors.New("ssh: connect to host: timed out")
	later := runOn("run-2", "ci-runner-3", "")
	if _, _, err := takeClaim(dir, testHead, later, claimRerun, m); err == nil {
		t.Fatal("the run again was let run though the earlier one could not be ended")
	}
	if h, ok := readClaim(filepath.Join(dir, testHead)); !ok || !h.same(first) {
		t.Fatalf("the claim after the failed run again: %v %v", h, ok)
	}
}

func TestTheUnitOfARunAndTheHomeMachine(t *testing.T) {
	for in, want := range map[string]string{
		"0::/system.slice/ownci-run-11011-fe62044d1e89.service\n": "ownci-run-11011-fe62044d1e89",
		"0::/system.slice/ownci-run-11011-hand-125403.service\n":  "ownci-run-11011-hand-125403",
		"0::/user.slice/user-0.slice/session-12.scope\n":          "",
	} {
		if got := unitOfCgroup(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	name, addr := homeOf("# the machines\n\nci-runner-1 10.0.0.11\nci-runner-2 10.0.0.12\nci-runner-3 10.0.0.13 light\n")
	if name != "ci-runner-1" || addr != "10.0.0.11" {
		t.Errorf("home: %q %q", name, addr)
	}
	if name, _ := homeOf(""); name != "" {
		t.Errorf("home of no machines: %q", name)
	}
}
