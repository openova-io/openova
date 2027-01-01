package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// refusal is a reason the cut stops (exit 1), as against a failure to run it (exit 2).
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, a ...any) error { return refusal{fmt.Sprintf(format, a...)} }

// The kinds of a version value: a version-only line is one that equals the other once these
// values, quotes and a trailing comment are taken out. The empty kind is the empty quoted value
// of a key, in double or single quotes, the slot a build fills with its commit (products/fingate/chart/values.yaml:
// tag: ""); a bare empty value (YAML null) holds no slot.
const (
	kindDigest = "digest"
	kindTime   = "time"
	kindSemver = "semver"
	kindHex    = "hex"
	kindEmpty  = "empty"
)

// The version values in their order of precedence. Go has no look-around: the look-behind of the
// last three is the check of the byte before, the look-ahead is the class after the group.
var (
	digestValue = regexp.MustCompile(`^(sha256[:-][0-9a-f]{64})(?:[^0-9A-Za-z]|$)`)
	otherValue  = regexp.MustCompile(`^(?:([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?Z)` +
		`|(v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z][0-9A-Za-z.-]*)?(?:\+[0-9A-Za-z.-]+)?)` +
		`|([0-9a-f]{7,40}))(?:[^0-9A-Za-z]|$)`)
	trailingComment = regexp.MustCompile(`\s+#.*$`)
	// emptyValue is a key whose whole value (the body: no comment) is an empty quoted string.
	emptyValue = regexp.MustCompile(`:[ \t]+(?:""|'')$`)
)

type token struct {
	start, end int
	kind       string
}

func alnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

// tokens returns the version values of s (a body), left to right. An empty quoted value is an
// empty token between its quotes, so that "" and "abc1234" mask the same.
func tokens(s string) []token {
	var found []token
	for i := 0; i < len(s); {
		if m := digestValue.FindStringSubmatchIndex(s[i:]); m != nil {
			found = append(found, token{i + m[2], i + m[3], kindDigest})
			i += m[3]
			continue
		}
		if i == 0 || !alnum(s[i-1]) {
			if m := otherValue.FindStringSubmatchIndex(s[i:]); m != nil {
				for g, kind := range []string{kindTime, kindSemver, kindHex} {
					if m[2+2*g] >= 0 {
						found = append(found, token{i + m[2+2*g], i + m[3+2*g], kind})
						i += m[3+2*g]
						break
					}
				}
				continue
			}
		}
		i++
	}
	if emptyValue.MatchString(s) {
		found = append(found, token{len(s) - 1, len(s) - 1, kindEmpty})
	}
	return found
}

// body is the line without trailing blanks and without its trailing comment.
func body(line string) string {
	line = strings.TrimRightFunc(line, unicode.IsSpace)
	if m := trailingComment.FindStringIndex(line); m != nil {
		line = line[:m[0]]
	}
	return line
}

// masked is the line with each version value replaced by <v>, without quotes and comment: two
// lines mask the same when only their version values differ. scripts/check-release-owned-lines.py
// (value) reads a value the same way; testdata/value-lines.txt holds both to it.
func masked(line string) string {
	b := body(line)
	var out strings.Builder
	last := 0
	for _, t := range tokens(b) {
		out.WriteString(b[last:t.start])
		out.WriteString("<v>")
		last = t.end
	}
	out.WriteString(b[last:])
	return strings.NewReplacer(`"`, "", "'", "").Replace(out.String())
}

// mergeLine applies the move base -> theirs (release/pending) of one version-only line onto
// ours (main). Where both moved a value, pickValue decides.
func mergeLine(ours, base, theirs string) (string, error) {
	switch {
	case ours == base:
		return theirs, nil
	case theirs == base || theirs == ours:
		return ours, nil
	}
	if masked(ours) != masked(base) || masked(theirs) != masked(base) {
		return "", refuse("main changed more than a version value of the line release/pending moves: %q (base %q, pending %q)", ours, base, theirs)
	}
	if builtFromLine.MatchString(ours) && builtFromLine.MatchString(theirs) {
		return theirs, nil // a commit and the digest built from it are one value, never half of each
	}
	ob, bb, tb := body(ours), body(base), body(theirs)
	ot, bt, tt := tokens(ob), tokens(bb), tokens(tb)
	if len(ot) != len(bt) || len(tt) != len(bt) {
		return "", refuse("the line %q holds a different number of version values on main and on release/pending", ours)
	}
	var out strings.Builder
	last := 0
	for i := range ot {
		v, err := pickValue(ob[ot[i].start:ot[i].end], ot[i].kind, bb[bt[i].start:bt[i].end], tb[tt[i].start:tt[i].end], tt[i].kind)
		if err != nil {
			return "", err
		}
		out.WriteString(ob[last:ot[i].start])
		out.WriteString(v)
		last = ot[i].end
	}
	out.WriteString(ours[last:])
	return out.String(), nil
}

// pickValue is the value a cut keeps where main (o) and release/pending (t) both moved the value
// b: a digest or a commit id from pending wins; of two versions or two times the higher wins.
func pickValue(o, oKind, b, t, tKind string) (string, error) {
	switch {
	case o == b || o == t:
		return t, nil
	case t == b:
		return o, nil
	case tKind == kindDigest || tKind == kindHex:
		return t, nil
	case oKind != tKind:
		return "", refuse("main moved %s to %s, release/pending to %s: a %s and a %s do not compare", b, o, t, oKind, tKind)
	case tKind == kindSemver:
		if compareSemver(o, t) > 0 {
			return o, nil
		}
		return t, nil
	}
	to, err1 := time.Parse(time.RFC3339Nano, o)
	tt, err2 := time.Parse(time.RFC3339Nano, t)
	if err := errors.Join(err1, err2); err != nil {
		return "", refuse("main moved %s to %s, release/pending to %s: %v", b, o, t, err)
	}
	if to.After(tt) {
		return o, nil
	}
	return t, nil
}

// compareSemver orders two semantic versions (an optional leading v; build metadata ignored).
func compareSemver(a, b string) int {
	ac, ap := splitSemver(a)
	bc, bp := splitSemver(b)
	for i := 0; i < 3; i++ {
		if c := compareNumeric(ac[i], bc[i]); c != 0 {
			return c
		}
	}
	switch {
	case ap == "" && bp == "":
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	ai, bi := strings.Split(ap, "."), strings.Split(bp, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		an, aErr := strconv.ParseUint(ai[i], 10, 64)
		bn, bErr := strconv.ParseUint(bi[i], 10, 64)
		var c int
		switch {
		case aErr == nil && bErr == nil:
			c = compareUint(an, bn)
		case aErr == nil:
			c = -1
		case bErr == nil:
			c = 1
		default:
			c = strings.Compare(ai[i], bi[i])
		}
		if c != 0 {
			return c
		}
	}
	return compareUint(uint64(len(ai)), uint64(len(bi)))
}

func splitSemver(v string) (core [3]string, pre string) {
	v = strings.TrimPrefix(v, "v")
	v, _, _ = strings.Cut(v, "+")
	v, pre, _ = strings.Cut(v, "-")
	copy(core[:], strings.SplitN(v, ".", 3))
	return core, pre
}

// compareNumeric orders two strings of digits by their number, of any length.
func compareNumeric(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return compareUint(uint64(len(a)), uint64(len(b)))
	}
	return strings.Compare(a, b)
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// splitLines cuts text into lines that keep their "\n"; the last line has none when the text
// does not end in one.
func splitLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
