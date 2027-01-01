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
}

// A move that stands still gets a longer lease, and it is renewed well before
// its end whatever its length.
func TestLease_GrowsWithAStandstill(t *testing.T) {
	at := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	for renewals, ttl := range map[int]time.Duration{0: time.Minute, quickRenewals - 1: time.Minute, quickRenewals: 11 * time.Minute, 5000: 11 * time.Minute} {
		if got := (LeaseCommits{Count: renewals, Renewals: renewals}).TTL(time.Minute); got != ttl {
			t.Errorf("%d renewals: a lease of %s", renewals, got)
		}
		l := LeaseFile{Holder: "a", RenewedAt: ts(at), TTLSeconds: int(ttl / time.Second)}
		early, due := at.Add(ttl-40*time.Second), at.Add(ttl-39*time.Second)
		if l.RenewDue("a", time.Minute, early) || !l.RenewDue("a", time.Minute, due) || l.RenewDue("b", time.Minute, due) {
			t.Errorf("a lease of %s is not due at 40 s before its end, for its holder", ttl)
		}
		if l.Expired(due) {
			t.Errorf("a lease of %s has lapsed when it is due", ttl)
		}
	}
	if !(LeaseFile{Holder: "a"}).RenewDue("a", time.Minute, at) {
		t.Error("a lease without a time is due")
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

func TestSettings_PauseAfterThree(t *testing.T) {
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
		until    string // "" = may be set now
	}{
		"never":                          {nil, "a", ""},
		"twice":                          {ago(2*time.Minute, time.Minute), "a", ""},
		"three times":                    {ago(3*time.Minute, 2*time.Minute, time.Minute), "a", "2026-11-08T13:59:00Z"},
		"three times, the last long ago": {ago(4*time.Hour, 3*time.Hour, 2*time.Hour), "a", ""},
		"one of three yesterday":         {ago(24*time.Hour, 2*time.Minute, time.Minute), "a", ""},
		"another writer (a takeover)":    {ago(3*time.Minute, 2*time.Minute, time.Minute), "b", ""},
	} {
		got := settingWaits(m, c.writer, View{Now: now, Settings: c.settings})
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
	next, step := NextSettings(stored, set, v, LeaseCommits{})
	if len(next) != 1 || len(next["acme/wp@a"]) != 1 || step == nil || step.At != ts(now) {
		t.Errorf("a setting that is about to be committed: %v, %+v", next, step)
	}
	l := LeaseFile{Settings: next, Setting: step}
	if got := l.SettingsIn(v.Files); len(got["acme/wp@a"]) != 1 {
		t.Errorf("a setting that never reached the file: %v", got)
	}
	release := &Commit{Member: "acme/wp", Region: "a", Fields: regionfile.TransitionFields{Primary: "a"}}
	for name, c := range map[string]*Commit{"a release": release, "no commit": nil} {
		if got, step := NextSettings(stored, c, v, LeaseCommits{}); len(got["acme/wp@a"]) != 1 || step != nil {
			t.Errorf("%s: %v, %+v", name, got, step)
		}
	}
	v.Files["acme/wp"]["a"] = FileView{Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}}
	for range 2 { // however often it is read
		if got := l.SettingsIn(v.Files); len(got["acme/wp@a"]) != 2 || got["acme/wp@a"][1] != ts(now) {
			t.Errorf("a setting that the file shows: %v", got)
		}
	}
	if got := (LeaseFile{Setting: step}).SettingsIn(v.Files); len(got["acme/wp@a"]) != 1 {
		t.Errorf("the first setting of a group: %v", got)
	}
	if got, step := NextSettings(nil, set, v, LeaseCommits{}); got != nil || step != nil {
		t.Errorf("a file that already asks for it: %v, %+v", got, step)
	}
}

// A request taken back because the writer says that its standby is gone does not
// count; one taken back while it follows, or without a reading, does. Neither
// does an outage of a standby that has cost half the commits of the day. As long
// as the file still asks for the standby, nothing was taken back.
func TestNextSettings_AnOutageDoesNotCount(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	release := &Commit{Member: "acme/wp", Region: "a", Fields: regionfile.TransitionFields{Primary: "a"}}
	stored := map[string][]string{"acme/wp@a": {ts(now.Add(-2 * time.Hour)), ts(now.Add(-time.Hour))}}
	for name, c := range map[string]struct {
		standby *StandbyStream
		commits int
		want    int
	}{
		"it is gone":                   {&StandbyStream{Streams: False}, CommitsPerDay/2 - 1, 1},
		"it is gone, on an uneasy day": {&StandbyStream{Streams: False}, CommitsPerDay / 2, 2},
		"it follows":                   {&StandbyStream{Streams: True}, 0, 2},
		"the writer cannot say":        {&StandbyStream{Streams: Unknown}, 0, 2},
		"the writer has not been read": {nil, 0, 2},
	} {
		v := View{Now: now, Files: map[string]map[string]FileView{"acme/wp": {"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}}}},
			Regions: map[string]RegionView{"a": {Members: map[string]MemberStatus{"acme/wp": {DB: DBStatus{Standby: c.standby}}}}}}
		next, step := NextSettings(stored, release, v, LeaseCommits{Count: c.commits})
		l := LeaseFile{Settings: next, Setting: step}
		if got := l.SettingsIn(v.Files); len(got["acme/wp@a"]) != 2 {
			t.Errorf("%s, and the release was refused: %v", name, got)
		}
		v.Files["acme/wp"]["a"] = FileView{Exists: true, Fields: release.Fields}
		if got := l.SettingsIn(v.Files); len(got["acme/wp@a"]) != c.want {
			t.Errorf("%s: %v", name, got)
		}
		if len(stored["acme/wp@a"]) != 2 {
			t.Fatalf("%s: the stored list changed", name)
		}
	}
}
