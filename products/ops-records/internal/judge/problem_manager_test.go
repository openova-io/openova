package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/correlate"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

func prbID(n int) string { return "PRB-" + ulid(n) }

// problemIDs makes the identifiers of new problem records: PRB 50, 51, and so on.
func problemIDs() correlate.Linker {
	n := 49
	return correlate.Linker{NewProblemID: func() string { n++; return prbID(n) }}
}

// The recurrence scenario: incident 5 ("disk full on db") was resolved at t0-30m and holds the
// cleared signal of the fingerprint alert/c1/a5; incident 6 opened at t0-5m holds an open signal
// of the same fingerprint.
var (
	diskResolvedAt = t0.Add(-30 * time.Minute)
	diskResolved   = store.Incident{ID: incID(5), Organization: "acme", Title: "disk full on db", Severity: 2,
		SeveritySetBy: store.ByRules, State: store.IncidentResolved, OpenedBy: store.ByRules,
		OpenedAt: t0.Add(-time.Hour), ResolvedAt: &diskResolvedAt}
	diskCleared = store.Signal{ID: ulid(5), Organization: "acme", Source: store.SourceAlert, Kind: "disk-full",
		EntityKind: "statefulset", EntityRef: "acme/db", Cluster: "c1", SeverityFloor: 2, Title: "disk full on db",
		Fingerprint: "alert/c1/a5", State: store.SignalCleared, FirstSeen: t0.Add(-time.Hour),
		LastSeen: t0.Add(-40 * time.Minute), IncidentID: incID(5)}
	diskAgain = store.Incident{ID: incID(6), Organization: "acme", Title: "disk full on db again", Severity: 3,
		SeveritySetBy: store.ByRules, State: store.IncidentOpen, OpenedBy: store.ByRules, OpenedAt: t0.Add(-5 * time.Minute)}
	diskOpen = store.Signal{ID: ulid(6), Organization: "acme", Source: store.SourceAlert, Kind: "disk-full",
		EntityKind: "statefulset", EntityRef: "acme/db", Cluster: "c1", SeverityFloor: 3, Title: "disk full on db",
		Fingerprint: "alert/c1/a5", State: store.SignalOpen, FirstSeen: t0.Add(-5 * time.Minute),
		LastSeen: t0.Add(-5 * time.Minute), IncidentID: incID(6)}
)

// recurrenceOffered is the exact text the problem-manager is offered about the scenario: the
// dispatcher sends the request with its keys sorted.
const recurrenceOffered = `{"allowed":["link","none"],"incident":{"fingerprints":["alert/c1/a5"],` +
	`"incidentId":"INC-01JCF0R1K2M3N4P5Q6R7S80006","openedAt":"2026-12-01T08:55:00Z","severity":3,"state":"open",` +
	`"title":"disk full on db again"},"organization":"acme","problems":[],"resolved":[{"incidentId":` +
	`"INC-01JCF0R1K2M3N4P5Q6R7S80005","problemId":"","resolvedAt":"2026-12-01T08:30:00Z","title":"disk full on db"}],` +
	`"task":"link-problem"}`

func linkAnswer(problemID, recurrenceOf string) string {
	return fmt.Sprintf(`{"decision":"link","problemId":"%s","recurrenceOf":"%s","reason":"the disk fills again"}`,
		problemID, recurrenceOf)
}

const noneAnswer = `{"decision":"none","problemId":"","recurrenceOf":"","reason":"a different cause"}`

func recurrenceRig(t *testing.T, incidents ...store.Incident) *rig {
	t.Helper()
	if len(incidents) == 0 {
		incidents = []store.Incident{diskResolved, diskAgain}
	}
	return newRig(t, nil, incidents, []store.Signal{diskCleared, diskOpen})
}

// withEarlier adds incident 7, resolved at t0-20m (after incident 5) with a cleared signal of
// the fingerprint alert/c1/a5, and links incident 5 to the problem record PRB 40.
func (r *rig) withEarlier(t *testing.T) {
	t.Helper()
	at := t0.Add(-20 * time.Minute)
	seven := diskResolved
	seven.ID, seven.Title, seven.OpenedAt, seven.ResolvedAt = incID(7), "disk full on db at noon", t0.Add(-25*time.Minute), &at
	s := diskCleared
	s.ID, s.IncidentID, s.FirstSeen, s.LastSeen = ulid(7), incID(7), t0.Add(-25*time.Minute), t0.Add(-22*time.Minute)
	err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		if err := tx.InsertProblem(ctx, store.Problem{ID: prbID(40), Organization: "acme", Title: "disk full",
			State: store.ProblemOpen, CreatedAt: t0.Add(-2 * time.Hour)}); err != nil {
			return err
		}
		five, err := tx.GetIncident(ctx, "acme", incID(5))
		if err != nil {
			return err
		}
		five.ProblemID = prbID(40)
		return errors.Join(tx.UpdateIncident(ctx, five), tx.InsertIncident(ctx, seven), tx.InsertSignal(ctx, s))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// recurrence finds the one recurrence of the rig's store.
func (r *rig) recurrence(t *testing.T) correlate.Recurrence {
	t.Helper()
	recs, err := correlate.FindRecurrences(context.Background(), r.st, "")
	if err != nil || len(recs) != 1 {
		t.Fatalf("%d recurrences (%v), want 1", len(recs), err)
	}
	return recs[0]
}

// problemOf returns the problem record of the incident, "" for none.
func (r *rig) problemOf(t *testing.T, incidentID string) string {
	t.Helper()
	return r.incident(t, incidentID).ProblemID
}

func TestValidateProblemLink(t *testing.T) {
	req := correlate.ProblemRequest{Task: correlate.TaskLinkProblem, Organization: "acme",
		Resolved: []correlate.ResolvedIncident{{IncidentID: incID(5)}},
		Problems: []correlate.ProblemRecord{{ProblemID: prbID(40)}},
		Allowed:  []string{correlate.ProblemLink, correlate.ProblemNone}}
	onlyNone := req
	onlyNone.Allowed = []string{correlate.ProblemNone}
	reason := "the disk fills again"
	for _, tc := range []struct {
		name, answer string
		req          correlate.ProblemRequest
		want         correlate.ProblemAnswer
		err          string
	}{
		{name: "link_new", answer: linkAnswer(correlate.ProblemNew, incID(5)), req: req,
			want: correlate.ProblemAnswer{Decision: correlate.ProblemLink, ProblemID: correlate.ProblemNew,
				RecurrenceOf: incID(5), Reason: reason}},
		{name: "link_offered", answer: linkAnswer(prbID(40), incID(5)), req: req,
			want: correlate.ProblemAnswer{Decision: correlate.ProblemLink, ProblemID: prbID(40), RecurrenceOf: incID(5),
				Reason: reason}},
		{name: "none", answer: "\n" + noneAnswer + " ", req: req,
			want: correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "a different cause"}},
		{name: "not_json", answer: `link`, req: req, err: "the answer is not one JSON object"},
		{name: "list", answer: `[` + noneAnswer + `]`, req: req, err: "the answer is not one JSON object"},
		{name: "unknown_key", answer: `{"decision":"none","problemId":"","recurrenceOf":"","reason":"r","title":"t"}`,
			req: req, err: `unknown key "title"`},
		{name: "missing_key", answer: `{"decision":"none","problemId":"","reason":"r"}`, req: req,
			err: "recurrenceOf is missing"},
		{name: "null_value", answer: `{"decision":"none","problemId":null,"recurrenceOf":"","reason":"r"}`, req: req,
			err: "problemId is null"},
		{name: "not_a_string", answer: `{"decision":true,"problemId":"","recurrenceOf":"","reason":"r"}`, req: req,
			err: "decision is not a string"},
		{name: "unknown_decision", answer: `{"decision":"close","problemId":"","recurrenceOf":"","reason":"r"}`, req: req,
			err: `decision "close" is not link or none`},
		{name: "not_allowed", answer: linkAnswer(correlate.ProblemNew, incID(5)), req: onlyNone,
			err: "decision link is not allowed"},
		{name: "recurrence_not_offered", answer: linkAnswer(correlate.ProblemNew, incID(9)), req: req,
			err: `recurrenceOf "INC-01JCF0R1K2M3N4P5Q6R7S80009" is not an offered resolved incident`},
		{name: "problem_not_offered", answer: linkAnswer(prbID(41), incID(5)), req: req,
			err: `problemId "PRB-01JCF0R1K2M3N4P5Q6R7S80041" is not an offered problem record or new`},
		{name: "link_without_problem", answer: linkAnswer("", incID(5)), req: req,
			err: `problemId "" is not an offered problem record or new`},
		{name: "none_with_problem", answer: fmt.Sprintf(`{"decision":"none","problemId":"%s","recurrenceOf":"","reason":"r"}`,
			prbID(40)), req: req, err: `none names the problem "PRB-01JCF0R1K2M3N4P5Q6R7S80040" of ""`},
		{name: "none_with_recurrence", answer: fmt.Sprintf(`{"decision":"none","problemId":"","recurrenceOf":"%s","reason":"r"}`,
			incID(5)), req: req, err: `none names the problem "" of "INC-01JCF0R1K2M3N4P5Q6R7S80005"`},
		{name: "blank_reason", answer: fmt.Sprintf(`{"decision":"link","problemId":"new","recurrenceOf":"%s","reason":"  "}`,
			incID(5)), req: req, err: "the reason is blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateProblemLink(tc.req, json.RawMessage(tc.answer))
			if tc.err != "" {
				if !errors.Is(err, ErrInvalidAnswer) || err.Error() != ErrInvalidAnswer.Error()+": "+tc.err {
					t.Fatalf("error %v, want %s", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v (%v), want %+v", got, err, tc.want)
			}
		})
	}
}

func TestProblemLinkingUrgency(t *testing.T) {
	for _, tc := range []struct {
		severity int
		urgent   bool
	}{{1, true}, {2, true}, {3, false}, {4, false}} {
		x := diskAgain
		x.Severity = tc.severity
		q := ProblemLinking(correlate.Recurrence{Organization: "acme", Incident: x,
			Resolved: []store.Incident{diskResolved}}, problemIDs())
		if q.Urgent != tc.urgent || q.Judge != ProblemManager || q.SubjectKind != SubjectRecurrence || q.SubjectID != incID(6) {
			t.Fatalf("severity %d: question %s %s %s urgent %t", tc.severity, q.Judge, q.SubjectKind, q.SubjectID, q.Urgent)
		}
	}
}

func TestProblemManagerFakeAgent(t *testing.T) {
	ask := func(t *testing.T, r *rig) string {
		t.Helper()
		id, err := r.d.Ask(context.Background(), ProblemLinking(r.recurrence(t), problemIDs()))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// linkedNew checks that incidents 6 and 5 are linked to the new problem record PRB 50 by the
	// actor kind by.
	linkedNew := func(t *testing.T, r *rig, by string) {
		t.Helper()
		for _, id := range []string{incID(6), incID(5)} {
			if got := r.problemOf(t, id); got != prbID(50) {
				t.Fatalf("incident %s is linked to %q, want %s", id, got, prbID(50))
			}
			if k := r.kinds(t, id); k != by+":"+correlate.EventProblemLinked {
				t.Fatalf("timeline of %s %s", id, k)
			}
		}
		p, err := r.st.GetProblem(context.Background(), "acme", prbID(50))
		want := "INC-01JCF0R1K2M3N4P5Q6R7S80006 repeats INC-01JCF0R1K2M3N4P5Q6R7S80005, resolved at " +
			"2026-12-01T08:30:00Z (alert/c1/a5)."
		if err != nil || p.Title != "disk full on db" || p.State != store.ProblemOpen || p.Statement != want {
			t.Fatalf("problem %+v (%v)", p, err)
		}
	}
	t.Run("valid", func(t *testing.T) {
		r := recurrenceRig(t)
		id := ask(t, r)
		if tm := r.clock.next(t); tm.d != 300*time.Second {
			t.Fatalf("deadline %s, want 300s", tm.d)
		}
		c := r.agent.next(t)
		if want := "http://kagent-controller.acme.svc.cluster.local:8083/agents/acme/problem-manager"; c.url != want {
			t.Fatalf("url %s, want %s", c.url, want)
		}
		if c.bearer != "agent-token-acme-problem-manager" {
			t.Fatalf("bearer %s", c.bearer)
		}
		want := TokenRequest{Organization: "acme", Agent: ProblemManager, Tier: TierViewer, TTLSeconds: 1800}
		if len(r.tokens.reqs) != 1 || r.tokens.reqs[0] != want {
			t.Fatalf("token requests %+v", r.tokens.reqs)
		}
		if c.text != recurrenceOffered {
			t.Fatalf("offered\n%s\nwant\n%s", c.text, recurrenceOffered)
		}
		c.answer(linkAnswer(correlate.ProblemNew, incID(5)))
		j := r.outcome(t, store.OutcomeApplied)
		var rule correlate.ProblemAnswer
		wantRule := correlate.ProblemAnswer{Decision: correlate.ProblemLink, ProblemID: correlate.ProblemNew,
			RecurrenceOf: incID(5), Reason: "rule: repeats INC-01JCF0R1K2M3N4P5Q6R7S80005, which is linked to no problem record"}
		if err := json.Unmarshal(j.RuleResult, &rule); err != nil || rule != wantRule {
			t.Fatalf("rule result %s (%v), want %+v", j.RuleResult, err, wantRule)
		}
		if j.ID != id || j.Judge != ProblemManager || j.SubjectKind != SubjectRecurrence || j.SubjectID != incID(6) {
			t.Fatalf("judgement %+v", j)
		}
		linkedNew(t, r, store.ByAgent)
	})
	t.Run("urgent_keeps_the_background_deadline", func(t *testing.T) {
		hot := diskAgain
		hot.Severity = 1
		r := recurrenceRig(t, diskResolved, hot)
		ask(t, r)
		if tm := r.clock.next(t); tm.d != 300*time.Second {
			t.Fatalf("deadline %s, want 300s: the problem-manager has no urgent deadline", tm.d)
		}
	})
	t.Run("rule_links_the_known_problem", func(t *testing.T) {
		r := recurrenceRig(t)
		r.withEarlier(t)
		ask(t, r)
		tm := r.clock.next(t)
		r.agent.next(t)
		tm.fire()
		j := r.outcome(t, store.OutcomeTimeout)
		var rule correlate.ProblemAnswer
		wantRule := correlate.ProblemAnswer{Decision: correlate.ProblemLink, ProblemID: prbID(40), RecurrenceOf: incID(5),
			Reason: "rule: repeats INC-01JCF0R1K2M3N4P5Q6R7S80005, which is linked to PRB-01JCF0R1K2M3N4P5Q6R7S80040"}
		if err := json.Unmarshal(j.RuleResult, &rule); err != nil || rule != wantRule {
			t.Fatalf("rule result %s (%v), want %+v", j.RuleResult, err, wantRule)
		}
		if got := r.problemOf(t, incID(6)); got != prbID(40) {
			t.Fatalf("incident 6 is linked to %q", got)
		}
		if got := r.problemOf(t, incID(7)); got != "" {
			t.Fatalf("incident 7 is linked to %q", got)
		}
		if k := r.kinds(t, incID(6)) + "|" + r.kinds(t, incID(5)); k != "rules:problem_linked|" {
			t.Fatalf("timelines %s", k)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		r := recurrenceRig(t)
		ask(t, r)
		r.clock.next(t)
		r.agent.next(t).answer(linkAnswer(prbID(41), incID(5)))
		j := r.outcome(t, store.OutcomeRejectedInvalid)
		var got correlate.ProblemAnswer
		if err := json.Unmarshal(j.Answer, &got); err != nil || got.ProblemID != prbID(41) {
			t.Fatalf("recorded answer %s (%v)", j.Answer, err)
		}
		linkedNew(t, r, store.ByRules)
	})
	t.Run("timeout", func(t *testing.T) {
		r := recurrenceRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		r.agent.next(t)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		linkedNew(t, r, store.ByRules)
	})
	t.Run("late_and_valid", func(t *testing.T) {
		r := recurrenceRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		c := r.agent.next(t)
		r.clock.advance(300 * time.Second)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		linkedNew(t, r, store.ByRules)
		r.clock.advance(time.Minute)
		c.answer(noneAnswer)
		r.outcome(t, store.OutcomeLateApplied)
		for _, id := range []string{incID(6), incID(5)} {
			if got := r.problemOf(t, id); got != "" {
				t.Fatalf("incident %s is still linked to %q", id, got)
			}
		}
		if k := r.kinds(t, incID(6)); k != "rules:problem_linked,agent:problem_unlinked,agent:judge_late" {
			t.Fatalf("timeline of incident 6 %s", k)
		}
		if k := r.kinds(t, incID(5)); k != "rules:problem_linked,agent:problem_unlinked" {
			t.Fatalf("timeline of incident 5 %s", k)
		}
		if got := r.revision(t, incID(6)); got != "unlinked" {
			t.Fatalf("revision %q", got)
		}
		if _, err := r.st.GetProblem(context.Background(), "acme", prbID(50)); err != nil {
			t.Fatalf("the problem record the rules opened is gone: %v", err)
		}
	})
	t.Run("late_and_invalid", func(t *testing.T) {
		r := recurrenceRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		c := r.agent.next(t)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		c.answer(`{"decision":"none","reason":"no"}`)
		r.outcome(t, store.OutcomeLateRejected)
		linkedNew(t, r, store.ByRules)
	})
}

func TestReviseProblemLink(t *testing.T) {
	agent := correlate.Actor{Kind: store.ByAgent, Name: ProblemManager}
	for _, tc := range []struct {
		name     string
		earlier  bool                            // the scenario with incident 7 and PRB 40
		act      func(six, five *store.Incident) // what a person did after the rules
		answer   correlate.ProblemAnswer
		revision string
		six      string // the problem records of incidents 6, 5 and 7 after the revision
		five     string
		seven    string
		timeline string // the timelines of incidents 6, 5 and 7, joined by |
	}{
		{name: "kept_new", answer: correlate.ProblemAnswer{Decision: correlate.ProblemLink, ProblemID: correlate.ProblemNew,
			RecurrenceOf: incID(5), Reason: "r"}, revision: "kept", six: prbID(50), five: prbID(50),
			timeline: "rules:problem_linked,agent:judge_late|rules:problem_linked|"},
		{name: "kept_known", earlier: true, answer: correlate.ProblemAnswer{Decision: correlate.ProblemLink,
			ProblemID: prbID(40), RecurrenceOf: incID(7), Reason: "r"}, revision: "kept", six: prbID(40), five: prbID(40),
			timeline: "rules:problem_linked,agent:judge_late||"},
		{name: "unlinked", answer: correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "r"},
			revision: "unlinked",
			timeline: "rules:problem_linked,agent:problem_unlinked,agent:judge_late|rules:problem_linked,agent:problem_unlinked|"},
		{name: "relinked", earlier: true, answer: correlate.ProblemAnswer{Decision: correlate.ProblemLink,
			ProblemID: correlate.ProblemNew, RecurrenceOf: incID(7), Reason: "r"}, revision: "relinked",
			six: prbID(50), five: prbID(40), seven: prbID(50),
			timeline: "rules:problem_linked,agent:problem_unlinked,agent:problem_linked,agent:judge_late||agent:problem_linked"},
		{name: "person_unlinked_the_incident", act: func(six, _ *store.Incident) { six.ProblemID = "" },
			answer:   correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "r"},
			revision: "kept: a person acted on the incident", five: prbID(50),
			timeline: "rules:problem_linked,agent:judge_late|rules:problem_linked|"},
		{name: "person_unlinked_the_resolved_incident", act: func(_, five *store.Incident) { five.ProblemID = "" },
			answer:   correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "r"},
			revision: "kept: a person acted on the incident", six: prbID(50),
			timeline: "rules:problem_linked,agent:judge_late|rules:problem_linked|"},
		{name: "person_unlinked_the_known_problem", earlier: true, act: func(six, _ *store.Incident) { six.ProblemID = "" },
			answer:   correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "r"},
			revision: "kept: a person acted on the incident", five: prbID(40),
			timeline: "rules:problem_linked,agent:judge_late||"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recurrenceRig(t)
			if tc.earlier {
				r.withEarlier(t)
			}
			rec := r.recurrence(t)
			l := problemIDs()
			ctx := context.Background()
			var written correlate.Linked
			err := r.st.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
				_, rule := correlate.PrepareRecurrence(rec)
				written, err = l.Apply(ctx, tx, rec, rule, correlate.Rules, t0)
				if err != nil || tc.act == nil {
					return err
				}
				six, err := tx.GetIncident(ctx, "acme", incID(6))
				if err != nil {
					return err
				}
				five, err := tx.GetIncident(ctx, "acme", incID(5))
				if err != nil {
					return err
				}
				tc.act(&six, &five)
				return errors.Join(tx.UpdateIncident(ctx, six), tx.UpdateIncident(ctx, five))
			})
			if err != nil {
				t.Fatal(err)
			}
			err = r.st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				return ReviseProblemLink(ctx, tx, l, rec, written, tc.answer, agent, t0.Add(time.Minute))
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.revision(t, incID(6)); got != tc.revision {
				t.Fatalf("revision %q, want %q", got, tc.revision)
			}
			got := []string{r.problemOf(t, incID(6)), r.problemOf(t, incID(5)), ""}
			timeline := r.kinds(t, incID(6)) + "|" + r.kinds(t, incID(5)) + "|"
			if tc.earlier {
				got[2] = r.problemOf(t, incID(7))
				timeline += r.kinds(t, incID(7))
			}
			if want := []string{tc.six, tc.five, tc.seven}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("problem records of 6, 5, 7: %q, want %q", got, want)
			}
			if timeline != tc.timeline {
				t.Fatalf("timelines %s, want %s", timeline, tc.timeline)
			}
		})
	}
	t.Run("nothing_linked", func(t *testing.T) {
		r := recurrenceRig(t)
		rec := r.recurrence(t)
		written := correlate.Linked{Organization: "acme", Decision: correlate.ProblemNone, IncidentID: incID(6)}
		err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			return ReviseProblemLink(ctx, tx, problemIDs(), rec, written, correlate.ProblemAnswer{
				Decision: correlate.ProblemLink, ProblemID: correlate.ProblemNew, RecurrenceOf: incID(5), Reason: "r"}, agent, t0)
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := r.revision(t, incID(6)); got != "kept: the rules linked nothing" {
			t.Fatalf("revision %q", got)
		}
		if got := r.problemOf(t, incID(6)) + r.kinds(t, incID(5)); got != "" {
			t.Fatalf("a revision of nothing wrote %s", got)
		}
	})
	for _, tc := range []struct {
		name    string
		written correlate.Linked
		err     string
	}{
		{name: "other_organization", written: correlate.Linked{Organization: "other", Decision: correlate.ProblemLink,
			IncidentID: incID(6), ProblemID: prbID(50)},
			err: "judge: revise: the rules wrote for other/INC-01JCF0R1K2M3N4P5Q6R7S80006, " +
				"not for the recurrence acme/INC-01JCF0R1K2M3N4P5Q6R7S80006"},
		{name: "other_incident", written: correlate.Linked{Organization: "acme", Decision: correlate.ProblemLink,
			IncidentID: incID(5), ProblemID: prbID(50)},
			err: "judge: revise: the rules wrote for acme/INC-01JCF0R1K2M3N4P5Q6R7S80005, " +
				"not for the recurrence acme/INC-01JCF0R1K2M3N4P5Q6R7S80006"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recurrenceRig(t)
			rec := r.recurrence(t)
			err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
				return ReviseProblemLink(ctx, tx, problemIDs(), rec, tc.written,
					correlate.ProblemAnswer{Decision: correlate.ProblemNone, Reason: "r"}, agent, t0)
			})
			if err == nil || err.Error() != tc.err {
				t.Fatalf("error %v, want %s", err, tc.err)
			}
			if k := r.kinds(t, incID(6)) + r.kinds(t, incID(5)); k != "" {
				t.Fatalf("a mistake wrote %s", k)
			}
		})
	}
}

func TestProblemTicker(t *testing.T) {
	r := recurrenceRig(t)
	tick := &ProblemTicker{Store: r.st, Dispatcher: r.d, Linker: problemIDs()}
	asked, err := tick.Tick(context.Background())
	if err != nil || len(asked) != 1 {
		t.Fatalf("asked %v (%v), want one judgement", asked, err)
	}
	if !r.d.Busy("acme", SubjectRecurrence, incID(6)) {
		t.Fatal("the recurrence is not named by its incident")
	}
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("asked %v (%v) while the recurrence is in flight", again, err)
	}
	r.clock.next(t)
	r.agent.next(t).answer(noneAnswer)
	r.outcome(t, store.OutcomeApplied)
	r.idle(t, SubjectRecurrence, incID(6))
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("asked %v (%v) about a decided recurrence", again, err)
	}
	// Another incident with the repeated fingerprint is a new recurrence.
	eight := diskAgain
	eight.ID, eight.OpenedAt = incID(8), t0
	s := diskOpen
	s.ID, s.IncidentID, s.FirstSeen, s.LastSeen = ulid(8), incID(8), t0, t0
	err = r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return errors.Join(tx.InsertIncident(ctx, eight), tx.InsertSignal(ctx, s))
	})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 1 {
		t.Fatalf("asked %v (%v), want the new recurrence", again, err)
	}
	if !r.d.Busy("acme", SubjectRecurrence, incID(8)) {
		t.Fatal("the new recurrence was not asked")
	}
}

// TestProblemTickerGoesOnAfterAFailedRecurrence: the recurrence of Organization "ab" is the
// newest and comes first; its question is refused (the slug is too short), and the recurrence
// of acme after it is asked.
func TestProblemTickerGoesOnAfterAFailedRecurrence(t *testing.T) {
	old, again := diskResolved, diskAgain
	old.ID, old.Organization = incID(10), "ab"
	again.ID, again.Organization, again.OpenedAt = incID(11), "ab", t0
	cleared, open := diskCleared, diskOpen
	cleared.ID, cleared.Organization, cleared.IncidentID = ulid(10), "ab", incID(10)
	open.ID, open.Organization, open.IncidentID, open.FirstSeen, open.LastSeen = ulid(11), "ab", incID(11), t0, t0
	r := newRig(t, nil, []store.Incident{diskResolved, diskAgain, old, again},
		[]store.Signal{diskCleared, diskOpen, cleared, open})
	tick := &ProblemTicker{Store: r.st, Dispatcher: r.d, Linker: problemIDs()}
	asked, err := tick.Tick(context.Background())
	if !errors.Is(err, ErrQuestion) || len(asked) != 1 {
		t.Fatalf("asked %v (%v), want the acme recurrence and the error of the ab recurrence", asked, err)
	}
	if !r.d.Busy("acme", SubjectRecurrence, incID(6)) {
		t.Fatal("the acme recurrence was not asked")
	}
}
