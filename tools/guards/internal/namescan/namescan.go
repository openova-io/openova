// Package namescan is the one search of the repository for the two words that
// nothing a cloud stores or shows may carry where the cloud must not name the
// company or the product: the words of the names guard of the AWS pack
// (infra/providers/aws/tests/names.tftest.hcl, its scan_words), compared in any
// letter case, with a hyphen, an underscore, a dot or a blank allowed between
// the two halves of a word. Every test that searches a text the cloud keeps
// for those words calls Occurrences; no test carries a copy of it.
//
// The search decodes before it searches. In the text, and again in each thing
// it decodes, down to decodeDepth encodings:
//
//   - the words are searched as they read, so a run that is not base64 (or
//     does not decode) is still searched, as part of the text it stands in;
//   - every maximal run of minRun or more characters of the standard base64
//     alphabet, and every one of the URL alphabet, is decoded wherever it
//     stands: alone, after a key and an equals sign (name=VALUE), after a path
//     (a/VALUE), before a separator (VALUE:rest), or glued to letters of the
//     alphabet that are not part of it (each run is decoded from each of its
//     first four characters, so any prefix of any length falls away);
//   - padding is optional: a value is decoded with its padding taken off, so a
//     padded and an unpadded value read alike, and a run whose length leaves
//     one character over loses that character instead of being refused;
//   - lines that hold nothing but base64 characters are joined and decoded as
//     one value too (a value folded over lines, a block of a file);
//   - gzip inside base64 is unpacked (up to 1 MiB, a truncated stream to where
//     it breaks);
//   - decoded bytes are searched as BYTES for the two words in every letter
//     case, whether or not the rest of them is printable, and every printable
//     run inside bytes that are not all printable is searched for encoded
//     values in its turn.
//
// What it cannot see, said plainly:
//
//   - a value encrypted, or compressed with anything but gzip (zstd, bzip2,
//     xz, a raw deflate stream without the gzip header, zip);
//   - other encodings: hex, base32, base85, percent-encoding of a URL,
//     quoted-printable, \u escapes of JSON or HTML entities, punycode, rot13;
//     and the words in UTF-16 or any other wide encoding of their letters;
//   - a word SPLIT across two values: each value is decoded and searched on
//     its own and decodings are never joined to one another, so two encoded
//     values side by side whose decodings hold one half each (the first ends
//     in the first half of a word, the next starts with the rest) are not
//     found, nor are halves stored apart and joined only at run time (two
//     variables, two files, a shell or a program that concatenates them); the
//     search proves no name is written in one value, not that no name can be
//     composed from two;
//   - a word spelled with other letters (look-alike letters, digits for
//     letters) or with another separator, or more than one, between its halves;
//   - more than decodeDepth encodings nested in one another, and gzip that
//     unpacks to more than 1 MiB past that point;
//   - a base64 run shorter than minRun characters; the shortest encoding of
//     either word alone is ten characters, so no encoding of a whole word is
//     that short, but a run that encodes only part of a word is not joined to
//     the rest of it;
//   - anything it is not given: it searches the text a test hands it, and a
//     stored name that no test renders is not searched.
package namescan

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The two words, a separator allowed between the halves of each.
var words = []string{"open[-_. ]?ova", "cata[-_. ]?lyst"}

const (
	// decodeDepth is how many encodings deep the search goes.
	decodeDepth = 4
	// minRun is the shortest run of base64 characters that is decoded.
	minRun = 8
	// gzipLimit is how much of one gzip stream is unpacked.
	gzipLimit = 1 << 20
)

var (
	// reNamed finds each run of text around one of the two words, up to a
	// blank, a quote, an equals sign or a comma: the occurrence as it reads.
	reNamed = regexp.MustCompile(`(?i)[^\s"'=,]*(?:` + strings.Join(words, "|") + `)[^\s"'=,]*`)
	// reWord finds the bare word, in bytes that need not be text.
	reWord = regexp.MustCompile(`(?i)(?:` + strings.Join(words, "|") + `)`)
	// A maximal run of the standard base64 alphabet and one of the URL
	// alphabet, each with the padding that follows it.
	reStdRun = regexp.MustCompile(fmt.Sprintf(`[A-Za-z0-9+/]{%d,}={0,2}`, minRun))
	reURLRun = regexp.MustCompile(fmt.Sprintf(`[A-Za-z0-9_-]{%d,}={0,2}`, minRun))
	// A line that holds nothing but base64 characters (either alphabet).
	reB64Line = regexp.MustCompile(`^[A-Za-z0-9+/_-]{4,}={0,2}$`)
)

// Occurrences counts each occurrence of the two words in the text, plain or
// inside encoded values. The key is the occurrence as it reads; one found
// inside encodings is marked with how many it was under, and one found in
// decoded bytes that are not all printable is marked so. An empty map is a
// clean text.
func Occurrences(text string) map[string]int {
	found := map[string]int{}
	scan([]byte(text), 0, found)
	return found
}

func scan(b []byte, depth int, found map[string]int) {
	printable := depth == 0 || isPrintable(b)
	text := string(b)
	if printable {
		mark := ""
		if depth > 0 {
			mark = fmt.Sprintf(" (under %d encodings)", depth)
		}
		for _, m := range reNamed.FindAllString(text, -1) {
			found[m+mark]++
		}
	}
	if !printable {
		for _, m := range reWord.FindAll(b, -1) {
			found[fmt.Sprintf("%s (amid bytes that are not printable, under %d encodings)", m, depth)]++
		}
		text = printableRuns(b)
	}
	if depth == decodeDepth {
		return
	}
	// One value can be decoded from more than one candidate (a URL-alphabet run
	// inside a standard one, a line of a folded value and the joined value), so a
	// decoding that finds a word counts only when it is not part of a longer
	// decoding, from an overlapping stretch of the text, that already found one:
	// the longest come first.
	var kept []decoded
	for _, d := range decodings(text) {
		local := map[string]int{}
		scan(d.b, depth+1, local)
		if len(local) == 0 || d.within(kept) {
			continue
		}
		kept = append(kept, d)
		for k, n := range local {
			found[k] += n
		}
	}
}

// A candidate value and a decoding, each with the stretch of the text
// [lo, hi) it stands in.
type candidate struct {
	v      string
	lo, hi int
}

type decoded struct {
	b      []byte
	lo, hi int
}

// within answers whether the decoding is part of a kept one from an
// overlapping stretch of the text.
func (d decoded) within(kept []decoded) bool {
	for _, k := range kept {
		if d.lo < k.hi && k.lo < d.hi && bytes.Contains(k.b, d.b) {
			return true
		}
	}
	return false
}

// decodings lists every distinct decoding of the candidate values of a text,
// each candidate decoded from each of its first four characters, the longest
// first.
func decodings(text string) []decoded {
	seen := map[string]bool{}
	var out []decoded
	for _, c := range candidates(text) {
		for k := 0; k < 4 && k < len(c.v); k++ {
			b, ok := decode(c.v[k:])
			key := fmt.Sprintf("%d:%d:%s", c.lo+k, c.hi, b)
			if !ok || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, decoded{b, c.lo + k, c.hi})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].b) > len(out[j].b) })
	return out
}

// candidates lists the candidate encoded values of a text: each group of
// consecutive lines that hold nothing but base64 characters, joined, and each
// maximal run of either alphabet.
func candidates(text string) []candidate {
	var out []candidate
	var group []string
	lo, at := 0, 0
	flush := func(hi int) {
		if len(group) > 1 {
			out = append(out, candidate{strings.Join(group, ""), lo, hi})
		}
		group = group[:0]
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		if l := strings.TrimSpace(line); reB64Line.MatchString(l) {
			if len(group) == 0 {
				lo = at
			}
			group = append(group, l)
		} else {
			flush(at)
		}
		at += len(line)
	}
	flush(at)
	for _, re := range []*regexp.Regexp{reStdRun, reURLRun} {
		for _, m := range re.FindAllStringIndex(text, -1) {
			out = append(out, candidate{text[m[0]:m[1]], m[0], m[1]})
		}
	}
	return out
}

// decode decodes one value of either base64 alphabet, padded or not, and the
// gzip it holds if it holds one. It answers for any bytes, printable or not.
func decode(v string) ([]byte, bool) {
	v = strings.TrimRight(v, "=")
	if len(v)%4 == 1 {
		v = v[:len(v)-1]
	}
	if len(v) < minRun {
		return nil, false
	}
	std, url := strings.ContainsAny(v, "+/"), strings.ContainsAny(v, "-_")
	if std && url {
		return nil, false
	}
	enc := base64.RawStdEncoding
	if url {
		enc = base64.RawURLEncoding
	}
	b, err := enc.DecodeString(v)
	if err != nil {
		return nil, false
	}
	if bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		if z := gunzip(b); len(z) > 0 {
			return z, true
		}
	}
	return b, true
}

// gunzip unpacks a gzip stream up to gzipLimit, a truncated stream to where it
// breaks; nothing when the header is not gzip.
func gunzip(b []byte) []byte {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	z, _ := io.ReadAll(io.LimitReader(r, gzipLimit))
	return z
}

// isPrintable answers whether the bytes are text: valid UTF-8, every
// character printable or a line break or a tab.
func isPrintable(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, r := range string(b) {
		if !unicode.IsPrint(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}

// printableRuns returns the runs of printable ASCII of at least minRun bytes
// inside bytes that are not all printable, one per line.
func printableRuns(b []byte) string {
	var runs []string
	start := -1
	for i := 0; i <= len(b); i++ {
		if i < len(b) && (b[i] >= 0x20 && b[i] < 0x7f || b[i] == '\t') {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 && i-start >= minRun {
			runs = append(runs, string(b[start:i]))
		}
		start = -1
	}
	return strings.Join(runs, "\n")
}
