package review

import (
	"regexp"
	"unicode/utf8"
)

// MaxExcerpt is the most characters an excerpt keeps; lead is how many of
// them stand before the match when the line is longer.
const (
	MaxExcerpt = 200
	lead       = 40
)

// Redact applies every redaction of the file to the line, in file order.
func (r *Rules) Redact(line string) string {
	for _, d := range r.redactions {
		line = d.re.ReplaceAllString(line, d.replace)
	}
	return line
}

// excerpt is the line redacted as a whole and then cut to MaxExcerpt
// characters around where re matches it; a line is never cut before it is
// redacted, so a cut never leaves part of a secret that a redaction would
// have hidden.
func (r *Rules) excerpt(line string, re *regexp.Regexp) string {
	red := []rune(r.Redact(line))
	if len(red) <= MaxExcerpt {
		return string(red)
	}
	start := 0
	if loc := re.FindStringIndex(string(red)); loc != nil {
		start = max(0, utf8.RuneCountInString(string(red)[:loc[0]])-lead)
	}
	start = min(start, len(red)-MaxExcerpt)
	return string(red[start : start+MaxExcerpt])
}
