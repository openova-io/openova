package main

import (
	"regexp"
	"strings"
)

// mark stands in the text of a template for the output of one action.
const mark = '\x01'

// level is one key or list item around a place. Its column counts double, so
// that an item ("- x") is deeper than a key at its own column.
type level struct {
	col int
	key string
}

var (
	keyLine   = regexp.MustCompile(`^("[^"]*"|'[^']*'|[^\s:#"'{\[|>-][^:]*?|-[^\s:][^:]*?)\s*:(\s|$)`)
	blockHead = regexp.MustCompile(`^\s*([&!]\S+\s+)*[|>][-+0-9]*\s*(#.*)?$`)
)

// places returns, for each mark of s in order, the path of YAML keys it stands
// under. s is the text of a template with every branch of it, one after the
// other, so this reads indentation and keys and is no YAML parser.
func places(s string) []string {
	var out []string
	var stack []level
	block, blockPath, open := -1, "", false // open: the line before was "key:" alone
	emit := func(n int, path string) {
		for ; n > 0; n-- {
			out = append(out, path)
		}
	}
	marks := func(t string) int { return strings.Count(t, string(mark)) }
	for _, line := range strings.Split(s, "\n") {
		rest := strings.TrimLeft(line, " ")
		col := len(line) - len(rest)
		if strings.TrimSpace(rest) == "" {
			continue
		}
		if block >= 0 {
			if col > block {
				emit(marks(line), blockPath)
				continue
			}
			block = -1
		}
		if rest[0] == '#' {
			emit(marks(line), remark)
			continue
		}
		if strings.HasPrefix(line, "---") {
			stack = nil
			emit(marks(line), "")
			continue
		}
		outer, dash := col, false
		for rest == "-" || strings.HasPrefix(rest, "- ") {
			stack = append(below(stack, 2*col+1), level{2*col + 1, eachKey})
			next := strings.TrimLeft(rest[1:], " ")
			outer = col
			col += len(rest) - len(next)
			rest, dash = next, true
		}
		if m := keyLine.FindStringSubmatchIndex(rest); m != nil {
			stack = below(stack, 2*col)
			key := rest[m[2]:m[3]]
			emit(marks(key), join(pathOf(stack), keyPart))
			stack = append(stack, level{2 * col, strings.Trim(strings.ReplaceAll(key, string(mark), ""), `"'`)})
			tail := rest[m[3]:]
			tail = tail[strings.IndexByte(tail, ':')+1:]
			open = strings.TrimSpace(tail) == ""
			if blockHead.MatchString(tail) {
				block, blockPath = col, join(pathOf(stack), text)
				emit(marks(tail), remark)
				continue
			}
			out = append(out, flow(pathOf(stack), tail)...)
			continue
		}
		at := stack
		if !dash {
			c := 2 * col
			if open && rest[0] == mark {
				c++ // a map or list printed at the column of its key
			}
			at = below(stack, c)
		}
		if blockHead.MatchString(rest) {
			block, blockPath = outer, join(pathOf(at), text)
			emit(marks(rest), remark)
			continue
		}
		out = append(out, flow(pathOf(at), rest)...)
		open = false
	}
	return out
}

func below(stack []level, col int) []level {
	n := len(stack)
	for n > 0 && stack[n-1].col >= col {
		n--
	}
	return stack[:n:n]
}

func pathOf(stack []level) string {
	p := ""
	for _, l := range stack {
		k := l.key
		if k == "" {
			k = anyKey
		}
		p = join(p, k)
	}
	return p
}

// flow returns the path of each mark in the value s of base: inside {a: 1, "b": 2}
// the key of the entry comes last.
func flow(base, s string) []string {
	var out []string
	var keys []string
	word, quote := "", byte(0)
	path := func() string {
		p := base
		for _, k := range keys {
			if k == "" {
				k = anyKey
			}
			p = join(p, k)
		}
		return p
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		inMap := len(keys) > 0 && keys[len(keys)-1] != eachKey
		switch {
		case c == mark:
			out = append(out, path())
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word += string(rune(c))
			}
		case c == '"' || c == '\'':
			quote, word = c, ""
		case c == '{':
			keys, word = append(keys, ""), ""
		case c == '[':
			keys, word = append(keys, eachKey), ""
		case c == '}' || c == ']':
			if len(keys) > 0 {
				keys = keys[:len(keys)-1]
			}
			word = ""
		case c == ',' && inMap:
			keys[len(keys)-1], word = "", ""
		case c == ':' && inMap:
			keys[len(keys)-1], word = word, ""
		case c != ' ':
			word += string(rune(c))
		}
	}
	return out
}
