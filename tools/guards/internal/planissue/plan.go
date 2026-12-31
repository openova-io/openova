package planissue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	planFile = "docs/ledger/plan.yaml"
	rowsDir  = "docs/ledger/plan/issues"
	// firstNumber is where the search for a free number begins. The numbers below it
	// were laid out by hand when the plan was written, with gaps that mean something.
	firstNumber = 600
	lastNumber  = 999
)

var (
	planRow  = regexp.MustCompile(`^- id: ([A-Z]{3}-(?:[0-9]{3}|S[0-9]))$`)
	planLane = regexp.MustCompile(`^  lane: ([A-Z]+)$`)
	numbered = regexp.MustCompile(`\b[A-Z]{3}-[0-9]{3}\b`)
	madeRow  = regexp.MustCompile(`:` + regexp.QuoteMeta(rowsDir) + `/([A-Z]{3}-[0-9]{3})\.yaml:(issue|dropped): (\S+)$`)
)

// plan is what the program knows of the plan at one commit of main.
type plan struct {
	dropped map[string]bool           // every task of the plan, and whether it is dropped
	lanes   map[string]map[string]int // area -> lane -> tasks
	taken   map[string]bool           // identifiers that are never given (again)
	rows    map[int]string            // issue -> the task that was made from it
}

// readPlan reads the plan file, the lines "issue" and "dropped" of the rows made from
// issues as git grep prints them, and the messages of the commits on main. An identifier
// counts as taken when any of them names it: a repair may be on main before its row is,
// and a number stays given when its row is gone.
func readPlan(file, rows, log string) (*plan, error) {
	_, packages, found := strings.Cut(file, "\npackages:\n")
	if !found {
		return nil, errors.New(planFile + " has no list of packages")
	}
	p := &plan{dropped: map[string]bool{}, lanes: map[string]map[string]int{}, taken: map[string]bool{}, rows: map[int]string{}}
	id := ""
	for _, line := range strings.Split(packages, "\n") {
		if m := planRow.FindStringSubmatch(line); m != nil {
			id = m[1]
			p.dropped[id] = false
		} else if m := planLane.FindStringSubmatch(line); m != nil && id != "" {
			if p.lanes[id[:3]] == nil {
				p.lanes[id[:3]] = map[string]int{}
			}
			p.lanes[id[:3]][m[1]]++
		} else if line == "  dropped: true" {
			p.dropped[id] = true
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(rows), "\n") {
		if line == "" {
			continue
		}
		m := madeRow.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("a row under %s cannot be read: %q", rowsDir, line)
		}
		p.taken[m[1]] = true
		if m[2] == "dropped" {
			p.dropped[m[1]] = m[3] == "true"
			continue
		}
		issue, err := strconv.Atoi(m[3])
		if err != nil {
			return nil, fmt.Errorf("%s/%s.yaml: issue %q is not a number", rowsDir, m[1], m[3])
		}
		p.rows[issue] = m[1]
	}
	for _, text := range []string{file, log} {
		for _, id := range numbered.FindAllString(text, -1) {
			p.taken[id] = true
		}
	}
	return p, nil
}

// lane is the lane most tasks of the area are in.
func (p *plan) lane(area string) string {
	best := ""
	for lane, n := range p.lanes[area] {
		if most := p.lanes[area][best]; n > most || n == most && lane < best {
			best = lane
		}
	}
	return best
}

// add gives the task its identifier and returns the row, or says what is wrong.
func (p *plan) add(t task) (id, row string, faults []string) {
	if p.lanes[t.area] == nil {
		return "", "", []string{fmt.Sprintf("`%s` is not an area of the plan.", t.area)}
	}
	for _, w := range t.waitsFor {
		if gone, known := p.dropped[w]; !known {
			faults = append(faults, fmt.Sprintf("The task waits for `%s`, which is not in the plan.", w))
		} else if gone {
			faults = append(faults, fmt.Sprintf("The task waits for `%s`, which is dropped and will never be merged.", w))
		}
	}
	if faults != nil {
		return "", "", faults
	}
	for n := firstNumber; n <= lastNumber; n++ {
		if id = fmt.Sprintf("%s-%03d", t.area, n); !p.taken[id] {
			p.taken[id], p.dropped[id], p.rows[t.issue] = true, false, id
			return id, t.row(id, p.lane(t.area)), nil
		}
	}
	return "", "", []string{fmt.Sprintf("The area `%s` has no free number left.", t.area)}
}

// forget takes back what add did for a task whose row is refused.
func (p *plan) forget(id string, issue int) {
	delete(p.taken, id)
	delete(p.dropped, id)
	delete(p.rows, issue)
}

// row is the text of the file: the number of the issue and the fields of a package of
// docs/ledger/plan.yaml, as a task without a ticket has them.
func (t task) row(id, lane string) string {
	return fmt.Sprintf(`# Made from issue #%d by tools/guards/cmd/plan-issue. Nobody adds such a file by hand (docs/PROTOCOL.md 11.4).
issue: %d
id: %s
title: %s
area: %s
epic: null
type: fix
wave: W4
size: %s
lane: %s
depends_on: [%s]
after: []
touches: []
resources: []
flips: []
implements: []
proven_by: null
precondition: null
acceptance: []
rollback: revert
adr: null
due: null
budget: null
repeatable: false
ticket_rev: 0
dropped: false
delivers: %s
`, t.issue, t.issue, id, quote(t.title), t.area, t.size, lane, strings.Join(t.waitsFor, ", "), quote(t.delivers))
}

// quote writes a text as a JSON string, which is a YAML string too: nothing in it can end
// the value or begin a new one.
func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes, and a buffer always takes it
	return strings.TrimSpace(b.String())
}
