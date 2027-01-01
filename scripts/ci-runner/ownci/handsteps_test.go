package main

import (
	"strings"
	"testing"
)

// Every form a person writes the line in names one step.
func TestAHandStepIsSeenInEveryFormAPersonWrites(t *testing.T) {
	for name, text := range map[string]string{
		"plain":                       "Hand-Step: move the volume",
		"a numbered item":             "1. Hand-Step: move the volume",
		"a numbered item, bracket":    "12) Hand-Step: move the volume",
		"an open checkbox":            "- [ ] Hand-Step: move the volume",
		"a ticked checkbox":           "* [x] Hand-Step: move the volume",
		"in backticks":                "`Hand-Step: move the volume`",
		"the words in backticks":      "`Hand-Step:` move the volume",
		"a table row":                 "| Hand-Step | move the volume |",
		"a table row in one cell":     "| 3 | Hand-Step: move the volume |",
		"a plus item":                 "+ Hand-Step: move the volume",
		"a dash item":                 "- Hand-Step: move the volume",
		"a quote":                     "> > Hand-Step: move the volume",
		"a heading":                   "### Hand-Step: move the volume",
		"bold":                        "**Hand-Step:** move the volume",
		"half bold":                   "**Hand**-Step: move the volume",
		"underscores":                 "__Hand-Step:__ move the volume",
		"an underscore between":       "Hand_Step: move the volume",
		"struck through":              "~~Hand-Step: move the volume~~",
		"small letters":               "hand-step: move the volume",
		"capitals":                    "HAND-STEP: move the volume",
		"a blank between":             "Hand Step: move the volume",
		"nothing between":             "Handstep: move the volume",
		"several":                     "Hand-Steps: move the volume",
		"no colon":                    "Hand-Step move the volume",
		"leading blanks":              "      Hand-Step: move the volume",
		"a tab":                       "\tHand-Step:\tmove the volume",
		"trailing blanks":             "Hand-Step: move the volume   ",
		"non-breaking space":          "Hand\u00a0Step: move the volume",
		"non-breaking space in front": "\u00a0\u00a0Hand-Step: move the volume",
		"non-breaking space, entity":  "Hand&nbsp;Step: move the volume",
		"non-breaking hyphen":         "Hand\u2011Step: move the volume",
		"a long dash":                 "Hand\u2013Step: move the volume",
		"a character without width":   "Hand-\u200bStep: move the volume",
		"an escaped dash":             "Hand\\-Step: move the volume",
		"in HTML":                     "<b>Hand</b>-Step: move the volume",
		"in an HTML comment":          "<!-- Hand-Step: move the volume -->",
		"in a sentence":               "Bind the volume first, a hand step before it runs.",
		"wrapped between the words":   "- the volume is moved by hand\n  step by step",
		"windows line ends":           "a\r\nHand-Step: move the volume\r\nb",
		"old line ends":               "a\rHand-Step: move the volume\rb",
		"nothing said":                "Hand-Step:",
		"none, and more":              "Hand-Step: none, but bind it first",
		"none for one":                "Hand-Step: none for region A",
		"not applicable":              "Hand-Step: n/a",
	} {
		for suffix, more := range map[string]string{"": "", " beside a none": "\n\nHand-Step: none", " after a none": "none"} {
			whole := text + more
			if more == "none" {
				whole = "Hand-Step: none\n" + text
			}
			if got := handSteps(whole); len(got) != 1 {
				t.Errorf("%s%s: %q names %q, want one step", name, suffix, whole, got)
			}
		}
	}
}

func TestOnlyALineThatSaysNoneIsANo(t *testing.T) {
	const lead = "\nBefore the upgrade nothing is needed"
	for _, l := range []string{"Hand-Step: none", "hand-steps: None.", "**Hand-Step:** none", "- [x] Hand-Step: none", "1. `Hand-Step: none`",
		"| Hand-Step | none |", "> Hand-Step:\u00a0none", "  Hand-Step: none  \r"} {
		if got := handSteps(l + lead); len(got) != 0 {
			t.Errorf("%q names %q, want none", l, got)
		}
	}
	if got := handSteps(strings.TrimSpace(lead)); len(got) != 1 {
		t.Errorf("without the line the text names %q, want one", got)
	}
}

// A text that does not use the words still says it in its own; `none` is the way to say no.
func TestAStepInOtherWordsIsHeld(t *testing.T) {
	for text, want := range map[string]int{
		"Hand-Step: a\nHand-Step: b":                      2,
		"Hand-Step: a\n\nHand-Step: a":                    1, // the message of a commit repeats the text of its pull request
		"### Upgrade notes\nx":                            1,
		"After the update: restart it":                    1,
		"Before upgrading, move it":                       1,
		"## Before the release":                           1,
		"### To know before the release":                  1,
		"It is refused after the upgrade. Bind it first.": 1,
		"Prior to any roll-out it is moved":               1,
		"Manual steps":                                    1,
		"One manual step is left":                         1,
		"Handling of steps, beforehand stepped":           0,
		"The release notes and the upgrade engine":        0,
		"The step before is gone.":                        0,
	} {
		if got := handSteps(text); len(got) != want {
			t.Errorf("%q names %q, want %d", text, got, want)
		}
	}
}
