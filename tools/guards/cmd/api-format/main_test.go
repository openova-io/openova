package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	good   = "package p\n\nvar x = 1\n"
	bad    = "package p\n\nvar  x  =  1\n"
	broken = "package p\n\nfunc {\n"
)

func gitIn(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...) // #nosec G204 -- the test's own temporary folder
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

// put writes files; a name without a folder lies in the module.
func put(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if !strings.Contains(name, "/") {
			name = module + "/" + name
		}
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// repo builds a repository whose first commit holds files.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	gitIn(t, root, "init", "-q", "-b", "main")
	put(t, root, files)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	return root
}

func judge(root string, args ...string) (int, string) {
	var out bytes.Buffer
	code := run(append([]string{"--root", root}, args...), &out, &out)
	return code, out.String()
}

func TestCheck(t *testing.T) {
	old := map[string]string{"old.go": bad, "clean.go": good, "other/x.go": bad}
	for _, c := range []struct {
		name   string
		change map[string]string
		move   [2]string
		want   int
		says   string
	}{
		{name: "an untouched file is counted, not refused", change: map[string]string{"clean.go": good + "\nvar y = 2\n"}, want: 0, says: "0 refused; 1 of the module's 2 files"},
		{name: "a new file must be in the form", change: map[string]string{"new.go": bad}, want: 1, says: "FAIL " + module + "/new.go is changed here"},
		{name: "an edited file must be in the form", change: map[string]string{"old.go": bad + "\nvar y = 2\n"}, want: 1, says: "FAIL " + module + "/old.go is changed here"},
		{name: "a change that formats the file it touches lowers the count", change: map[string]string{"old.go": good}, want: 0, says: "1 Go file(s) of " + module + " changed, 0 refused; 0 of the module's 2 files"},
		{name: "a renamed file must be in the form", move: [2]string{"old.go", "moved.go"}, want: 1, says: "FAIL " + module + "/moved.go is changed here"},
		{name: "a changed file that does not parse is refused", change: map[string]string{"new.go": broken}, want: 1, says: "new.go does not parse"},
		{name: "a file outside the module is not judged", change: map[string]string{"other/y.go": bad}, want: 0, says: "0 Go file(s)"},
		{name: "a file gofmt skips is not judged", change: map[string]string{".hidden.go": bad, "text.golden": bad}, want: 0, says: "0 Go file(s)"},
	} {
		for _, commit := range []bool{true, false} {
			state := " (working tree)"
			if commit {
				state = " (committed)"
			}
			t.Run(c.name+state, func(t *testing.T) {
				root := repo(t, old)
				base := "HEAD"
				put(t, root, c.change)
				if c.move[0] != "" {
					gitIn(t, root, "mv", module+"/"+c.move[0], module+"/"+c.move[1])
				}
				if commit {
					gitIn(t, root, "add", "-A")
					gitIn(t, root, "commit", "-q", "-m", "change")
					base = "HEAD^1"
				}
				code, out := judge(root, "--base", base)
				if code != c.want || !strings.Contains(out, c.says) {
					t.Fatalf("exit %d, want %d with %q:\n%s", code, c.want, c.says, out)
				}
			})
		}
	}
}

// A base branch that moved on puts none of its own changes on the change's account.
func TestTheChangeStartsAtTheMergeBase(t *testing.T) {
	root := repo(t, map[string]string{"clean.go": good, "old.go": good})
	gitIn(t, root, "checkout", "-q", "-b", "change")
	put(t, root, map[string]string{"clean.go": good + "\nvar y = 2\n"})
	gitIn(t, root, "commit", "-q", "-am", "change")
	gitIn(t, root, "checkout", "-q", "main")
	put(t, root, map[string]string{"old.go": good + "\nvar z = 3\n"})
	gitIn(t, root, "commit", "-q", "-am", "main moves on")
	gitIn(t, root, "checkout", "-q", "change")
	if code, out := judge(root, "--base", "main"); code != 0 || !strings.Contains(out, "1 Go file(s)") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestItRefusesToJudge(t *testing.T) {
	full := map[string]string{"clean.go": good}
	for _, c := range []struct {
		name  string
		files map[string]string
		args  []string
		says  string
	}{
		{"without a base", full, nil, "a base commit is required"},
		{"with a base that is not a commit", full, []string{"--base", "nothing"}, "git merge-base"},
		{"a module without a Go file", map[string]string{"README.md": "x"}, []string{"--base", "HEAD"}, "no Go file"},
		{"--write on a file that does not parse", map[string]string{"a.go": bad, "b.go": broken}, []string{"--write"}, "b.go"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := repo(t, c.files)
			if code, out := judge(root, c.args...); code != 2 || !strings.Contains(out, c.says) {
				t.Fatalf("exit %d, want 2 with %q:\n%s", code, c.says, out)
			}
			if b, err := git(root, "status", "--porcelain"); err != nil || b != "" {
				t.Fatalf("the tree changed: %v\n%s", err, b)
			}
		})
	}
}

func TestWriteFormatsTheModuleAndNothingElse(t *testing.T) {
	root := repo(t, map[string]string{"old.go": bad, "clean.go": good, "other/x.go": bad})
	code, out := judge(root, "--write")
	if code != 0 || !strings.Contains(out, "1 of 2 Go files") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	b, err := os.ReadFile(filepath.Join(root, module, "old.go")) // #nosec G304 -- the test's own temporary folder
	if err != nil || string(b) != good {
		t.Fatalf("old.go: %v\n%s", err, b)
	}
	if names, err := git(root, "diff", "--name-only"); err != nil || strings.TrimSpace(names) != module+"/old.go" {
		t.Fatalf("changed: %v\n%s", err, names)
	}
	if code, out := judge(root, "--base", "HEAD"); code != 0 || !strings.Contains(out, "0 of the module's 2 files") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}
