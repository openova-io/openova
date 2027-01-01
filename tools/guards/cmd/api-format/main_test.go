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
	base := map[string]string{"clean.go": good, "other/x.go": bad}
	for _, c := range []struct {
		name   string
		base   map[string]string
		change map[string]string
		want   int
		says   string
	}{
		{name: "a module in the form is green", base: base, want: 0, says: "1 Go files of " + module + ", 0 refused"},
		{name: "a file the change does not touch is refused", base: map[string]string{"old.go": bad, "clean.go": good}, change: map[string]string{"clean.go": good + "\nvar y = 2\n"}, want: 1, says: "FAIL " + module + "/old.go is not in the form"},
		{name: "a new file must be in the form", base: base, change: map[string]string{"new.go": bad}, want: 1, says: "FAIL " + module + "/new.go is not in the form"},
		{name: "a file in a folder below must be in the form", base: base, change: map[string]string{module + "/internal/a/new.go": bad}, want: 1, says: "internal/a/new.go is not in the form"},
		{name: "a test file must be in the form", base: base, change: map[string]string{"new_test.go": bad}, want: 1, says: "new_test.go is not in the form"},
		{name: "a file that does not parse is refused", base: base, change: map[string]string{"new.go": broken}, want: 1, says: "new.go does not parse"},
		{name: "every file is named, not only the first", base: map[string]string{"a.go": bad, "b.go": bad}, want: 1, says: "2 refused"},
		{name: "a file outside the module is not judged", base: base, change: map[string]string{"other/y.go": bad}, want: 0, says: "0 refused"},
		{name: "a file gofmt skips is not judged", base: base, change: map[string]string{".hidden.go": bad, "text.golden": bad}, want: 0, says: "1 Go files"},
	} {
		for _, commit := range []bool{true, false} {
			state := " (working tree)"
			if commit {
				state = " (committed)"
			}
			t.Run(c.name+state, func(t *testing.T) {
				root := repo(t, c.base)
				put(t, root, c.change)
				if commit {
					gitIn(t, root, "add", "-A")
					gitIn(t, root, "commit", "-q", "--allow-empty", "-m", "change")
				}
				code, out := judge(root)
				if code != c.want || !strings.Contains(out, c.says) {
					t.Fatalf("exit %d, want %d with %q:\n%s", code, c.want, c.says, out)
				}
			})
		}
	}
}

func TestItRefusesToJudge(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		args  []string
		says  string
	}{
		{"a module without a Go file", map[string]string{"README.md": "x"}, nil, "no Go file"},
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
	if code, out := judge(root); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}
