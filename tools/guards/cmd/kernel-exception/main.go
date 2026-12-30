// Command kernel-exception answers the cut of a release candidate
// (scripts/release-candidate.sh cut) when more than one kernel component moved
// since the newest candidate, against the rule of ADR-0022 that allows one:
// does one accepted decision record allow exactly this transition (ADR-0040)?
//
// The cut gives the moves on the standard input, one a line, as it prints them:
// "<component> (<from> -> <to>)". A record allows a transition with its header
// lines (docs/adr/README.md, section "Header lines of records from 0016 on"):
//
//	Allows-Kernel-Moves-After: rc/<id>                  the newest candidate before it, once
//	Allows-Kernel-Move: <component> (<from> -> <to>)    one line per component that moved
//
// The records are read at the commit that is cut (-rev), by the reader of
// decision records that cmd/first-boot-size uses (internal/decisionrecord). The
// cut is allowed only when exactly one record names the candidate -after, that
// record holds "Status: Accepted", and its moves are exactly the moves given:
// the same components, each with the same from and to versions. It is refused
// when a fifth component moved, one of the components is at another version, a
// recorded component did not move, the record names another earlier candidate,
// the record is not accepted, two records name the candidate, or a record line
// does not read. The exception holds once by construction: once a candidate is
// cut after rc/<id>, the next cut compares with that candidate.
//
// Usage, from tools/guards:
//
//	printf '%s\n' "$moved" | go run ./cmd/kernel-exception -root R -rev <commit> -after rc/<id>
//
// On stdout: the line that names the record that allows the cut, or one reason
// a line. Exit 0 allowed, 1 refused, 2 when the records or the input cannot be
// read (the error on stderr).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/decisionrecord"
)

const (
	fieldAfter = "Allows-Kernel-Moves-After"
	fieldMove  = "Allows-Kernel-Move"
)

var (
	reMove  = regexp.MustCompile(`^(\S+) \((.*) -> (.*)\)$`)
	reAfter = regexp.MustCompile(`^rc/\S+$`)
)

// move is one kernel component and its upstream versions before and after.
type move struct{ comp, from, to string }

func (m move) String() string { return fmt.Sprintf("%s (%s -> %s)", m.comp, m.from, m.to) }

// parseMove reads one line "<component> (<from> -> <to>)".
func parseMove(s string) (move, bool) {
	m := reMove.FindStringSubmatch(s)
	if m == nil {
		return move{}, false
	}
	return move{comp: m[1], from: m[2], to: m[3]}, true
}

// readMoves reads the moves the cut gives, one a line; empty lines are skipped.
func readMoves(r io.Reader) ([]move, error) {
	var out []move
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), " \t\r")
		if l == "" {
			continue
		}
		m, ok := parseMove(l)
		if !ok {
			return nil, fmt.Errorf("the move %q is not \"<component> (<from> -> <to>)\"", l)
		}
		if seen[m.comp] {
			return nil, fmt.Errorf("the component %s is given twice", m.comp)
		}
		seen[m.comp] = true
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no move on the standard input")
	}
	return out, nil
}

// judge decides whether the records allow exactly the moves since the
// candidate after. It returns the line that allows the cut, or the reasons
// that refuse it (one a line, never empty when allowed is empty).
func judge(records []decisionrecord.Record, after string, moved []move) (allowed string, reasons []string) {
	var named []decisionrecord.Record
	others := map[string][]string{} // a candidate another record names -> those records
	found := false
	for _, r := range records {
		afters, moves := r.Values(fieldAfter), r.Values(fieldMove)
		if len(afters) == 0 && len(moves) == 0 {
			continue
		}
		found = true
		if !r.Accepted() {
			reasons = append(reasons, fmt.Sprintf("%s allows kernel moves but does not hold the line 'Status: Accepted'", r.Path))
			continue
		}
		if len(afters) != 1 {
			reasons = append(reasons, fmt.Sprintf("%s must hold exactly one line '%s: rc/<id>', it holds %d", r.Path, fieldAfter, len(afters)))
			continue
		}
		if afters[0] != after {
			others[afters[0]] = append(others[afters[0]], r.Path)
			continue
		}
		named = append(named, r)
	}
	if !found {
		return "", []string{"no decision record in " + decisionrecord.Dir + " allows kernel moves"}
	}
	switch {
	case len(named) > 1:
		var paths []string
		for _, r := range named {
			paths = append(paths, r.Path)
		}
		return "", append(reasons, fmt.Sprintf("%d decision records allow the kernel moves after %s, at most one may: %s", len(named), after, strings.Join(paths, ", ")))
	case len(named) == 0:
		if len(reasons) == 0 {
			var cands []string
			for c := range others {
				cands = append(cands, c)
			}
			sort.Strings(cands)
			for _, c := range cands {
				reasons = append(reasons, fmt.Sprintf("%s allows the kernel moves after %s, not after %s", strings.Join(others[c], ", "), c, after))
			}
		}
		return "", reasons
	}
	r := named[0]
	if len(reasons) > 0 {
		// Another record that allows kernel moves does not read: the cut is not
		// judged on one record while another is broken.
		return "", reasons
	}
	recorded := map[string]move{}
	for _, v := range r.Values(fieldMove) {
		m, ok := parseMove(v)
		if !ok {
			reasons = append(reasons, fmt.Sprintf("%s: the line '%s: %s' is not '%s: <component> (<from> -> <to>)'", r.Path, fieldMove, v, fieldMove))
			continue
		}
		if _, dup := recorded[m.comp]; dup {
			reasons = append(reasons, fmt.Sprintf("%s names the kernel component %s twice", r.Path, m.comp))
			continue
		}
		recorded[m.comp] = m
	}
	given := map[string]bool{}
	for _, m := range moved {
		given[m.comp] = true
		want, ok := recorded[m.comp]
		switch {
		case !ok:
			reasons = append(reasons, fmt.Sprintf("%s moved, and %s does not allow it", m, r.Path))
		case want != m:
			reasons = append(reasons, fmt.Sprintf("%s moved, and %s allows only %s", m, r.Path, want))
		}
	}
	var missing []string
	for c, m := range recorded {
		if !given[c] {
			missing = append(missing, fmt.Sprintf("%s allows %s, which did not move: it allows exactly the transition it names", r.Path, m))
		}
	}
	sort.Strings(missing)
	reasons = append(reasons, missing...)
	if len(reasons) > 0 {
		return "", reasons
	}
	return fmt.Sprintf("allowed by ADR-%s (%s): the %d kernel moves since %s are the ones it records", r.Num, r.Path, len(moved), after), nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kernel-exception", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the repository that holds the commit")
	rev := fs.String("rev", "", "the commit that is cut: the records are read there")
	after := fs.String("after", "", "the newest earlier candidate, rc/<id>")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *rev == "" || !reAfter.MatchString(*after) {
		_, _ = fmt.Fprintln(stderr, "kernel-exception: usage: kernel-exception -root R -rev <commit> -after rc/<id> < moves")
		return 2
	}
	moved, err := readMoves(stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kernel-exception: %v\n", err)
		return 2
	}
	records, err := decisionrecord.At(*root, *rev, "")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kernel-exception: %v\n", err)
		return 2
	}
	allowed, reasons := judge(records, *after, moved)
	answer, code := allowed, 0
	if allowed == "" {
		answer, code = strings.Join(reasons, "\n"), 1
	}
	// An answer that cannot be written is no answer: the cut refuses on exit 2.
	if _, err := fmt.Fprintln(stdout, answer); err != nil {
		_, _ = fmt.Fprintf(stderr, "kernel-exception: %v\n", err)
		return 2
	}
	return code
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
