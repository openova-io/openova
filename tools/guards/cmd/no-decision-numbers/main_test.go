package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// w is the word the guard looks for, written in two parts so this file holds no mention.
const w = "rul" + "ing"

// tree writes the files and returns the root and the list of their paths.
func tree(t *testing.T, files map[string]string) (string, []string) {
	root := t.TempDir()
	var list []string
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		list = append(list, p)
	}
	sort.Strings(list)
	return root, list
}

const ticket = "docs/ledger/plan/tickets/SOV-242.md"

func TestEveryRuleCanFail(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"the number of a decision", map[string]string{"a.md": "Generated files (" + w + " 147):\n"}, 1,
			`a.md:1: "` + w + ` 147": cite the rule`},
		{"a number after #", map[string]string{"a.md": "by " + w + " #12\n"}, 1, `a.md:1: "` + w + ` #12"`},
		{"two decisions", map[string]string{"a.md": w + "s 12 and 13\n"}, 1, `a.md:1: "` + w + `s 12"`},
		{"a capital and a colon", map[string]string{"a.md": "R" + w[1:] + " 12: the parent gets\n"}, 1,
			`a.md:1: "R` + w[1:] + ` 12"`},
		{"a date", map[string]string{"a.go": "// Founder " + w + " 2026-05-15:\n"}, 1, `a.go:1: "` + w + ` 2026-05-15"`},
		{"a number on the next line, at its line", map[string]string{"a.md": "one\nby the\n" + w + "\n147 of\n"}, 1,
			`a.md:3: "` + w + ` 147"`},
		{"each mention counted", map[string]string{"a.md": w + " 1\n", "b.sh": "# " + w + " 2 and " + w + " 3\n"}, 1,
			"3 mention(s) of the number of a decision in 2 file(s) read"},
		{"the ordinary word passes", map[string]string{"a.md": "#5038's " + w + "; A29 " + w + " (2026-05-19); 2-region " +
			w + "\nover" + w + " 3\n"}, 0, "no number of a decision in 1 file(s) read"},
		{"the excluded ticket is not judged", map[string]string{ticket: w + " 163 part 6\n", "a.md": "x\n"}, 0,
			"not judged: " + ticket + ": a ticket"},
		{"another ticket is judged", map[string]string{"docs/ledger/plan/tickets/SOV-999.md": w + " 163\n"}, 1,
			`SOV-999.md:1: "` + w + ` 163"`},
		{"an excluded file with no mention is named", map[string]string{ticket: "clean\n"}, 0,
			"excluded " + ticket + " holds no mention any more"},
		{"an excluded file that is gone is named", map[string]string{"a.md": "x\n"}, 0,
			"excluded " + ticket + " is not in the tree any more"},
		{"a binary file is not read", map[string]string{"a.png": "\x00" + w + " 5", "a.md": "x\n"}, 0,
			"in 1 file(s) read"},
		{"nothing read", map[string]string{"a.png": "\x00" + w + " 5"}, 2, "no text file was read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, files := tree(t, c.files)
			lines, code := judge(root, files)
			out := strings.Join(lines, "\n")
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want %d; output:\n%s\nwant a line holding: %s", code, c.code, out, c.want)
			}
		})
	}
}

// TestTheTree judges the files Git tracks in this repository.
func TestTheTree(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	files, err := listFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if lines, code := judge(root, files); code != 0 {
		t.Fatalf("exit %d:\n%s", code, strings.Join(lines, "\n"))
	}
}
