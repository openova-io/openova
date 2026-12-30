package correlate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// prbID returns a valid problem identifier that sorts by n.
func prbID(n int) string { return "PRB-" + ulid(n) }

func prb(n int, title, state string) store.Problem {
	return store.Problem{ID: prbID(n), Organization: "acme", Title: title, State: state, CreatedAt: t0.Add(-3 * time.Hour)}
}

// resolved returns incident n resolved at t0 + at, linked to problem record p (0 for none).
func resolved(n int, at time.Duration, p int) store.Incident {
	return incident(n, 3, func(in *store.Incident) {
		in.OpenedAt = t0.Add(-2 * time.Hour)
		resolve(in, t0.Add(at))
		if p != 0 {
			in.ProblemID = prbID(p)
		}
	})
}

// fp returns signal n of incident in (0 for none) with fingerprint alert/c1/a<f>, in state
// state, last seen at t0 + last.
func fp(n, f, in int, state string, last time.Duration) store.Signal {
	return with(sig(n, "deployment", "acme/web", 3, last), func(s *store.Signal) {
		s.Fingerprint = fmt.Sprintf("alert/c1/a%d", f)
		s.State = state
		if in != 0 {
			s.IncidentID = incID(in)
		}
	})
}

func seedAll(t *testing.T, problems []store.Problem, incidents []store.Incident, signals []store.Signal) *store.Memory {
	t.Helper()
	st := seed(t, nil, nil)
	if err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		for _, p := range problems {
			if err := tx.InsertProblem(ctx, p); err != nil {
				return err
			}
		}
		for _, in := range incidents {
			if err := tx.InsertIncident(ctx, in); err != nil {
				return err
			}
		}
		for _, s := range signals {
			if err := tx.InsertSignal(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func fmtRecurrence(r Recurrence) string {
	var res, ps []string
	for _, in := range r.Resolved {
		res = append(res, in.ID)
	}
	for _, p := range r.Problems {
		ps = append(ps, p.ID)
	}
	return fmt.Sprintf("%s %s fps=%s resolved=[%s] problems=[%s]", r.Organization, short(r.Subject()),
		strings.Join(r.Fingerprints, ","), shorts(res), shorts(ps))
}

func TestFindRecurrences(t *testing.T) {
	open, cleared := store.SignalOpen, store.SignalCleared
	ps := []store.Problem{prb(7, "web restarts", store.ProblemKnown), prb(8, "disk fills", store.ProblemOpen)}
	recurring := incident(2, 3, func(in *store.Incident) { in.OpenedAt = t0.Add(-10 * time.Minute) })
	beta := func(in store.Incident) store.Incident { in.Organization = "beta"; return in }
	cases := []struct {
		name      string
		incidents []store.Incident
		signals   []store.Signal
		want      []string
	}{
		{"an open signal repeats a cleared signal of a resolved incident",
			[]store.Incident{resolved(1, -30*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, -10*time.Minute)},
			[]string{"acme i2 fps=alert/c1/a1 resolved=[i1] problems=[]"}},
		{"a mitigated incident recurs too",
			[]store.Incident{resolved(1, -30*time.Minute, 7), incident(2, 3, func(in *store.Incident) {
				in.State = store.IncidentMitigated
			})},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)},
			[]string{"acme i2 fps=alert/c1/a1 resolved=[i1] problems=[p7]"}},
		{"resolved after the signal was last seen is no recurrence",
			[]store.Incident{resolved(1, -5*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, -10*time.Minute)}, nil},
		{"resolved when the signal was last seen is a recurrence",
			[]store.Incident{resolved(1, -10*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, -10*time.Minute)},
			[]string{"acme i2 fps=alert/c1/a1 resolved=[i1] problems=[]"}},
		{"an incident not resolved is no recurrence target",
			[]store.Incident{incident(1, 3, func(in *store.Incident) { in.State = store.IncidentMitigated }), recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)}, nil},
		{"a merged incident counts as the resolved incident it joined",
			[]store.Incident{resolved(3, -30*time.Minute, 0), incident(1, 3, func(in *store.Incident) { in.ParentID = incID(3) }),
				recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)},
			[]string{"acme i2 fps=alert/c1/a1 resolved=[i3] problems=[]"}},
		{"an incident linked to a problem record already is no recurrence",
			[]store.Incident{resolved(1, -30*time.Minute, 0), incident(2, 3, func(in *store.Incident) { in.ProblemID = prbID(8) })},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)}, nil},
		{"a merged incident is no recurrence; its parent is the one asked",
			[]store.Incident{resolved(1, -30*time.Minute, 0), incident(4, 3, nil),
				incident(2, 3, func(in *store.Incident) { in.ParentID = incID(4) })},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)}, nil},
		{"a cleared signal outside any incident is no evidence",
			[]store.Incident{resolved(1, -30*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 1, 0, cleared, -40*time.Minute), fp(3, 1, 1, cleared, -50*time.Minute),
				fp(2, 1, 2, open, 0)},
			[]string{"acme i2 fps=alert/c1/a1 resolved=[i1] problems=[]"}},
		{"another fingerprint is no recurrence",
			[]store.Incident{resolved(1, -30*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 5, 1, cleared, -40*time.Minute), fp(2, 1, 2, open, 0)}, nil},
		{"only open signals of the incident are compared",
			[]store.Incident{resolved(1, -30*time.Minute, 0), recurring},
			[]store.Signal{fp(1, 1, 1, cleared, -40*time.Minute), fp(2, 1, 2, cleared, 0), fp(3, 4, 2, open, 0)}, nil},
		{"Organizations are apart",
			[]store.Incident{beta(resolved(1, -30*time.Minute, 0)), recurring},
			[]store.Signal{with(fp(1, 1, 1, cleared, -40*time.Minute), func(s *store.Signal) { s.Organization = "beta" }),
				fp(2, 1, 2, open, 0)}, nil},
		{"the most recently resolved first, each problem record once, at most five",
			[]store.Incident{recurring, resolved(3, -60*time.Minute, 7), resolved(4, -50*time.Minute, 8),
				resolved(5, -40*time.Minute, 0), resolved(6, -30*time.Minute, 7), resolved(7, -20*time.Minute, 0),
				resolved(8, -50*time.Minute, 0)},
			[]store.Signal{fp(2, 1, 2, open, 0), fp(9, 3, 2, open, 0), fp(13, 1, 3, cleared, -90*time.Minute),
				fp(14, 1, 4, cleared, -90*time.Minute), fp(15, 3, 5, cleared, -90*time.Minute),
				fp(16, 1, 6, cleared, -90*time.Minute), fp(17, 1, 7, cleared, -90*time.Minute),
				fp(18, 1, 8, cleared, -90*time.Minute), fp(19, 1, 6, cleared, -95*time.Minute)},
			[]string{"acme i2 fps=alert/c1/a1,alert/c1/a3 resolved=[i7,i6,i5,i4,i8] problems=[p7,p8]"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := seedAll(t, ps, c.incidents, c.signals)
			recs, err := FindRecurrences(context.Background(), st, "acme")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range recs {
				got = append(got, fmtRecurrence(r))
			}
			if fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Fatalf("recurrences\n%v\nwant\n%v", got, c.want)
			}
		})
	}
}

// linkStore seeds problem records 7 (known) and 8, incident 1 resolved at t0-30m and linked
// to none, incident 3 resolved at t0-40m and linked to 7, both with a cleared signal of
// fingerprint a1, and incident 2, open, whose open signal of a1 was seen at t0-10m.
func linkStore(t *testing.T) *store.Memory {
	return seedAll(t, []store.Problem{prb(7, "web restarts", store.ProblemKnown), prb(8, "disk fills", store.ProblemOpen)},
		[]store.Incident{resolved(1, -30*time.Minute, 0), resolved(3, -40*time.Minute, 7),
			incident(2, 2, func(in *store.Incident) { in.OpenedAt = t0.Add(-10 * time.Minute) })},
		[]store.Signal{fp(1, 1, 1, store.SignalCleared, -45*time.Minute), fp(3, 1, 3, store.SignalCleared, -50*time.Minute),
			fp(2, 1, 2, store.SignalOpen, -10*time.Minute)})
}

func recurrenceIn(t *testing.T, st store.Store) Recurrence {
	t.Helper()
	recs, err := FindRecurrences(context.Background(), st, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("recurrences %+v", recs)
	}
	return recs[0]
}

func TestPrepareRecurrence(t *testing.T) {
	rec := recurrenceIn(t, linkStore(t))
	req, rule := PrepareRecurrence(rec)
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"task":"link-problem","organization":"acme","incident":{"incidentId":"` + incID(2) + `","title":"incident 2",` +
		`"severity":2,"state":"open","openedAt":"2026-12-01T08:50:00Z","fingerprints":["alert/c1/a1"]},"resolved":[` +
		`{"incidentId":"` + incID(1) + `","title":"incident 1","resolvedAt":"2026-12-01T08:30:00Z","problemId":""},` +
		`{"incidentId":"` + incID(3) + `","title":"incident 3","resolvedAt":"2026-12-01T08:20:00Z","problemId":"` + prbID(7) + `"}],` +
		`"problems":[{"problemId":"` + prbID(7) + `","title":"web restarts","state":"known"}],"allowed":["link","none"]}`
	if string(raw) != want {
		t.Fatalf("request\n%s\nwant\n%s", raw, want)
	}
	if want := (ProblemAnswer{Decision: ProblemLink, ProblemID: prbID(7), RecurrenceOf: incID(3),
		Reason: "rule: repeats " + incID(3) + ", which is linked to " + prbID(7)}); rule != want {
		t.Fatalf("rule %+v, want %+v", rule, want)
	}

	rec.Resolved, rec.Problems = rec.Resolved[:1], nil
	req, rule = PrepareRecurrence(rec)
	raw, err = json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"problems":[],"allowed"`) {
		t.Fatalf("no problem record is not an empty list: %s", raw)
	}
	if want := (ProblemAnswer{Decision: ProblemLink, ProblemID: ProblemNew, RecurrenceOf: incID(1),
		Reason: "rule: repeats " + incID(1) + ", which is linked to no problem record"}); rule != want {
		t.Fatalf("rule %+v, want %+v", rule, want)
	}
}

func fmtLinked(l Linked) string {
	return fmt.Sprintf("%s %s %s of=%s created=%t both=%t %s", l.Decision, short(l.IncidentID), short(l.ProblemID),
		short(l.RecurrenceOf), l.Created, l.LinkedRecurrence, l.Note)
}

func problems900() Linker {
	n := 899
	return Linker{NewProblemID: func() string { n++; return prbID(n) }}
}

func TestLinkerApply(t *testing.T) {
	agent := Actor{Kind: store.ByAgent, Name: "problem-manager"}
	link := func(p string, of int) ProblemAnswer {
		return ProblemAnswer{Decision: ProblemLink, ProblemID: p, RecurrenceOf: incID(of), Reason: "same fault"}
	}
	const records = "p7 known \"web restarts\"\np8 open \"disk fills\"\n"
	const sigs = "s1>i1\ns2>i2\ns3>i3\n"
	const untouched = "i1 resolved parent=- sev=3/rules problem=- events=\n" +
		"i2 open parent=- sev=2/rules problem=- events=\n" +
		"i3 resolved parent=- sev=3/rules problem=p7 events=\n" + records + sigs
	cases := []struct {
		name      string
		meanwhile func(context.Context, store.Tx) error
		a         ProblemAnswer
		by        Actor
		wantErr   error
		want      string // fmtLinked
		after     string // dump; empty means untouched
	}{
		{"the rules link to the problem record of the resolved incident", nil, link(prbID(7), 3), Rules, nil,
			"link i2 p7 of=i3 created=false both=false ",
			"i1 resolved parent=- sev=3/rules problem=- events=\n" +
				"i2 open parent=- sev=2/rules problem=p7 events=correlate-rules:problem_linked\n" +
				"i3 resolved parent=- sev=3/rules problem=p7 events=\n" + records + sigs},
		{"a new problem record links both incidents", nil, link(ProblemNew, 1), agent, nil,
			"link i2 p900 of=i1 created=true both=true ",
			"i1 resolved parent=- sev=3/rules problem=p900 events=problem-manager:problem_linked\n" +
				"i2 open parent=- sev=2/rules problem=p900 events=problem-manager:problem_linked\n" +
				"i3 resolved parent=- sev=3/rules problem=p7 events=\n" + records + "p900 open \"incident 1\"\n" + sigs},
		{"an offered record links a resolved incident that had none", nil, link(prbID(7), 1), agent, nil,
			"link i2 p7 of=i1 created=false both=true ",
			"i1 resolved parent=- sev=3/rules problem=p7 events=problem-manager:problem_linked\n" +
				"i2 open parent=- sev=2/rules problem=p7 events=problem-manager:problem_linked\n" +
				"i3 resolved parent=- sev=3/rules problem=p7 events=\n" + records + sigs},
		{"a new record is not opened when the resolved incident was linked meanwhile",
			update(1, func(in *store.Incident) { in.ProblemID = prbID(8) }), link(ProblemNew, 1), agent, nil,
			"link i2 p8 of=i1 created=false both=false " + incID(1) + " is linked to " + prbID(8) + " by now",
			"i1 resolved parent=- sev=3/rules problem=p8 events=\n" +
				"i2 open parent=- sev=2/rules problem=p8 events=problem-manager:problem_linked\n" +
				"i3 resolved parent=- sev=3/rules problem=p7 events=\n" + records + sigs},
		{"an incident linked meanwhile is kept as it is",
			update(2, func(in *store.Incident) { in.ProblemID = prbID(8) }), link(ProblemNew, 1), agent, nil,
			"link i2 - of=- created=false both=false the incident is linked to " + prbID(8) + " already", ""},
		{"none writes nothing", nil, ProblemAnswer{Decision: ProblemNone, Reason: "a coincidence"}, agent, nil,
			"none i2 - of=- created=false both=false ", ""},
		{"a resolved incident not offered is refused", nil, link(ProblemNew, 2), agent, ErrBadDecision, "", ""},
		{"a problem record not offered is refused", nil, link(prbID(8), 1), agent, ErrBadDecision, "", ""},
		{"a link to no problem record is refused", nil, link("", 1), agent, ErrBadDecision, "", ""},
		{"an unknown decision is refused", nil, ProblemAnswer{Decision: "close", ProblemID: prbID(7), RecurrenceOf: incID(3)},
			agent, ErrBadDecision, "", ""},
		{"a person is no actor of a decision", nil, link(prbID(7), 3), Actor{Kind: store.ByPerson, Name: "a@acme.example"},
			ErrBadDecision, "", ""},
		{"an actor needs a name", nil, link(prbID(7), 3), Actor{Kind: store.ByRules}, ErrBadDecision, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := linkStore(t)
			rec := recurrenceIn(t, st)
			before := dump(t, st)
			if before != untouched {
				t.Fatalf("seed\n%s", before)
			}
			if c.meanwhile != nil {
				if err := st.InTx(ctx, c.meanwhile); err != nil {
					t.Fatal(err)
				}
				before = dump(t, st)
			}
			var got Linked
			err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				var err error
				got, err = problems900().Apply(ctx, tx, rec, c.a, c.by, t0)
				return err
			})
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("error %v, want %v", err, c.wantErr)
				}
				if after := dump(t, st); after != before {
					t.Fatalf("an error wrote\n%s", after)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := fmtLinked(got); s != c.want {
				t.Fatalf("result %q, want %q", s, c.want)
			}
			want := c.after
			if want == "" {
				want = before
			}
			if after := dump(t, st); after != want {
				t.Fatalf("store\n%s\nwant\n%s", after, want)
			}
		})
	}
}

// TestProblemTimeline: the new record states the recurrence and the entries hold the decision.
func TestProblemTimeline(t *testing.T) {
	ctx := context.Background()
	st := linkStore(t)
	rec := recurrenceIn(t, st)
	by := Actor{Kind: store.ByAgent, Name: "problem-manager"}
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := problems900().Apply(ctx, tx, rec, ProblemAnswer{Decision: ProblemLink, ProblemID: ProblemNew,
			RecurrenceOf: incID(1), Reason: "same fault"}, by, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p, err := st.GetProblem(ctx, "acme", prbID(900))
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.Problem{ID: prbID(900), Organization: "acme", Title: "incident 1", State: store.ProblemOpen,
		Statement: incID(2) + " repeats " + incID(1) + ", resolved at 2026-12-01T08:30:00Z (alert/c1/a1).",
		CreatedAt: t0}); !p.CreatedAt.Equal(want.CreatedAt) || p.ID != want.ID || p.Organization != want.Organization ||
		p.Title != want.Title || p.State != want.State || p.Statement != want.Statement {
		t.Fatalf("problem record %+v, want %+v", p, want)
	}
	entry := func(n int) string {
		evs, err := st.ListIncidentEvents(ctx, "acme", incID(n))
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || !evs[0].At.Equal(t0) || evs[0].ActorKind != store.ByAgent || evs[0].Actor != by.Name ||
			evs[0].Kind != EventProblemLinked {
			t.Fatalf("timeline %+v", evs)
		}
		return string(evs[0].Data)
	}
	if got, want := entry(2), `{"created":true,"problemId":"`+prbID(900)+`","reason":"same fault","recurrenceOf":"`+
		incID(1)+`"}`; got != want {
		t.Fatalf("recurring\n%s\nwant\n%s", got, want)
	}
	if got, want := entry(1), `{"created":true,"problemId":"`+prbID(900)+`","reason":"same fault","recurrence":"`+
		incID(2)+`"}`; got != want {
		t.Fatalf("resolved\n%s\nwant\n%s", got, want)
	}
}

func TestUnlink(t *testing.T) {
	ctx := context.Background()
	st := linkStore(t)
	rec := recurrenceIn(t, st)
	var l Linked
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		l, err = problems900().Apply(ctx, tx, rec, ProblemRule(Recurrence{Resolved: rec.Resolved[:1]}), Rules, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	by := Actor{Kind: store.ByAgent, Name: "problem-manager"}
	unlink := func(l Linked) bool {
		var wrote bool
		if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			wrote, err = Unlink(ctx, tx, l, by, t0.Add(time.Minute))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return wrote
	}
	// A person linked the resolved incident to record 8 since: that link stays.
	if err := st.InTx(ctx, update(1, func(in *store.Incident) { in.ProblemID = prbID(8) })); err != nil {
		t.Fatal(err)
	}
	if !unlink(l) {
		t.Fatal("unlink wrote nothing")
	}
	want := "i1 resolved parent=- sev=3/rules problem=p8 events=correlate-rules:problem_linked\n" +
		"i2 open parent=- sev=2/rules problem=- events=correlate-rules:problem_linked,problem-manager:problem_unlinked\n" +
		"i3 resolved parent=- sev=3/rules problem=p7 events=\n" +
		"p7 known \"web restarts\"\np8 open \"disk fills\"\np900 open \"incident 1\"\n" +
		"s1>i1\ns2>i2\ns3>i3\n"
	if got := dump(t, st); got != want {
		t.Fatalf("store\n%s\nwant\n%s", got, want)
	}
	if unlink(l) {
		t.Fatal("a second unlink wrote again")
	}
	if unlink(Linked{Organization: "acme", Decision: ProblemNone, IncidentID: incID(2)}) {
		t.Fatal("unlinking none wrote")
	}
	evs, err := st.ListIncidentEvents(ctx, "acme", incID(2))
	if err != nil {
		t.Fatal(err)
	}
	if d := string(evs[len(evs)-1].Data); d != `{"problemId":"`+prbID(900)+`"}` {
		t.Fatalf("problem_unlinked %s", d)
	}
	// Both links of a new record are removed when both are still in place.
	st = linkStore(t)
	rec = recurrenceIn(t, st)
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		l, err = problems900().Apply(ctx, tx, rec, ProblemAnswer{Decision: ProblemLink, ProblemID: ProblemNew,
			RecurrenceOf: incID(1)}, Rules, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !unlink(l) {
		t.Fatal("unlink wrote nothing")
	}
	if got := dump(t, st); !strings.HasPrefix(got,
		"i1 resolved parent=- sev=3/rules problem=- events=correlate-rules:problem_linked,problem-manager:problem_unlinked\n"+
			"i2 open parent=- sev=2/rules problem=- events=correlate-rules:problem_linked,problem-manager:problem_unlinked\n") {
		t.Fatalf("store\n%s", got)
	}
}

func TestProblemEngineTick(t *testing.T) {
	ctx := context.Background()
	st := linkStore(t)
	e := &ProblemEngine{Store: st, Linker: problems900(), Now: func() time.Time { return t0 }}
	got, err := e.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Organization != "acme" || fmtLinked(got[0]) != "link i2 p7 of=i3 created=false both=false " {
		t.Fatalf("tick %+v", got)
	}
	evs, err := st.ListIncidentEvents(ctx, "acme", incID(2))
	if err != nil || len(evs) != 1 || evs[0].Actor != RuleActor || !evs[0].At.Equal(t0) {
		t.Fatalf("timeline %+v %v", evs, err)
	}
	if again, err := e.Tick(ctx); err != nil || len(again) != 0 {
		t.Fatalf("a second tick %+v %v", again, err)
	}
}
