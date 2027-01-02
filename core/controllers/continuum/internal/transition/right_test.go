package transition

import (
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// Every commit after which a region may confirm without the other one needs the
// right, a loss move that of every database of the group; no other commit does.
func TestRight_WhatNeedsIt(t *testing.T) {
	regions := []string{"a", "b"}
	pg := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	docs := Member{Name: "dr-docs", Namespace: "acme", App: "docs", Stateful: true, Regions: regions}
	web := Member{Name: "dr-web", Namespace: "acme", App: "web", Regions: regions}
	g := Group{Members: []Member{pg, docs, web}}
	v := View{Files: map[string]map[string]FileView{}}
	for _, m := range g.Members {
		v.Files[m.Key()] = map[string]FileView{
			"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}},
			"b": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}},
		}
	}
	commit := func(m Member, r, primary, token string, waits bool) *Commit {
		return &Commit{Member: m.Key(), Region: r, Fields: regionfile.TransitionFields{Primary: primary, PromotionToken: token, PeerStandby: waits}}
	}
	loss := &Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true}
	both := []RightNeed{{Member: pg, Region: "b", Promotes: true}, {Member: docs, Region: "b", Promotes: true}}
	for _, tc := range []struct {
		name   string
		stored *Record
		res    Result
		want   []RightNeed
	}{
		{"nothing is written", nil, Result{}, nil},
		{"the wait ends", nil, Result{Commit: commit(pg, "a", "a", "", false)}, []RightNeed{{Member: pg, Region: "a"}}},
		{"the wait stays", nil, Result{Commit: commit(pg, "a", "a", "", true)}, nil},
		{"the writer is demoted", nil, Result{Commit: commit(pg, "a", "b", "", false)}, []RightNeed{{Member: pg, Region: "a"}}},
		{"a promotion with the token", nil, Result{Commit: commit(pg, "b", "b", "tok", true)}, []RightNeed{{Member: pg, Region: "b", Promotes: true, Token: true}}},
		{"a promotion without a token", nil, Result{Commit: commit(pg, "b", "b", "", false)}, []RightNeed{{Member: pg, Region: "b", Promotes: true}}},
		{"an application without data", nil, Result{Commit: commit(web, "b", "b", "", false)}, nil},
		{"a loss move begins", nil, Result{Record: loss}, both},
		{"another loss move begins", &Record{ID: "a-to-b-0", LossMode: true}, Result{Record: loss}, both},
		{"a loss move goes on", loss, Result{Record: loss}, nil},
		{"the lost writer's file in a loss move", loss, Result{Record: loss, Commit: commit(pg, "a", "b", "", false)}, []RightNeed{{Member: pg, Region: "b", Promotes: true}}},
	} {
		if got := RightNeeds(g, tc.stored, v, tc.res); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: needs %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestRight_WhoMayTakeIt(t *testing.T) {
	for _, tc := range []struct {
		need  RightNeed
		holds string
		why   string // "" = it may
	}{
		{RightNeed{Region: "a"}, "", ""},
		{RightNeed{Region: "a"}, "a+b", ""},
		{RightNeed{Region: "a"}, "a", ""},
		{RightNeed{Region: "a"}, "b", "goes on waiting"},
		{RightNeed{Region: "b", Promotes: true}, "", "never recorded"},
		{RightNeed{Region: "b", Promotes: true}, "a+b", ""},
		{RightNeed{Region: "b", Promotes: true}, "a", "a may have confirmed writes that b does not have"},
		{RightNeed{Region: "b", Promotes: true, Token: true}, "a", ""},
		{RightNeed{Region: "b", Promotes: true}, "a+bb", "a+bb may have confirmed writes"},
	} {
		if why := tc.need.Refused(tc.holds); (why == "") != (tc.why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("%+v while the register says %q: %q, want %q", tc.need, tc.holds, why, tc.why)
		}
	}
}

// A loss move took the right for b, and a, the last writer, answers again before b
// was promoted. b shows that it never was: the right goes back to a for its
// demotion. It stays with b where anything says that b may have confirmed a write.
func TestRight_GoesBackToTheLastWriter(t *testing.T) {
	m := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"a", "b", "c"}}
	k, g := m.Key(), Group{Members: []Member{m}}
	type state struct {
		file, applied  string
		db             DBStatus
		silent, unread bool
		rec            *Record
		names          string
		holds          string
	}
	standby := DBStatus{Found: true, RunningPrimary: False}
	done := []Activity{{ID: step{PhaseDataPrimary, m}.id(), State: StateSucceeded}}
	for name, tc := range map[string]struct {
		change func(*state)
		back   bool
	}{
		"b shows that it never promoted":       {func(*state) {}, true},
		"a is named again, to be demoted":      {func(s *state) { s.names = "a" }, true},
		"a is the last writer by the record":   {func(s *state) { s.rec.From, s.rec.LastWriters = "c", map[string]LastWriter{k: {Region: "a"}} }, true},
		"another region is":                    {func(s *state) { s.rec.LastWriters = map[string]LastWriter{k: {Region: "b"}} }, false},
		"this move did not leave a":            {func(s *state) { s.rec.From = "c" }, false},
		"this move has promoted it":            {func(s *state) { s.rec.Activity = done }, false},
		"no move is under way":                 {func(s *state) { s.rec.Outcome = OutcomeConverged }, false},
		"b's file names it":                    {func(s *state) { s.file = "b" }, false},
		"b still applies a file that names it": {func(s *state) { s.applied = "b" }, false},
		"b runs a primary":                     {func(s *state) { s.db.RunningPrimary = True }, false},
		"b does not show whether it runs one":  {func(s *state) { s.db.RunningPrimary = Unknown }, false},
		"b's Cluster is to be a primary":       {func(s *state) { s.db.Primary = true }, false},
		"b does not answer":                    {func(s *state) { s.silent = true }, false},
		"b's release is not observed":          {func(s *state) { s.unread = true }, false},
		"c holds it, and shows the same":       {func(s *state) { s.holds = "c" }, true},
		"somebody else holds it":               {func(s *state) { s.holds = "d" }, false},
	} {
		s := state{file: "a", applied: "a", db: standby, names: "b", holds: "b",
			rec: &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeTransitioning}}
		tc.change(&s)
		was := "a"
		if s.names == "a" {
			was = "b"
		}
		v := View{Files: map[string]map[string]FileView{k: {
			"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: was}},
			"b": {Exists: true, Fields: regionfile.TransitionFields{Primary: s.file}},
			"c": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}}}},
			Regions: map[string]RegionView{
				"b": {Reachable: !s.silent, Members: map[string]MemberStatus{k: {Observed: !s.unread, AppliedPrimary: s.applied, DB: s.db}}},
				"c": {Reachable: true, Members: map[string]MemberStatus{k: {Observed: true, AppliedPrimary: "a", DB: standby}}}}}
		needs := RightNeeds(g, s.rec, v, Result{Record: s.rec, Commit: &Commit{Member: k, App: "pg", Region: "a", Fields: regionfile.TransitionFields{Primary: s.names}}})
		if len(needs) != 1 || needs[0].Region != "a" {
			t.Errorf("%s: needs %+v", name, needs)
			continue
		}
		if why := needs[0].Refused(s.holds); (why == "") != tc.back || needs[0].Returns(s.holds) != tc.back {
			t.Errorf("%s: goes back %t, want %t (%q)", name, needs[0].Returns(s.holds), tc.back, why)
		}
	}
}

// A loss move takes the right for the whole group, so it goes back for the whole
// group when the move goes on as a planned one: else a register names a region that
// was never promoted, and the files follow it when that region falls silent.
func TestRight_GoesBackForTheWholeGroup(t *testing.T) {
	regions := []string{"a", "b"}
	pg := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	docs := Member{Name: "dr-docs", Namespace: "acme", App: "docs", Stateful: true, Regions: regions}
	web := Member{Name: "dr-web", Namespace: "acme", App: "web", Regions: regions}
	g := Group{Members: []Member{pg, docs, web}}
	type state struct {
		rec     *Record
		docs    string // the primary that docs' file in b names
		docsRun Tri
		holds   string
	}
	for name, tc := range map[string]struct {
		change        func(*state)
		needs         int
		has, returned bool
	}{
		"b holds docs and never used it":     {func(*state) {}, 2, false, true},
		"b runs docs":                        {func(s *state) { s.docsRun = True }, 2, false, false},
		"the register names both":            {func(s *state) { s.holds = "a+b" }, 2, true, false},
		"the register was never written":     {func(s *state) { s.holds = "" }, 2, true, false},
		"a holds docs already":               {func(s *state) { s.holds = "a" }, 2, true, false},
		"docs is promoted in b by its file":  {func(s *state) { s.docs = "b" }, 1, false, false},
		"the move does not wait for a token": {func(s *state) { s.rec.LossMode = true }, 1, false, false},
		"no move is under way":               {func(s *state) { s.rec.Outcome = OutcomeConverged }, 1, false, false},
	} {
		s := state{docs: "a", docsRun: False, holds: "b", rec: &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeTransitioning}}
		tc.change(&s)
		in := func(p string) FileView {
			return FileView{Exists: true, Fields: regionfile.TransitionFields{Primary: p}}
		}
		st := func(run Tri) MemberStatus {
			return MemberStatus{Observed: true, AppliedPrimary: "a", DB: DBStatus{Found: true, RunningPrimary: run}}
		}
		v := View{Files: map[string]map[string]FileView{
			pg.Key(): {"a": in("a"), "b": in("a")}, docs.Key(): {"a": in("a"), "b": in(s.docs)}, web.Key(): {"a": in("a"), "b": in("a")}},
			Regions: map[string]RegionView{"b": {Reachable: true, Members: map[string]MemberStatus{pg.Key(): st(False), docs.Key(): st(s.docsRun)}}}}
		needs := RightNeeds(g, s.rec, v, Result{Record: s.rec, Commit: &Commit{Member: pg.Key(), App: "pg", Region: "a", Fields: regionfile.TransitionFields{Primary: "b"}}})
		if len(needs) != tc.needs {
			t.Errorf("%s: needs %+v, want %d", name, needs, tc.needs)
			continue
		}
		if tc.needs == 1 {
			continue
		}
		n := needs[1]
		if n.Member.App != "docs" || n.Region != "a" || n.Has(s.holds) != tc.has || n.Returns(s.holds) != tc.returned || (n.Refused(s.holds) == "") != (tc.has || tc.returned) {
			t.Errorf("%s: %+v: has %t, goes back %t, refused %q", name, n, n.Has(s.holds), n.Returns(s.holds), n.Refused(s.holds))
		}
	}
}

// A loss move took the right for b, its first commit did not arrive, and a answers
// again: nothing is left to commit. The move stays open until the register no longer
// names b, else the files follow b as soon as it is silent.
func TestRight_GoesBackWhereAMoveEndsWithoutACommit(t *testing.T) {
	pg := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"a", "b"}}
	docs := Member{Name: "dr-docs", Namespace: "acme", App: "docs", Stateful: true, Regions: []string{"a", "b"}}
	g := Group{Members: []Member{pg, docs}}
	in := FileView{Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}}
	waits := MemberStatus{Observed: true, AppliedPrimary: "a", DB: DBStatus{Found: true, RunningPrimary: False}}
	files := map[string]FileView{"a": in, "b": in}
	v := View{Files: map[string]map[string]FileView{pg.Key(): files, docs.Key(): files}, Regions: map[string]RegionView{
		"b": {Reachable: true, Members: map[string]MemberStatus{pg.Key(): waits, docs.Key(): waits}}}}
	open := &Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true, Outcome: OutcomeTransitioning}
	ended := &Record{ID: "a-to-a-1", From: "a", To: "a", Outcome: OutcomeConverged}

	needs := RightNeeds(g, open, v, Result{Record: ended, Outcome: OutcomeConverged})
	if len(needs) != 2 {
		t.Fatalf("needs %+v, want one for each database", needs)
	}
	for _, n := range needs {
		if n.Region != "a" || n.Has("b") || !n.Returns("b") || n.Refused("b") != "" {
			t.Errorf("%+v: the right does not go back from b", n)
		}
		if !n.Has("a+b") || !n.Has("") || !n.Has("a") {
			t.Errorf("%+v: a register that does not name b alone keeps the move open", n)
		}
	}
	// b does not answer: whether it used the right is not known.
	v.Regions["b"] = RegionView{}
	for _, n := range RightNeeds(g, open, v, Result{Record: ended}) {
		if n.Returns("b") || n.Refused("b") == "" {
			t.Errorf("%+v: the right goes back from a region that does not answer", n)
		}
	}
	for name, stored := range map[string]*Record{"no move was open": ended, "nothing is recorded": nil} {
		if needs := RightNeeds(g, stored, v, Result{Record: ended}); len(needs) != 0 {
			t.Errorf("%s: needs %+v", name, needs)
		}
	}
}

// The files follow the register, but not against a primary that is seen not to
// run, and not against a person who named the survivor.
func TestRight_TheFilesFollowIt(t *testing.T) {
	w, _, key := standbyWorld(t, "a", "a", "b")
	m := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"a", "b"}}
	if cm := Adopt(m, w.view(), "b", "a"); cm != nil {
		t.Errorf("b does not run as the writer: %+v", cm)
	}
	w.down["b"] = w.now
	cm := Adopt(m, w.view(), "b", "a")
	if cm == nil || cm.Region != "b" || cm.Fields.Primary != "b" {
		t.Errorf("b cannot be asked: %+v, want its file to name b", cm)
	}
	for _, holds := range []string{"", "a", "a+b"} {
		if cm := Adopt(m, w.view(), holds, "a"); cm != nil {
			t.Errorf("the register says %q: %+v", holds, cm)
		}
	}
	w.asks(key, "a", false)
	if cm := Adopt(m, w.view(), "b", "a"); cm != nil {
		t.Errorf("a person gave b up: %+v", cm)
	}
}
