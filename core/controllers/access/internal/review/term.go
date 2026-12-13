package review

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// The bounds of one terminal stream: the longest line kept, and the longest
// control sequence parameter read.
const (
	maxLine  = 4096
	maxParam = 32
)

// The states of the terminal's byte reader.
const (
	stText = iota
	stEsc  // after ESC
	stCSI  // in ESC [ ... final
	stOSC  // in ESC ] ... BEL or ESC \
	stEsc1 // ESC and one more byte, such as a character set choice
)

// term rebuilds the lines a terminal shows from the bytes a program wrote to
// it: it keeps one line and a cursor, and understands the cursor moves and
// erasures a shell's line editor sends while it echoes and edits a command.
// A line is committed when the terminal moves to the next one.
type term struct {
	line   []rune
	col    int
	st     int
	par    []byte
	pend   []byte
	oscEsc bool
}

// Screen rebuilds the lines of a terminal stream for a reader outside the
// matcher, such as the review tools: the same rebuild the rules match against.
type Screen struct{ t term }

// Feed reads the bytes and calls commit with each line they end.
func (s *Screen) Feed(b []byte, commit func(string)) { s.t.feed(b, commit) }

// Pending is the line the bytes so far have not ended.
func (s *Screen) Pending() string { return s.t.current() }

// feed reads the bytes and calls commit with each line they end.
func (t *term) feed(b []byte, commit func(string)) {
	for _, c := range b {
		switch t.st {
		case stText:
			t.text(c, commit)
		case stEsc:
			switch c {
			case '[':
				t.st, t.par = stCSI, t.par[:0]
			case ']':
				t.st, t.oscEsc = stOSC, false
			case '(', ')', '*', '+', '#', '%':
				t.st = stEsc1
			default:
				t.st = stText
			}
		case stCSI:
			if c >= 0x40 && c <= 0x7e {
				t.st = stText
				t.csi(c, string(t.par), commit)
			} else if len(t.par) < maxParam {
				t.par = append(t.par, c)
			}
		case stOSC:
			if c == 0x07 || (t.oscEsc && c == '\\') {
				t.st = stText
			}
			t.oscEsc = c == 0x1b
		case stEsc1:
			t.st = stText
		}
	}
}

func (t *term) text(c byte, commit func(string)) {
	if len(t.pend) > 0 && c < 0x80 {
		t.pend = t.pend[:0]
		t.put(utf8.RuneError)
	}
	if c >= 0x80 {
		t.pend = append(t.pend, c)
		if utf8.FullRune(t.pend) {
			r, _ := utf8.DecodeRune(t.pend)
			t.pend = t.pend[:0]
			t.put(r)
		}
		return
	}
	switch c {
	case 0x1b:
		t.st = stEsc
	case '\r':
		t.col = 0
	case '\n':
		t.commit(commit)
	case '\b':
		t.col = max(t.col-1, 0)
	case '\t':
		t.col = min((t.col/8+1)*8, maxLine)
	default:
		if c >= 0x20 && c != 0x7f {
			t.put(rune(c))
		}
	}
}

// put writes r at the cursor, padding the line with spaces up to it.
func (t *term) put(r rune) {
	if t.col >= maxLine {
		return
	}
	for len(t.line) < t.col {
		t.line = append(t.line, ' ')
	}
	if t.col < len(t.line) {
		t.line[t.col] = r
	} else {
		t.line = append(t.line, r)
	}
	t.col++
}

func (t *term) commit(commit func(string)) {
	commit(t.current())
	t.line, t.col = t.line[:0], 0
}

// current is the line as it stands, without trailing spaces.
func (t *term) current() string {
	return strings.TrimRight(string(t.line), " ")
}

// csiN is the first parameter of a control sequence, or def when it is
// absent, zero or not a number.
func csiN(p string, def int) int {
	p = strings.TrimLeft(p, "?>=")
	if i := strings.IndexByte(p, ';'); i >= 0 {
		p = p[:i]
	}
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 {
		return def
	}
	return min(n, maxLine)
}

func (t *term) csi(final byte, p string, commit func(string)) {
	switch final {
	case 'P': // delete characters
		if t.col < len(t.line) {
			end := min(t.col+csiN(p, 1), len(t.line))
			t.line = append(t.line[:t.col], t.line[end:]...)
		}
	case '@': // insert blanks
		if t.col < len(t.line) {
			n := min(csiN(p, 1), maxLine-len(t.line))
			t.line = append(t.line[:t.col], append(make([]rune, n), t.line[t.col:]...)...)
			for i := range n {
				t.line[t.col+i] = ' '
			}
		}
	case 'K': // erase in line
		switch csiN(p, 0) {
		case 0:
			if t.col < len(t.line) {
				t.line = t.line[:t.col]
			}
		case 1:
			for i := 0; i <= t.col && i < len(t.line); i++ {
				t.line[i] = ' '
			}
		case 2:
			t.line = t.line[:0]
		}
	case 'X': // erase characters
		for i := 0; i < csiN(p, 1) && t.col+i < len(t.line); i++ {
			t.line[t.col+i] = ' '
		}
	case 'C': // cursor forward
		t.col = min(t.col+csiN(p, 1), maxLine)
	case 'D': // cursor back
		t.col = max(t.col-csiN(p, 1), 0)
	case 'G': // cursor to column
		t.col = csiN(p, 1) - 1
	case 'H', 'J': // cursor home, erase display: the line is left
		if len(t.line) > 0 {
			t.commit(commit)
		}
		t.line, t.col = t.line[:0], 0
	}
}
