package review

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// begun is a matcher on the shipped rules with one session begun, and the
// clock it reads.
func begun(t *testing.T, kind string, keys bool) (*Matcher, *clock) {
	t.Helper()
	c := &clock{}
	m := New(shipped(t), c.now)
	m.Begin(testUID, Session{Namespace: "org-a", Name: "s1", Kind: kind, Start: testStart, Keys: keys})
	return m, c
}

func press(m *Matcher, sym int) bool {
	found := m.Key(testUID, sym, true)
	m.Key(testUID, sym, false)
	return found
}

func TestFindingFromKeysAndTerminal(t *testing.T) {
	m, c := begun(t, accessv1.KindSSH, true)
	c.off = 5*time.Second + 900*time.Millisecond
	if !typeLine(m, testUID, "history -c") {
		t.Fatal("history -c typed made no finding")
	}
	typed := accessv1.ReviewFinding{
		ID: "history-wiped-5", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 5,
		Evidence: "keys", Source: "rule", Excerpt: "history -c", Action: "none",
	}
	if got := m.Findings(testUID); !reflect.DeepEqual(got, []accessv1.ReviewFinding{typed}) {
		t.Fatalf("findings %+v, want %+v", got, typed)
	}
	c.off = 6 * time.Second
	if m.Terminal(testUID, "1", []byte("eve@web-1:~$ history -c\r\n")) {
		t.Fatal("the echo of the typed line made a second finding")
	}
	c.off = 15 * time.Second
	if m.Terminal(testUID, "1", []byte("eve@web-1:~$ history -c\r\n")) {
		t.Fatal("the terminal 10 s after the typed line made a second finding")
	}
	c.off = 16 * time.Second
	if !m.Terminal(testUID, "1", []byte("eve@web-1:~$ history -c\r\n")) {
		t.Fatal("the terminal 11 s after the typed line made no finding")
	}
	printed := accessv1.ReviewFinding{
		ID: "history-wiped-16", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 16,
		Evidence: "terminal", Source: "rule", Excerpt: "eve@web-1:~$ history -c", Action: "none",
	}
	if got := m.Findings(testUID); !reflect.DeepEqual(got, []accessv1.ReviewFinding{typed, printed}) {
		t.Fatalf("findings %+v, want %+v and %+v", got, typed, printed)
	}
	if typeLine(m, testUID, "history -c") {
		t.Fatal("the same rule at the same second made a second finding")
	}
	if got := len(m.Findings(testUID)); got != 2 {
		t.Fatalf("%d findings, want 2", got)
	}
}

func TestFindingIsRedacted(t *testing.T) {
	m, _ := begun(t, accessv1.KindPod, true)
	typeLine(m, testUID, "history -c; export API_TOKEN=abc123")
	got := m.Findings(testUID)
	if len(got) != 1 || got[0].Excerpt != "history -c; export API_TOKEN=[redacted]" {
		t.Fatalf("findings %+v, want one with the value redacted", got)
	}
}

func TestKeyEditing(t *testing.T) {
	m, c := begun(t, accessv1.KindSSH, true)
	next := func(want bool, what string, keys ...int) {
		t.Helper()
		c.off += time.Second
		got := false
		for _, k := range keys {
			got = press(m, k) || got
		}
		if got != want {
			t.Fatalf("%s: found %v, want %v", what, got, want)
		}
	}
	typeKeys(m, testUID, "history -x")
	next(true, "backspace", symBackSpace, 'c', symReturn)

	typeKeys(m, testUID, "history -c")
	m.Key(testUID, symControlL, true)
	press(m, 'c')
	m.Key(testUID, symControlL, false)
	next(false, "control-c drops the line", symReturn)

	typeKeys(m, testUID, "history -c")
	m.Key(testUID, symControlR, true)
	press(m, 'U')
	m.Key(testUID, symControlR, false)
	next(false, "control-u drops the line", symReturn)

	typeKeys(m, testUID, "history -")
	m.Key(testUID, symAltL, true)
	press(m, 'x')
	m.Key(testUID, symAltL, false)
	m.Key(testUID, symAltR, true)
	press(m, 'c')
	m.Key(testUID, symAltR, false)
	typeKeys(m, testUID, "c")
	next(true, "a key with alt held is not text", symKPEnter)

	typeKeys(m, testUID, "history -")
	m.Key(testUID, 0xffe1, true) // Shift_L held types the same character
	press(m, 'c')
	m.Key(testUID, 0xffe1, false)
	next(true, "shift", symReturn)

	press(m, 0xe9)
	typeKeys(m, testUID, "é; history -c")
	next(true, "latin-1 and unicode keysyms", symReturn)
	got := m.Findings(testUID)
	if len(got) != 4 {
		t.Fatalf("%d findings, want 4", len(got))
	}
	for i, want := range []string{"history -c", "history -c", "history -c", "éé; history -c"} {
		if got[i].Excerpt != want {
			t.Errorf("finding %d reads %q, want %q", i, got[i].Excerpt, want)
		}
	}
}

func TestKeysNotRecorded(t *testing.T) {
	m, _ := begun(t, accessv1.KindSSH, false)
	if typeLine(m, testUID, "history -c") || len(m.Findings(testUID)) != 0 {
		t.Fatal("keys of a session whose keys are not recorded made a finding")
	}
	if !m.Terminal(testUID, "1", []byte("$ history -c\r\n")) {
		t.Fatal("the terminal of a session whose keys are not recorded made no finding")
	}
	other := New(shipped(t), nil)
	if other.Key(testUID, 'a', true) || other.Terminal(testUID, "1", []byte("$ history -c\r\n")) || other.Findings(testUID) != nil {
		t.Fatal("a session not begun is read")
	}
	if now := other.now(); now.Before(time.Now().Add(-time.Minute)) || now.After(time.Now().Add(time.Minute)) {
		t.Fatalf("a matcher without a clock reads %v", now)
	}
}

func TestSecretPromptSkipsTheNextLine(t *testing.T) {
	m, c := begun(t, accessv1.KindSSH, true)
	if m.Terminal(testUID, "1", []byte("eve@web-1:~$ sudo -k ls\r\n[sudo] password for eve: ")) {
		t.Fatal("a secret prompt made a finding")
	}
	if typeLine(m, testUID, "history -c") || len(m.Findings(testUID)) != 0 {
		t.Fatal("the line typed at a secret prompt was matched")
	}
	m.Terminal(testUID, "1", []byte("\r\nfile\r\neve@web-1:~$ "))
	c.off = 20 * time.Second
	if !typeLine(m, testUID, "history -c") {
		t.Fatal("the line after the answered prompt was skipped")
	}
	m.Terminal(testUID, "1", []byte("Enter PIN for token: "))
	c.off = 40 * time.Second
	if typeLine(m, testUID, "history -c") {
		t.Fatal("the line typed at a PIN prompt was matched")
	}
	c.off = 60 * time.Second
	if !typeLine(m, testUID, "history -c") {
		t.Fatal("the skip outlived the line it was for")
	}
	m.Terminal(testUID, "1", []byte("\r\n[sudo] password for eve: "))
	m.Key(testUID, symControlL, true)
	press(m, 'c')
	m.Key(testUID, symControlL, false)
	c.off = 80 * time.Second
	if !typeLine(m, testUID, "history -c") {
		t.Fatal("the line after a prompt abandoned with control-c was skipped")
	}
}

func TestKindAndStream(t *testing.T) {
	m, _ := begun(t, accessv1.KindDatabase, true)
	if typeLine(m, testUID, "history -c") {
		t.Fatal("a shell rule read a database session")
	}
	if !typeLine(m, testUID, "DROP DATABASE app;") {
		t.Fatal("a database rule did not read a database session")
	}
	if got := ruleIDs(m.Findings(testUID)); !slices.Equal(got, []string{"database-schema-dropped"}) {
		t.Fatalf("rules %v", got)
	}

	m, _ = begun(t, accessv1.KindSSH, true)
	if typeLine(m, testUID, "-----BEGIN OPENSSH PRIVATE KEY-----") {
		t.Fatal("a terminal rule read a typed line")
	}
	if !m.Terminal(testUID, "1", []byte("-----BEGIN OPENSSH PRIVATE KEY-----\r\n")) {
		t.Fatal("a terminal rule did not read the terminal")
	}
}

func TestBounds(t *testing.T) {
	m, c := begun(t, accessv1.KindSSH, true)
	for i := range accessv1.MaxFindings + 10 {
		c.off = time.Duration(i) * time.Second
		found := typeLine(m, testUID, "history -c")
		if found != (i < accessv1.MaxFindings) {
			t.Fatalf("line %d found %v", i, found)
		}
	}
	got := m.Findings(testUID)
	if len(got) != accessv1.MaxFindings || got[len(got)-1].ID != fmt.Sprintf("history-wiped-%d", accessv1.MaxFindings-1) {
		t.Fatalf("%d findings, want the first %d", len(got), accessv1.MaxFindings)
	}

	m, c = begun(t, accessv1.KindSSH, true)
	c.off = -5 * time.Second
	typeLine(m, testUID, "history -c")
	if got := m.Findings(testUID); len(got) != 1 || got[0].OffsetSeconds != 0 || got[0].ID != "history-wiped-0" {
		t.Fatalf("a clock before the start reads %+v", got)
	}

	// The bound counts live streams only (ACC-202): the terminals of nine
	// tunnels one after another are all read, each freed when its tunnel ends.
	key := []byte("-----BEGIN RSA PRIVATE KEY-----\r\n")
	for i := range maxStreams + 1 {
		c.off = time.Duration(i+1) * time.Minute
		if m.Full(testUID) || !m.Terminal(testUID, fmt.Sprintf("typescript-%d", i), key) {
			t.Fatalf("the terminal of tunnel %d of %d one after another was not read", i+1, maxStreams+1)
		}
		m.Cut(testUID)
	}
	for i := range maxStreams {
		m.Terminal(testUID, fmt.Sprintf("s%d", i), []byte("ok\r\n"))
	}
	if !m.Full(testUID) {
		t.Fatalf("%d live streams are not Full", maxStreams)
	}
	c.off = 20 * time.Minute
	if m.Terminal(testUID, "s8", key) {
		t.Fatal("a new stream was read while eight are live")
	}
	if !m.Terminal(testUID, "s7", key) {
		t.Fatal("a live stream was not read")
	}
	m.Terminal(testUID, "s6", key[:20])
	m.Cut(testUID)
	c.off = 21 * time.Minute
	if m.Full(testUID) || !m.Terminal(testUID, "s6", key[20:]) {
		t.Fatal("the last chunk of a stream of the tunnel that ended was not read with its line, or its streams are still live")
	}

	typeKeys(m, testUID, string(make([]rune, maxLine+10)))
	if got := len(m.m[testUID].line); got != 0 {
		t.Fatalf("control characters typed are text: %d", got)
	}
	for range maxLine + 10 {
		m.Key(testUID, 'a', true)
	}
	if got := len(m.m[testUID].line); got != maxLine {
		t.Fatalf("a typed line holds %d runes, want %d", got, maxLine)
	}
}

func TestBeginAndForget(t *testing.T) {
	m, c := begun(t, accessv1.KindSSH, true)
	typeKeys(m, testUID, "history -")
	m.Begin(testUID, Session{Kind: accessv1.KindDatabase, Start: testStart, Keys: true})
	typeKeys(m, testUID, "c")
	if !press(m, symReturn) {
		t.Fatal("a second Begin dropped the session's state")
	}
	typeKeys(m, testUID, "echo ") // a line half typed, and a key held, as the tunnel drops
	m.Key(testUID, symControlL, true)
	m.Cut(testUID)
	m.Cut("not-begun")
	c.off = time.Minute
	typeKeys(m, testUID, "history -c")
	if !press(m, symReturn) || len(m.Findings(testUID)) != 2 {
		t.Fatalf("a cut kept the line or the key held: %+v", m.Findings(testUID))
	}
	m.Forget(testUID)
	if m.Findings(testUID) != nil {
		t.Fatal("a forgotten session keeps its findings")
	}
	if m.Key(testUID, 'a', true) {
		t.Fatal("a forgotten session is read")
	}
}
