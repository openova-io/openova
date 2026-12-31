package planissue

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/decisionnumber"
)

// partnerNames is the variable that holds the names no file of this public repository may
// say, as an extended regular expression. It is a secret of the repository, and the workflow
// .github/workflows/redact-guard.yml reads it from the same variable.
const partnerNames = "PARTNER_REDACT_REGEX"

var errNoNames = errors.New(partnerNames + " is not set: without it a row that names a partner could go to main, so no row is made")

// refuse judges the file of a row before it is committed, as a check round judges the tree:
// a commit on main cannot be taken back. It returns one fault per check and heading. A fault
// stays inside the program (see refusal); even so it names the heading and never the word.
func refuse(row string) ([]string, error) {
	var faults []string
	fault := func(line int, says string) {
		where := "The text of the issue"
		switch text := strings.Split(row, "\n")[line]; {
		case strings.HasPrefix(text, "title: "):
			where = "The text below `## Title`"
		case strings.HasPrefix(text, "delivers: "):
			where = "The text below `## Delivers`"
		}
		if f := where + " " + says; !slices.Contains(faults, f) {
			faults = append(faults, f)
		}
	}
	for _, m := range decisionnumber.Mention.FindAllStringIndex(row, -1) {
		fault(strings.Count(row[:m[0]], "\n"), "cites a decision by its number. Name the rule and the place where it is written instead.")
	}
	lines, err := partnerLines(row)
	if err != nil {
		return nil, err
	}
	for _, line := range lines {
		fault(line, "holds a name that this public repository may not say. Take the name out.")
	}
	return faults, nil
}

// partnerLines returns the lines of the text, counted from 0, that hold a name of
// partnerNames. The search is the one of redact-guard.yml, git grep with the same options,
// so both read the expression alike. What Git says about an expression it cannot read is not
// passed on, because it repeats the expression.
func partnerLines(text string) ([]int, error) {
	names := os.Getenv(partnerNames)
	if strings.TrimSpace(names) == "" {
		return nil, errNoNames
	}
	dir, err := os.MkdirTemp("", "plan-issue-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "row"), []byte(text), 0o600); err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "grep", "--no-index", "--no-color", "-h", "-ni", "-E", "-e", names, "--", "row") // #nosec G204 -- the expression is a setting of the repository, no text of an issue
	cmd.Dir = dir
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // no line matches
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the search for the names of %s failed, so no row is made: %w", partnerNames, err)
	}
	var lines []int
	for _, found := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		number, _, _ := strings.Cut(found, ":")
		n, err := strconv.Atoi(number)
		if err != nil {
			return nil, errors.New("the answer of git grep cannot be read, so no row is made")
		}
		lines = append(lines, n-1)
	}
	return lines, nil
}
