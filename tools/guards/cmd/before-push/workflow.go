package main

import (
	"fmt"
	"strings"
)

// step is one step of a job. unknown names the first key this reader has no meaning for.
type step struct {
	name, id, condition, uses, run, goesOn, unknown string
	with                                            map[string]string
	env                                             [][2]string
}

// readSteps reads the steps of the one job of a workflow. tools/guards has no YAML library, so this reads the one
// layout the files have: a step at 6 spaces, its keys at 8, the lines of a block or of a mapping at 10. Any other line
// is an error, never a step that is passed over: the count of the run rests on it.
func readSteps(file, text string) ([]step, error) {
	lines := strings.Split(text, "\n")
	at, jobs := 0, false
	for ; at < len(lines) && lines[at] != "    steps:"; at++ {
		line := lines[at]
		key, _, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch depth := indent(line); {
		case blank(line):
		case depth == 0 && (key == "env" || key == "defaults"),
			depth == 4 && jobs && key != "name" && key != "runs-on" && key != "timeout-minutes":
			return nil, fmt.Errorf("%s:%d: this run does not know %q outside a step", file, at+1, key)
		case line == "jobs:":
			jobs = true
		}
	}
	var steps []step
	for at++; at < len(lines); {
		line := lines[at]
		if blank(line) {
			at++
			continue
		}
		if strings.HasPrefix(line, "      - ") {
			steps = append(steps, step{with: map[string]string{}})
			line = "        " + line[8:]
		}
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if len(steps) == 0 || !ok || indent(line) != 8 {
			return nil, fmt.Errorf("%s:%d: not a line of a step this run can read: %s", file, at+1, line)
		}
		number := at + 1
		at++
		var block []string
		for ; at < len(lines) && (strings.TrimSpace(lines[at]) == "" || indent(lines[at]) >= 10); at++ {
			block = append(block, strings.TrimPrefix(lines[at], "          "))
		}
		if err := steps[len(steps)-1].set(key, strings.TrimSpace(value), block); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", file, number, err)
		}
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("%s: no steps", file)
	}
	for i := range steps {
		if s := &steps[i]; s.name == "" { // the name the check round gives it
			first, _, _ := strings.Cut(s.uses+s.run, "\n")
			s.name = "Run " + first
		}
	}
	return steps, nil
}

func indent(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

func blank(line string) bool {
	line = strings.TrimSpace(line)
	return line == "" || strings.HasPrefix(line, "#")
}

// set gives the step one key with the value on its line and the deeper lines under it.
func (s *step) set(key, value string, block []string) error {
	if key == "run" && value == "|" {
		s.run = strings.TrimRight(strings.Join(block, "\n"), "\n")
		return nil
	}
	if key == "with" || key == "env" {
		for _, line := range block {
			if blank(line) {
				continue
			}
			name, text, ok := strings.Cut(line, ":")
			if !ok || indent(line) != 0 || value != "" {
				return fmt.Errorf("not a mapping this run can read: %s", line)
			}
			text, err := scalar(text)
			if err != nil {
				return err
			}
			if key == "env" {
				s.env = append(s.env, [2]string{name, text})
			} else {
				s.with[name] = text
			}
		}
		return nil
	}
	field, ok := map[string]*string{"name": &s.name, "id": &s.id, "if": &s.condition, "uses": &s.uses, "run": &s.run,
		"continue-on-error": &s.goesOn}[key]
	if !ok {
		s.unknown = key
		return nil
	}
	for _, line := range block {
		if !blank(line) {
			return fmt.Errorf("the value of %q goes on under its line", key)
		}
	}
	text, err := scalar(value)
	*field = text
	return err
}

// scalar reads a value on one line: plain, or in single or double quotes without an escape.
func scalar(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value[:1], "|>&*[{!") {
		return "", fmt.Errorf("not a value on one line: %q", value)
	}
	quote := value[:1]
	if quote != "'" && quote != `"` {
		plain, _, _ := strings.Cut(value, " #")
		return strings.TrimSpace(plain), nil
	}
	inner := strings.ReplaceAll(value[1:], "''", "\x00")
	inner, rest, ok := strings.Cut(inner, quote)
	if !ok || !blank(rest) || (quote == `"` && strings.ContainsAny(inner, "\\\x00")) {
		return "", fmt.Errorf("not a quoted value this run can read: %s", value)
	}
	return strings.ReplaceAll(inner, "\x00", "'"), nil
}

// expand puts the values of a pull request into each ${{ }} of a text. An expression is a value the run knows, a text
// in single quotes, or several of them joined with ||, of which the first that is not empty counts. Any other is an
// error, never an empty text.
func expand(text string, values map[string]string) (string, error) {
	var out strings.Builder
	for {
		before, after, found := strings.Cut(text, "${{")
		out.WriteString(before)
		if !found {
			return out.String(), nil
		}
		expression, rest, closed := strings.Cut(after, "}}")
		if !closed {
			return "", fmt.Errorf("an expression without an end: %s", after)
		}
		result := ""
		for _, term := range strings.Split(expression, "||") {
			term = strings.TrimSpace(term)
			value, known := values[term]
			if len(term) > 1 && term[0] == '\'' && strings.IndexByte(term[1:], '\'') == len(term)-2 {
				value, known = term[1:len(term)-1], true
			}
			if !known {
				return "", fmt.Errorf("this run does not know the expression %s", term)
			}
			if result == "" {
				result = value
			}
		}
		out.WriteString(result)
		text = rest
	}
}
