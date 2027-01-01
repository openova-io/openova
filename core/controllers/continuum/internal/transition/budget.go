package transition

// The bound on the lease commits of a group.
//
// Every write of the lease file is a commit in the Git history of the
// installation, and while the writer of a database runs outside the region that
// holds Git nothing but this bound keeps their number small. The file therefore
// counts its own commits of the day (LeaseCommits), and:
//
//   - a step of a transition, a release and a gap that opens are always
//     written, at once: they fence, or they are the record of a loss;
//   - the lease of a move is always renewed, however long the move stands
//     still. The two regions may see the installation differently, and then
//     only a lease that is held keeps one from undoing the steps of the other:
//     the compare-and-swap stops a write on an old file, not a region that has
//     read the newest one. After quickRenewals of a day the lease is therefore
//     made longer (TTL), never left to lapse;
//   - a text alone is not written;
//   - a writer that is made to wait for its standby again and again waits
//     longer for the next time (settingWaits). Taking the request back is never
//     held up: a writer must not hang on a standby that is gone. A request
//     counts once the region file in Git shows it (SettingsIn): one whose
//     commit was refused, or lost its swap, never made anybody wait.
//
// CommitsPerDay is what these rules come to for one fault that lasts all day.
// Nothing stops at it: a day of several faults or many moves may pass it, and
// the metrics show that.
//
// The count alone never causes a write.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"
)

const (
	// quickRenewals is how often in one day (UTC) a lease is renewed at its base
	// length: 20 minutes of a move that stands still, at one each 30 s.
	quickRenewals = 40
	// longLease is what every later lease of the day is longer by. It is also
	// what the other region waits longer if the holder dies in such a move.
	longLease = 10 * time.Minute
	// CommitsPerDay is what the commits of one group in one day (UTC) are meant
	// to stay under.
	CommitsPerDay = 200
	// settingsFree is how often in settingsKept a writer is made to wait for
	// its standby without a pause; settingPause is the pause after each more.
	settingsFree = 3
	settingPause = 2 * time.Hour
	settingsKept = 24 * time.Hour
)

// LeaseCommits counts the commits of a group on one day: the writes of its
// lease file and the region-file writes they fence.
type LeaseCommits struct {
	Day      string `json:"day"`
	Count    int    `json:"count"`
	Renewals int    `json:"renewals,omitempty"`
}

// CommitsOn is the count of the day of now; a count of another day is over.
func (l LeaseFile) CommitsOn(now time.Time) LeaseCommits {
	day := now.UTC().Format(time.DateOnly)
	if l.Commits == nil || l.Commits.Day != day {
		return LeaseCommits{Day: day}
	}
	return *l.Commits
}

// TTL is the length of the next lease of a move, for the base length of the
// controller.
func (c LeaseCommits) TTL(base time.Duration) time.Duration {
	if c.Renewals < quickRenewals {
		return base
	}
	return base + longLease
}

// RenewDue reports that region holds the lease and has to write it again: it
// does so with two thirds of the base length left, however long the lease is.
func (l LeaseFile) RenewDue(region string, base time.Duration, now time.Time) bool {
	if l.Holder != region {
		return false
	}
	at, err := time.Parse(time.RFC3339, l.RenewedAt)
	return err != nil || now.Sub(at) > time.Duration(l.TTLSeconds)*time.Second-base*2/3
}

// With is the count after one more write of the lease file, which fences the
// region-file commit c (nil = none).
func (c LeaseCommits) With(commit *Commit, renewal bool) *LeaseCommits {
	c.Count++
	if commit != nil {
		c.Count++
	}
	if renewal {
		c.Renewals++
	}
	return &c
}

// SameStep reports that two records differ in nothing but their texts. The
// texts carry running durations, and nothing decides on them or on the stored
// interruption.
func SameStep(a, b *Record) bool {
	return bytes.Equal(withoutTexts(a), withoutTexts(b))
}

// withoutTexts is the record as the lease file would hold it, less its texts.
func withoutTexts(r *Record) []byte {
	if r == nil {
		return nil
	}
	r = r.clone()
	r.Message, r.Interruption = "", nil
	for i := range r.Activity {
		r.Activity[i].Message = ""
	}
	b, _ := json.Marshal(r) // a Record is plain data: it always encodes
	return b
}

func settingKey(member, writer string) string { return member + "@" + writer }

// SettingStep is what the region-file commit fenced by a write of the lease does
// to LeaseFile.Settings if it lands. The lease is written before that commit, so
// it can only say what is meant to happen.
type SettingStep struct {
	Member string `json:"member"`
	Writer string `json:"writer"`
	// At is when the writer was asked to wait for its standby ("" = the last
	// request is taken back and does not count).
	At string `json:"at,omitempty"`
}

// SettingsIn is Settings with the step the last write announced, if the
// writer's region file shows that it landed. Every write of the lease settles
// the step before it, so this looks at the newest commit alone.
func (l LeaseFile) SettingsIn(files map[string]map[string]FileView) map[string][]string {
	s := l.Setting
	if s == nil {
		return l.Settings
	}
	f := files[s.Member][s.Writer]
	if !f.Exists || f.Fields.Primary != s.Writer || f.Fields.PeerStandby != (s.At != "") {
		return l.Settings
	}
	next := maps.Clone(l.Settings)
	if next == nil {
		next = map[string][]string{}
	}
	k := settingKey(s.Member, s.Writer)
	switch times := slices.Clone(next[k]); {
	case s.At != "":
		next[k] = append(times, s.At)
	case len(times) > 1:
		next[k] = times[:len(times)-1]
	default:
		delete(next, k)
	}
	return next
}

// NextSettings is the times of the last day at which a writer was made to wait
// for its standby, and what c, the commit about to be made (nil = none), does
// to them once it is in Git.
//
// A request that is taken back because the writer itself reports that its
// standby does not follow was an ordinary outage and leaves the list, so a
// standby that drops out now and then is waited for again as soon as it
// follows. That ends at half the commits of the day (n): one that comes and
// goes all day is slowed down like any other.
func NextSettings(stored map[string][]string, c *Commit, v View, n LeaseCommits) (map[string][]string, *SettingStep) {
	next := map[string][]string{}
	var step *SettingStep
	for k, times := range stored {
		if kept := recentSettings(times, v.Now); len(kept) > 0 {
			next[k] = kept
		}
	}
	if c != nil && c.Fields.Primary == c.Region {
		asked := v.Files[c.Member][c.Region].Fields.PeerStandby
		switch {
		case c.Fields.PeerStandby && !asked:
			step = &SettingStep{Member: c.Member, Writer: c.Region, At: ts(v.Now)}
		case !c.Fields.PeerStandby && asked && n.Count < CommitsPerDay/2 && saysGone(c.Member, c.Region, v):
			step = &SettingStep{Member: c.Member, Writer: c.Region}
		}
	}
	if len(next) == 0 {
		next = nil
	}
	return next, step
}

// saysGone reports that the writer itself says that its standby does not follow.
func saysGone(member, writer string, v View) bool {
	s := v.Regions[writer].Members[member].DB.Standby
	return s != nil && s.Streams == False
}

func recentSettings(times []string, now time.Time) []string {
	var kept []string
	for _, s := range times {
		if at, ok := parseTS(s); ok && now.Sub(at) < settingsKept {
			kept = append(kept, s)
		}
	}
	return kept
}

// settingWaits says why the writer of m is not made to wait for its standby
// again yet ("" = it may be).
func settingWaits(m Member, writer string, v View) string {
	times := recentSettings(v.Settings[settingKey(m.Key(), writer)], v.Now)
	if len(times) < settingsFree {
		return ""
	}
	last, _ := parseTS(times[len(times)-1])
	until := last.Add(settingPause)
	if !v.Now.Before(until) {
		return ""
	}
	return fmt.Sprintf("the writer in %s was made to wait for its standby %d times in the last day and each time something took that back; it is asked for again at %s. Either the standby or the way to it comes and goes, or the two regions judge it differently: then compare the regions the Continuum of each region names, they must be the same", writer, len(times), ts(until))
}
