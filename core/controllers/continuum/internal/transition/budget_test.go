package transition

import (
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

func TestLeaseCommits_CountOneDay(t *testing.T) {
	day := time.Date(2026, 11, 8, 23, 59, 0, 0, time.UTC)
	n := LeaseFile{}.CommitsOn(day)
	n = *n.With(nil, true)
	n = *n.With(&Commit{}, false)
	if n.Count != 3 || n.Renewals != 1 || n.Day != "2026-11-08" {
		t.Fatalf("a renewal and a fenced region-file write: %+v", n)
	}
	l := LeaseFile{Commits: &n}
	if got := l.CommitsOn(day.In(time.FixedZone("", 4*3600))); got != n {
		t.Errorf("the day is not UTC: %+v", got)
	}
	if got := l.CommitsOn(day.Add(time.Minute)); got.Count != 0 || got.Renewals != 0 {
		t.Errorf("the next day starts with %+v", got)
	}
	for name, c := range map[string]struct {
		n    LeaseCommits
		want bool
	}{
		"room":              {LeaseCommits{Count: 5, Renewals: RenewalsPerDay - 1}, true},
		"renewals used up":  {LeaseCommits{Count: 150, Renewals: RenewalsPerDay}, false},
		"commits used up":   {LeaseCommits{Count: CommitsPerDay, Renewals: 1}, false},
		"steps past it too": {LeaseCommits{Count: CommitsPerDay + 9}, false},
	} {
		if got := c.n.MayRenew(); got != c.want {
			t.Errorf("%s: MayRenew = %t", name, got)
		}
	}
}

// What a text says is no step; everything else of a record is.
func TestSameStep(t *testing.T) {
	rec := func(change func(*Record)) *Record {
		r := &Record{ID: "x", From: "a", To: "b", Activity: []Activity{{ID: "s", State: "Running"}}}
		change(r)
		return r
	}
	base := rec(func(*Record) {})
	for name, c := range map[string]struct {
		change func(*Record)
		want   bool
	}{
		"the message":               {func(r *Record) { r.Message = "for 3m" }, true},
		"the message of a step":     {func(r *Record) { r.Activity[0].Message = "for 3m" }, true},
		"an empty map":              {func(r *Record) { r.GateHeld = map[string]int64{} }, true},
		"the state of a step":       {func(r *Record) { r.Activity[0].State = "Succeeded" }, false},
		"a token":                   {func(r *Record) { r.Tokens = map[string]string{"m": "t"} }, false},
		"the outcome":               {func(r *Record) { r.Outcome = OutcomeFailed }, false},
		"since when it failed":      {func(r *Record) { r.FailedSince = "2026-11-08T10:00:00Z" }, false},
		"the wait for a reboot":     {func(r *Record) { r.RebootWaitSince = "2026-11-08T10:00:00Z" }, false},
		"the demotion issued again": {func(r *Record) { r.Demotions = map[string]Demotion{"m": {}} }, false},
	} {
		next := rec(c.change)
		if got := SameStep(base, next); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
		if name == "the message" && next.Message == "" {
			t.Error("the compared record lost its text")
		}
	}
	if SameStep(nil, base) || !SameStep(nil, nil) {
		t.Error("no record is the same as none only")
	}
}

func TestSettings_PauseGrowsNoFurtherThanItMust(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	m := Member{Namespace: "acme", App: "wp"}
	ago := func(ds ...time.Duration) map[string][]string {
		var out []string
		for _, d := range ds {
			out = append(out, ts(now.Add(-d)))
		}
		return map[string][]string{"acme/wp@a": out}
	}
	for name, c := range map[string]struct {
		settings map[string][]string
		writer   string
		spent    bool
		until    string // "" = may be set now
	}{
		"never":                          {nil, "a", false, ""},
		"twice":                          {ago(2*time.Minute, time.Minute), "a", false, ""},
		"twice, on a spent day":          {ago(2*time.Minute, time.Minute), "a", true, ""},
		"three times":                    {ago(3*time.Minute, 2*time.Minute, time.Minute), "a", false, "2026-11-08T13:59:00Z"},
		"three times, on a spent day":    {ago(3*time.Hour, 3*time.Hour, 3*time.Hour), "a", true, "2026-11-09T00:00:00Z"},
		"three times, the last long ago": {ago(4*time.Hour, 3*time.Hour, 2*time.Hour), "a", false, ""},
		"one of three yesterday":         {ago(24*time.Hour, 2*time.Minute, time.Minute), "a", false, ""},
		"another writer (a takeover)":    {ago(3*time.Minute, 2*time.Minute, time.Minute), "b", false, ""},
	} {
		got := settingWaits(m, c.writer, View{Now: now, Settings: c.settings, Spent: c.spent})
		if (got == "") != (c.until == "") || !strings.Contains(got, c.until) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestNextSettings(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	v := View{Now: now, Files: map[string]map[string]FileView{"acme/wp": {"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}}}}}
	set := &Commit{Member: "acme/wp", Region: "a", Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}}
	stored := map[string][]string{"acme/wp@a": {ts(now.Add(-25 * time.Hour)), ts(now.Add(-time.Hour))}, "acme/wp@b": {ts(now.Add(-30 * time.Hour))}}
	next := NextSettings(stored, set, v)
	if len(next) != 1 || len(next["acme/wp@a"]) != 2 || next["acme/wp@a"][1] != ts(now) {
		t.Errorf("a setting: %v", next)
	}
	release := &Commit{Member: "acme/wp", Region: "a", Fields: regionfile.TransitionFields{Primary: "a"}}
	for name, c := range map[string]*Commit{"a release": release, "no commit": nil} {
		if got := NextSettings(stored, c, v); len(got["acme/wp@a"]) != 1 {
			t.Errorf("%s: %v", name, got)
		}
	}
	v.Files["acme/wp"]["a"] = FileView{Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}}
	if got := NextSettings(nil, set, v); got != nil {
		t.Errorf("a file that already asks for it: %v", got)
	}
}

// Once the commits of the day are spent a gap that has closed stays on the
// record until the next day; a gap that opens is still written.
func TestGap_ASpentDayKeepsItOpen(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	open := map[string]StandbyGap{key: {Member: key, Writer: "a", Peer: "b", ReleasedAt: ts(w.now)}}
	for _, spent := range []bool{false, true} {
		v := w.view()
		v.Spent = spent
		if gaps, _, changed := NextGaps(open, nil, g, nil, v, nil); changed == spent || (len(gaps) == 1) != spent {
			t.Errorf("spent %t: changed %t, gaps %+v", spent, changed, gaps)
		}
		release := &Commit{Member: key, Region: "a", Fields: regionfile.TransitionFields{Primary: "a"}, Reason: "it stopped"}
		if gaps, _, changed := NextGaps(nil, nil, g, nil, v, release); !changed || len(gaps) != 1 {
			t.Errorf("spent %t: the release opened no gap: %t, %+v", spent, changed, gaps)
		}
	}
}
