package review

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The bounds of one session's review: the terminal streams live at once, and
// how many seconds apart a typed and a printed match of one rule may stand and
// still be one finding (a command typed, and then echoed by the terminal). A
// stream is live from its first chunk until its tunnel ends; a session that
// holds maxStreams live streams is Full, and the broker refuses it a new tunnel
// rather than relay a terminal no one reads.
const (
	maxStreams = 8
	sameWithin = 10
)

// The keysyms a session's keys are rebuilt from.
const (
	symBackSpace = 0xff08
	symReturn    = 0xff0d
	symKPEnter   = 0xff8d
	symModFirst  = 0xffe1 // Shift_L
	symModLast   = 0xffee // Hyper_R
	symControlL  = 0xffe3
	symControlR  = 0xffe4
	symAltL      = 0xffe9
	symAltR      = 0xffea
	symUnicode   = 0x01000000
)

// Session is what the matcher needs of a session.
type Session struct {
	Namespace string
	Name      string
	Kind      string
	// Start is when the session started; a finding's offset counts from it.
	Start time.Time
	// Keys is set when the session's keys are recorded; only then are the
	// lines it types read.
	Keys bool
}

// Matcher holds the review of every session the controller relays: the line
// being typed, the terminal's lines and the findings so far. It keeps them in
// memory only; the reconciler records each finding in the session's status.
// Its lock guards only the set of sessions; each session's review has a lock
// of its own, so a long terminal chunk of one session never holds up the keys
// another session relays.
type Matcher struct {
	rules *Rules
	now   func() time.Time
	mu    sync.Mutex
	m     map[types.UID]*state
}

type state struct {
	Session
	mu       sync.Mutex
	line     []rune
	mods     map[int]bool
	prompted bool
	terms    map[string]*term // the live streams
	old      map[string]*term // the streams of the tunnel that ended last, whose last chunks may still come
	found    []accessv1.ReviewFinding
}

// New is a matcher on the rules; now is the clock a finding's offset is read
// from.
func New(rules *Rules, now func() time.Time) *Matcher {
	if now == nil {
		now = time.Now
	}
	return &Matcher{rules: rules, now: now, m: map[types.UID]*state{}}
}

// Rules is the rule file the matcher reads with.
func (m *Matcher) Rules() *Rules { return m.rules }

// Begin starts the review of a session; a session already begun keeps its
// state.
func (m *Matcher) Begin(uid types.UID, s Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m[uid] == nil {
		m.m[uid] = &state{Session: s, mods: map[int]bool{}, terms: map[string]*term{}, old: map[string]*term{}}
	}
}

// Forget drops a session's review.
func (m *Matcher) Forget(uid types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, uid)
}

// get is the session's review, locked, or nil; the caller unlocks it.
func (m *Matcher) get(uid types.UID) *state {
	m.mu.Lock()
	st := m.m[uid]
	m.mu.Unlock()
	if st != nil {
		st.mu.Lock()
	}
	return st
}

// Cut drops the line being typed and the modifier keys held: the tunnel that
// carried them ended, so a key released or a line typed after it was never
// relayed. It frees the live streams too: a session has one tunnel at a time,
// so every live stream was the ended tunnel's. Their last chunks, sealed after
// the tunnel ended, are still read until the next tunnel ends, but no longer
// count as live. The findings and a secret prompt stay.
func (m *Matcher) Cut(uid types.UID) {
	if st := m.get(uid); st != nil {
		st.line, st.mods = st.line[:0], map[int]bool{}
		st.old, st.terms = st.terms, map[string]*term{}
		st.mu.Unlock()
	}
}

// Full reports whether a session holds maxStreams live streams, so that a
// new stream would not be read: the broker refuses such a session a new
// tunnel, and nothing it prints is ever left unreviewed in silence.
func (m *Matcher) Full(uid types.UID) bool {
	if st := m.get(uid); st != nil {
		defer st.mu.Unlock()
		return len(st.terms) >= maxStreams
	}
	return false
}

// Findings are the session's findings so far, oldest first.
func (m *Matcher) Findings(uid types.UID) []accessv1.ReviewFinding {
	if st := m.get(uid); st != nil {
		defer st.mu.Unlock()
		return slices.Clone(st.found)
	}
	return nil
}

// Key reads one key event a session sent, by its keysym, and reports whether
// it ended a line that made a new finding. A key typed with Control or Alt
// held is not text; Control-C and Control-U drop the line, and Control-C also
// abandons a secret prompt, so the line after it is read again. The line typed
// after the terminal asked for a secret is neither matched nor kept.
func (m *Matcher) Key(uid types.UID, sym int, pressed bool) bool {
	st := m.get(uid)
	if st == nil {
		return false
	}
	defer st.mu.Unlock()
	if !st.Keys {
		return false
	}
	if sym >= symModFirst && sym <= symModLast {
		if pressed {
			st.mods[sym] = true
		} else {
			delete(st.mods, sym)
		}
		return false
	}
	if !pressed {
		return false
	}
	control := st.mods[symControlL] || st.mods[symControlR]
	switch {
	case control || st.mods[symAltL] || st.mods[symAltR]:
		if control && (sym == 'c' || sym == 'C' || sym == 'u' || sym == 'U') {
			st.line = st.line[:0]
		}
		if control && (sym == 'c' || sym == 'C') {
			st.prompted = false
		}
	case sym == symReturn || sym == symKPEnter:
		line := string(st.line)
		st.line = st.line[:0]
		if st.prompted {
			st.prompted = false
			return false
		}
		return m.match(st, line, true)
	case sym == symBackSpace:
		if len(st.line) > 0 {
			st.line = st.line[:len(st.line)-1]
		}
	case sym >= 0x20 && sym <= 0x7e, sym >= 0xa0 && sym <= 0xff:
		st.add(rune(sym))
	case sym > symUnicode && sym <= symUnicode+0x10ffff:
		st.add(rune(sym - symUnicode))
	}
	return false
}

func (st *state) add(r rune) {
	if len(st.line) < maxLine {
		st.line = append(st.line, r)
	}
}

// Terminal reads bytes a session's terminal stream printed and reports
// whether a line they ended made a new finding. When the line the terminal
// stands on at the end asks for a secret, the next line typed is skipped. A
// new stream while maxStreams are live is not read: see Full.
func (m *Matcher) Terminal(uid types.UID, stream string, b []byte) bool {
	st := m.get(uid)
	if st == nil {
		return false
	}
	defer st.mu.Unlock()
	t := st.terms[stream]
	if t == nil {
		t = st.old[stream]
	}
	if t == nil {
		if len(st.terms) >= maxStreams {
			return false
		}
		t = &term{}
		st.terms[stream] = t
	}
	found := false
	t.feed(b, func(line string) {
		found = m.match(st, line, false) || found
	})
	st.prompted = m.rules.prompted(t.current())
	return found
}

// match records a finding for every rule the line matches, and reports
// whether there was one. A rule that already found the same line through the
// other stream within sameWithin seconds makes no second finding.
func (m *Matcher) match(st *state, line string, typed bool) bool {
	if line == "" {
		return false
	}
	off := int64(max(m.now().Sub(st.Start), 0) / time.Second)
	ev := EvidenceTerminal
	if typed {
		ev = EvidenceTyped
	}
	found := false
	for _, u := range m.rules.rules {
		if len(st.found) >= accessv1.MaxFindings {
			break
		}
		if !u.applies(st.Kind) || (typed && !u.keys) {
			continue
		}
		re := u.printed
		if typed {
			re = u.typed
		}
		if !re.MatchString(line) || st.seen(u.id, ev, off) {
			continue
		}
		st.found = append(st.found, accessv1.ReviewFinding{
			ID:            fmt.Sprintf("%s-%d", u.id, off),
			RuleID:        u.id,
			Severity:      u.severity,
			OffsetSeconds: off,
			Evidence:      ev,
			Source:        SourceRule,
			Excerpt:       m.rules.excerpt(line, re),
			Action:        ActionNone,
		})
		found = true
	}
	return found
}

func (st *state) seen(rule, ev string, off int64) bool {
	for _, f := range st.found {
		if f.RuleID != rule {
			continue
		}
		if f.OffsetSeconds == off || (f.Evidence != ev && f.OffsetSeconds >= off-sameWithin && f.OffsetSeconds <= off+sameWithin) {
			return true
		}
	}
	return false
}
