package planissue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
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
	numbered = regexp.MustCompile(`\b[A-Z]{3}-[0-9]{3}\b`)
	madeLine = regexp.MustCompile(`:` + regexp.QuoteMeta(rowsDir) + `/([A-Z]{3}-[0-9]{3})\.yaml:([a-z_]+):(.*)$`)
)

// plan is what the program knows of the plan at one commit of main.
type plan struct {
	dropped map[string]bool           // every task of the plan, and whether it is dropped
	lanes   map[string]map[string]int // area -> lane -> tasks
	taken   map[string]bool           // identifiers that are never given (again)
	rows    map[int]string            // issue -> the task that was made from it
}

// ReadAt reads the plan as it is at a commit, for Rows: the plan file, and the plain lines of the
// rows made from issues as git grep prints them. git runs in any folder of the repository. These
// are the files scripts/plan.py reads as the plan.
func ReadAt(git func(args ...string) (string, error), commit string) (file, made string, err error) {
	if file, err = git("show", commit+":"+planFile); err != nil {
		return "", "", err
	}
	made, err = git("grep", "--full-name", "-E", "^[a-z_]+:", commit, "--", ":(top,glob)"+rowsDir+"/*.yaml")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // no line matches: there is no row yet
		return file, "", nil
	}
	return file, made, err
}

// Rows gives the plain "key: value" lines of every task of the plan, from both places a row can
// stand in: an entry "- id: <ID>" of the plan file with its keys two spaces in, or a file made from
// an issue. It is the one reader of rows in this module, which is standard library only. That the
// files are YAML and each row is whole is for scripts/plan.py to say.
func Rows(file, made string) (map[string]map[string]string, error) {
	rows := map[string]map[string]string{}
	var row map[string]string
	found, inside := false, false
	for _, l := range strings.Split(file, "\n") {
		l = strings.TrimRight(l, " \r")
		switch {
		case l == "" || l[0] == '#':
		case l[0] == '-' && inside:
			row = nil
			if m := planRow.FindStringSubmatch(l); m != nil {
				if rows[m[1]] != nil {
					return nil, fmt.Errorf("%s holds %s more than once", planFile, m[1])
				}
				row = map[string]string{}
				rows[m[1]] = row
				put(row, l[2:])
			}
		case l[0] != ' ':
			inside, row = l == "packages:", nil
			found = found || inside
		case row != nil && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   "):
			put(row, l[2:])
		}
	}
	if !found {
		return nil, errors.New(planFile + " has no list of packages")
	}
	files := map[string]map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(made), "\n") {
		if l == "" {
			continue
		}
		m := madeLine.FindStringSubmatch(l)
		if m == nil {
			return nil, fmt.Errorf("a row under %s cannot be read: %q", rowsDir, l)
		}
		if files[m[1]] == nil {
			files[m[1]] = map[string]string{}
		}
		put(files[m[1]], m[2]+":"+m[3])
	}
	for id, row := range files {
		switch {
		case row["id"] != id:
			return nil, fmt.Errorf("%s/%s.yaml: its id is %q", rowsDir, id, row["id"])
		case rows[id] != nil:
			return nil, fmt.Errorf("%s stands in %s and in %s", id, planFile, rowsDir)
		}
		rows[id] = row
	}
	return rows, nil
}

func put(row map[string]string, line string) {
	if k, v, ok := strings.Cut(line, ":"); ok {
		row[k] = strings.TrimSpace(v)
	}
}

// readPlan reads the rows as ReadAt gives them, and the messages of the commits on main. An
// identifier counts as taken when any of them names it: a repair may be on main before its row
// is, and a number stays given when its row is gone.
func readPlan(file, made, log string) (*plan, error) {
	rows, err := Rows(file, made)
	if err != nil {
		return nil, err
	}
	p := &plan{dropped: map[string]bool{}, lanes: map[string]map[string]int{}, taken: map[string]bool{}, rows: map[int]string{}}
	for id, row := range rows {
		p.taken[id], p.dropped[id] = true, row["dropped"] == "true"
		if lane := row["lane"]; lane != "" {
			if p.lanes[id[:3]] == nil {
				p.lanes[id[:3]] = map[string]int{}
			}
			p.lanes[id[:3]][lane]++
		}
		if from, ok := row["issue"]; ok {
			issue, err := strconv.Atoi(from)
			if err != nil {
				return nil, fmt.Errorf("%s/%s.yaml: issue %q is not a number", rowsDir, id, from)
			}
			if d := row["dropped"]; d != "true" && d != "false" {
				return nil, fmt.Errorf("%s/%s.yaml: dropped is %q, not true or false", rowsDir, id, d)
			}
			p.rows[issue] = id
		}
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
