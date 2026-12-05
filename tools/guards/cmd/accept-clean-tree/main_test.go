// Package main holds the tests of scripts/accept-clean-tree.sh, through which
// scripts/plan.py accept runs every acceptance command of a work package: each
// command runs from the same state, its own fresh git worktree of the commit
// under test, and the checkout that accept is run in is never written.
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
// accept. tmp is the TMPDIR of every run, log a file outside every checkout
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
	return b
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

// A1 writes an ignored file and an untracked file; A2 fails when either is
// there. A3 sees the commit, not the uncommitted work of the checkout. A4 reads
// origin/main and the merge base, as the commands of a pull request do.
func TestEachCommandRunsFromTheSameState(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{
			"pwd >> '" + b.log + "' && touch x.lock new.txt && test -e x.lock && test -e new.txt",
			"pwd >> '" + b.log + "' && test ! -e x.lock && test ! -e new.txt",
			"test \"$(cat a.txt)\" = a && test ! -e untracked.txt",
			"test \"$(git merge-base origin/main HEAD)\" = \"$(git rev-parse origin/main)\" && git diff --quiet origin/main HEAD",
		}}
	})
	before := b.files(t)
	out, err := b.accept("AAA-001").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "A4 passed") {
		t.Fatalf("accept: %v, want every command to pass:\n%s", err, out)
	}
	if r := b.ran(t); len(r) != 2 || r[0] == r[1] {
		t.Errorf("A1 and A2 ran in %v, want two different folders", r)
	}
	same(t, "a run that passed", b.files(t), before)
	if l := b.left(t); len(l) > 0 {
		t.Errorf("a run that passed left %v", l)
	}
}

// The check of A2 can fail: in one tree it sees what A1 wrote.
func TestTheCheckCanFailInOneTree(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{"touch x.lock new.txt && test ! -e x.lock"}, {"touch x.lock new.txt && test ! -e new.txt"}}
	})
	for _, id := range []string{"AAA-001", "AAA-002"} {
		if out, err := b.accept(id).CombinedOutput(); err == nil || !strings.Contains(string(out), "A1 failed: exit code 1") {
			t.Errorf("%s: %v, want A1 to fail with exit code 1:\n%s", id, err, out)
		}
	}
}

// A command that fails leaves the checkout byte for byte as it was, and no
// temporary checkout.
func TestAFailedCommandLeavesNothing(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{"pwd >> '" + b.log + "' && touch x.lock new.txt && exit 4", "true"}}
	})
	before := b.files(t)
	out, err := b.accept("AAA-001").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "A1 failed: exit code 4") || strings.Contains(string(out), "A2 $") {
		t.Fatalf("accept: %v, want A1 to fail with exit code 4 and A2 not to run:\n%s", err, out)
	}
	same(t, "a run that failed", b.files(t), before)
	if l := b.left(t); len(l) > 0 {
		t.Errorf("a run that failed left %v", l)
	}
}

// SIGTERM to the process group of accept, as timeout(1) and a runner that
// cancels a job send it: the command and every process it started end, the
// checkout is as it was, and no temporary checkout is left.
func TestSigtermLeavesNothing(t *testing.T) {
	b := newBox(t, func(b box) [][]string {
		return [][]string{{"pwd >> '" + b.log + "' && touch x.lock new.txt && sleep 61 & echo $$ > '" + b.pid + "' && sleep 62"}}
	})
	before := b.files(t)
	c := b.accept("AAA-001")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	var group int
	for i := 0; i < 300 && group == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		if text, err := os.ReadFile(b.pid); err == nil {
			_, _ = fmt.Sscan(string(text), &group)
		}
	}
	if group == 0 {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		_ = c.Wait()
		t.Fatal("the command did not start within 30 seconds")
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
	var alive error
	for i := 0; i < 300; i++ {
		alive = syscall.Kill(-group, 0)
		if l = b.left(t); len(l) == 0 && errors.Is(alive, syscall.ESRCH) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !errors.Is(alive, syscall.ESRCH) {
		t.Errorf("the process group %d of the command still runs after SIGTERM", group)
	}
	if len(l) > 0 {
		t.Errorf("a run stopped by SIGTERM left %v", l)
	}
	same(t, "a run stopped by SIGTERM", b.files(t), before)
}

// The script on its own: the exit status is the command's, under
// bash -euo pipefail; a usage error is 2; outside a Git checkout it is 3 and
// nothing is left.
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
	}{{"exit 4", 4}, {"false | true", 1}, {"unset x; echo \"$x\"", 1}, {"test -e a.txt && test ! -e untracked.txt", 0}} {
		if got, out := run(b.work, c.command); got != c.want {
			t.Errorf("%q: exit %d, want %d:\n%s", c.command, got, c.want, out)
		}
	}
	if got, _ := run(b.work); got != 2 {
		t.Errorf("no command: exit %d, want 2", got)
	}
	if got, out := run(b.tmp, "true"); got != 3 || !strings.Contains(out, "no worktree of HEAD could be made") {
		t.Errorf("outside a checkout: exit %d, want 3 and the reason:\n%s", got, out)
	}
	if l := b.left(t); len(l) > 0 {
		t.Errorf("the script left %v", l)
	}
}
