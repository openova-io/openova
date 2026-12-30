package review

import (
	"slices"
	"strings"
	"testing"
)

// lines feeds the chunks to a fresh terminal and returns the lines it
// committed, then the line it stands on.
func lines(chunks ...string) ([]string, string) {
	var t term
	got := []string{}
	for _, c := range chunks {
		t.feed([]byte(c), func(l string) { got = append(got, l) })
	}
	return got, t.current()
}

func TestTerm(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   []string
		at     string
	}{
		{"plain", []string{"ls -l\r\n", "total 0\r\n"}, []string{"ls -l", "total 0"}, ""},
		{"backspace and erase to the end", []string{"histx\b\x1b[Kory -c\r\n"}, []string{"history -c"}, ""},
		{"insert a blank", []string{"hisory -c\x1b[6D\x1b[1@t\r\n"}, []string{"history -c"}, ""},
		{"delete a character", []string{"histoxry -c\x1b[6D\x1b[P\r\n"}, []string{"history -c"}, ""},
		{"carriage return overwrites", []string{"abcdef\rxy\r\n"}, []string{"xycdef"}, ""},
		{"erase the whole line", []string{"abc\x1b[2K\rxyz\r\n"}, []string{"xyz"}, ""},
		{"erase to the start", []string{"abcdef\x1b[3D\x1b[1K\r\n"}, []string{"    ef"}, ""},
		{"erase characters", []string{"abcdef\x1b[3D\x1b[2X\r\n"}, []string{"abc  f"}, ""},
		{"cursor to a column", []string{"abcdef\x1b[2Gz\r\n"}, []string{"azcdef"}, ""},
		{"cursor forward pads", []string{"a\x1b[3Cb\r\n"}, []string{"a   b"}, ""},
		{"title ended by BEL", []string{"\x1b]0;eve@web-1\x07ls\r\n"}, []string{"ls"}, ""},
		{"title ended by ESC backslash", []string{"\x1b]0;eve@web-1\x1b\\ls\r\n"}, []string{"ls"}, ""},
		{"character set", []string{"\x1b(Bls\r\n"}, []string{"ls"}, ""},
		{"private mode", []string{"\x1b[?2004hls\r\n"}, []string{"ls"}, ""},
		{"two-byte escape", []string{"\x1b7ls\r\n"}, []string{"ls"}, ""},
		{"tab", []string{"a\tb\r\n"}, []string{"a       b"}, ""},
		{"bell, delete and controls are not text", []string{"a\x07\x7f\x01b\r\n"}, []string{"ab"}, ""},
		{"a character split across chunks", []string{"caf\xc3", "\xa9\r\n"}, []string{"café"}, ""},
		{"an invalid byte", []string{"a\xffb\r\n"}, []string{"a�b"}, ""},
		{"a cut character", []string{"a\xc3b\r\n"}, []string{"a�b"}, ""},
		{"an escape split across chunks", []string{"ab\x1b", "[1D", "\x1b[Kc\r\n"}, []string{"ac"}, ""},
		{"home and clear commit the line once", []string{"ls\x1b[H\x1b[2Jx\r\n"}, []string{"ls", "x"}, ""},
		{"an overlong parameter reads as one", []string{"abc\x1b[" + strings.Repeat("9", 40) + "Dz\r\n"}, []string{"abz"}, ""},
		{"an empty line", []string{"\r\n"}, []string{""}, ""},
		{"the line it stands on", []string{"ok\r\n[sudo] password for eve: "}, []string{"ok"}, "[sudo] password for eve:"},
	}
	for _, c := range cases {
		got, at := lines(c.chunks...)
		if !slices.Equal(got, c.want) || at != c.at {
			t.Errorf("%s: lines %q standing on %q, want %q standing on %q", c.name, got, at, c.want, c.at)
		}
	}
}

func TestTermBounds(t *testing.T) {
	got, _ := lines(strings.Repeat("a", 5000) + "\r\n")
	if len(got) != 1 || got[0] != strings.Repeat("a", maxLine) {
		t.Fatalf("a long line is not cut at %d runes: %d lines", maxLine, len(got))
	}
	got, _ = lines("a\x1b[99999Cb\x1b[99999@\r\n")
	if !slices.Equal(got, []string{"a"}) {
		t.Fatalf("a cursor moved past the bound wrote %q", got)
	}
	got, _ = lines(strings.Repeat("a", maxLine-2) + "\x1b[5D\x1b[9@\r\n")
	if len(got) != 1 || len([]rune(got[0])) != maxLine {
		t.Fatalf("inserted blanks grew the line past %d runes", maxLine)
	}
	var tm term
	tm.feed([]byte("\x1b["+strings.Repeat(";", 100)), func(string) {})
	if len(tm.par) != maxParam {
		t.Fatalf("a parameter of %d bytes is kept, want %d", len(tm.par), maxParam)
	}
}
