// Package main holds the tests of scripts/accept-clean-tree.sh, through which
// scripts/plan.py accept runs every acceptance command of a work package: each
// command runs from the same state, its own fresh git worktree of the work
// under test (HEAD with the uncommitted changes of the checkout, without the
// files Git ignores), and the checkout that accept is run in is never written.
//
// There is no command in this folder: the script is the tool and these tests
// are its self-test. They are Go so that the Python does not grow
// (cmd/python-shrinks); plan.py only names the script.
//
// The case that made the rule (pull request 9733, SEC-229): A1 and A2 each
// began with `bash scripts/helm-dep.sh build <chart>`. The first found no
// Chart.lock, so helm resolved the dependencies and wrote Chart.lock and
// charts/*.tgz, both ignored by Git; the second found the lock, and a build
// from a lock needs the repositories defined: "no repository definition".
// The tests stand in for it with an ignored and an untracked file.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// box is a scratch repository with a bare origin, the plan file plan.py reads
// and a .gitignore that ignores *.lock, committed and pushed; then an
// uncommitted change and an untracked file, the work of the person who runs
// accept before the commit (docs/PROTOCOL.md 11.3 step 5), and an ignored
// file. tmp is the TMPDIR of every run, log a file outside every checkout
// where the commands write the folder they ran in.
type box struct {
	root, work, tmp, log, pid, head string
}

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// env is the environment of every run: the caller's, without the settings of
// the person who runs the tests, and with the TMPDIR of the box.
func (b box) env() []string {
	return append(os.Environ(), "TMPDIR="+b.tmp, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
}

func (b box) git(t *testing.T, args ...string) string {
	t.Helper()
	// #nosec G204 -- git is fixed; the arguments are the steps of the tests.
	c := exec.Command("git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
	c.Dir, c.Env = b.work, b.env()
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// quote is a YAML single-quoted scalar.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// plan is a plan file that scripts/plan.py reads as well formed, with one
// package per list of commands: AAA-001, AAA-002, ...
func plan(packages ...[]string) string {
	var b strings.Builder
	b.WriteString("schema: openova.io/plan/v1\nlanes: [RAILS]\nresources: []\n" +
		"limits: {executors: 1, open_prs: 1, in_progress_per_lane: 1, spikes: 1}\n" +
		"budgets: {XS: {files: 1, lines: 1}, S: {files: 1, lines: 1}, M: {files: 1, lines: 1}}\n" +
		"locks: []\nbootstrap: []\nadr_next: 1\nepics: []\npackages:\n")
	for n, commands := range packages {
		fmt.Fprintf(&b, "- id: AAA-%03d\n  title: t\n  area: a\n  epic: null\n  type: fix\n  wave: W0\n  size: XS\n  lane: RAILS\n"+
			"  depends_on: []\n  after: []\n  touches: []\n  resources: []\n  flips: []\n  implements: []\n  proven_by: null\n"+
			"  precondition: null\n  rollback: revert\n  adr: null\n  due: null\n  budget: null\n  repeatable: false\n"+
			"  ticket_rev: 0\n  dropped: false\n  delivers: d\n  acceptance:\n", n+1)
		for i, c := range commands {
			fmt.Fprintf(&b, "  - id: A%d\n    run: %s\n", i+1, quote(c))
		}
	}
	return b.String()
}

func newBox(t *testing.T, packages func(b box) [][]string) box {
	t.Helper()
	d := t.TempDir()
	b := box{root: repoRoot(t), work: filepath.Join(d, "work"), tmp: filepath.Join(d, "tmp"),
		log: filepath.Join(d, "log"), pid: filepath.Join(d, "pid")}
	for _, p := range []string{b.work, b.tmp} {
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	b.git(t, "init", "-q", "--bare", filepath.Join(d, "origin.git"))
	b.git(t, "init", "-q")
	b.git(t, "symbolic-ref", "HEAD", "refs/heads/main")
	b.git(t, "remote", "add", "origin", filepath.Join(d, "origin.git"))
	put(t, filepath.Join(b.work, ".gitignore"), "*.lock\n")
	put(t, filepath.Join(b.work, "a.txt"), "a\n")
	put(t, filepath.Join(b.work, "docs/ledger/plan.yaml"), plan(packages(b)...))
	b.git(t, "add", "--", ".gitignore", "a.txt", "docs")
	b.git(t, "commit", "-q", "-m", "base")
	b.git(t, "push", "-q", "origin", "main")
	b.git(t, "fetch", "-q", "origin")
	b.head = b.git(t, "rev-parse", "HEAD")
	put(t, filepath.Join(b.work, "a.txt"), "a\nchanged\n")
	put(t, filepath.Join(b.work, "untracked.txt"), "u\n")
	put(t, filepath.Join(b.work, "kept.lock"), "k\n")
	return b
}

// state is what accept must not write besides the files: the index and HEAD
// of the checkout.
func (b box) state(t *testing.T) string {
	t.Helper()
	return b.git(t, "ls-files", "--stage") + "\n" + b.git(t, "status", "--porcelain") + "\n" + b.git(t, "rev-parse", "HEAD")
}

// files is every file of the checkout outside .git, with its content.
func (b box) files(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(b.work, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && e.Name() == ".git" {
			return filepath.SkipDir
		}
		if !e.IsDir() {
			text, err := os.ReadFile(filepath.Clean(p))
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(b.work, p)
			got[rel] = string(text)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// left is what a run left behind: the worktrees Git lists besides the
// checkout, the folders the commands ran in that still exist, and the entries
// of TMPDIR. Empty when nothing is left.
func (b box) left(t *testing.T) []string {
	t.Helper()
	var got []string
	for n, line := range strings.Split(b.git(t, "worktree", "list", "--porcelain"), "\n\n") {
		if n > 0 && line != "" { // the first entry is the checkout itself
			got = append(got, "git lists "+strings.Split(line, "\n")[0])
		}
	}
	text, err := os.ReadFile(b.log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(text)) {
		if _, err := os.Stat(p); err == nil {
			got = append(got, "still there: "+p)
		}
	}
	entries, err := os.ReadDir(b.tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		got = append(got, "in TMPDIR: "+e.Name())
	}
	return got
}

// ran is the folders the commands ran in, in order.
func (b box) ran(t *testing.T) []string {
	t.Helper()
	text, err := os.ReadFile(b.log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(text))
}

// accept runs python3 scripts/plan.py accept --id ID of this repository in
// the checkout of the box.
func (b box) accept(id string) *exec.Cmd {
	// #nosec G204 -- the interpreter and the tool are fixed; only the package id varies.
	c := exec.Command("python3", filepath.Join(b.root, "scripts/plan.py"), "accept", "--id", id)
	c.Dir, c.Env = b.work, b.env()
	return c
}

func same(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		keys := func(m map[string]string) []string {
			var k []string
			for x := range m {
				k = append(k, x)
			}
			sort.Strings(k)
			return k
		}
		t.Errorf("%s: the checkout changed: files %v, want %v", what, keys(got), keys(want))
	}
}

// writes and unseen are A1 and A2 of TestEachCommandRunsFromTheSameState: A1
// writes an ignored file and an untracked file; A2 fails when either is there.
func writes(b box) string {
	return "pwd >> '" + b.log + "' && touch x.lock new.txt && test -e x.lock && test -e new.txt"
}

func unseen(b box) string {
	return "pwd >> '" + b.log + "' && test ! -e x.lock && test ! -e new.txt"
}

// A2 does not see what A1 wrote. A3 sees the work of the checkout, its
// uncommitted change and its untracked file, and not its ignored file. A4
// reads origin/main and the merge base, as the commands of a pull request do:
// a diff against the merge base sees the work, which is not committed yet.
func TestEachCommandRunsFromTheSameState(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{
			writes(b),
			unseen(b),
			"grep -qx changed a.txt && test \"$(cat untracked.txt)\" = u && test ! -e kept.lock",
			"base=\"$(git merge-base origin/main HEAD)\" && test \"$base\" = \"$(git rev-parse origin/main)\" && " +
				"git diff --quiet \"$base\" -- .gitignore docs && ! git diff --quiet \"$base\" -- a.txt && ! git diff --quiet \"$base\" -- untracked.txt",
		}}
	})
	before, state := b.files(t), b.state(t)
	out, err := b.accept("AAA-001").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "A4 passed") {
		t.Fatalf("accept: %v, want every command to pass:\n%s", err, out)
	}
	// One path for the commands of one run, a fresh worktree at it each time:
	// A2 passed, so it did not see what A1 wrote there.
	if r := b.ran(t); len(r) != 2 || r[0] != r[1] || !strings.HasPrefix(r[0], b.tmp+string(filepath.Separator)) {
		t.Errorf("A1 and A2 ran in %v, want one folder under %s", r, b.tmp)
	}
	same(t, "a run that passed", b.files(t), before)
	if s := b.state(t); s != state {
		t.Errorf("a run that passed changed the index or HEAD of the checkout:\n%s\nwant\n%s", s, state)
	}
	if l := b.left(t); len(l) > 0 {
		t.Errorf("a run that passed left %v", l)
	}
}

// The check of A2 can fail: run as plan.py ran them before, one after
// another in the one tree of the checkout, A2 sees what A1 wrote. Through
// accept both pass (TestEachCommandRunsFromTheSameState).
func TestTheCheckCanFailInOneTree(t *testing.T) {
	b := newBox(t, func(box) [][]string { return [][]string{{"true"}} })
	for n, c := range []struct {
		command string
		pass    bool
	}{{writes(b), true}, {unseen(b), false}} {
		// #nosec G204 -- bash is fixed; the commands are A1 and A2 above.
		run := exec.Command("bash", "-euo", "pipefail", "-c", c.command)
		run.Dir, run.Env = b.work, b.env()
		if out, err := run.CombinedOutput(); (err == nil) != c.pass {
			t.Errorf("A%d in one tree: %v, want passed=%v:\n%s", n+1, err, c.pass, out)
		}
	}
}

// A command that fails leaves the checkout byte for byte as it was, and no
// temporary checkout.
func TestAFailedCommandLeavesNothing(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{"pwd >> '" + b.log + "' && touch x.lock new.txt && exit 4", "true"}}
	})
	before, state := b.files(t), b.state(t)
	out, err := b.accept("AAA-001").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "A1 failed: exit code 4") || strings.Contains(string(out), "A2 $") {
		t.Fatalf("accept: %v, want A1 to fail with exit code 4 and A2 not to run:\n%s", err, out)
	}
	same(t, "a run that failed", b.files(t), before)
	if s := b.state(t); s != state {
		t.Errorf("a run that failed changed the index or HEAD of the checkout:\n%s\nwant\n%s", s, state)
	}
	if l := b.left(t); len(l) > 0 {
		t.Errorf("a run that failed left %v", l)
	}
}

// running reports whether the process pid still runs the program whose
// arguments, each ended by a NUL as /proc/<pid>/cmdline has them, are want. A
// pid that is gone, a zombie (its cmdline is empty) or a pid the system gave to
// another program since is not running.
func running(t *testing.T, pid int, want string) bool {
	t.Helper()
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	} else if err != nil && !errors.Is(err, syscall.EPERM) {
		t.Fatalf("signal 0 to %d: %v", pid, err)
	}
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if errors.Is(err, os.ErrNotExist) {
		return false
	} else if err != nil {
		t.Fatal(err)
	}
	return string(text) == want
}

// background is the pid the command wrote: that of the process it started in
// the background ($!), not of its shell.
func (b box) background(t *testing.T) int {
	t.Helper()
	text, err := os.ReadFile(b.pid)
	if err != nil {
		return 0
	}
	var pid int
	if _, err := fmt.Sscan(string(text), &pid); err != nil || pid <= 1 {
		return 0
	}
	return pid
}

// SIGTERM to the process group of accept, as timeout(1) and a runner that
// cancels a job send it: the command and every process it started end, the
// checkout is as it was, and no temporary checkout is left.
func TestSigtermLeavesNothing(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		// The files are written before the pid, so the stop comes after them.
		return [][]string{{"pwd >> '" + b.log + "' && touch x.lock new.txt && { sleep 61 & } && echo $! > '" + b.pid + "' && sleep 62"}}
	})
	before := b.files(t)
	c := b.accept("AAA-001")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	// The probe is first seen to find the sleep running, so its later answer
	// "ended" is evidence and not the answer of a probe that cannot see it.
	pid := 0
	for i := 0; i < 300 && (pid == 0 || !running(t, pid, "sleep\x0061\x00")); i++ {
		time.Sleep(100 * time.Millisecond)
		pid = b.background(t)
	}
	if pid == 0 || !running(t, pid, "sleep\x0061\x00") {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		_ = c.Wait()
		t.Fatal("the command did not start its background sleep within 30 seconds")
	}
	if err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); err == nil {
		t.Errorf("accept ended with exit code 0 after SIGTERM")
	}
	// The script ends the command's process group and removes its worktree
	// after plan.py has gone: wait for that, at most 30 seconds.
	var l []string
	for i := 0; i < 300; i++ {
		if l = b.left(t); len(l) == 0 && !running(t, pid, "sleep\x0061\x00") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if running(t, pid, "sleep\x0061\x00") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("the sleep %d the command started in the background still runs after SIGTERM", pid)
	}
	if len(l) > 0 {
		t.Errorf("a run stopped by SIGTERM left %v", l)
	}
	same(t, "a run stopped by SIGTERM", b.files(t), before)
}

// A process the command leaves running ends with the command, when the
// command passed as when it failed, so it never writes into a removed tree.
func TestABackgroundProcessEndsWithTheCommand(t *testing.T) {
	for _, end := range []string{"true", "exit 5"} {
		b := newBox(t, func(b box) [][]string {
			return [][]string{{"pwd >> '" + b.log + "' && { sleep 63 > /dev/null 2>&1 & } && echo $! > '" + b.pid + "' && " + end}}
		})
		if out, err := b.accept("AAA-001").CombinedOutput(); (err == nil) != (end == "true") {
			t.Fatalf("%s: accept: %v:\n%s", end, err, out)
		}
		pid := b.background(t)
		if pid == 0 {
			t.Fatalf("%s: the command wrote no pid of its background sleep", end)
		}
		alive := true
		for i := 0; i < 100 && alive; i++ {
			if alive = running(t, pid, "sleep\x0063\x00"); alive {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if alive {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("%s: the sleep %d the command left running still runs 10 seconds after accept ended", end, pid)
		}
		if l := b.left(t); len(l) > 0 {
			t.Errorf("%s: the run left %v", end, l)
		}
	}
}

// When git cannot remove the worktree of a run (here the command removed its
// .git file, so git no longer takes the folder for a worktree), the script
// removes the folder and its own entry of the checkout's worktrees, and no
// other: the stale entry of another worktree, whose folder is gone, is still
// there after the run.
func TestTheFallBackRemovesOnlyItsOwnEntry(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{"pwd >> '" + b.log + "' && rm .git"}}
	})
	for _, name := range []string{"stale", "control"} {
		b.git(t, "worktree", "add", "-q", "--detach", filepath.Join(b.tmp, "..", name), "HEAD")
	}
	if err := os.RemoveAll(filepath.Join(b.tmp, "..", "stale")); err != nil {
		t.Fatal(err)
	}
	// The control: git refuses to remove a worktree without its .git file, so
	// the run takes the fall-back path.
	control := filepath.Join(b.tmp, "..", "control")
	if err := os.Remove(filepath.Join(control, ".git")); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- git is fixed; the path is the control above.
	refuse := exec.Command("git", "worktree", "remove", "--force", "--force", control)
	refuse.Dir, refuse.Env = b.work, b.env()
	if out, err := refuse.CombinedOutput(); err == nil {
		t.Fatalf("git removed a worktree without its .git file, so this test would not reach the fall-back path:\n%s", out)
	}
	if err := os.RemoveAll(control); err != nil {
		t.Fatal(err)
	}
	b.git(t, "worktree", "remove", "--force", "--force", control)
	listed := b.git(t, "worktree", "list", "--porcelain")
	if !strings.Contains(listed, "/stale\n") {
		t.Fatalf("no stale entry to keep:\n%s", listed)
	}
	if out, err := b.accept("AAA-001").CombinedOutput(); err != nil || !strings.Contains(string(out), "A1 passed") {
		t.Fatalf("accept: %v, want A1 to pass:\n%s", err, out)
	}
	if got := b.git(t, "worktree", "list", "--porcelain"); got != listed {
		t.Errorf("the worktrees of the checkout after the run:\n%s\nwant as before it, the stale entry kept:\n%s", got, listed)
	}
	b.git(t, "worktree", "prune")
	if l := b.left(t); len(l) > 0 {
		t.Errorf("the run left %v", l)
	}
}

// A command that reads its standard input gets end of file at once, though the
// standard input of accept stays open and holds a line (as a terminal would):
// an acceptance command never waits for a person, and the run ends.
func TestAReadOfStandardInputGetsEndOfFile(t *testing.T) {
	b := newBox(t, func(box) [][]string {
		return [][]string{{"if read -r x; then echo \"read [$x]\"; exit 7; fi && echo end-of-file"}}
	})
	in, feed, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = feed.Close() }()
	if _, err := feed.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	c := b.accept("AAA-001")
	var out strings.Builder
	c.Stdin, c.Stdout, c.Stderr = in, &out, &out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	stop := time.AfterFunc(60*time.Second, func() { _ = feed.Close(); _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
	err = c.Wait()
	if !stop.Stop() {
		t.Fatalf("the run still waited 60 seconds after it started:\n%s", out.String())
	}
	if err != nil || !strings.Contains(out.String(), "end-of-file") || !strings.Contains(out.String(), "A1 passed") {
		t.Errorf("accept: %v, want the read to get end of file and A1 to pass:\n%s", err, out.String())
	}
}

// The script on its own: the exit status is the command's, under
// bash -euo pipefail; the work of the checkout is a commit on HEAD, and a
// clean checkout runs HEAD itself; a usage error is 2; outside a Git checkout
// it is 3 and nothing is left.
func TestTheScript(t *testing.T) {
	b := newBox(t, func(box) [][]string { return [][]string{{"true"}} })
	script := filepath.Join(b.root, "scripts/accept-clean-tree.sh")
	run := func(dir string, args ...string) (int, string) {
		// #nosec G204 -- bash and the script are fixed; the arguments are the cases below.
		c := exec.Command("bash", append([]string{script}, args...)...)
		c.Dir, c.Env = dir, b.env()
		out, err := c.CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), string(out)
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0, string(out)
	}
	for _, c := range []struct {
		command string
		want    int
	}{{"exit 4", 4}, {"false | true", 1}, {"unset x; echo \"$x\"", 1},
		{"test \"$(git rev-parse HEAD^)\" = " + b.head + " && grep -qx changed a.txt && test -e untracked.txt && test ! -e kept.lock", 0}} {
		if got, out := run(b.work, c.command); got != c.want {
			t.Errorf("%q: exit %d, want %d:\n%s", c.command, got, c.want, out)
		}
	}
	b.git(t, "checkout", "--", "a.txt")
	if err := os.Remove(filepath.Join(b.work, "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	if got, out := run(b.work, "test \"$(git rev-parse HEAD)\" = "+b.head+" && test \"$(cat a.txt)\" = a"); got != 0 {
		t.Errorf("a clean checkout (an ignored file only): exit %d, want HEAD itself to run:\n%s", got, out)
	}
	if got, _ := run(b.work); got != 2 {
		t.Errorf("no command: exit %d, want 2", got)
	}
	if got, out := run(b.tmp, "true"); got != 3 || !strings.Contains(out, "no worktree of HEAD and the work of the checkout could be made") {
		t.Errorf("outside a checkout: exit %d, want 3 and the reason:\n%s", got, out)
	}
	// A folder at the path of the run that the run did not make (here the
	// test's, as another run under the same parent or another user would have
	// one) is neither used nor emptied: the command runs in a fresh folder.
	taken := filepath.Join(b.tmp, fmt.Sprintf("plan-accept-%d", os.Getpid()))
	put(t, filepath.Join(taken, "theirs"), "t\n")
	if got, out := run(b.work, "pwd >> '"+b.log+"'"); got != 0 {
		t.Errorf("the path of the run taken: exit %d, want 0:\n%s", got, out)
	}
	if r := b.ran(t); len(r) != 1 || strings.HasPrefix(r[0], taken+string(filepath.Separator)) || !strings.HasPrefix(r[0], b.tmp) {
		t.Errorf("the command ran in %v, want one folder under %s and outside %s", r, b.tmp, taken)
	}
	if text, err := os.ReadFile(filepath.Join(taken, "theirs")); err != nil || string(text) != "t\n" {
		t.Errorf("the folder the run did not make changed: %q, %v", text, err)
	}
	if err := os.RemoveAll(taken); err != nil {
		t.Fatal(err)
	}
	if l := b.left(t); len(l) > 0 {
		t.Errorf("the script left %v", l)
	}
}
