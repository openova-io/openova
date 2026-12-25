package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// A job act skipped was skipped by its own condition, by a needed job that was itself skipped, or
// because a needed job failed. act prints the same line for all three: "Skipping job 'x' due to
// '<its if>'", and its "evaluated to 'false'" is about success() && <its if>. So the watcher asks
// here whether the condition is false whatever the red jobs did. The answer is yes only when that
// follows from what is known; everything this file does not know is unknown, never false.

// runFacts is what is known of the event act plays.
type runFacts struct {
	event   string         // github.event_name
	ref     string         // github.ref, "" when it is not known
	payload map[string]any // github.event
}

// readFacts reads the event act is given (its name and its payload file). The ref is act's: of a
// pull request its merge ref, else the ref in the payload.
func readFacts(event, file string) (runFacts, error) {
	f := runFacts{event: event}
	if file == "" {
		return f, nil
	}
	b, err := os.ReadFile(file) //nolint:gosec // G304: the event file the caller names
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f.payload); err != nil {
		return f, fmt.Errorf("%s: %w", file, err)
	}
	switch event {
	case "pull_request":
		if n, ok := f.payload["number"].(float64); ok {
			f.ref = fmt.Sprintf("refs/pull/%.0f/merge", n)
		}
	case "push", "workflow_dispatch":
		f.ref, _ = f.payload["ref"].(string)
	}
	return f, nil
}

// lookup is the value of a context path (github.event_name, github.event.x.y); ok is false for
// one that is not known, also for a payload field that is absent or no plain value.
func (f runFacts) lookup(path []string) (v any, ok bool) {
	if len(path) < 2 || path[0] != "github" {
		return nil, false
	}
	switch {
	case len(path) == 2 && path[1] == "event_name":
		return f.event, f.event != ""
	case len(path) == 2 && path[1] == "ref":
		return f.ref, f.ref != ""
	case len(path) > 2 && path[1] == "event":
		v = f.payload
		for _, k := range path[2:] {
			m, isMap := v.(map[string]any)
			if !isMap {
				return nil, false
			}
			if v, ok = m[k]; !ok {
				return nil, false
			}
		}
		switch v.(type) {
		case string, bool, float64:
			return v, true
		}
	}
	return nil, false
}

// truth is what is known of a condition.
type truth int

const (
	tUnknown truth = iota
	isFalse
	isTrue
)

func truthOf(b bool) truth {
	if b {
		return isTrue
	}
	return isFalse
}

func and(a, b truth) truth {
	switch {
	case a == isFalse || b == isFalse:
		return isFalse
	case a == isTrue && b == isTrue:
		return isTrue
	}
	return tUnknown
}

func not(a truth) truth {
	switch a {
	case isTrue:
		return isFalse
	case isFalse:
		return isTrue
	}
	return tUnknown
}

// condValue is a part of a condition: its truth, and its value when that is known (string, bool,
// float64). a && b and a || b give one of their operands, so only their truth is kept.
type condValue struct {
	truth truth
	value any
}

func known(v any) condValue {
	switch x := v.(type) {
	case string:
		return condValue{truthOf(x != ""), x}
	case bool:
		return condValue{truthOf(x), x}
	case float64:
		return condValue{truthOf(x != 0), x}
	}
	return condValue{}
}

// ownCondition is the truth of a job's if without regard to a red job. success is what is known of
// success() then: false when a needed job was skipped, else unknown. As at GitHub, a condition
// that names no status function means success() && <condition>.
func ownCondition(expr string, f runFacts, success truth) truth {
	expr = strings.TrimSpace(expr)
	if in, ok := strings.CutPrefix(expr, "${{"); ok {
		if in, ok = strings.CutSuffix(in, "}}"); !ok || strings.Contains(in, "${{") {
			return tUnknown
		}
		expr = in
	}
	toks, err := condTokens(expr)
	if err != nil {
		return tUnknown
	}
	p := &condParser{toks: toks, facts: f, success: success}
	v := p.or()
	if p.bad || p.pos != len(p.toks) {
		return tUnknown
	}
	if !p.status {
		return and(success, v.truth)
	}
	return v.truth
}

// condToken is a token of a condition: kind 's' a string, 'n' a number, 'i' a name, 'o' an operator.
type condToken struct {
	kind byte
	text string
	num  float64
}

var errCondition = errors.New("not a condition the runner reads")

func isNameChar(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func condTokens(s string) ([]condToken, error) {
	var out []condToken
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			var b strings.Builder
			for i++; ; i++ {
				if i >= len(s) {
					return nil, errCondition
				}
				if s[i] == '\'' {
					if i+1 >= len(s) || s[i+1] != '\'' {
						break
					}
					i++ // '' is one quote
				}
				b.WriteByte(s[i])
			}
			i++
			out = append(out, condToken{kind: 's', text: b.String()})
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && (isNameChar(s[j]) || s[j] == '.') {
				j++
			}
			n, err := strconv.ParseFloat(s[i:j], 64)
			if err != nil {
				return nil, errCondition
			}
			out = append(out, condToken{kind: 'n', num: n})
			i = j
		case isNameChar(c) && c != '-':
			j := i
			for j < len(s) && isNameChar(s[j]) {
				j++
			}
			out = append(out, condToken{kind: 'i', text: s[i:j]})
			i = j
		case i+1 < len(s) && (s[i:i+2] == "==" || s[i:i+2] == "!=" || s[i:i+2] == "&&" || s[i:i+2] == "||"):
			out = append(out, condToken{kind: 'o', text: s[i : i+2]})
			i += 2
		case strings.IndexByte("!().,", c) >= 0:
			out = append(out, condToken{kind: 'o', text: string(c)})
			i++
		default: // <, >, [ ], *: not read
			return nil, errCondition
		}
	}
	return out, nil
}

// condParser reads a condition by GitHub's order: ! before == and !=, before &&, before ||.
type condParser struct {
	toks    []condToken
	pos     int
	facts   runFacts
	success truth
	status  bool // the condition names a status function
	bad     bool // it cannot be read
}

func (p *condParser) take(op string) bool {
	if p.pos < len(p.toks) && p.toks[p.pos].kind == 'o' && p.toks[p.pos].text == op {
		p.pos++
		return true
	}
	return false
}

func (p *condParser) need(op string) {
	if !p.take(op) {
		p.bad = true
	}
}

func (p *condParser) or() condValue {
	v := p.and()
	for !p.bad && p.take("||") {
		r := p.and()
		v = condValue{truth: not(and(not(v.truth), not(r.truth)))}
	}
	return v
}

func (p *condParser) and() condValue {
	v := p.equal()
	for !p.bad && p.take("&&") {
		r := p.equal()
		v = condValue{truth: and(v.truth, r.truth)}
	}
	return v
}

func (p *condParser) equal() condValue {
	v := p.unary()
	for !p.bad {
		ne := false
		if !p.take("==") {
			if !p.take("!=") {
				break
			}
			ne = true
		}
		t := sameValue(v.value, p.unary().value)
		if ne {
			t = not(t)
		}
		v = condValue{}
		if t != tUnknown {
			v = known(t == isTrue)
		}
	}
	return v
}

// sameValue compares two known values of one type (strings without regard to case, as GitHub
// does); GitHub's conversions between types are not repeated here.
func sameValue(a, b any) truth {
	switch x := a.(type) {
	case string:
		if y, ok := b.(string); ok {
			return truthOf(strings.EqualFold(x, y))
		}
	case bool:
		if y, ok := b.(bool); ok {
			return truthOf(x == y)
		}
	case float64:
		if y, ok := b.(float64); ok {
			return truthOf(x == y)
		}
	}
	return tUnknown
}

func (p *condParser) unary() condValue {
	if p.take("!") {
		if t := not(p.unary().truth); t != tUnknown {
			return known(t == isTrue)
		}
		return condValue{}
	}
	if p.take("(") {
		v := p.or()
		p.need(")")
		return v
	}
	if p.pos >= len(p.toks) || p.toks[p.pos].kind == 'o' {
		p.bad = true
		return condValue{}
	}
	t := p.toks[p.pos]
	p.pos++
	switch t.kind {
	case 's':
		return known(t.text)
	case 'n':
		return known(t.num)
	}
	if p.take("(") {
		return p.call(strings.ToLower(t.text))
	}
	path := []string{t.text}
	for p.take(".") {
		if p.pos >= len(p.toks) || p.toks[p.pos].kind != 'i' {
			p.bad = true
			return condValue{}
		}
		path = append(path, p.toks[p.pos].text)
		p.pos++
	}
	if len(path) == 1 && (t.text == "true" || t.text == "false") {
		return known(t.text == "true")
	}
	if v, ok := p.facts.lookup(path); ok {
		return known(v)
	}
	return condValue{}
}

// call reads the arguments of a function and gives its value: success() as it is known,
// startsWith, endsWith and contains of two known strings; every other one is unknown.
func (p *condParser) call(name string) condValue {
	var args []any
	for !p.bad && !p.take(")") {
		if len(args) > 0 {
			p.need(",")
		}
		args = append(args, p.or().value)
	}
	switch name {
	case "success":
		p.status = true
		return condValue{truth: p.success}
	case "failure", "always", "cancelled":
		p.status = true
		return condValue{}
	}
	if len(args) != 2 {
		return condValue{}
	}
	a, okA := args[0].(string)
	b, okB := args[1].(string)
	if !okA || !okB {
		return condValue{}
	}
	a, b = strings.ToLower(a), strings.ToLower(b)
	switch name {
	case "startswith":
		return known(strings.HasPrefix(a, b))
	case "endswith":
		return known(strings.HasSuffix(a, b))
	case "contains":
		return known(strings.Contains(a, b))
	}
	return condValue{}
}
