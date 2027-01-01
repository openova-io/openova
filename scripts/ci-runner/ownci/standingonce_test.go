package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The record cannot be written, at every write of a round and for each of its three files (a folder
// lies where the file goes, which fails for root too, as a full disk does). Then room is there
// again and the poller asks as often as it likes: no step is ever started a second time.
func TestAFullDiskNeverStartsAStepAgain(t *testing.T) {
	// Write 1 is before the update, 2 and 3 before a gate run, 4 the end of the round; a red update
	// writes its stop in the place of write 2.
	for at := 1; at <= 4; at++ {
		for _, file := range []string{"standing.json.new", "STANDING.md.new", "history.log"} {
			for _, red := range []bool{false, true} {
				if red && at != 2 {
					continue
				}
				name := fmt.Sprintf("write %d, %s, red %v", at, file, red)
				l := newStandLab(t)
				l.cut(rc1, "one")
				l.begin()
				l.cut(rc2, "two")
				p := l.s.path(file)
				block := func() {
					if file == "history.log" {
						if err := os.Rename(p, p+".kept"); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Mkdir(p, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				if red {
					l.result[1] = "red"
				}
				l.during = func(n int) {
					if n == at-1 {
						block()
					}
				}
				if at == 1 {
					block()
				}
				code, err := l.s.verb("follow", "", "", "", nil)
				if err == nil || (code != standingNoGo && code != standingStopped && at != 4) {
					t.Errorf("%s: exit %d (%v), want a stop with its error", name, code, err)
				}
				if !strings.Contains(l.out.String(), "STOP: the record") || !strings.Contains(fmt.Sprint(err), "no step is started") {
					t.Errorf("%s: no line says that it stops:\n%s", name, l.out.String())
				}
				if len(l.args) != at-1 {
					t.Fatalf("%s: %d dispatches, want %d", name, len(l.args), at-1)
				}
				// Still full: whatever the poller asks starts nothing.
				for range 2 {
					_, _ = l.s.verb("due", "", "", "", nil)
					_, _ = l.s.verb("follow", "", "", "", nil)
				}
				if len(l.args) != at-1 {
					t.Fatalf("%s: %d dispatches while the disk is full, want %d", name, len(l.args), at-1)
				}
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					_, _ = l.s.verb("due", "", "", "", nil)
					_, _ = l.s.verb("follow", "", "", "", nil)
				}
				starts := map[string]int{}
				for _, a := range l.args {
					starts[a[strings.LastIndex(a, "step="):]]++
				}
				if at > 1 && len(l.args) != at-1 {
					t.Errorf("%s: with room again %v were started, want nothing more than %d", name, starts, at-1)
				}
				if starts["step=update"] > 1 || starts["step=gate"] > 2 {
					t.Errorf("%s: a step was started again: %v", name, starts)
				}
				// Stopped, but where the green end of the round itself was written and only its text was not.
				want := stStopped
				if at == 4 && file != "standing.json.new" {
					want = stFollowing
				}
				if r := l.record(); at > 1 && (r.State != want || (want == stFollowing && r.StandsOn != rc2)) {
					t.Errorf("%s: the record says %s, want %s: %+v", name, r.State, want, r)
				}
			}
		}
	}
}

// run-workflow.sh plays a workflow once more after a set-up step that failed (75), and up to three
// times after a full disk (76). Never the one that changes a running installation.
func TestTheStandingWorkflowIsPlayedOnce(t *testing.T) {
	text := slurp(t, "../run-workflow.sh")
	i := strings.Index(text, "\nrc=0\nattempt=1\n")
	if i < 0 {
		t.Fatal("run-workflow.sh has no first attempt")
	}
	for _, c := range []struct {
		event, wf string
		code      int
		plays     int
		exit      int
	}{
		{"workflow_dispatch", standingWorkflow, 0, 1, 0},
		{"workflow_dispatch", standingWorkflow, 1, 1, 1},
		{"workflow_dispatch", standingWorkflow, 75, 1, 1},
		{"workflow_dispatch", standingWorkflow, 76, 1, 1},
		{"pull_request", standingWorkflow, 75, 2, 75}, // the self-test alone runs there
		{"workflow_dispatch", "w.yaml", 75, 2, 75},
		{"workflow_dispatch", "w.yaml", 76, 4, 76},
	} {
		dir := t.TempDir()
		script := "set -eu\nhere=" + dir + " run=" + dir + " wf=\"$2\" stem=w mode=light port=1 label=l uses_kind=false leak_pairs= GO_CACHE= metrics_pid=\n" +
			"EVENT=" + c.event + " WF_NAME=w PR=0 HEAD_SHA=abcdefgh file=" + dir + "/w.yaml admitted_s=0 before=\n" +
			"docker() { :; }\nyq() { :; }\nsweep_services() { :; }\nsweep_leftovers() { :; }\nremove_containers() { :; }\ncleanup() { :; }\n" +
			"play() { echo \"$attempt\" >> \"$here/plays\"; return " + fmt.Sprint(c.code) + "; }\n" + text[i:]
		put(t, filepath.Join(dir, "free-disk.sh"), "", 0o600)
		put(t, filepath.Join(dir, "run.sh"), script, 0o600)
		cmd := exec.Command("sh", filepath.Join(dir, "run.sh"), dir, c.wf, "light", "1") //nolint:gosec // G204: the end of run-workflow.sh of this tree
		cmd.Env = append(os.Environ(), "OWNCI_DISK_REQUEUE=0")
		out, _ := cmd.CombinedOutput()
		played := slurp(t, filepath.Join(dir, "plays"))
		plays := strings.Count(played, "\n")
		// The only play counts as the last one: else a set-up step that failed is in no result.
		if last := strings.HasPrefix(played, "2\n"); last != (c.wf == standingWorkflow && c.event != "pull_request") {
			t.Errorf("%s on %s: its plays are the attempts %q", c.wf, c.event, played)
		}
		if exit := cmd.ProcessState.ExitCode(); plays != c.plays || exit != c.exit {
			t.Errorf("%s on %s, exit %d of the run: played %d times, exit %d, want %d and %d\n%s", c.wf, c.event, c.code, plays, exit, c.plays, c.exit, out)
		}
		if c.wf == standingWorkflow && c.plays == 1 && c.code > 1 && !strings.Contains(string(out), "STOP: "+standingWorkflow) {
			t.Errorf("exit %d: no line says that it stops:\n%s", c.code, out)
		}
	}
}

// Eight programs begin the same update in the same moment: one does its three steps, the others
// find the lock taken or nothing left to do. The dispatch of the lab is not safe for two at once, so
// the race detector sees a second one too.
func TestEightFollowersStartEachStepOnce(t *testing.T) {
	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	l.during = func(int) { time.Sleep(50 * time.Millisecond) }
	begin, codes, errs := make(chan struct{}), make([]int, 8), make([]error, 8)
	var wg sync.WaitGroup
	for i := range codes {
		one := *l.s
		one.out, one.now = io.Discard, time.Now
		wg.Go(func() {
			<-begin
			codes[i], errs[i] = one.verb("follow", "", "", "", nil)
		})
	}
	close(begin)
	wg.Wait()
	l.is(stFollowing, rc2, 3)
	did := 0
	for i, err := range errs {
		switch {
		case err == nil && codes[i] == standingOK:
			did++
		case !errors.Is(err, errLocked) && (err != nil || codes[i] != standingIdle):
			t.Errorf("follower %d: exit %d, %v", i, codes[i], err)
		}
	}
	if did != 1 {
		t.Errorf("%d followers did the update, want 1", did)
	}
}

// ownci standing and ownci flight expire may shred the folder in the same moment: neither fails on
// a file the other has already taken.
func TestTwoMayShredTheRunsLoginsAtOnce(t *testing.T) {
	s := &standing{memory: t.TempDir()}
	dir := filepath.Join(s.memory, standingRunLogins)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		for i := range 40 {
			put(t, filepath.Join(dir, fmt.Sprint(i)), "x", 0o600)
		}
		begin, errs := make(chan struct{}), make([]error, 4)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				<-begin
				errs[i] = s.shredRunLogins()
			})
		}
		close(begin)
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if left := filesBelow(t, dir); len(left) != 0 {
			t.Fatalf("%d logins stay", len(left))
		}
	}
}
