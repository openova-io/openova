package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// asFound writes release/pending as text built around its held lines (the fixture's d1, two).
func (f *fixture) asFound(t *testing.T, text func(good []string) string) {
	t.Helper()
	g := gitRepo{dir: f.work}
	at, pf, err := fetchPending(g, "origin")
	if err != nil || len(pf.lines) != 2 || len(pf.bad) != 0 {
		t.Fatalf("release/pending: %v, %d line(s); want the fixture's two pins", err, len(pf.lines))
	}
	if _, ok, err := writePending(g, "origin", at, text(pf.lines), "test: release/pending as found", false); err != nil || !ok {
		t.Fatalf("writePending: %v %v", ok, err)
	}
}

func runBuf(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// T2: one line that does not read as a pin, in the middle, at the end (a half-written line) or
// none in an empty file. The reader of the pull-request checks goes on with the valid lines and
// warns; the writer (an image build) appends its own line and reports; the cut refuses and names
// the exact repair, which heals it.
func TestPendingReadersWithABadLine(t *testing.T) {
	t.Parallel()
	site := appDir + "/values.yaml"
	half := "{\"path\":\"" + site
	for _, c := range []struct {
		name  string
		text  func(good []string) string
		bad   string // the repair the reports name, with the bad line's hash; empty when nothing is bad
		valid int
	}{
		{"a bad line in the middle", func(g []string) string { return g[0] + "\n{not json\n" + g[1] + "\n" }, "drop-line 2 " + lineHash("{not json"), 2},
		{"a half-written line at the end", func(g []string) string { return g[0] + "\n" + g[1] + "\n" + half }, "drop-line 3 " + lineHash(half), 2},
		{"an empty file", func([]string) string { return "" }, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			f.writer(t)
			f.asFound(t, c.text)

			code, out, errs := runBuf("pending-pins", "-repo", f.work)
			if code != 0 {
				t.Fatalf("pending-pins exit %d, want 0: another change's bad line never fails a pull request\n%s", code, errs)
			}
			if c.valid > 0 && !strings.Contains(out, site) {
				t.Errorf("pending-pins printed %q, want the valid lines' site %s", out, site)
			}
			if warned := strings.Contains(errs, "warning:") && strings.Contains(errs, c.bad); c.bad != "" && !warned || c.bad == "" && strings.Contains(errs, "warning:") {
				t.Errorf("pending-pins warning %q, want one naming %q only when a line is bad", errs, c.bad)
			}

			code, _, errs = runBuf("hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", f.work, "-message", "deploy: app", "-time", "2026-12-18T02:00:00Z", "--", site)
			if code != 0 {
				t.Fatalf("hold exit %d beside the bad line, want 0 (the writer appends its own line)\n%s", code, errs)
			}
			if c.bad != "" && !strings.Contains(errs, c.bad) {
				t.Errorf("hold did not report the bad line: %q", errs)
			}
			_, pf, err := fetchPending(gitRepo{dir: f.work}, "origin")
			if err != nil || c.bad != "" && len(pf.pins) <= c.valid || len(pf.bad) != map[bool]int{true: 1, false: 0}[c.bad != ""] {
				t.Fatalf("after hold: %v, %d pin(s), %d bad; want the new line appended and the bad one kept", err, len(pf.pins), len(pf.bad))
			}

			main := f.ref(t, "main")
			_, err = cut(f.options(t))
			var r refusal
			if c.bad == "" {
				if err != nil {
					t.Fatalf("cut over an empty release/pending: %v", err)
				}
				return
			}
			if !errors.As(err, &r) || !strings.Contains(err.Error(), "release-cut pending "+c.bad) {
				t.Fatalf("cut = %v, want a refusal naming `release-cut pending %s`", err, c.bad)
			}
			if f.ref(t, "main") != main {
				t.Errorf("a refused cut moved main")
			}
			held := len(pf.pins)
			words := strings.Fields(c.bad)
			if code, _, errs := runBuf("pending", words[0], "-repo", f.work, words[1], words[2]); code != 0 {
				t.Fatalf("pending %s exit %d: %s", c.bad, code, errs)
			}
			if _, pf, err := fetchPending(gitRepo{dir: f.work}, "origin"); err != nil || len(pf.bad) != 0 || len(pf.pins) != held {
				t.Fatalf("after the repair: %v, %d pin(s), %d bad; want %d pins and none bad", err, len(pf.pins), len(pf.bad), held)
			}
			if _, err := cut(f.options(t)); err != nil {
				t.Fatalf("the cut after the repair: %v", err)
			}
		})
	}
}

// T2, V4: drop-line removes only a line that does not read as a pin, named by its number AND the
// hash of its text as the cut's report prints them, only when the checkout's key is the release
// writer's; it says why it will not.
func TestPendingDropLineRefusals(t *testing.T) {
	t.Parallel()
	bad := lineHash("{not json")
	for _, c := range []struct {
		name   string
		writer bool
		args   []string
		code   int
		says   string
	}{
		{"a line that reads as a pin", true, nil, 1, "reads as a pin"},
		{"no line 3", true, []string{"3", bad}, 1, "there is no line 3"},
		{"no line 9", true, []string{"9", bad}, 1, "there is no line 9"},
		{"not a number", true, []string{"x", bad}, 2, "is not a line number"},
		{"the number without the hash", true, []string{"2"}, 2, "usage:"},
		{"not a hash", true, []string{"2", "{not json"}, 2, "is not the hash of a line"},
		{"the hash of another line", true, []string{"2", lineHash("{not json}")}, 1, "has the hash " + bad},
		{"the hash of the bad line on line 1", true, []string{"1", bad}, 1, "has the hash"},
		{"a checkout without the writer's key", false, []string{"2", bad}, 1, "only run by the release writer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			if c.writer {
				f.writer(t)
			}
			var good []string
			f.asFound(t, func(g []string) string { good = g; return g[0] + "\n{not json\n" })
			args := c.args
			if args == nil {
				args = []string{"1", lineHash(good[0])}
			}
			pending := f.ref(t, "release/pending")
			code, _, errs := runBuf(append([]string{"pending", "drop-line", "-repo", f.work}, args...)...)
			if code != c.code || !strings.Contains(errs, c.says) {
				t.Errorf("drop-line %v: exit %d %q, want %d naming %q", args, code, errs, c.code, c.says)
			}
			if got := f.ref(t, "release/pending"); got != pending {
				t.Errorf("a refused drop-line moved release/pending from %s to %s", pending, got)
			}
		})
	}
}

// V4: the drop that passes is the release writer's: its commit on release/pending is signed by the
// key the allowed signers of main name, and only the bad line is gone.
func TestPendingDropLineIsTheWritersSignedCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	f.asFound(t, func(g []string) string { return g[0] + "\n{not json\n" + g[1] + "\n" })
	code, out, errs := runBuf("pending", "drop-line", "-repo", f.work, "2", lineHash("{not json"))
	if code != 0 {
		t.Fatalf("drop-line exit %d: %s", code, errs)
	}
	g := gitRepo{dir: f.work}
	commit := f.ref(t, "release/pending")
	if !strings.HasPrefix(out, commit) {
		t.Errorf("drop-line printed %q, want the commit %s first", out, commit)
	}
	signers, err := readSigners(g, f.ref(t, "main"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(signers) }()
	if good, err := signedByWriter(g, commit, signers); err != nil || !good {
		t.Errorf("the drop's commit %s is not good against the allowed signers of main: %v %v", commit, good, err)
	}
	if _, pf, err := fetchPending(g, "origin"); err != nil || len(pf.lines) != 2 || len(pf.bad) != 0 {
		t.Errorf("after the drop: %v, %d line(s), %d bad; want the two pins", err, len(pf.lines), len(pf.bad))
	}
}

// T4c: a push that fails for another cause than a moved ref names the full ref and the cause,
// never "another writer moved".
func TestPushErrorNamesTheRefAndTheCause(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	origin := mustGit(t, f.work, "remote", "get-url", "origin")
	// The hook is the system's `false`: it refuses every push, and git names the refusal.
	refuse, err := exec.LookPath("false")
	if err != nil {
		t.Skip("no `false` on this machine")
	}
	if err := os.Symlink(refuse, filepath.Join(origin, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	g := gitRepo{dir: f.work}
	at, pf, err := fetchPending(g, "origin")
	if err != nil {
		t.Fatal(err)
	}
	_, ok, err := writePending(g, "origin", at, joinLines(pf.lines), "test: refused", false)
	if ok || err == nil || !strings.Contains(err.Error(), pendingRef) || !strings.Contains(err.Error(), "pre-receive hook declined") || strings.Contains(err.Error(), "another writer") {
		t.Errorf("writePending = %v, %v; want the error naming %s and the hook's refusal", ok, err, pendingRef)
	}
	if got := short(pendingRef); got != pendingRef {
		t.Errorf("short(%s) = %s, want the full ref", pendingRef, got)
	}
}
