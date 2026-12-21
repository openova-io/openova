package main

// push-run.txt, read in one place: the workflows push mode runs, the limit a run line states
// for its workflow, and the reasoned lines of the workflows it does not run. `ownci publishes`
// (readRunList, publish.go) and the runner (`ownci timeout`, timeout.go) both read the list
// through parseRunList, so a line one would take and the other refuse cannot reach main: the
// publishes check refuses it first.
//
//	<workflow file>                                  a run line
//	<workflow file> timeout=<whole number><s|m|h|d>  a run line that states its workflow's limit
//	# <workflow file> <why the runner does not run it>
//	# anything else                                  a comment
//
// A run line takes no other word, a workflow is listed once, and a stated limit is at most
// maxTimeout.

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxTimeout is the longest limit a run line may state. A flight is hours, not days: the
// design's flight and ready are 240 + 300 minutes (9h), and 12h leaves them room. A longer
// limit only lets a run that hangs hold the machine, and the facts of its flight store in RAM,
// for days.
const maxTimeout = 12 * time.Hour

// timeoutRE is the form of a stated limit: what timeout(1) takes, in whole units.
var timeoutRE = regexp.MustCompile(`^[1-9][0-9]*[smhd]$`)

var timeoutUnits = map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}

// runLine is one run line: its workflow, the limit it states ("" when none) and its number.
type runLine struct {
	workflow string
	timeout  string
	line     int
}

// runList is push-run.txt: the run lines in their order, and the reason of each workflow a
// reasoned line names.
type runList struct {
	runs    []runLine
	reasons map[string]string
}

// limitOK tells whether v is a limit a run line may state: the form, and at most maxTimeout.
func limitOK(v string) (form, bound bool) {
	if !timeoutRE.MatchString(v) {
		return false, false
	}
	unit := timeoutUnits[v[len(v)-1]]
	n, err := strconv.ParseInt(v[:len(v)-1], 10, 64)
	return true, err == nil && n <= int64(maxTimeout/unit)
}

// parseRunList reads push-run.txt; src names it in errors.
func parseRunList(r io.Reader, src string) (runList, error) {
	l := runList{reasons: map[string]string{}}
	first := map[string]int{}
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		f := strings.Fields(sc.Text())
		switch {
		case len(f) == 0:
			continue
		case f[0] == "#" && len(f) >= 3 && (strings.HasSuffix(f[1], ".yml") || strings.HasSuffix(f[1], ".yaml")):
			l.reasons[f[1]] = strings.Join(f[2:], " ")
			continue
		case strings.HasPrefix(f[0], "#"):
			continue
		}
		wf, limit := f[0], ""
		for _, w := range f[1:] {
			v, ok := strings.CutPrefix(w, "timeout=")
			if !ok || limit != "" {
				return runList{}, fmt.Errorf("%s line %d: %q: a run line takes the workflow and at most one timeout=<n><s|m|h|d>", src, n, sc.Text())
			}
			form, bound := limitOK(v)
			if !form {
				return runList{}, fmt.Errorf("%s line %d: timeout=%s for %s: not a whole number followed by s, m, h or d", src, n, v, wf)
			}
			if !bound {
				return runList{}, fmt.Errorf("%s line %d: timeout=%s for %s: above the tool's bound of %s (a flight is hours, not days)", src, n, v, wf, strings.TrimSuffix(maxTimeout.String(), "0m0s"))
			}
			limit = v
		}
		if at, twice := first[wf]; twice {
			return runList{}, fmt.Errorf("%s line %d: %s is listed twice (lines %d and %d): one run line a workflow", src, n, wf, at, n)
		}
		first[wf] = n
		l.runs = append(l.runs, runLine{workflow: wf, timeout: limit, line: n})
	}
	if err := sc.Err(); err != nil {
		return runList{}, fmt.Errorf("%s: %w", src, err)
	}
	return l, nil
}
