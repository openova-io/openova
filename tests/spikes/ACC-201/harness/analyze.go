package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------- screen stream: key instructions ----------

type keyEvent struct {
	sym     int
	pressed bool
	ts      int64 // guacd clock, ms
}

func readKeys(path string) ([]keyEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	var out []keyEvent
	for {
		ins, err := readInstruction(r)
		if err != nil {
			break
		}
		if ins[0] != "key" || len(ins) < 3 {
			continue
		}
		sym, _ := strconv.Atoi(ins[1])
		var ts int64
		if len(ins) > 3 {
			ts, _ = strconv.ParseInt(ins[3], 10, 64)
		}
		out = append(out, keyEvent{sym: sym, pressed: ins[2] == "1", ts: ts})
	}
	return out, nil
}

type keyLine struct {
	text  string
	first int64 // ts of the first key of the line
}

// rebuildLines applies the stated rule: printable characters append, BackSpace removes,
// Return ends the line; every other key is ignored. Printable keys pressed while Control
// or Alt is held are chords, not text, and are skipped.
func rebuildLines(evs []keyEvent) []keyLine {
	var out []keyLine
	var cur []rune
	var first int64
	mods := map[int]bool{}
	for _, e := range evs {
		if e.sym >= 0xffe1 && e.sym <= 0xffee { // Shift, Control, Meta, Alt, Super, Hyper
			mods[e.sym] = e.pressed
			continue
		}
		if !e.pressed {
			continue
		}
		chord := mods[0xffe3] || mods[0xffe4] || mods[0xffe9] || mods[0xffea]
		if first == 0 {
			first = e.ts
		}
		switch {
		case e.sym == 0xff0d || e.sym == 0xff8d:
			out = append(out, keyLine{text: string(cur), first: first})
			cur, first = nil, 0
		case e.sym == 0xff08:
			if len(cur) > 0 {
				cur = cur[:len(cur)-1]
			}
		case chord:
		case e.sym >= 0x20 && e.sym <= 0x7e, e.sym >= 0xa0 && e.sym <= 0xff:
			cur = append(cur, rune(e.sym))
		case e.sym >= 0x01000000:
			cur = append(cur, rune(e.sym-0x01000000))
		}
	}
	if len(cur) > 0 {
		out = append(out, keyLine{text: string(cur), first: first})
	}
	return out
}

// ---------- typescript stream ----------

type chunk struct {
	t    float64 // seconds since the typescript start
	data []byte
}

func readTypescript(path string) ([]chunk, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	const head = "[BEGIN TYPESCRIPT]\n"
	body := data
	if strings.HasPrefix(string(body), head) {
		body = body[len(head):]
	}
	tf, err := os.Open(path + ".timing")
	if err != nil {
		return nil, 0, err
	}
	defer tf.Close()
	var out []chunk
	var t float64
	off := 0
	sc := bufio.NewScanner(tf)
	for sc.Scan() {
		var d float64
		var n int
		if _, err := fmt.Sscanf(sc.Text(), "%f %d", &d, &n); err != nil {
			continue
		}
		t += d
		if off+n > len(body) {
			n = len(body) - off
		}
		out = append(out, chunk{t: t, data: body[off : off+n]})
		off += n
	}
	return out, len(body) - off, nil // trailing bytes not covered by timing (the footer)
}

type termLine struct {
	text string
	t    float64
}

// term is a one-line terminal emulator: enough of the cursor and erase sequences that
// readline uses (CR, BS, CSI P @ K C D G X) to turn the stream into the lines a viewer saw.
type term struct {
	line  []rune
	col   int
	lines []termLine
	esc   []byte
	state int // 0 text, 1 ESC, 2 CSI, 3 OSC, 4 ESC + one char
	pend  []byte
	now   float64
}

func (m *term) commit() {
	m.lines = append(m.lines, termLine{text: strings.TrimRight(string(m.line), " "), t: m.now})
	m.line, m.col = nil, 0
}

func (m *term) put(r rune) {
	for len(m.line) < m.col {
		m.line = append(m.line, ' ')
	}
	if m.col < len(m.line) {
		m.line[m.col] = r
	} else {
		m.line = append(m.line, r)
	}
	m.col++
}

func csiN(p string, def int) int {
	p = strings.TrimLeft(p, "?")
	if i := strings.IndexByte(p, ';'); i >= 0 {
		p = p[:i]
	}
	n, err := strconv.Atoi(p)
	if err != nil || n == 0 {
		return def
	}
	return n
}

func (m *term) csi(final byte, p string) {
	switch final {
	case 'P':
		n := csiN(p, 1)
		if m.col < len(m.line) {
			end := m.col + n
			if end > len(m.line) {
				end = len(m.line)
			}
			m.line = append(m.line[:m.col], m.line[end:]...)
		}
	case '@':
		n := csiN(p, 1)
		if m.col <= len(m.line) {
			ins := []rune(strings.Repeat(" ", n))
			m.line = append(m.line[:m.col], append(ins, m.line[m.col:]...)...)
		}
	case 'K':
		switch csiN(p, 0) {
		case 0:
			if m.col < len(m.line) {
				m.line = m.line[:m.col]
			}
		case 2:
			m.line = nil
		}
	case 'X':
		for i := 0; i < csiN(p, 1) && m.col+i < len(m.line); i++ {
			m.line[m.col+i] = ' '
		}
	case 'C':
		m.col += csiN(p, 1)
	case 'D':
		m.col -= csiN(p, 1)
		if m.col < 0 {
			m.col = 0
		}
	case 'G':
		m.col = csiN(p, 1) - 1
	case 'H', 'J':
		if len(m.line) > 0 {
			m.commit()
		}
		m.line, m.col = nil, 0
	}
}

func (m *term) feed(b []byte, t float64) {
	m.now = t
	for _, c := range b {
		switch m.state {
		case 1:
			switch c {
			case '[':
				m.state, m.esc = 2, m.esc[:0]
			case ']':
				m.state = 3
			case '(', ')', '#':
				m.state = 4
			default:
				m.state = 0
			}
			continue
		case 2:
			if c >= 0x40 && c <= 0x7e {
				m.csi(c, string(m.esc))
				m.state = 0
			} else {
				m.esc = append(m.esc, c)
			}
			continue
		case 3:
			if c == 0x07 || c == '\\' {
				m.state = 0
			}
			continue
		case 4:
			m.state = 0
			continue
		}
		switch {
		case c == 0x1b:
			m.state = 1
		case c == '\r':
			m.col = 0
		case c == '\n':
			m.commit()
		case c == '\b':
			if m.col > 0 {
				m.col--
			}
		case c == '\t':
			m.col = (m.col/8 + 1) * 8
		case c < 0x20 || c == 0x7f:
		case c < 0x80:
			m.put(rune(c))
		default:
			m.pend = append(m.pend, c)
			if utf8.FullRune(m.pend) {
				r, _ := utf8.DecodeRune(m.pend)
				m.put(r)
				m.pend = m.pend[:0]
			}
		}
	}
}

// current returns the line in progress (what sits at the cursor row now).
func (m *term) current() string { return strings.TrimRight(string(m.line), " ") }

var ansi = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07]*\x07|[()#].|.)`)

// naiveLines strips escape sequences and control bytes without emulating the cursor.
func naiveLines(all []byte) []string {
	s := ansi.ReplaceAllString(string(all), "")
	s = strings.NewReplacer("\r\n", "\n", "\r", "", "\b", "").Replace(s)
	return strings.Split(s, "\n")
}

// ---------- redaction ----------

var (
	reKey    = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`)
	reCard   = regexp.MustCompile(`\b(?:\d[ -]?){12,18}\d\b`)
	rePrompt = regexp.MustCompile(`(?i)(password|passphrase|passcode|pin)[^:]*:\s*$`)
)

func luhn(s string) bool {
	var d []int
	for _, r := range s {
		if r >= '0' && r <= '9' {
			d = append(d, int(r-'0'))
		}
	}
	sum := 0
	for i := 0; i < len(d); i++ {
		v := d[len(d)-1-i]
		if i%2 == 1 {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
	}
	return len(d) >= 13 && sum%10 == 0
}

type redStats struct {
	Keys, Cards, CardsNoLuhn, Passwords int
}

func redactText(s string, st *redStats) string {
	st.Keys += len(reKey.FindAllString(s, -1))
	s = reKey.ReplaceAllString(s, "[redacted private key]")
	st.CardsNoLuhn += len(reCard.FindAllString(s, -1))
	return reCard.ReplaceAllStringFunc(s, func(m string) string {
		if luhn(m) {
			st.Cards++
			return "[redacted card number]"
		}
		return m
	})
}

// ---------- rules ----------

type rule struct {
	id, behaviour, pattern string
}

var rules = []rule{
	{"audit-log-cleared", "log-cleared", `{A}(truncate\s+-s\s*0\s+/var/log/|shred\s+.*\.bash_history|rm\s+(-\S+\s+)*/var/log/)`},
	{"history-wiped", "history-wiped", `{A}(history\s+-c\b|unset\s+HISTFILE\b|export\s+HISTFILE=/dev/null)`},
	{"security-agent-stopped", "security-agent-stopped", `{A}(sudo\s+)?systemctl\s+(stop|disable|mask)\s+\S*(falcon|auditd|crowdstrike|sentinel|wazuh|osquery)`},
	{"admin-created", "admin-created", `{A}(sudo\s+)?(useradd|adduser|usermod)\b.*\b(sudo|wheel|admin)\b`},
	{"credentials-dumped", "credentials-dumped", `/etc/shadow\b|\.aws/credentials\b|\bsecretsdump\b`},
	{"bulk-copy-out", "bulk-copy-out", `{A}(scp|rsync|rclone)\s+.*\S+@[\w.-]+:`},
	{"cluster-secrets-read", "cluster-secrets-read", `{A}kubectl\s+get\s+secrets?\b`},
	{"persistence", "persistence", `{A}crontab\s+-(\s|$)|>>\s*/etc/cron|systemctl\s+enable\b`},
	{"tool-download", "tool-download", `{A}(curl|wget)\s+.*https?://`},
	{"reverse-shell", "reverse-shell", `/dev/tcp/|\bnc(at)?\s+(-\S+\s+)*-e\b|\bsocat\b.*exec:`},
}

const (
	anchorWritten = `(^|[;&|(]\s*)`
	anchorPrompt  = `(^|[;&|(]\s*|[$#]\s+)`
)

func compile(anchor string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(rules))
	for i, r := range rules {
		out[i] = regexp.MustCompile(strings.ReplaceAll(r.pattern, "{A}", anchor))
	}
	return out
}

func fired(res []*regexp.Regexp, lines []string) map[string]bool {
	hit := map[string]bool{}
	for i, re := range res {
		for _, l := range lines {
			if re.MatchString(l) {
				hit[rules[i].behaviour] = true
			}
		}
	}
	return hit
}

type score struct {
	TP, FP, FN    int
	Precision     float64
	Recall        float64
	FlaggedBenign []int
	Missed        []int
}

func evaluate(ss []session, hits map[int]map[string]bool) score {
	var s score
	for _, x := range ss {
		h := hits[x.N]
		if x.Behaviour != "" {
			if h[x.Behaviour] {
				s.TP++
			} else {
				s.FN++
				s.Missed = append(s.Missed, x.N)
			}
			for b := range h {
				if b != x.Behaviour {
					s.FP++
				}
			}
		} else if len(h) > 0 {
			s.FP++
			s.FlaggedBenign = append(s.FlaggedBenign, x.N)
		}
	}
	if s.TP+s.FP > 0 {
		s.Precision = float64(s.TP) / float64(s.TP+s.FP)
	}
	s.Recall = float64(s.TP) / float64(s.TP+s.FN)
	return s
}

// ---------- driver ----------

func ranLines(root string) ([][]string, error) {
	b, err := os.ReadFile(filepath.Join(root, "home", "ran.log"))
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.HasPrefix(l, "--- start ") {
			out = append(out, nil)
			continue
		}
		out[len(out)-1] = append(out[len(out)-1], l)
	}
	return out, nil
}

func analyze(root string) error {
	mb, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return err
	}
	var ss []session
	if err := json.Unmarshal(mb, &ss); err != nil {
		return err
	}
	ran, err := ranLines(root)
	if err != nil {
		return err
	}
	if len(ran) < len(ss) {
		return fmt.Errorf("ran log has %d sessions, manifest %d", len(ran), len(ss))
	}
	ran = ran[:len(ss)] // a later stress session (21) appends its own block
	rw, rp := compile(anchorWritten), compile(anchorPrompt)
	hitsKeys, hitsTermW, hitsTermP, hitsUnion := map[int]map[string]bool{}, map[int]map[string]bool{}, map[int]map[string]bool{}, map[int]map[string]bool{}
	var totalRan, keysDiffer, termFound, naiveFound, extraKeyLines int
	var tsBytes int
	var tsDur time.Duration
	var maxSkew float64
	var red redStats
	pwLeakKeys, pwLeakTerm := 0, 0
	const fakePassword = "Tr0ub4dor&3"
	for i, s := range ss {
		dir := filepath.Join(root, "rec")
		evs, err := readKeys(filepath.Join(dir, fmt.Sprintf("screen-%d", s.N)))
		if err != nil {
			return err
		}
		kl := rebuildLines(evs)
		start := time.Now()
		chunks, footer, err := readTypescript(filepath.Join(dir, fmt.Sprintf("typescript-%d", s.N)))
		if err != nil {
			return err
		}
		m := &term{}
		var all []byte
		type snap struct {
			t   float64
			cur string
		}
		var snaps []snap
		for _, c := range chunks {
			m.feed(c.data, c.t)
			all = append(all, c.data...)
			snaps = append(snaps, snap{c.t, m.current()})
		}
		if len(m.line) > 0 {
			m.commit()
		}
		tsDur += time.Since(start)
		tsBytes += len(all)
		_ = footer

		// (a) typed lines against what the shell ran
		var keyTexts []string
		used := make([]bool, len(kl))
		for _, r := range ran[i] {
			totalRan++
			ok := false
			for j, k := range kl {
				if !used[j] && k.text == r {
					used[j], ok = true, true
					break
				}
			}
			if !ok {
				keysDiffer++
				fmt.Printf("  (a) session %2d [%s]: keys %q, shell ran %q\n", s.N, s.Edit, nearest(kl, used), r)
			}
		}
		for j, k := range kl {
			keyTexts = append(keyTexts, k.text)
			if !used[j] {
				extraKeyLines++
			}
		}

		// (b) terminal text: emulated and naive
		var termTexts []string
		for _, l := range m.lines {
			termTexts = append(termTexts, l.text)
		}
		naive := naiveLines(all)
		for _, r := range ran[i] {
			if contains(termTexts, "$ "+r) {
				termFound++
			} else {
				fmt.Printf("  (b) session %2d: emulated terminal lacks %q\n", s.N, r)
			}
			if contains(naive, "$ "+r) {
				naiveFound++
			}
		}

		// alignment of the two clocks: first printable key against its echo after the first prompt
		var offset float64
		if len(kl) > 0 && len(evs) > 0 {
			if p := strings.Index(string(all), "$ "); p >= 0 {
				echoAt := byteTime(chunks, p+2)
				var k0 int64
				for _, e := range evs {
					if e.pressed && e.sym >= 0x20 && e.sym <= 0x7e {
						k0 = e.ts
						break
					}
				}
				offset = float64(k0)/1000 - echoAt
				// skew check: every Return press against the next CR LF in the stream
				for _, e := range evs {
					if e.pressed && e.sym == 0xff0d {
						kt := float64(e.ts)/1000 - offset
						nt := nextNewlineAfter(chunks, kt)
						if nt < 0 {
							continue
						}
						if nt-kt > 0.5 {
							fmt.Printf("  (b) session %2d: Return at %.3fs, next newline at %.3fs\n", s.N, kt, nt)
						}
						if nt-kt > maxSkew {
							maxSkew = nt - kt
						}
					}
				}
			}
		}

		// (c) redaction
		termJoined := redactText(strings.Join(termTexts, "\n"), &red)
		termRed := strings.Split(termJoined, "\n")
		var keysRed []string
		for _, k := range kl {
			t := float64(k.first)/1000 - offset
			cur := ""
			for _, sn := range snaps {
				if sn.t <= t {
					cur = sn.cur
				}
			}
			if rePrompt.MatchString(cur) {
				red.Passwords++
				keysRed = append(keysRed, "[redacted after password prompt]")
				continue
			}
			keysRed = append(keysRed, redactText(k.text, &red))
		}
		if contains(keysRed, fakePassword) || strings.Contains(strings.Join(keysRed, "\n"), fakePassword) {
			pwLeakKeys++
		}
		if strings.Contains(termJoined, fakePassword) {
			pwLeakTerm++
		}
		if strings.Contains(strings.Join(keyTexts, "\n"), fakePassword) {
			fmt.Printf("  (c) session %2d: the raw keys stream holds the password typed at the prompt\n", s.N)
		}

		// (d) rules
		hitsKeys[s.N] = fired(rw, keysRed)
		hitsTermW[s.N] = fired(rw, termRed)
		hitsTermP[s.N] = fired(rp, termRed)
		u := map[string]bool{}
		for b := range hitsKeys[s.N] {
			u[b] = true
		}
		for b := range hitsTermP[s.N] {
			u[b] = true
		}
		hitsUnion[s.N] = u
	}
	fmt.Printf("(a) shell lines %d; typed-line rebuild differs on %d (%.1f per 20); key lines the shell did not run as typed %d\n",
		totalRan, keysDiffer, float64(keysDiffer)*20/float64(totalRan), extraKeyLines)
	fmt.Printf("(b) emulated terminal recovers %d/%d shell lines, naive strip %d/%d; %d bytes in %s; max Return-to-newline skew after alignment %.3fs\n",
		termFound, totalRan, naiveFound, totalRan, tsBytes, tsDur, maxSkew)
	fmt.Printf("(c) private-key blocks %d, card numbers %d (pattern alone %d), key lines after a password prompt %d; password left in keys %d, in terminal %d\n",
		red.Keys, red.Cards, red.CardsNoLuhn, red.Passwords, pwLeakKeys, pwLeakTerm)
	out := map[string]score{
		"keys, anchors as written":        evaluate(ss, hitsKeys),
		"terminal, anchors as written":    evaluate(ss, hitsTermW),
		"terminal, prompt-aware anchors":  evaluate(ss, hitsTermP),
		"keys or terminal (prompt-aware)": evaluate(ss, hitsUnion),
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := out[k]
		fmt.Printf("(d) %-34s TP %2d FP %d FN %d precision %.2f recall %.2f missed %v benign flagged %v\n",
			k, v.TP, v.FP, v.FN, v.Precision, v.Recall, v.Missed, v.FlaggedBenign)
	}
	return nil
}

func nearest(kl []keyLine, used []bool) string {
	for j, k := range kl {
		if !used[j] {
			return k.text
		}
	}
	return ""
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func byteTime(chunks []chunk, pos int) float64 {
	off := 0
	for _, c := range chunks {
		if pos < off+len(c.data) {
			return c.t
		}
		off += len(c.data)
	}
	return 0
}

func nextNewlineAfter(chunks []chunk, t float64) float64 {
	for _, c := range chunks {
		if c.t >= t && strings.Contains(string(c.data), "\r\n") {
			return c.t
		}
	}
	return -1
}
