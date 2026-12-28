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
//   - a write that changes nothing but the time, a position or a text is a
//     RENEWAL: at most RenewalsPerDay. Past it the lease lapses, as it does in
//     the steady state; each write is still compared and swapped, so a lapsed
//     lease fences by that alone, and a takeover waits for nothing;
//   - a writer that is made to wait for its standby again and again waits
//     longer for the next time (settingWaits). Taking the request back is never
//     held up: a writer must not hang on a standby that is gone.
//
// The count alone never causes a write.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

const (
	// RenewalsPerDay bounds the renewals of one lease file in one day (UTC).
	// It carries a lease of 60 s through 40 minutes of waiting.
	RenewalsPerDay = 120
	// CommitsPerDay is the bound on all commits of one group in one day (UTC).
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

// MayRenew reports that the day has room for one more renewal.
func (c LeaseCommits) MayRenew() bool { return c.Renewals < RenewalsPerDay && !c.Spent() }

// Spent reports that the day's bound is reached.
func (c LeaseCommits) Spent() bool { return c.Count >= CommitsPerDay }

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

// NextSettings is the times of the last day at which a writer was made to wait
// for its standby, with c, the commit that does it now (nil = none).
func NextSettings(stored map[string][]string, c *Commit, v View) map[string][]string {
	next := map[string][]string{}
	for k, times := range stored {
		if kept := recentSettings(times, v.Now); len(kept) > 0 {
			next[k] = kept
		}
	}
	if c != nil && c.Fields.Primary == c.Region && c.Fields.PeerStandby && !v.Files[c.Member][c.Region].Fields.PeerStandby {
		k := settingKey(c.Member, c.Region)
		next[k] = append(next[k], ts(v.Now))
	}
	if len(next) == 0 {
		return nil
	}
	return next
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
	if v.Spent {
		until = v.Now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	}
	if !v.Now.Before(until) {
		return ""
	}
	return fmt.Sprintf("the writer in %s was made to wait for its standby %d times in the last day and each time something took that back; it is asked for again at %s. Compare the regions the Continuum of each region names: they must be the same", writer, len(times), ts(until))
}
