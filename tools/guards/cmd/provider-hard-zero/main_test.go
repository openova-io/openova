package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dirs is a list of two directories for the cases.
var dirs = []string{"core/", "platform/cilium/"}

// files has a tracked file under each directory of dirs and two outside them: one whose path
// starts with a directory's name and one that holds a directory's name in the middle of its path.
var files = []string{"core/a.go", "platform/cilium/chart/values.yaml", "corex/b.go", "lib/core/x.go"}

func TestEveryRuleCanFail(t *testing.T) {
	for _, c := range []struct {
		name     string
		baseline string
		tracked  []string
		code     int
		want     string
	}{
		{"a line outside the directories passes", "corex/b.go\t3\ninfra/x.tf\t1\nlib/core/x.go\t1\n", files, 0,
			"2 hard-zero directories (2 tracked files) hold none of the 3 baseline lines"},
		{"an empty baseline passes", "", files, 0, "hold none of the 0 baseline lines"},
		{"a line under a directory fails", "corex/b.go\t3\ncore/a.go\t2\n", files, 1,
			"scripts/provider-leak-baseline.tsv:2: core/a.go 2: a baseline line in the hard-zero directory core/"},
		{"a line deep under a directory fails", "platform/cilium/chart/values.yaml\t1\n", files, 1,
			"in the hard-zero directory platform/cilium/"},
		{"each line is named", "core/a.go\t1\ncore/c.go\t4\nplatform/cilium/x.yaml\t1\n", files, 1,
			"tsv:1: core/a.go 1: a baseline line in the hard-zero directory core/\n" +
				"tsv:2: core/c.go 4: a baseline line in the hard-zero directory core/\n" +
				"tsv:3: platform/cilium/x.yaml 1: a baseline line in the hard-zero directory platform/cilium/\n" +
				"3 finding(s) for 2 hard-zero directories"},
		{"a directory with no tracked file fails", "", []string{"core/a.go", "platform/cilium-x/v.yaml"}, 1,
			"hard-zero directory platform/cilium/: Git tracks no file under it"},
		{"a line that is not path tab count", "core/a.go 2\n", files, 2, `:1: "core/a.go 2" is not <path><TAB><count>`},
		{"a count that is not a number", "corex/b.go\tmany\n", files, 2, "is not <path><TAB><count>"},
		{"a blank line", "corex/b.go\t1\n\ninfra/x.tf\t1\n", files, 2, `:2: "" is not`},
		{"no tracked file", "", nil, 2, "Git tracks no file under the root"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lines, code := judge([]byte(c.baseline), c.tracked, dirs)
			out := strings.Join(lines, "\n")
			if code != c.code {
				t.Fatalf("exit %d, want %d; output:\n%s", code, c.code, out)
			}
			for _, w := range strings.Split(c.want, "\n") { // each line of want is held by a line of the output
				if !strings.Contains(out, w) {
					t.Fatalf("output:\n%s\nwant a line holding: %s", out, w)
				}
			}
		})
	}
}

// TestTheListedDirectories names the seven directories of the hard zero, so a change of the
// list is a change of this test too.
func TestTheListedDirectories(t *testing.T) {
	want := "products/catalyst/bootstrap/api/ products/catalyst/bootstrap/ui/ infra/providers/_shared/ " +
		"clusters/_template/bootstrap-kit/ core/ platform/cilium/ platform/crossplane-claims/"
	if got := strings.Join(hardZero, " "); got != want {
		t.Fatalf("hard-zero directories:\n%s\nwant:\n%s", got, want)
	}
}

// gitTree writes the files into a new Git tree (staged, so git ls-files lists them) and returns
// its root.
func gitTree(t *testing.T, files map[string]string) string {
	root := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	add := exec.Command("git", "add", ".")
	add.Dir = root
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	return root
}

// TestRunReadsTheTree runs the guard on Git trees of its own: the baseline and the tracked files
// it reads, and the refusals when they cannot be read.
func TestRunReadsTheTree(t *testing.T) {
	all := map[string]string{}
	for _, d := range hardZero {
		all[d+"a.go"] = "package a\n"
	}
	with := func(baseline string) map[string]string {
		m := map[string]string{baselinePath: baseline}
		for p, s := range all {
			m[p] = s
		}
		return m
	}
	for _, c := range []struct {
		name string
		root string
		code int
		want string
	}{
		{"a clean tree passes", gitTree(t, with("lib/a.go\t2\n")), 0,
			"7 hard-zero directories (7 tracked files) hold none of the 1 baseline lines"},
		{"a baseline line under core/ fails", gitTree(t, with("core/a.go\t2\n")), 1,
			"core/a.go 2: a baseline line in the hard-zero directory core/"},
		{"no baseline", gitTree(t, all), 2, "cannot read the baseline"},
		{"not a Git tree", t.TempDir(), 2, "cannot read the baseline"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lines, code := run(c.root)
			out := strings.Join(lines, "\n")
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want %d; output:\n%s\nwant a line holding: %s", code, c.code, out, c.want)
			}
		})
	}
	t.Run("a baseline outside Git", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root)) // no Git tree above the folder is found
		if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(baselinePath)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if lines, code := run(root); code != 2 || !strings.Contains(strings.Join(lines, "\n"), "cannot list the files") {
			t.Fatalf("exit %d, want 2; output:\n%s", code, strings.Join(lines, "\n"))
		}
	})
}

// TestTheTree judges the baseline and the files Git tracks in this repository.
func TestTheTree(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	if lines, code := run(root); code != 0 {
		t.Fatalf("exit %d:\n%s", code, strings.Join(lines, "\n"))
	}
}
