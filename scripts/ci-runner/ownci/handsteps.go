package main

import (
	"html"
	"regexp"
	"strings"
	"unicode"
)

// The steps for a person that a text names. A step that is missed lets an update run without it; a
// text held for nothing costs a person one look (ownci standing done). So the words "hand step" name
// a step wherever and however they are written, and only a line that says `Hand-Step: none` and
// nothing else is a no.

var (
	handWordsRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])hand[\s_-]*steps?(?:$|[^\pL\pN])`)
	// Exactly none, also as a table row (`| Hand-Step | none |`).
	handNoneRE = regexp.MustCompile(`(?i)^hand[\s_-]*steps?\s*[:|]\s*none\.?$`)
	// A text that does not use the words may still say when a person acts.
	handLeadRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:manual[\s_-]+steps?|(?:before|after|prior\s+to)\s+(?:(?:the|an?|each|every|this|any|your|next)\s+)*` +
		`(?:upgrad(?:e|es|ing)|updat(?:e|es|ing)|roll-?\s?outs?|rolling\s+out|releas(?:e|es|ing)|deploy(?:s|ing|ment|ments)?))(?:$|[^\pL\pN])`)
	upgradeNotesRE = regexp.MustCompile(`(?i)^upgrade\s+notes?(?:$|[^\pL\pN])`)
	handEndRE      = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])hand[\s_-]*$`)
	stepBeginRE    = regexp.MustCompile(`(?i)^steps?(?:$|[^\pL\pN])`)

	htmlTagRE  = regexp.MustCompile(`</?[A-Za-z][^<>]*>`)
	lineEndsRE = regexp.MustCompile(`[\n\r\v\f\x{0085}\x{2028}\x{2029}]+`)
	// What Markdown puts before a line: quote, heading, list item, number, checkbox, table bar.
	markerRE = regexp.MustCompile(`^(?:[\s#>|+_-]+|\(?[0-9A-Za-z]{1,3}[.)]\s+|\[[ xX]?\]\s*)+`)
)

// plainText writes every space as a blank and every dash as a hyphen, and takes out what a reader
// does not see: emphasis, backticks, escapes, characters without a width.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune("*`~\\", r), unicode.Is(unicode.Cf, r):
			return -1
		case unicode.Is(unicode.Pd, r), r == '\u2212', r == '\u2043':
			return '-'
		case unicode.IsSpace(r), unicode.Is(unicode.Zs, r):
			return ' '
		case r == '\uff1a':
			return ':'
		}
		return r
	}, html.UnescapeString(s))
}

// handSteps are the steps for a person a text names. `Hand-Step: none` answers for the text's other
// wording, never for a step that is named.
func handSteps(text string) []string {
	var named, leads []string
	seen := map[string]bool{}
	add := func(to *[]string, l string) {
		if !seen[l] {
			seen[l] = true
			*to = append(*to, l)
		}
	}
	none, open := false, ""
	for _, raw := range lineEndsRE.Split(text, -1) {
		whole := plainText(raw)
		bare := plainText(htmlTagRE.ReplaceAllString(raw, ""))
		l := strings.TrimSpace(markerRE.ReplaceAllString(whole, ""))
		before := open
		open = ""
		if handEndRE.MatchString(whole) {
			open = l
		}
		switch {
		case handNoneRE.MatchString(strings.TrimRight(l, " |_")):
			none = true
		case handWordsRE.MatchString(whole), handWordsRE.MatchString(bare):
			add(&named, l)
		case before != "" && stepBeginRE.MatchString(l): // the line was wrapped between the two words
			add(&named, before+" "+l)
		case handLeadRE.MatchString(whole), handLeadRE.MatchString(bare), upgradeNotesRE.MatchString(l):
			add(&leads, l)
		}
	}
	if len(named) > 0 || none {
		return named
	}
	return leads
}
