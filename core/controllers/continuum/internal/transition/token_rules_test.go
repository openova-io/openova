package transition

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// Each rule about tokens and last writers by itself. renew and takeBack stand in
// for each other in most orders: without one of them the other one still reaches a
// writer, later. Here each of them has a state that only it ends.

// cell is what one region has for the member: the primary and the token in its
// file, what its Flux applied, and its database.
type cell struct {
	file, tok, applied string
	db                 DBStatus
	silent             bool
}

var (
	ruleMember = db("a", "b", "c")
	ruleKey    = ruleMember.Key()
	ruleNow    = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
)

func standbyWith(demotion, used string) DBStatus {
	return DBStatus{Found: true, RunningPrimary: False, DemotionToken: demotion, LastPromotionToken: used}
}

// naming is a database that is to be the primary and has not promoted.
func naming() DBStatus { return DBStatus{Found: true, Primary: true, RunningPrimary: False} }

func rulesOf(rec *Record, p Policy, cells map[string]cell) evaluator {
	v := View{Now: ruleNow, Files: map[string]map[string]FileView{ruleKey: {}}, Regions: map[string]RegionView{}}
	for r, c := range cells {
		v.Files[ruleKey][r] = FileView{Exists: true, Desired: rec.To, Fields: regionfile.TransitionFields{Primary: c.file, PromotionToken: c.tok, PeerStandby: p.Fenced}}
		if c.silent {
			v.Regions[r] = RegionView{LastSeen: ruleNow.Add(-time.Hour)}
			continue
		}
		v.Regions[r] = RegionView{Reachable: true, LastSeen: ruleNow, Members: map[string]MemberStatus{ruleKey: {Observed: true, AppliedPrimary: c.applied, DB: c.db}}}
	}
	if rec.Tokens == nil {
		rec.Tokens = map[string]string{}
	}
	rec.Outcome = OutcomeTransitioning
	return evaluator{g: Group{Members: []Member{ruleMember}}, rec: rec, v: v, p: p}
}

// aToB is the state of a move from a to b after b was named with token t1 of a.
func aToB(change func(c map[string]cell)) map[string]cell {
	c := map[string]cell{
		"a": {file: "b", applied: "b", db: standbyWith("t1", "")},
		"b": {file: "b", tok: "t1", applied: "b", db: naming()},
		"c": {file: "b", applied: "b", db: standbyWith("", "")},
	}
	change(c)
	return c
}

func set(c map[string]cell, r string, f func(*cell)) {
	x := c[r]
	f(&x)
	c[r] = x
}

func TestRule_ANewerTokenReplacesTheOne(t *testing.T) {
	tokens := func() *Record { return &Record{From: "a", To: "b", Tokens: map[string]string{ruleKey: "t1"}} }
	shows := func(r string, db DBStatus) func(map[string]cell) {
		return func(c map[string]cell) { set(c, r, func(x *cell) { x.db = db }) }
	}
	used := naming()
	used.LastPromotionToken, used.DemotionToken = "t1", "t2"
	runs := DBStatus{Found: true, Primary: true, RunningPrimary: True}
	again := naming()
	again.DemotionToken = "t2"
	owed := func(shown string) *Record {
		return &Record{From: "a", To: "b", LastWriters: map[string]LastWriter{ruleKey: {Region: "a", Token: "t1", Shown: shown}}}
	}
	for name, tc := range map[string]struct {
		rec    *Record
		change func(map[string]cell)
		want   string // the token; what the record holds of it
	}{
		"nothing newer":                          {tokens(), func(map[string]cell) {}, "t1 Tokens=t1"},
		"its region was demoted once more":       {tokens(), shows("a", standbyWith("t2", "")), "t2 Tokens=t2"},
		"another region used it and was demoted": {tokens(), shows("c", standbyWith("t2", "t1")), "t2 HandOver=t2 of c"},
		"and the next region used that one": {tokens(), func(c map[string]cell) {
			shows("a", standbyWith("t2", ""))(c)
			shows("c", standbyWith("t3", "t2"))(c)
		}, "t3 HandOver=t3 of c"},
		"the new primary used it and was demoted":                   {tokens(), shows("b", used), "t2 HandOver=t2 of b"},
		"the new primary runs":                                      {tokens(), func(c map[string]cell) { shows("a", standbyWith("t2", ""))(c); shows("b", runs)(c) }, "t1 Tokens=t1"},
		"its region is to be a primary":                             {tokens(), shows("a", again), "t1 Tokens=t1"},
		"a token of a region that never used it":                    {tokens(), shows("c", standbyWith("t2", "")), "t1 Tokens=t1"},
		"it was handed over by another region":                      {&Record{From: "a", To: "b", HandOver: map[string]string{ruleKey: "t1"}, HandOverFrom: map[string]string{ruleKey: "c"}}, shows("c", standbyWith("t2", "")), "t2 HandOver=t2 of c"},
		"it is the one of the last writer on record":                {&Record{From: "a", To: "b", LastWriters: map[string]LastWriter{ruleKey: {Region: "a", Token: "t1"}}}, shows("c", standbyWith("t2", "t1")), "t2 LastWriter=t2 of c"},
		"the new primary promoted by an older file and was demoted": {owed("t0"), shows("b", again), "t2 LastWriter=t2 of b"},
		"the new primary showed that token when it was named":       {owed("t2"), shows("b", again), "t1 LastWriter=t1 of a"},
		"the new primary shows one and is named with another": {owed("t0"), func(c map[string]cell) {
			shows("b", again)(c)
			set(c, "b", func(x *cell) { x.tok = "t0" })
		}, "t1 LastWriter=t1 of a"},
	} {
		e := rulesOf(tc.rec, policy, aToB(tc.change))
		got := e.renew(ruleMember, "b", "t1")
		if x := e.rec.Tokens[ruleKey]; x != "" {
			got += " Tokens=" + x
		}
		if x := e.rec.HandOver[ruleKey]; x != "" {
			got += " HandOver=" + x + " of " + e.rec.HandOverFrom[ruleKey]
		}
		if o, ok := e.rec.LastWriters[ruleKey]; ok {
			got += " LastWriter=" + o.Token + " of " + o.Region
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// a was demoted once more and has no token of that: b can never promote with t1.
func TestRule_ANameIsTakenBackOnlyWhenItCanNeverServe(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(map[string]cell)
		want   string
	}{
		"a does not show the token any more": {func(map[string]cell) {}, "a"},
		"a shows it":                         {func(c map[string]cell) { set(c, "a", func(x *cell) { x.db = standbyWith("t1", "") }) }, ""},
		"a does not answer":                  {func(c map[string]cell) { set(c, "a", func(x *cell) { x.silent = true }) }, ""},
		"a does not show whether it runs":    {func(c map[string]cell) { set(c, "a", func(x *cell) { x.db.RunningPrimary = Unknown }) }, ""},
		"Flux in a is behind":                {func(c map[string]cell) { set(c, "a", func(x *cell) { x.applied = "a" }) }, ""},
		"b used the token":                   {func(c map[string]cell) { set(c, "b", func(x *cell) { x.db.LastPromotionToken = "t1" }) }, ""},
		"b runs":                             {func(c map[string]cell) { set(c, "b", func(x *cell) { x.db.RunningPrimary = True }) }, ""},
		"b does not answer":                  {func(c map[string]cell) { set(c, "b", func(x *cell) { x.silent = true }) }, ""},
		"Flux in b is behind":                {func(c map[string]cell) { set(c, "b", func(x *cell) { x.applied = "a" }) }, ""},
		"b is named with another token":      {func(c map[string]cell) { set(c, "b", func(x *cell) { x.tok = "t0" }) }, ""},
	} {
		cells := aToB(func(c map[string]cell) {
			set(c, "a", func(x *cell) { x.db = standbyWith("", "") })
			tc.change(c)
		})
		e := rulesOf(&Record{From: "a", To: "b", Tokens: map[string]string{ruleKey: "t1"}}, policy, cells)
		if got := e.takeBack(ruleMember, "b", "t1"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Both rules hold in the move that names b, and in the move out of b that has to
// promote it there first.
func TestRule_BothStepsKeepTheTokenNew(t *testing.T) {
	for _, tc := range []struct {
		phase string
		rec   func() *Record
	}{
		{PhaseDataPrimary, func() *Record { return &Record{From: "a", To: "b", Tokens: map[string]string{ruleKey: "t1"}} }},
		{PhaseTrafficOff, func() *Record {
			return &Record{From: "b", To: "a", HandOver: map[string]string{ruleKey: "t1"}, HandOverFrom: map[string]string{ruleKey: "a"}}
		}},
	} {
		for shows, want := range map[string]regionfile.TransitionFields{
			"":   {Primary: "a"},
			"t2": {Primary: "b", PromotionToken: "t2"},
		} {
			e := rulesOf(tc.rec(), policy, aToB(func(c map[string]cell) { set(c, "a", func(x *cell) { x.db = standbyWith(shows, "") }) }))
			r := e.eval(step{tc.phase, ruleMember})
			if r.commit == nil || r.commit.Region != "b" || r.commit.Fields != want {
				t.Errorf("%s, a shows %q: %+v, want b's file to have %+v; %s", tc.phase, shows, r.commit, want, r.msg)
			}
		}
	}
}

func TestRule_TheTokenOfTheLastWriter(t *testing.T) {
	writer := func(o LastWriter) *Record {
		return &Record{From: "a", To: "b", LastWriters: map[string]LastWriter{ruleKey: o}}
	}
	fenced := policy
	fenced.Fenced = true
	// b is not named yet.
	before := func(change func(map[string]cell)) map[string]cell {
		return aToB(func(c map[string]cell) {
			for _, r := range []string{"a", "b", "c"} {
				set(c, r, func(x *cell) { x.file, x.tok, x.applied = "b", "", "b" })
			}
			c["b"] = cell{file: "a", applied: "a", db: standbyWith("", "")}
			change(c)
		})
	}
	for name, tc := range map[string]struct {
		rec    *Record
		p      Policy
		change func(map[string]cell)
		want   string
	}{
		"it is read": {writer(LastWriter{Region: "a"}), policy, func(map[string]cell) {}, `"t1" true`},
		"Flux there is behind its file": {writer(LastWriter{Region: "a"}), policy,
			func(c map[string]cell) { set(c, "a", func(x *cell) { x.applied = "a" }) }, `"" false`},
		"the one on record is outdated": {writer(LastWriter{Region: "a", Token: "t1"}), policy,
			func(c map[string]cell) { set(c, "a", func(x *cell) { x.db = standbyWith("t2", "") }) }, `"t2" true`},
		"c never used the one it was given": {writer(LastWriter{Region: "c", Unsure: true, Given: "t1", By: "a"}), policy, func(map[string]cell) {}, `"t1" true`},
		"c never used it and it is outdated": {writer(LastWriter{Region: "c", Unsure: true, Given: "t1", By: "a"}), policy,
			func(c map[string]cell) { set(c, "a", func(x *cell) { x.db = standbyWith("t2", "") }) }, `"t2" true`},
		"b itself never used it": {writer(LastWriter{Region: "b", Unsure: true, Given: "t1", By: "a"}), policy, func(map[string]cell) {}, `"t1" true`},
		"b itself, and its Flux is behind": {writer(LastWriter{Region: "b", Unsure: true, Given: "t1", By: "a"}), policy,
			func(c map[string]cell) { set(c, "b", func(x *cell) { x.applied = "c" }) }, `"" false`},
		"a is lost, and no policy allows to leave it": {writer(LastWriter{Region: "a"}), policy,
			func(c map[string]cell) { set(c, "a", func(x *cell) { x.silent = true }) }, `"" false`},
		"a is lost, and the right decides": {writer(LastWriter{Region: "a"}), fenced,
			func(c map[string]cell) { set(c, "a", func(x *cell) { x.silent = true }) }, `"" true`},
	} {
		e := rulesOf(tc.rec, tc.p, before(tc.change))
		tok, ok, wait := e.tokenOf(ruleMember, "b")
		if got := fmt.Sprintf("%q %t", tok, ok); got != tc.want {
			t.Errorf("%s: %s, want %s; %s", name, got, tc.want, wait.msg)
		}
		if o := e.rec.LastWriters[ruleKey]; tok != "" && o.Token != tok && e.rec.HandOver[ruleKey] != tok {
			t.Errorf("%s: the record does not hold %s for the next evaluation: %+v, %v", name, tok, o, e.rec.HandOver)
		}
	}

	// The same in the first step of a move out of a region that fell silent after
	// the move began.
	for _, p := range []Policy{policy, fenced} {
		want := p.Fenced
		e := rulesOf(&Record{From: "a", To: "b"}, p, map[string]cell{"a": {file: "a", silent: true},
			"b": {file: "a", applied: "a", db: standbyWith("", "")}, "c": {file: "a", applied: "a", db: standbyWith("", "")}})
		// Its file names the third region: what it was to follow stands in Git.
		f := e.v.Files[ruleKey]["a"]
		f.Fields.Primary = "b"
		e.v.Files[ruleKey]["a"] = f
		if r := e.eval(step{PhaseTrafficOff, ruleMember}); r.done != want || e.rec.LossMode != want {
			t.Errorf("fenced %t: done %t, loss %t, want %t; %s", p.Fenced, r.done, e.rec.LossMode, want, r.msg)
		}
	}
}

// b is not named yet with the token that it was promised, and a has a newer one by
// then: b is named with that one at once.
func TestRule_AnOutdatedTokenIsNotNamedAtAll(t *testing.T) {
	e := rulesOf(&Record{From: "b", To: "a", HandOver: map[string]string{ruleKey: "t1"}, HandOverFrom: map[string]string{ruleKey: "a"}}, policy, aToB(func(c map[string]cell) {
		set(c, "a", func(x *cell) { x.db = standbyWith("t2", "") })
		c["b"] = cell{file: "a", applied: "a", db: standbyWith("", "")}
	}))
	want := regionfile.TransitionFields{Primary: "b", PromotionToken: "t2"}
	if r := e.eval(step{PhaseTrafficOff, ruleMember}); r.commit == nil || r.commit.Region != "b" || r.commit.Fields != want {
		t.Errorf("%+v, want b's file to have %+v; %s", r.commit, want, r.msg)
	}
}

// A region that was named with a token and is lost: the record keeps who gave it.
func TestRule_ATokenKeepsItsRegion(t *testing.T) {
	e := rulesOf(&Record{From: "b", To: "a", HandOver: map[string]string{ruleKey: "t1"}, HandOverFrom: map[string]string{ruleKey: "c"}}, policy, aToB(func(map[string]cell) {}))
	e.lostHere(ruleMember, "b", e.file(ruleMember, "b"))
	if o := e.rec.LastWriters[ruleKey]; o.Region != "b" || !o.Unsure || o.Given != "t1" || o.By != "c" || e.rec.HandOver[ruleKey] != "" {
		t.Errorf("the record: %+v, %v", o, e.rec.HandOver)
	}
}

// No region is named beside one that does not show whether it runs, and none
// while its Flux is behind.
func TestRule_NobodyIsNamedBesideAnUnknown(t *testing.T) {
	e := rulesOf(&Record{From: "a", To: "b"}, policy, aToB(func(c map[string]cell) { set(c, "c", func(x *cell) { x.db.RunningPrimary = Unknown }) }))
	if why := e.notYet(ruleMember, "b", "t1"); !strings.Contains(why, "c does not show") {
		t.Errorf("c may run a primary: %q", why)
	}
	e = rulesOf(&Record{From: "a", To: "b"}, policy, aToB(func(c map[string]cell) {
		set(c, "b", func(x *cell) { x.file, x.db = "a", standbyWith("", "") })
		set(c, "a", func(x *cell) { x.applied = "a" })
	}))
	if r := e.nameAgain(ruleMember, "a", Demotion{}); r.commit != nil {
		t.Errorf("a has not applied the change before: %+v", r.commit)
	}
}

func TestRule_ARegionThatRunsIsTheLastWriter(t *testing.T) {
	runs := DBStatus{Found: true, Primary: true, RunningPrimary: True}
	for name, tc := range map[string]struct {
		o      LastWriter
		change func(*cell)
		want   string
	}{
		"b was named without a token and runs":     {LastWriter{Region: "c"}, func(*cell) {}, "b false"},
		"b does not run":                           {LastWriter{Region: "c"}, func(x *cell) { x.db = naming() }, "c false"},
		"b was named with a token":                 {LastWriter{Region: "c"}, func(x *cell) { x.tok = "t1" }, "c false"},
		"b has not applied its file":               {LastWriter{Region: "c"}, func(x *cell) { x.applied = "c" }, "c false"},
		"b does not answer":                        {LastWriter{Region: "c"}, func(x *cell) { x.silent = true }, "c false"},
		"it was not sure of b":                     {LastWriter{Region: "b", Unsure: true, Given: "t1"}, func(x *cell) { x.tok = "t1" }, "b false"},
		"it was not sure of b, which is a standby": {LastWriter{Region: "b", Unsure: true, Given: "t1"}, func(x *cell) { x.db = naming() }, "b true"},
	} {
		e := rulesOf(&Record{From: "b", To: "a", LastWriters: map[string]LastWriter{ruleKey: tc.o}}, policy, aToB(func(c map[string]cell) {
			set(c, "b", func(x *cell) { x.tok, x.db = "", runs; tc.change(x) })
		}))
		e.rec.seen(e.g, e.v)
		if o := e.rec.LastWriters[ruleKey]; fmt.Sprintf("%s %t", o.Region, o.Unsure) != tc.want {
			t.Errorf("%s: %+v, want %s", name, o, tc.want)
		}
	}
}

// b was named without a token after a, was lost, and showed the file of before
// when it answered again. Its Flux applies the one that named it next.
func TestRule_ARegionThatPromotesLateIsTheLastWriter(t *testing.T) {
	runs := DBStatus{Found: true, Primary: true, RunningPrimary: True}
	used := runs
	used.LastPromotionToken = "t1"
	for name, tc := range map[string]struct {
		token  string
		change func(*cell)
		want   string
	}{
		"it runs":                              {"", func(*cell) {}, "b"},
		"it runs, and not by the token of a":   {"t1", func(*cell) {}, "b"},
		"it runs by the token of a":            {"t1", func(x *cell) { x.db = used }, "a"},
		"it does not run":                      {"", func(x *cell) { x.db = naming() }, "a"},
		"it does not answer":                   {"", func(x *cell) { x.silent = true }, "a"},
		"it follows a already and is stopping": {"", func(x *cell) { x.applied = "a" }, "a"},
	} {
		rec := &Record{From: "b", To: "a", HandOver: map[string]string{ruleKey: "t1"}, Tokens: map[string]string{ruleKey: "t1"},
			LastWriters: map[string]LastWriter{ruleKey: {Region: "a", Token: tc.token, Named: "b"}}}
		e := rulesOf(rec, policy, aToB(func(c map[string]cell) {
			set(c, "b", func(x *cell) { x.file, x.tok, x.applied, x.db = "a", "", "b", runs; tc.change(x) })
		}))
		e.rec.seen(e.g, e.v)
		if o := e.rec.LastWriters[ruleKey]; o.Region != tc.want {
			t.Errorf("%s: the last writer is %q, want %q", name, o.Region, tc.want)
		}
		for _, tok := range []string{e.rec.HandOver[ruleKey], e.rec.Tokens[ruleKey]} {
			if (tok != "") != (tc.want == "a") {
				t.Errorf("%s: the older tokens: %v, %v", name, e.rec.HandOver, e.rec.Tokens)
			}
		}
	}
}

func TestRule_WhoWroteLastInThisMove(t *testing.T) {
	done := []Activity{{ID: step{PhaseDataPrimary, ruleMember}.id(), State: StateSucceeded}}
	owed := map[string]LastWriter{ruleKey: {Region: "c"}}
	for want, rec := range map[string]*Record{
		"a": {From: "a", To: "b"},
		"b": {From: "a", To: "b", Activity: done, LastWriters: owed},
		"c": {From: "a", To: "b", LastWriters: owed},
	} {
		if got := rec.writer(ruleMember); got != want {
			t.Errorf("%+v: %q, want %q", rec, got, want)
		}
	}
}

// The move c to b named b only to demote it once more, for its token. When the
// Primary is changed to a then, b has not become the writer by that.
func TestRule_ARegionNamedForItsTokenIsNotTheNewWriter(t *testing.T) {
	for _, again := range []bool{true, false} {
		rec := &Record{ID: "c-to-b-1", From: "c", To: "b"}
		if again {
			rec.LastWriters = map[string]LastWriter{ruleKey: {Region: "b", Demotion: Demotion{Attempts: 1, Restoring: true}}}
		}
		e := rulesOf(rec, policy, map[string]cell{
			"a": {file: "c", applied: "c", db: standbyWith("", "")},
			"b": {file: "b", applied: "b", db: naming()},
			"c": {file: "b", applied: "b", db: standbyWith("t1", "")},
		})
		for r, f := range e.v.Files[ruleKey] {
			f.Desired = "a"
			e.v.Files[ruleKey][r] = f
		}
		gs, errs := Groups([]Member{ruleMember})
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		want := map[bool]string{true: "c", false: "b"}[again]
		if res := Plan(gs[0], rec, e.v, policy); res.Record == nil || res.Record.To != "a" || res.Record.From != want {
			t.Errorf("named for its token %t: %+v, want a move from %s; %s", again, res.Record, want, res.Message)
		}
	}
}

// Every file names b, which promoted each member, and each database of b was then
// demoted once more by an older file: no file is to be changed by any step, and
// still each is promoted again, with the token of that demotion.
func TestRule_ASpentTokenOfAFinishedMoveIsReplaced(t *testing.T) {
	w, g := groupOf(t, true, "a", "a", "b")
	s := &gapRun{}
	w.setDesired("b")
	s.ticks(w, g, policy, 60)
	newer := map[string]string{}
	for k := range w.live {
		ms := w.live[k]["b"]
		if s.rec.Outcome != OutcomeConverged || ms.DB.RunningPrimary != True || ms.DB.LastPromotionToken == "" {
			t.Fatalf("setup: %s, %+v", s.rec.Message, ms.DB)
		}
		newer[k] = "tok-b-of-" + k
		ms.DB.Primary, ms.DB.RunningPrimary, ms.DB.DemotionToken, w.newest[k] = false, False, newer[k], newer[k]
	}
	s.ticks(w, g, policy, 60)
	for k, want := range newer {
		if db := w.live[k]["b"].DB; db.RunningPrimary != True || db.LastPromotionToken != want {
			t.Errorf("%s runs %s with %q, want %q; %s", k, db.RunningPrimary, db.LastPromotionToken, want, commitsString(w.commits))
		}
	}
}

// Every file names b with the token of a. The Primary was changed to a and back
// before a file was, and a was demoted once more by then: the move that was called
// back still owed b its promotion, so the new one gives b the newest token.
func TestRule_AMoveCalledBackBeforeItsFirstCommitStillPromotes(t *testing.T) {
	m := ruleMember
	rec := &Record{ID: "b-to-a-1", From: "b", To: "a", HandOver: map[string]string{ruleKey: "t1"}, HandOverFrom: map[string]string{ruleKey: "a"}}
	e := rulesOf(rec, policy, aToB(func(c map[string]cell) { set(c, "a", func(x *cell) { x.db = standbyWith("t2", "") }) }))
	for r, f := range e.v.Files[ruleKey] {
		f.Desired = "b"
		e.v.Files[ruleKey][r] = f
	}
	gs, errs := Groups([]Member{m})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	res := Plan(gs[0], rec, e.v, policy)
	if c := res.Commit; c == nil || c.Region != "b" || c.Fields.Primary != "b" || c.Fields.PromotionToken != "t2" {
		t.Errorf("%+v, want b to be named with t2; %s: %s", c, res.Outcome, res.Message)
	}
}

// a was lost, and the move away from it named b without a token. b is lost before
// it is seen to run, and a person sends the group to c. a, the last writer,
// answers by then: the new move knows of it and asks it for its token.
func TestRule_AMoveOnTheRightKeepsTheLastWriter(t *testing.T) {
	p := policy
	p.Fenced = true
	rec := &Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true}
	e := rulesOf(rec, p, aToB(func(c map[string]cell) {
		set(c, "b", func(x *cell) { x.tok, x.silent = "", true })
	}))
	for r, f := range e.v.Files[ruleKey] {
		f.Desired = "c"
		e.v.Files[ruleKey][r] = f
	}
	gs, errs := Groups([]Member{ruleMember})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	res := Plan(gs[0], rec, e.v, p)
	if r := res.Record; r == nil || r.From != "b" || r.To != "c" || !r.LossMode {
		t.Fatalf("the move: %+v, %s", r, res.Message)
	}
	if o := res.Record.LastWriters[ruleKey]; o.Region != "b" && o.Region != "a" || o.Region == "b" && (o.Prior == nil || o.Prior.Region != "a") {
		t.Errorf("the move does not know that a wrote last: %+v", o)
	}
}
