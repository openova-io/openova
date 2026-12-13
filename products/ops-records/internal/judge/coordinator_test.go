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

// The coordination scenario: incident 1 ("database unreachable", severity 2, opened first) and
// incident 2 ("database connections refused", severity 3) each hold a signal on statefulset
// acme/db. The rules group incident 2 under incident 1.
var (
	apiIncident = store.Incident{ID: incID(2), Organization: "acme", Title: "database connections refused",
		Severity: 3, SeveritySetBy: store.ByRules, State: store.IncidentOpen, OpenedBy: store.ByRules,
		OpenedAt: t0.Add(-5 * time.Minute)}
	apiSignal = store.Signal{ID: ulid(3), Organization: "acme", Source: store.SourceAlert, Kind: "db-connections-refused",
		EntityKind: "statefulset", EntityRef: "acme/db", Cluster: "c1", SeverityFloor: 3,
		Title: "database connections refused", Fingerprint: "alert/c1/a3", State: store.SignalOpen,
		FirstSeen: t0.Add(-5 * time.Minute), LastSeen: t0.Add(-5 * time.Minute), IncidentID: incID(2)}
)

// coordinationOffered is the exact text the coordinator is offered about the scenario: the
// dispatcher sends the request with its keys sorted.
const coordinationOffered = `{"allowed":["group","separate"],"entities":["statefulset/acme/db"],"incidents":[` +
	`{"entities":["statefulset/acme/db"],"incidentId":"INC-01JCF0R1K2M3N4P5Q6R7S80001","openedAt":"2026-12-01T08:50:00Z",` +
	`"severity":2,"state":"open","title":"database unreachable"},` +
	`{"entities":["statefulset/acme/db"],"incidentId":"INC-01JCF0R1K2M3N4P5Q6R7S80002","openedAt":"2026-12-01T08:55:00Z",` +
	`"severity":3,"state":"open","title":"database connections refused"}],"organization":"acme","task":"coordinate"}`

// groupAnswer is an answer of the coordinator that groups the cluster under the incident n.
func groupAnswer(n int) string {
	return fmt.Sprintf(`{"decision":"group","parentId":"%s","reason":"both fail on the database"}`, incID(n))
}

const separateAnswer = `{"decision":"separate","parentId":"","reason":"the causes differ"}`

func coordinationRig(t *testing.T, incidents ...store.Incident) *rig {
	t.Helper()
	if len(incidents) == 0 {
		incidents = []store.Incident{dbIncident, apiIncident}
	}
	return newRig(t, nil, incidents, []store.Signal{dbSignal, apiSignal})
}

// cluster loads the one cluster of the rig's store.
func (r *rig) cluster(t *testing.T) correlate.Cluster {
	t.Helper()
	views, err := correlate.LoadRoots(context.Background(), r.st, "")
	if err != nil {
		t.Fatal(err)
	}
	clusters := correlate.Clusters(views)
	if len(clusters) != 1 {
		t.Fatalf("%d clusters, want 1", len(clusters))
	}
	return clusters[0]
}

// revision returns the revision of the newest entry of the incident's timeline, which must be
// an entry judge_late.
func (r *rig) revision(t *testing.T, incidentID string) string {
	t.Helper()
	evs, err := r.st.ListIncidentEvents(context.Background(), "acme", incidentID)
	if err != nil || len(evs) == 0 {
		t.Fatalf("timeline of %s: %d entries (%v)", incidentID, len(evs), err)
	}
	last := evs[len(evs)-1]
	var d struct {
		Revision string `json:"revision"`
	}
	if last.Kind != EventLate || json.Unmarshal(last.Data, &d) != nil {
		t.Fatalf("newest entry %s %s, want %s", last.Kind, last.Data, EventLate)
	}
	return d.Revision
}

func TestValidateCoordination(t *testing.T) {
	req := correlate.CoordinateRequest{Task: correlate.TaskCoordinate, Organization: "acme",
		Incidents: []correlate.ClusterIncident{{IncidentID: incID(1)}, {IncidentID: incID(2)}},
		Allowed:   []string{correlate.CoordinateGroup, correlate.CoordinateSeparate}}
	onlySeparate := req
	onlySeparate.Allowed = []string{correlate.CoordinateSeparate}
	for _, tc := range []struct {
		name, answer string
		req          correlate.CoordinateRequest
		want         correlate.Grouping
		err          string
	}{
		{name: "group", answer: groupAnswer(2), req: req,
			want: correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(2), Reason: "both fail on the database"}},
		{name: "separate", answer: separateAnswer, req: req,
			want: correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "the causes differ"}},
		{name: "spaces", answer: " \n" + separateAnswer + "\n ", req: req,
			want: correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "the causes differ"}},
		{name: "not_json", answer: `group`, req: req, err: "the answer is not one JSON object"},
		{name: "list", answer: `[` + separateAnswer + `]`, req: req, err: "the answer is not one JSON object"},
		{name: "null", answer: `null`, req: req, err: "the answer is not one JSON object"},
		{name: "two_objects", answer: separateAnswer + separateAnswer, req: req, err: "the answer is not one JSON object"},
		{name: "unknown_key", answer: `{"decision":"separate","parentId":"","reason":"r","confidence":"high"}`, req: req,
			err: `unknown key "confidence"`},
		{name: "missing_key", answer: `{"decision":"separate","reason":"r"}`, req: req, err: "parentId is missing"},
		{name: "null_value", answer: `{"decision":"separate","parentId":null,"reason":"r"}`, req: req, err: "parentId is null"},
		{name: "not_a_string", answer: `{"decision":"separate","parentId":"","reason":7}`, req: req, err: "reason is not a string"},
		{name: "unknown_decision", answer: `{"decision":"merge","parentId":"","reason":"r"}`, req: req,
			err: `decision "merge" is not group or separate`},
		{name: "not_allowed", answer: groupAnswer(1), req: onlySeparate, err: "decision group is not allowed"},
		{name: "parent_not_offered", answer: groupAnswer(3), req: req,
			err: `parent "INC-01JCF0R1K2M3N4P5Q6R7S80003" is not an offered incident`},
		{name: "group_without_parent", answer: `{"decision":"group","parentId":"","reason":"r"}`, req: req,
			err: `parent "" is not an offered incident`},
		{name: "separate_with_parent", answer: fmt.Sprintf(`{"decision":"separate","parentId":"%s","reason":"r"}`, incID(1)),
			req: req, err: `separate names the parent "INC-01JCF0R1K2M3N4P5Q6R7S80001"`},
		{name: "blank_reason", answer: fmt.Sprintf(`{"decision":"group","parentId":"%s","reason":" \t"}`, incID(1)),
			req: req, err: "the reason is blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateCoordination(tc.req, json.RawMessage(tc.answer))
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

func TestCoordinatorFakeAgent(t *testing.T) {
	ask := func(t *testing.T, r *rig) string {
		t.Helper()
		id, err := r.d.Ask(context.Background(), Coordination(r.cluster(t)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// grouped checks that incident 2 is grouped under incident 1 by the actor kind by.
	grouped := func(t *testing.T, r *rig, by string) {
		t.Helper()
		if in := r.incident(t, incID(2)); in.ParentID != incID(1) {
			t.Fatalf("incident 2 has the parent %q, want %s", in.ParentID, incID(1))
		}
		if s := r.signal(t, apiSignal.ID); s.IncidentID != incID(1) {
			t.Fatalf("signal in %q, want %s", s.IncidentID, incID(1))
		}
		if k := r.kinds(t, incID(2)); k != by+":"+correlate.EventMerged {
			t.Fatalf("timeline of incident 2 %s", k)
		}
		if k := r.kinds(t, incID(1)); k != by+":"+correlate.EventAttached {
			t.Fatalf("timeline of incident 1 %s", k)
		}
	}
	t.Run("valid", func(t *testing.T) {
		r := coordinationRig(t)
		id := ask(t, r)
		if tm := r.clock.next(t); tm.d != 30*time.Second {
			t.Fatalf("deadline %s, want the urgent 30s: incident 1 has severity 2", tm.d)
		}
		c := r.agent.next(t)
		if want := "http://kagent-controller.acme.svc.cluster.local:8083/agents/acme/coordinator"; c.url != want {
			t.Fatalf("url %s, want %s", c.url, want)
		}
		if c.bearer != "agent-token-acme-coordinator" {
			t.Fatalf("bearer %s", c.bearer)
		}
		if want := (TokenRequest{Organization: "acme", Agent: Coordinator, Tier: TierViewer, TTLSeconds: 1800}); len(r.tokens.reqs) != 1 || r.tokens.reqs[0] != want {
			t.Fatalf("token requests %+v", r.tokens.reqs)
		}
		if c.text != coordinationOffered {
			t.Fatalf("offered\n%s\nwant\n%s", c.text, coordinationOffered)
		}
		c.answer(groupAnswer(1))
		j := r.outcome(t, store.OutcomeApplied)
		var rule correlate.Grouping
		wantRule := correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(1),
			Reason: "rule: the incidents share statefulset/acme/db; the first opened is the parent"}
		if err := json.Unmarshal(j.RuleResult, &rule); err != nil || rule != wantRule {
			t.Fatalf("rule result %s (%v), want %+v", j.RuleResult, err, wantRule)
		}
		if j.ID != id || j.Judge != Coordinator || j.SubjectKind != SubjectCluster || j.SubjectID != incID(2) {
			t.Fatalf("judgement %+v", j)
		}
		grouped(t, r, store.ByAgent)
	})
	t.Run("not_urgent", func(t *testing.T) {
		calm := dbIncident
		calm.Severity = 3
		r := coordinationRig(t, calm, apiIncident)
		ask(t, r)
		if tm := r.clock.next(t); tm.d != 120*time.Second {
			t.Fatalf("deadline %s, want 120s", tm.d)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		r := coordinationRig(t)
		ask(t, r)
		r.clock.next(t)
		r.agent.next(t).answer(groupAnswer(3))
		j := r.outcome(t, store.OutcomeRejectedInvalid)
		var got correlate.Grouping
		want := correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(3), Reason: "both fail on the database"}
		if err := json.Unmarshal(j.Answer, &got); err != nil || got != want {
			t.Fatalf("recorded answer %s (%v), want %+v", j.Answer, err, want)
		}
		grouped(t, r, store.ByRules)
	})
	t.Run("timeout", func(t *testing.T) {
		r := coordinationRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		r.agent.next(t)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		grouped(t, r, store.ByRules)
	})
	t.Run("late_and_valid", func(t *testing.T) {
		r := coordinationRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		c := r.agent.next(t)
		r.clock.advance(30 * time.Second)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		grouped(t, r, store.ByRules)
		r.clock.advance(time.Minute)
		c.answer(groupAnswer(2))
		r.outcome(t, store.OutcomeLateApplied)
		if in := r.incident(t, incID(1)); in.ParentID != incID(2) {
			t.Fatalf("incident 1 has the parent %q, want %s", in.ParentID, incID(2))
		}
		if in := r.incident(t, incID(2)); in.ParentID != "" || in.Severity != 2 || in.SeveritySetBy != store.ByAgent {
			t.Fatalf("incident 2 %+v, want a root of severity 2 set by the agent", in)
		}
		for _, id := range []string{dbSignal.ID, apiSignal.ID} {
			if s := r.signal(t, id); s.IncidentID != incID(2) {
				t.Fatalf("signal %s in %q, want %s", id, s.IncidentID, incID(2))
			}
		}
		if k := r.kinds(t, incID(1)); k != "rules:signals_attached,agent:signals_detached,agent:merged,agent:judge_late" {
			t.Fatalf("timeline of incident 1 %s", k)
		}
		if k := r.kinds(t, incID(2)); k != "rules:merged,agent:ungrouped,agent:signals_attached,agent:severity" {
			t.Fatalf("timeline of incident 2 %s", k)
		}
		if got := r.revision(t, incID(1)); got != "regrouped" {
			t.Fatalf("revision %q", got)
		}
	})
	t.Run("late_and_invalid", func(t *testing.T) {
		r := coordinationRig(t)
		ask(t, r)
		tm := r.clock.next(t)
		c := r.agent.next(t)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		c.answer(`{"decision":"group"}`)
		r.outcome(t, store.OutcomeLateRejected)
		grouped(t, r, store.ByRules)
	})
}

func TestReviseGrouping(t *testing.T) {
	agent := correlate.Actor{Kind: store.ByAgent, Name: Coordinator}
	resolve := func(in *store.Incident) {
		at := t0
		in.State, in.ResolvedAt = store.IncidentResolved, &at
	}
	for _, tc := range []struct {
		name     string
		act      func(parent, child *store.Incident) // what a person did after the rules
		answer   correlate.Grouping
		revision string
		parentOf string // the parent of incident 2 after the revision
		one, two string // the timelines of incidents 1 and 2 after the revision
	}{
		{name: "kept", answer: correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(1), Reason: "r"},
			revision: "kept", parentOf: incID(1),
			one: "rules:signals_attached,agent:judge_late", two: "rules:merged"},
		{name: "ungrouped", answer: correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "r"},
			revision: "ungrouped", parentOf: "",
			one: "rules:signals_attached,agent:signals_detached,agent:judge_late", two: "rules:merged,agent:ungrouped"},
		{name: "regrouped", answer: correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(2), Reason: "r"},
			revision: "regrouped", parentOf: "",
			one: "rules:signals_attached,agent:signals_detached,agent:merged,agent:judge_late",
			two: "rules:merged,agent:ungrouped,agent:signals_attached,agent:severity"},
		{name: "child_resolved", act: func(_, child *store.Incident) { resolve(child) },
			answer:   correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "r"},
			revision: "kept: a person acted on the incident", parentOf: incID(1),
			one: "rules:signals_attached,agent:judge_late", two: "rules:merged"},
		{name: "child_taken_out", act: func(_, child *store.Incident) { child.ParentID = "" },
			answer:   correlate.Grouping{Decision: correlate.CoordinateGroup, ParentID: incID(2), Reason: "r"},
			revision: "kept: a person acted on the incident", parentOf: "",
			one: "rules:signals_attached,agent:judge_late", two: "rules:merged"},
		{name: "parent_resolved", act: func(parent, _ *store.Incident) { resolve(parent) },
			answer:   correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "r"},
			revision: "kept: a person acted on the incident", parentOf: incID(1),
			one: "rules:signals_attached,agent:judge_late", two: "rules:merged"},
		{name: "parent_severity_by_person", act: func(parent, _ *store.Incident) { parent.SeveritySetBy = store.ByPerson },
			answer:   correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "r"},
			revision: "kept: a person acted on the incident", parentOf: incID(1),
			one: "rules:signals_attached,agent:judge_late", two: "rules:merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := coordinationRig(t)
			c := r.cluster(t)
			ctx := context.Background()
			var written correlate.Grouped
			err := r.st.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
				written, err = correlate.ApplyGrouping(ctx, tx, c, correlate.CoordinateRule(c), correlate.Rules, t0)
				if err != nil || tc.act == nil {
					return err
				}
				parent, err := tx.GetIncident(ctx, "acme", incID(1))
				if err != nil {
					return err
				}
				child, err := tx.GetIncident(ctx, "acme", incID(2))
				if err != nil {
					return err
				}
				tc.act(&parent, &child)
				return errors.Join(tx.UpdateIncident(ctx, parent), tx.UpdateIncident(ctx, child))
			})
			if err != nil {
				t.Fatal(err)
			}
			err = r.st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				return ReviseGrouping(ctx, tx, c, written, tc.answer, agent, t0.Add(time.Minute))
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.revision(t, incID(1)); got != tc.revision {
				t.Fatalf("revision %q, want %q", got, tc.revision)
			}
			if in := r.incident(t, incID(2)); in.ParentID != tc.parentOf {
				t.Fatalf("incident 2 has the parent %q, want %q", in.ParentID, tc.parentOf)
			}
			if k := r.kinds(t, incID(1)); k != tc.one {
				t.Fatalf("timeline of incident 1 %s, want %s", k, tc.one)
			}
			if k := r.kinds(t, incID(2)); k != tc.two {
				t.Fatalf("timeline of incident 2 %s, want %s", k, tc.two)
			}
		})
	}
	t.Run("nothing_grouped", func(t *testing.T) {
		r := coordinationRig(t)
		c := r.cluster(t)
		written := correlate.Grouped{Organization: "acme", Decision: correlate.CoordinateGroup, ParentID: incID(1)}
		err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			return ReviseGrouping(ctx, tx, c, written, correlate.Grouping{Decision: correlate.CoordinateSeparate, Reason: "r"},
				agent, t0)
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := r.revision(t, incID(1)); got != "kept: the rules grouped nothing" {
			t.Fatalf("revision %q", got)
		}
		if k := r.kinds(t, incID(2)); k != "" {
			t.Fatalf("timeline of incident 2 %s", k)
		}
	})
	for _, tc := range []struct {
		name    string
		written correlate.Grouped
		err     string
	}{
		{name: "other_organization", written: correlate.Grouped{Organization: "other", Decision: correlate.CoordinateGroup,
			ParentID: incID(1), Children: []correlate.GroupedChild{{IncidentID: incID(2)}}},
			err: `judge: revise: the rules wrote "group" for "other", not a grouping of the cluster of "acme"`},
		{name: "not_a_grouping", written: correlate.Grouped{Organization: "acme", Decision: correlate.CoordinateSeparate},
			err: `judge: revise: the rules wrote "separate" for "acme", not a grouping of the cluster of "acme"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := coordinationRig(t)
			c := r.cluster(t)
			err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
				return ReviseGrouping(ctx, tx, c, tc.written, correlate.Grouping{Decision: correlate.CoordinateSeparate,
					Reason: "r"}, agent, t0)
			})
			if err == nil || err.Error() != tc.err {
				t.Fatalf("error %v, want %s", err, tc.err)
			}
			if k := r.kinds(t, incID(1)) + r.kinds(t, incID(2)); k != "" {
				t.Fatalf("a mistake wrote %s", k)
			}
		})
	}
}

func TestCoordinationTicker(t *testing.T) {
	r := coordinationRig(t)
	tick := &CoordinationTicker{Store: r.st, Dispatcher: r.d}
	asked, err := tick.Tick(context.Background())
	if err != nil || len(asked) != 1 {
		t.Fatalf("asked %v (%v), want one judgement", asked, err)
	}
	if !r.d.Busy("acme", SubjectCluster, incID(2)) {
		t.Fatal("the cluster is not named by its newest incident")
	}
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("asked %v (%v) while the cluster is in flight", again, err)
	}
	r.clock.next(t)
	r.agent.next(t).answer(separateAnswer)
	r.outcome(t, store.OutcomeApplied)
	r.idle(t, SubjectCluster, incID(2))
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("asked %v (%v) about a decided cluster", again, err)
	}
	// An incident that joins the cluster makes it a new subject.
	joins := apiIncident
	joins.ID, joins.OpenedAt = incID(3), t0
	s := apiSignal
	s.ID, s.Fingerprint, s.IncidentID = ulid(4), "alert/c1/a4", incID(3)
	err = r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return errors.Join(tx.InsertIncident(ctx, joins), tx.InsertSignal(ctx, s))
	})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := tick.Tick(context.Background()); err != nil || len(again) != 1 {
		t.Fatalf("asked %v (%v), want the grown cluster", again, err)
	}
	if !r.d.Busy("acme", SubjectCluster, incID(3)) {
		t.Fatal("the grown cluster was not asked")
	}
}

// TestCoordinationTickerGoesOnAfterAFailedCluster: the cluster of Organization "ab" comes first
// and its question is refused (the slug is too short); the cluster of acme after it is asked.
func TestCoordinationTickerGoesOnAfterAFailedCluster(t *testing.T) {
	var incidents []store.Incident
	var signals []store.Signal
	for _, n := range []int{7, 8} {
		in := apiIncident
		in.ID, in.Organization = incID(n), "ab"
		s := apiSignal
		s.ID, s.Organization, s.Fingerprint, s.IncidentID = ulid(n), "ab", fmt.Sprintf("alert/c1/b%d", n), incID(n)
		incidents, signals = append(incidents, in), append(signals, s)
	}
	r := newRig(t, nil, append(incidents, dbIncident, apiIncident), append(signals, dbSignal, apiSignal))
	tick := &CoordinationTicker{Store: r.st, Dispatcher: r.d}
	asked, err := tick.Tick(context.Background())
	if !errors.Is(err, ErrQuestion) || len(asked) != 1 {
		t.Fatalf("asked %v (%v), want the acme cluster and the error of the ab cluster", asked, err)
	}
	if !r.d.Busy("acme", SubjectCluster, incID(2)) {
		t.Fatal("the acme cluster was not asked")
	}
}
