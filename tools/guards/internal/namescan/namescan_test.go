package namescan

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"strings"
	"testing"
)

func std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
func raw(s string) string { return base64.RawStdEncoding.EncodeToString([]byte(s)) }
func url(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }

func gzipped(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func total(found map[string]int) int {
	n := 0
	for _, c := range found {
		n += c
	}
	return n
}

// cleanDoc is a cloud-config that names neither word, in every shape the
// known answers take: a checksum line, words that start like the two, base64
// of generic text (padded, short, unpadded, joined to a key, a path or
// letters, of bytes that are not printable, of the URL alphabet) and a block
// of pseudo-random bytes in base64 folded over lines.
func cleanDoc() string {
	var r []byte
	x := uint64(7)
	for i := 0; i < 600; i++ {
		x = x*6364136223846793005 + 1442695040888963407
		r = append(r, byte(x>>56))
	}
	noise := std(string(r))
	folded := ""
	for len(noise) > 64 {
		folded += "      " + noise[:64] + "\n"
		noise = noise[64:]
	}
	folded += "      " + noise + "\n"
	return "#cloud-config\n" +
		"write_files:\n" +
		"  - path: /etc/node-content/SHA256SUMS\n    content: |\n" +
		"      e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  /var/tmp/node-content/content.tar.gz\n" +
		"  - path: /etc/node-content/notes\n    content: |\n      catalog operational opening ovals\n" +
		"  - path: /etc/x\n    encoding: b64\n    content: " + std("name: generic\n") + "\n" +
		"  - path: /etc/noise\n    encoding: b64\n    content: |\n" + folded +
		"runcmd:\n" +
		"  - [env, ID=" + raw("pull-bot") + ", KEY=" + std("short") + "]\n" +
		"  - [ls, /srv/" + raw("generic-name") + "/x, key" + std("operational") + "]\n" +
		"  - [true, " + std("\x00\x01\xffgeneric bytes\x00\xfe") + ", " + url("id? generic value") + "]\n" +
		"  - [poweroff]\n"
}

type known struct{ class, name, value string }

// knownAnswers are the values the search must find, each naming one word once.
// The classes short, unpadded, joined and binary are the four holes the
// reviews of pull requests 11242 and 11245 found in the first search.
func knownAnswers(t *testing.T) []known {
	return []known{
		{"plain", "a name as it reads", "owner: OpenOva"},
		{"plain", "a separator inside", "registry: cata-lyst"},
		{"encoded", "base64 of a line", std("name: openova\n")},
		{"encoded", "the URL alphabet", url("id? catalyst")},
		{"encoded", "gzip in base64", gzipped(t, "registry: Catalyst-mirror\n")},
		{"encoded", "base64 inside base64", std(std("openova-bot:token"))},
		{"encoded", "a run that does not decode, inside a decoding", std("id: !!openova!!~\n")},
		{"short", "the word alone, padded", std("openova")},
		{"short", "the other word alone, padded", std("catalyst")},
		{"short", "after a key", "id=" + std("OpenOva")},
		{"unpadded", "the word alone", raw("openova")},
		{"unpadded", "the other word alone", raw("catalyst")},
		{"unpadded", "with text after it", raw("openova") + "rest"},
		{"joined", "after a key", "name=" + raw("openova")},
		{"joined", "after a path, off the alignment", "a/" + std("foé openova")},
		{"joined", "before a separator", std("catalyst") + ":rest"},
		{"joined", "inside a path", "/srv/" + raw("cata_lyst") + "/x"},
		{"joined", "glued to letters", "key" + std("openova")},
		{"binary", "amid bytes that are not printable", std("\x00\x01\xffopenova\x00\xfe")},
		{"binary", "another letter case and a separator", std("\xfe\xffCaTa.LyST\x80")},
		{"binary", "an encoded name inside bytes that are not printable", std("\x00\xff\x01" + std("catalyst registry") + "\x00\x02")},
	}
}

// The known answers are the cases they are named for: a known answer that no
// longer is one proves nothing.
func TestTheKnownAnswersAreTheCasesTheyName(t *testing.T) {
	if v := url("id? catalyst"); !strings.ContainsAny(v, "-_") {
		t.Errorf("the URL-alphabet case %q has no character of that alphabet", v)
	}
	for _, w := range []string{"openova", "catalyst"} {
		if v := std(w); len(v) >= 16 {
			t.Errorf("the short case %q is not shorter than 16 characters", v)
		}
		if v := raw(w); len(v)%4 == 0 {
			t.Errorf("the unpadded case %q would need no padding", v)
		}
	}
	if v := std("foé openova"); strings.IndexAny(v, "+/")%4 == 3 || !strings.ContainsAny(v, "+/") {
		t.Errorf("the path case %q has no / or + off the alignment, so a run after it would be aligned", v)
	}
	if b, err := base64.RawStdEncoding.DecodeString(raw("openova") + "rest"); err != nil || isPrintable(b) {
		t.Errorf("the case with text after it decodes to printable text (%q, %v)", b, err)
	}
	for _, v := range []string{std("\x00\x01\xffopenova\x00\xfe"), std("\xfe\xffCaTa.LyST\x80"), std("\x00\xff\x01" + std("catalyst registry") + "\x00\x02")} {
		if b, err := base64.StdEncoding.DecodeString(v); err != nil || isPrintable(b) {
			t.Errorf("the binary case %q decodes to printable text (%v)", v, err)
		}
	}
}

func TestACleanTextFindsNothing(t *testing.T) {
	if found := Occurrences(cleanDoc()); len(found) != 0 {
		t.Errorf("the clean text: %v", found)
	}
}

// Each known answer is found exactly once, alone and planted in the clean text.
func TestEveryKnownAnswerIsFoundOnceAloneAndPlanted(t *testing.T) {
	clean := cleanDoc()
	for _, k := range knownAnswers(t) {
		t.Run(k.class+"/"+k.name, func(t *testing.T) {
			if found := Occurrences(k.value); total(found) != 1 {
				t.Errorf("alone, %q: %d occurrences %v, want 1", k.value, total(found), found)
			}
			planted := strings.Replace(clean, "write_files:\n", "write_files:\n  - path: /etc/planted\n    content: "+k.value+"\n", 1)
			if found := Occurrences(planted); total(found) != 1 {
				t.Errorf("planted, %q: %d occurrences %v, want 1", k.value, total(found), found)
			}
		})
	}
}

// A value decoded from more than one candidate (a line of a folded value and
// the value joined, a run of one alphabet inside one of the other) counts once;
// two values that each name a word count twice.
func TestOneValueCountsOnceAndTwoCountTwice(t *testing.T) {
	long := std(strings.Repeat("a line of the file\n", 6) + "owner: open_ova\n")
	folded := ""
	for len(long) > 60 {
		folded += "      " + long[:60] + "\n"
		long = long[60:]
	}
	folded += "      " + long + "\n"
	cases := []struct {
		name, text string
		want       int
	}{
		{"a value folded over lines", "content: |\n" + folded, 1},
		{"two values side by side", std("openova") + " " + std("openova"), 2},
		{"two values joined by a path", "/srv/" + raw("openova") + "/" + raw("catalyst") + "/x", 2},
		{"a value inside a value and the inner value again", std("x "+std("catalyst")+" y") + " " + std("catalyst"), 2},
	}
	for _, c := range cases {
		if found := Occurrences(c.text); total(found) != c.want {
			t.Errorf("%s: %d occurrences %v, want %d", c.name, total(found), found, c.want)
		}
	}
}
