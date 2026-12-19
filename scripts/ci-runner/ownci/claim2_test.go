package main

import (
	"errors"
	"os"
	"os/exec"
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

// A run outside systemd is known by its pid during one boot: after a reboot the same pid is
// another process.
func TestAPidOfAnotherBootIsNoRun(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30; true", "run-pr.sh")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	h := holder{Run: "run-1", Machine: machineName(), Pid: cmd.Process.Pid, Boot: bootID()}
	if !runAlive(h) {
		t.Fatalf("a run-pr.sh of this boot (pid %d) is not seen alive", h.Pid)
	}
	h.Boot = "00000000-0000-0000-0000-000000000000"
	if runAlive(h) {
		t.Fatal("a pid recorded in another boot is taken for the run")
	}
}
