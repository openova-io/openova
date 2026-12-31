package planissue

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/openova-io/openova/tools/guards/internal/ownliteral"
)

// The four headings of .github/ISSUE_TEMPLATE/task.md.
var headings = []string{"Title", "Size", "Waits for", "Delivers"}

const (
	maxTitle    = 160
	maxDelivers = 1500
)

var (
	comment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	heading   = regexp.MustCompile(`^##[ \t]+(.+?)[ \t]*$`)
	areaTitle = regexp.MustCompile(`^([A-Z]{3}):[ ]?(.+)$`)
	taskID    = regexp.MustCompile(`^[A-Z]{3}-(?:[0-9]{3}|S[0-9])$`)
	sizes     = map[string]bool{"XS": true, "S": true, "M": true}
)

// task is what an issue says. Its text came from outside: it is data, and every
// value has passed the rules of parse.
type task struct {
	issue    int
	area     string
	title    string
	size     string
	waitsFor []string
	delivers string
}

// sections returns the text below each of the four headings, and how often each stands.
// The comments of the form, which tell what to write, are no text.
func sections(body string) (map[string]string, map[string]int) {
	text, count, in := map[string]string{}, map[string]int{}, ""
	body = comment.ReplaceAllString(strings.ReplaceAll(body, "\r\n", "\n"), "")
	for _, line := range strings.Split(body, "\n") {
		if m := heading.FindStringSubmatch(line); m != nil {
			in = ""
			for _, h := range headings {
				if strings.EqualFold(m[1], h) {
					in = h
					count[h]++
				}
			}
			continue
		}
		if in != "" {
			text[in] += " " + line
		}
	}
	for h, s := range text {
		text[h] = strings.Join(strings.Fields(s), " ") // one line, single spaces
	}
	return text, count
}

// usesForm says whether an issue was opened with the form of a new task: two of
// its headings are there. So one that lost a heading is answered, not passed over.
func usesForm(body string) bool {
	_, count := sections(body)
	return len(count) >= 2
}

// parse reads the task from the body of an issue, or says what is wrong with it. No
// fault repeats what the issue says, except an identifier: an answer is public, and a
// name in it would notify a person.
func parse(issue int, body string) (task, []string) {
	text, count := sections(body)
	t, faults := task{issue: issue}, []string(nil)
	fault := func(format string, args ...any) { faults = append(faults, fmt.Sprintf(format, args...)) }
	for _, h := range headings {
		switch s := text[h]; {
		case count[h] == 0:
			fault("The heading `## %s` is missing.", h)
		case count[h] > 1:
			fault("The heading `## %s` stands more than once.", h)
		case s == "":
			fault("Nothing stands below `## %s`.", h)
		case strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }):
			fault("The text below `## %s` holds a character that cannot be printed.", h)
		case len(ownliteral.Find(s)) > 0:
			fault("The text below `## %s` names an installation, its cloud or one of its hosts. This repository is public: take the name out.", h)
		default:
			continue
		}
		delete(text, h) // it has its fault; no rule below adds a second one
	}
	if s, ok := text["Title"]; ok {
		if m := areaTitle.FindStringSubmatch(s); m == nil {
			fault("The title must begin with the three letters of its area and a colon, as in `FND: A new task begins as an issue`.")
		} else if t.area, t.title = m[1], m[2]; utf8.RuneCountInString(t.title) > maxTitle {
			fault("The title is longer than %d characters.", maxTitle)
		}
	}
	if s, ok := text["Size"]; ok {
		if t.size = s; !sizes[s] {
			fault("The size must be `XS`, `S` or `M` and nothing else. Larger work is several issues.")
		}
	}
	if s, ok := text["Waits for"]; ok && !strings.EqualFold(strings.TrimSuffix(s, "."), "nothing") {
		seen := map[string]bool{}
		for _, w := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
			switch {
			case w == "-" || w == "*": // the sign of a list
			case !taskID.MatchString(w):
				fault("Below `## Waits for` stands either the word `nothing` or identifiers of the plan such as `FND-021`, with a comma between them.")
				return t, faults
			case !seen[w]:
				seen[w] = true
				t.waitsFor = append(t.waitsFor, w)
			}
		}
		if len(seen) == 0 {
			fault("Nothing stands below `## Waits for`.")
		}
	}
	if s, ok := text["Delivers"]; ok {
		if t.delivers = s; utf8.RuneCountInString(s) > maxDelivers {
			fault("The text below `## Delivers` is longer than %d characters.", maxDelivers)
		}
	}
	return t, faults
}
