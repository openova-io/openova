// Command zero-change-judge reads the transcript of the gate check CLD-G12, which
// scripts/check-zero-change-plan.sh writes, and writes the result file of the check.
//
//	zero-change-judge <transcript> <result file>
//
// The transcript holds the lines "CLD-G12 begin|end|line|abort|group ..."; every other line is
// what a command printed. Exit 0 says that a result was written, PASS or FAIL: the caller reads
// the status in the file. Exit 1 says that no result could be written, 2 is a usage error.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	check       = "CLD-G12"
	pass        = "PASS"
	fail        = "FAIL"
	stampLayout = "2006-01-02T15:04:05Z"
	maxError    = 4000 // characters of an error that the record keeps
	lastLines   = 5    // lines of an unfinished step that its error quotes
	// nothing is the Plan line of a plan that makes, changes and ends no object: every other
	// count, and a count of another kind (to import, to forget), makes another line.
	nothing = "Plan: 0 to add, 0 to change, 0 to destroy."
)

var (
	groupLine = regexp.MustCompile(`^CLD-G12 group (r[0-9]+) ([a-z0-9-]+)$`)
	markLine  = regexp.MustCompile(`^CLD-G12 (begin|end|line|abort|group) ?(.*)$`)
	// actionLine is what OpenTofu says of an object it makes, changes, ends or reads; an object
	// that moved and changes too has such a line, and none that says it moved.
	actionLine = regexp.MustCompile(` (will|must) be `)
	stampForm  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
)

// step is one step of the result, in the form acceptance-gate.py merge-check reads.
type step struct {
	Journey    string         `json:"journey"`
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	StartedAt  string         `json:"started_at"`
	FinishedAt string         `json:"finished_at"`
	DurationMS int64          `json:"duration_ms"`
	Error      string         `json:"error,omitempty"`
	Evidence   map[string]any `json:"evidence,omitempty"`
}

type result struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Steps  []step `json:"steps"`
}

// spec is a step the check must hold: what it does, its name, and the provider of its group when
// the transcript states the group.
type spec struct{ id, verb, name, provider string }

// firstGroup returns the steps of the first provider group. A copy and a regenerate serve every
// group; another group adds its own init and plan.
func firstGroup() []spec {
	return []spec{
		{"copy", "copy", "copy the working directory and stage the module of the commit under test", ""},
		{"regenerate", "regenerate", "regenerate the variables file from the deployment record", ""},
		{"init", "init", "tofu init in the copy", ""},
		{"plan", "plan", "tofu plan -detailed-exitcode shows no change", ""},
	}
}

type ending struct {
	code int
	at   string
}

// transcript is what the lines of the check say.
type transcript struct {
	groups        [][]spec
	began         map[string]string
	ended         map[string]ending
	said          map[string][]string
	aborts, other []string
}

func read(text string) transcript {
	lines := strings.FieldsFunc(strings.ToValidUTF8(text, "\uFFFD"), func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	tr := transcript{
		groups: [][]spec{firstGroup()},
		began:  map[string]string{}, ended: map[string]ending{}, said: map[string][]string{},
	}
	known := map[string]bool{}
	for _, s := range tr.groups[0] {
		known[s.id] = true
	}
	for _, line := range lines {
		m := groupLine.FindStringSubmatch(line)
		if m == nil || known["plan-"+m[1]] {
			continue
		}
		var group []spec
		for _, s := range firstGroup()[2:] {
			s.id += "-" + m[1]
			s.name += fmt.Sprintf(", provider group %s (%s)", m[1], m[2])
			s.provider = m[2]
			known[s.id] = true
			group = append(group, s)
		}
		tr.groups = append(tr.groups, group)
	}
	for _, line := range lines {
		m := markLine.FindStringSubmatch(line)
		if m == nil {
			if line = strings.TrimSpace(line); line != "" {
				tr.other = append(tr.other, line)
			}
			continue
		}
		if m[1] == "abort" {
			tr.aborts = append(tr.aborts, m[2])
			continue
		}
		id, rest, _ := strings.Cut(m[2], " ")
		if !known[id] {
			continue
		}
		switch m[1] {
		case "begin":
			if rest != "" && !strings.Contains(rest, " ") {
				tr.began[id] = rest
			}
		case "end":
			f := strings.Split(rest, " ")
			if len(f) != 2 {
				continue
			}
			if code, err := strconv.ParseUint(f[0], 10, 31); err == nil {
				tr.ended[id] = ending{int(code), f[1]}
			}
		case "line":
			tr.said[id] = append(tr.said[id], rest)
		}
	}
	return tr
}

func stampOr(v, now string) string {
	if stampForm.MatchString(v) {
		return v
	}
	return now
}

func newStep(s spec, status, start, finish, now, why string, evidence map[string]any) step {
	start, finish = stampOr(start, now), stampOr(finish, now)
	var ms int64
	a, errA := time.Parse(stampLayout, start)
	b, errB := time.Parse(stampLayout, finish)
	if errA == nil && errB == nil {
		ms = max(0, b.Sub(a).Milliseconds())
	}
	if r := []rune(why); len(r) > maxError {
		why = string(r[:maxError])
	}
	return step{Journey: check, ID: s.id, Name: s.name, Status: status, StartedAt: start,
		FinishedAt: finish, DurationMS: ms, Error: why, Evidence: evidence}
}

func judge(tr transcript, now string) result {
	res := result{ID: check, Status: fail, Steps: []step{}}
	if len(tr.began) == 0 {
		why := strings.Join(append(append([]string{}, tr.aborts...), last(tr.other)...), "; ")
		if why == "" {
			why = "the transcript holds no step"
		}
		reach := spec{id: "reach", name: "reach the engine Pod of the parent"}
		res.Steps = append(res.Steps, newStep(reach, fail, now, now, now, "no step of the check ran: "+why, nil))
		return res
	}
	passed := true
	for i, group := range tr.groups {
		for _, s := range group {
			st := tr.judgeStep(s, now)
			res.Steps = append(res.Steps, st)
			if st.Status == pass {
				continue
			}
			passed = false
			if i == 0 && (s.verb == "copy" || s.verb == "regenerate") {
				return res // nothing of any group can follow
			}
			break // a failed step ends its group
		}
	}
	if passed {
		res.Status = pass
	}
	return res
}

func (tr transcript) judgeStep(s spec, now string) step {
	start, ok := tr.began[s.id]
	if !ok {
		return newStep(s, fail, now, now, now, "the step did not start", nil)
	}
	lines := tr.said[s.id]
	end, ok := tr.ended[s.id]
	if !ok {
		why := "the step did not finish"
		if len(lines) > 0 {
			why += ": " + strings.Join(last(lines), "; ")
		}
		return newStep(s, fail, start, now, now, why, nil)
	}
	if s.verb == "plan" {
		status, why, evidence := judgePlan(s, end.code, lines)
		return newStep(s, status, start, end.at, now, why, evidence)
	}
	if end.code != 0 {
		why := fmt.Sprintf("exit code %d: %s", end.code, joined(lines, "nothing was printed"))
		return newStep(s, fail, start, end.at, now, why, nil)
	}
	var evidence map[string]any
	if s.verb == "regenerate" && len(lines) > 0 {
		evidence = map[string]any{"keys": lines}
	}
	return newStep(s, pass, start, end.at, now, "", evidence)
}

// judgePlan reads a finished plan. Exit code 0 alone is no pass: the line "No changes." is asked
// for too. Exit code 2 is a plan with changes, and every planned action is evidence. OpenTofu
// also answers 2 when all that it plans is to record objects under another address (a moved
// block): that is no change, and the addresses are evidence of the pass. One other line beside
// them, another count or a changed output is a change.
func judgePlan(s spec, code int, lines []string) (status, why string, evidence map[string]any) {
	actions, moved, summary, errs, none, outputs := []string{}, []string{}, "no Plan line was printed", []string{}, false, false
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "  # ") && strings.Contains(l, " has moved to ") && !actionLine.MatchString(l):
			moved = append(moved, strings.TrimSpace(l))
		case strings.HasPrefix(l, "  # "):
			actions = append(actions, strings.TrimSpace(l))
		case strings.HasPrefix(l, "Plan: ") && !strings.HasPrefix(summary, "Plan: "):
			summary = l
		case strings.HasPrefix(l, "Changes to Outputs:"):
			outputs = true
		case strings.HasPrefix(l, "Error: "):
			errs = append(errs, l)
		}
		if text, _, _ := strings.Cut(l, " Your"); text == "No changes." {
			none = true
		}
	}
	evidence = map[string]any{}
	if len(moved) > 0 {
		evidence["moved"] = moved
	}
	if outputs {
		summary += " And changes to outputs."
	}
	onlyMoved := code == 2 && len(moved) > 0 && len(actions) == 0 && summary == nothing
	switch {
	case code == 0 && none, onlyMoved:
		evidence["plan"] = "No changes."
		if onlyMoved {
			evidence["plan"] = nothing
		}
		if s.provider != "" {
			evidence["provider"] = s.provider
		}
		return pass, "", evidence
	case code == 0:
		return fail, "tofu plan exited 0 without the line No changes.", nil
	case code == 2:
		evidence["actions"] = actions
		return fail, "the plan shows changes: " + summary, evidence
	}
	return fail, fmt.Sprintf("tofu plan exit code %d: %s", code, joined(errs, "no error was printed")), nil
}

func last(lines []string) []string { return lines[max(0, len(lines)-lastLines):] }

func joined(lines []string, none string) string {
	if text := strings.Join(lines, "; "); text != "" {
		return text
	}
	return none
}

func show(w io.Writer, res result) {
	for _, s := range res.Steps {
		text := fmt.Sprintf("%s %-10s %s", check, s.ID, s.Status)
		if s.Error != "" {
			text += ": " + s.Error
		}
		for _, kind := range []string{"actions", "moved"} {
			lines, _ := s.Evidence[kind].([]string)
			for _, l := range lines {
				text += "\n    " + l
			}
		}
		_, _ = fmt.Fprintln(w, text)
	}
	_, _ = fmt.Fprintln(w, check, res.Status)
}

func run(args []string, now time.Time, stdout io.Writer) error {
	text, err := os.ReadFile(args[0]) // #nosec G304 -- the transcript the caller names
	if err != nil {
		text = []byte(check + " abort the transcript could not be read: " + err.Error())
	}
	res := judge(read(string(text)), now.UTC().Format(stampLayout))
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return err
	}
	if err := os.WriteFile(args[1], out.Bytes(), 0o600); err != nil {
		return err
	}
	show(stdout, res)
	return nil
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: zero-change-judge <transcript> <result file>")
		os.Exit(2)
	}
	if err := run(os.Args[1:], time.Now(), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "zero-change-judge:", err)
		os.Exit(1)
	}
}
