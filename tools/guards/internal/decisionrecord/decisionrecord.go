// Package decisionrecord reads the decision records of docs/adr at a Git
// revision and the header lines they carry (`Field: value`, matched exactly at
// the start of a line, docs/adr/README.md). It is the reader of cmd/first-boot-size
// (a raise of a first-boot ceiling names an accepted record that unfreezes it)
// and of cmd/kernel-exception (an accepted record that allows one transition of
// release candidates with more than one kernel move, ADR-0040), one reader so
// that both see the same records.
package decisionrecord

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// Dir is the folder of the decision records, relative to the repository root.
const Dir = "docs/adr"

// Record is one file docs/adr/<num>-<name>.md.
type Record struct {
	Path  string   // docs/adr/0040-name.md
	Num   string   // 0040
	Lines []string // every line, its trailing space removed
}

var recordPath = regexp.MustCompile(`^` + Dir + `/([0-9]{4})-[^/]*\.md$`)

// Holds reports whether one of lines is exactly want.
func Holds(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

// Accepted reports whether the record holds the line `Status: Accepted`.
func (r Record) Accepted() bool { return Holds(r.Lines, "Status: Accepted") }

// Values returns, in order, the value of every line that begins with
// `<field>: `, the text after that prefix.
func (r Record) Values(field string) []string {
	var out []string
	for _, l := range r.Lines {
		if v, ok := strings.CutPrefix(l, field+": "); ok {
			out = append(out, v)
		}
	}
	return out
}

// At returns the records of docs/adr at rev in the repository at root, in the
// order of `git ls-tree`: every record when num is empty, else those numbered
// num. A revision without docs/adr has no records.
func At(root, rev, num string) ([]Record, error) {
	list, err := git(root, "ls-tree", "--name-only", rev, Dir+"/")
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, p := range strings.Split(strings.TrimSpace(list), "\n") {
		m := recordPath.FindStringSubmatch(p)
		if m == nil || (num != "" && m[1] != num) {
			continue
		}
		text, err := git(root, "show", rev+":"+p)
		if err != nil {
			return nil, err
		}
		var lines []string
		for _, l := range strings.Split(text, "\n") {
			lines = append(lines, strings.TrimRight(l, " \t\r\n\v\f"))
		}
		out = append(out, Record{Path: p, Num: m[1], Lines: lines})
	}
	return out, nil
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
