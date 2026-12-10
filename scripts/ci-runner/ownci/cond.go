package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// jobDef is what the watcher reads of one job of the workflow file act runs: its if and needs
// (to judge a job act never reached), and its outputs, run steps and matrix (to know whether a
// success of it can be handed on to the next try, keep.go).
type jobDef struct {
	If       string
	Needs    []string
	Outputs  map[string]string
	RunSteps map[string]bool // the ids of its steps that are run: steps
	Matrix   bool
	Raw      map[string]json.RawMessage
}

// parseDefs reads the jobs of a workflow given in JSON (yq -o=json).
func parseDefs(raw []byte) (map[string]*jobDef, error) {
	var wf struct {
		Jobs map[string]map[string]json.RawMessage `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, fmt.Errorf("workflow: %w", err)
	}
	out := map[string]*jobDef{}
	for id, j := range wf.Jobs {
		d := &jobDef{Raw: j, RunSteps: map[string]bool{}, Needs: stringList(j["needs"])}
		if v, ok := j["if"]; ok {
			var s string
			var b bool
			switch {
			case json.Unmarshal(v, &s) == nil:
				d.If = s
			case json.Unmarshal(v, &b) == nil:
				d.If = fmt.Sprint(b)
			}
		}
		if v, ok := j["outputs"]; ok {
			_ = json.Unmarshal(v, &d.Outputs)
		}
		var steps []map[string]json.RawMessage
		_ = json.Unmarshal(j["steps"], &steps)
		for _, s := range steps {
			var id string
			if _, run := s["run"]; run && json.Unmarshal(s["id"], &id) == nil && id != "" {
				d.RunSteps[id] = true
			}
		}
		var st struct {
			Matrix json.RawMessage `json:"matrix"`
		}
		if v, ok := j["strategy"]; ok && json.Unmarshal(v, &st) == nil && len(st.Matrix) > 0 && string(st.Matrix) != "null" {
			d.Matrix = true
		}
		out[id] = d
	}
	return out, nil
}

// statusFn finds a status function in an if: without one, GitHub runs the job only when every
// job it needs succeeded (success() is added to its if).
var statusFn = regexp.MustCompile(`(?i)\b(always|success|failure|cancelled)\s*\(`)

// ifFalse tells, with the reason, whether a job's if is false with certainty on what the runner
// knows when act stopped before the job: the event act plays (github.event_name) and the results
// of this run's jobs (done, for the ids in seen). It decides only:
//   - an if without a status function, on a job one of whose needs was skipped (GitHub skips it);
//   - an if that is a chain of && (no || outside parentheses or strings) with one term false: a
//     comparison (== or !=) of github.event_name, needs.<id>.result of a job of this run, or a
//     string; or the literal false.
//
// Every other if is not decided here (false, ""): the caller keeps the job's status an error.
func ifFalse(d *jobDef, event string, done map[string]string, seen map[string]bool) (string, bool) {
	expr := strings.TrimSpace(d.If)
	if strings.HasPrefix(expr, "${{") && strings.HasSuffix(expr, "}}") {
		expr = strings.TrimSpace(expr[3 : len(expr)-2])
	}
	if !statusFn.MatchString(expr) {
		for _, n := range d.Needs {
			if seen[n] && done[n] == "skipped" {
				return "it needs " + n + ", which was skipped", true
			}
		}
	}
	if expr == "" {
		return "", false
	}
	for _, c := range conjuncts(expr) {
		if v, ok := compare(c, event, done, seen); ok && !v {
			return c, true
		}
	}
	return "", false
}

// conjuncts splits an expression at its && outside parentheses and string literals, after taking
// away parentheses around the whole of it. An expression with || outside them has no conjuncts
// that decide it alone: nil.
func conjuncts(expr string) []string {
	for {
		expr = strings.TrimSpace(expr)
		if len(expr) < 2 || expr[0] != '(' || closing(expr, 0) != len(expr)-1 {
			break
		}
		expr = expr[1 : len(expr)-1]
	}
	var out []string
	depth, start, inStr := 0, 0, false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		switch {
		case c == '\'':
			inStr = !inStr // a quote inside a string is written '' and toggles twice
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && i+1 < len(expr) && c == '|' && expr[i+1] == '|':
			return nil
		case depth == 0 && i+1 < len(expr) && c == '&' && expr[i+1] == '&':
			out = append(out, strings.TrimSpace(expr[start:i]))
			start = i + 2
			i++
		}
	}
	return append(out, strings.TrimSpace(expr[start:]))
}

// closing is the index of the parenthesis that closes the one at open, outside string literals;
// -1 when there is none.
func closing(expr string, open int) int {
	depth, inStr := 0, false
	for i := open; i < len(expr); i++ {
		switch c := expr[i]; {
		case c == '\'':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

var cmpRe = regexp.MustCompile(`^('(?:[^']|'')*'|[A-Za-z_][A-Za-z0-9_.-]*)\s*(==|!=)\s*('(?:[^']|'')*'|[A-Za-z_][A-Za-z0-9_.-]*)$`)

var needsResultRe = regexp.MustCompile(`^needs\.([A-Za-z_][A-Za-z0-9_-]*)\.result$`)

// compare evaluates one term of a conjunction when the runner knows its value with certainty.
// GitHub compares strings without regard to case.
func compare(term, event string, done map[string]string, seen map[string]bool) (bool, bool) {
	if strings.EqualFold(strings.TrimSpace(term), "false") {
		return false, true
	}
	m := cmpRe.FindStringSubmatch(strings.TrimSpace(term))
	if m == nil {
		return false, false
	}
	value := func(op string) (string, bool) {
		if strings.HasPrefix(op, "'") {
			return strings.ReplaceAll(op[1:len(op)-1], "''", "'"), true
		}
		if op == "github.event_name" && event != "" {
			return event, true
		}
		// "runner" (an error of the runner) is the watcher's own word, not a result GitHub gives:
		// the job's result is not known.
		if n := needsResultRe.FindStringSubmatch(op); n != nil && seen[n[1]] && done[n[1]] != "" && done[n[1]] != "runner" {
			return done[n[1]], true
		}
		return "", false
	}
	a, ok1 := value(m[1])
	b, ok2 := value(m[3])
	if !ok1 || !ok2 {
		return false, false
	}
	eq := strings.EqualFold(a, b)
	if m[2] == "!=" {
		return !eq, true
	}
	return eq, true
}
