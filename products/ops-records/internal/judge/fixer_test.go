package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The fix scenario: incident 8 ("web is down", severity 3) of acme is open and holds the open
// signal 8 of the deployment acme/web.
var (
	webDown = store.Incident{ID: incID(8), Organization: "acme", Title: "web is down", Severity: 3,
		SeveritySetBy: store.ByRules, State: store.IncidentOpen, OpenedBy: store.ByRules, OpenedAt: t0.Add(-5 * time.Minute)}
	webRestarts = store.Signal{ID: ulid(8), Organization: "acme", Source: store.SourceAlert, Kind: "crashloop",
		EntityKind: "deployment", EntityRef: "acme/web", Cluster: "c1", SeverityFloor: 3, Title: "web restarts",
		Fingerprint: "alert/c1/a8", State: store.SignalOpen, FirstSeen: t0.Add(-5 * time.Minute),
		LastSeen: t0.Add(-5 * time.Minute), IncidentID: incID(8)}
)

// fixOffered is the exact text the fixer is offered about incident 8: the dispatcher sends the
// request with its keys sorted.
const fixOffered = `{"allowed":["proposed","none"],"incident":{"incidentId":"INC-01JCF0R1K2M3N4P5Q6R7S80008",` +
	`"openedAt":"2026-12-01T08:55:00Z","severity":3,"state":"open","title":"web is down"},"organization":"acme",` +
	`"repository":"acme/catalyst-tenant","signals":[{"cluster":"c1","entityKind":"deployment","entityRef":"acme/web",` +
	`"kind":"crashloop","state":"open","title":"web restarts"}],"task":"propose-fix"}`

const (
	fixChange = "01JCF0R1K2M3N4P5Q6R7S80099"
	fixPR     = "https://gitea.t01.omani.works/acme/catalyst-tenant/pulls/7"
	fixNone   = `{"decision":"none","changeId":"","pullRequestURL":"","reason":"the image is pulled again"}`
)

func proposedAnswer(change, pr string) string {
	return fmt.Sprintf(`{"decision":"proposed","changeId":"%s","pullRequestURL":"%s","reason":"raise the memory limit"}`,
		change, pr)
}

// withFixer adds the fixer to the policy: a background judge with a developer token.
func withFixer(p *Policy) {
	p.Judges[Fixer] = Judge{Agent: "fixer", Lane: LaneBackground, DeadlineSeconds: 600, TokenTier: TierDeveloper,
		TokenTTLSeconds: 900}
}

func fixRig(t *testing.T, incidents ...store.Incident) *rig {
	t.Helper()
	if len(incidents) == 0 {
		incidents = []store.Incident{webDown}
	}
	return newRig(t, withFixer, incidents, []store.Signal{webRestarts})
}

// tick runs the fixer's ticker once and checks the number of questions it started.
func (r *rig) tick(t *testing.T, want int) []string {
	t.Helper()
	asked, err := (&FixerTicker{Store: r.st, Dispatcher: r.d}).Tick(context.Background())
	if err != nil || len(asked) != want {
		t.Fatalf("asked %v (%v), want %d questions", asked, err, want)
	}
	return asked
}

func (r *rig) links(t *testing.T, incidentID string) []store.ChangeLink {
	t.Helper()
	links, err := r.st.ListChangeLinks(context.Background(), "acme", incidentID)
	if err != nil {
		t.Fatal(err)
	}
	return links
}

// lastData returns the data of the newest entry on the incident's timeline.
func (r *rig) lastData(t *testing.T, incidentID string) string {
	t.Helper()
	evs, err := r.st.ListIncidentEvents(context.Background(), "acme", incidentID)
	if err != nil || len(evs) == 0 {
		t.Fatalf("%d entries (%v)", len(evs), err)
	}
	return string(evs[len(evs)-1].Data)
}

func TestValidateFix(t *testing.T) {
	req := PrepareFix(webDown, nil)
	onlyNone := req
	onlyNone.Allowed = []string{FixNone}
	proposed := FixAnswer{Decision: FixProposed, ChangeID: fixChange, PullRequestURL: fixPR, Reason: "raise the memory limit"}
	for _, tc := range []struct {
		name, answer string
		req          FixRequest
		want         FixAnswer
		err          string
	}{
		{name: "proposed", answer: proposedAnswer(fixChange, fixPR), req: req, want: proposed},
		{name: "none", answer: " " + fixNone + "\n", req: req,
			want: FixAnswer{Decision: FixNone, Reason: "the image is pulled again"}},
		{name: "not_json", answer: `proposed`, req: req, err: "the answer is not one JSON object"},
		{name: "unknown_key", answer: `{"decision":"none","changeId":"","pullRequestURL":"","reason":"r","branch":"b"}`,
			req: req, err: `unknown key "branch"`},
		{name: "missing_key", answer: `{"decision":"none","changeId":"","reason":"r"}`, req: req,
			err: "pullRequestURL is missing"},
		{name: "unknown_decision", answer: `{"decision":"merged","changeId":"","pullRequestURL":"","reason":"r"}`,
			req: req, err: `decision "merged" is not proposed or none`},
		{name: "not_allowed", answer: proposedAnswer(fixChange, fixPR), req: onlyNone, err: "decision proposed is not allowed"},
		{name: "change_not_a_ulid", answer: proposedAnswer("change-7", fixPR), req: req,
			err: `changeId "change-7" is not a change identifier`},
		{name: "change_blank", answer: proposedAnswer("", fixPR), req: req, err: `changeId "" is not a change identifier`},
		{name: "other_organization", answer: proposedAnswer(fixChange,
			"https://gitea.t01.omani.works/beta/catalyst-tenant/pulls/7"), req: req, err: "is not a pull request of acme/catalyst-tenant"},
		{name: "other_repository", answer: proposedAnswer(fixChange, "https://gitea.t01.omani.works/acme/web/pulls/7"),
			req: req, err: "is not a pull request of"},
		{name: "issue", answer: proposedAnswer(fixChange, "https://gitea.t01.omani.works/acme/catalyst-tenant/issues/7"),
			req: req, err: "is not a pull request of"},
		{name: "http", answer: proposedAnswer(fixChange, "http://gitea.t01.omani.works/acme/catalyst-tenant/pulls/7"),
			req: req, err: "is not a pull request of"},
		{name: "number_zero", answer: proposedAnswer(fixChange, "https://g.example/acme/catalyst-tenant/pulls/0"),
			req: req, err: "is not a pull request of"},
		{name: "number_leading_zero", answer: proposedAnswer(fixChange, "https://g.example/acme/catalyst-tenant/pulls/07"),
			req: req, err: "is not a pull request of"},
		{name: "number_missing", answer: proposedAnswer(fixChange, "https://g.example/acme/catalyst-tenant/pulls/"),
			req: req, err: "is not a pull request of"},
		{name: "files_tab", answer: proposedAnswer(fixChange, "https://g.example/acme/catalyst-tenant/pulls/7/files"),
			req: req, err: "is not a pull request of"},
		{name: "query", answer: proposedAnswer(fixChange, fixPR+"?x=1"), req: req, err: "is not a pull request of"},
		{name: "user", answer: proposedAnswer(fixChange, "https://u@g.example/acme/catalyst-tenant/pulls/7"), req: req,
			err: "is not a pull request of"},
		{name: "no_host", answer: proposedAnswer(fixChange, "https:///acme/catalyst-tenant/pulls/7"), req: req,
			err: "is not a pull request of"},
		{name: "none_names_a_change", answer: `{"decision":"none","changeId":"` + fixChange + `","pullRequestURL":"","reason":"r"}`,
			req: req, err: "none names the change"},
		{name: "none_names_a_pull_request", answer: `{"decision":"none","changeId":"","pullRequestURL":"` + fixPR + `","reason":"r"}`,
			req: req, err: "none names the change"},
		{name: "blank_reason", answer: `{"decision":"none","changeId":"","pullRequestURL":"","reason":" \t"}`, req: req,
			err: "the reason is blank"},
		{name: "blank_reason_proposed", answer: `{"decision":"proposed","changeId":"` + fixChange + `","pullRequestURL":"` +
			fixPR + `","reason":" "}`, req: req, err: "the reason is blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateFix(tc.req, json.RawMessage(tc.answer))
			if tc.err == "" {
				if err != nil || got != tc.want {
					t.Fatalf("got %+v (%v), want %+v", got, err, tc.want)
				}
				return
			}
			if !errors.Is(err, ErrInvalidAnswer) || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
}

func TestPrepareFixCapsTheSignals(t *testing.T) {
	var signals []store.Signal
	for n := range fixSignals + 3 {
		s := webRestarts
		s.Title = fmt.Sprintf("signal %d", n)
		signals = append(signals, s)
	}
	req := PrepareFix(webDown, signals)
	if len(req.Signals) != 20 || req.Signals[19].Title != "signal 19" || req.Repository != "acme/catalyst-tenant" {
		t.Fatalf("%d signals, last %+v, repository %s", len(req.Signals), req.Signals[len(req.Signals)-1], req.Repository)
	}
}

func TestFixerFakeAgent(t *testing.T) {
	wantLink := store.ChangeLink{ID: 1, Organization: "acme", IncidentID: incID(8), ChangeID: fixChange,
		PullRequestURL: fixPR, State: store.ChangeOpen, ProposedBy: Fixer, At: t0.Add(2 * time.Minute)}
	wantProposed := `{"changeId":"` + fixChange + `","pullRequestURL":"` + fixPR + `","reason":"raise the memory limit"}`
	t.Run("proposed", func(t *testing.T) {
		r := fixRig(t)
		id := r.tick(t, 1)[0]
		if tm := r.clock.next(t); tm.d != 600*time.Second {
			t.Fatalf("deadline %s, want 600s", tm.d)
		}
		c := r.agent.next(t)
		if want := "http://kagent-controller.acme.svc.cluster.local:8083/agents/acme/fixer"; c.url != want {
			t.Fatalf("url %s, want %s", c.url, want)
		}
		want := TokenRequest{Organization: "acme", Agent: "fixer", Tier: TierDeveloper, TTLSeconds: 900}
		if len(r.tokens.reqs) != 1 || r.tokens.reqs[0] != want || c.bearer != "agent-token-acme-fixer" {
			t.Fatalf("token requests %+v, bearer %s", r.tokens.reqs, c.bearer)
		}
		if c.text != fixOffered {
			t.Fatalf("offered\n%s\nwant\n%s", c.text, fixOffered)
		}
		r.tick(t, 0) // the question is in flight
		c.answer(proposedAnswer(fixChange, fixPR))
		j := r.outcome(t, store.OutcomeApplied)
		if j.ID != id || j.Judge != Fixer || j.SubjectKind != SubjectFix || j.SubjectID != incID(8) ||
			string(j.RuleResult) != `{"decision":"none","reason":"the rules propose no change"}` {
			t.Fatalf("judgement %+v rule %s", j, j.RuleResult)
		}
		if got := r.links(t, incID(8)); !reflect.DeepEqual(got, []store.ChangeLink{wantLink}) {
			t.Fatalf("links %+v, want %+v", got, wantLink)
		}
		if k := r.kinds(t, incID(8)); k != "agent:"+EventFixProposed {
			t.Fatalf("timeline %s", k)
		}
		if d := r.lastData(t, incID(8)); d != wantProposed {
			t.Fatalf("data %s, want %s", d, wantProposed)
		}
		r.idle(t, SubjectFix, incID(8))
		r.tick(t, 0) // the incident was asked about once
	})
	t.Run("none", func(t *testing.T) {
		r := fixRig(t)
		r.tick(t, 1)
		r.clock.next(t)
		r.agent.next(t).answer(fixNone)
		r.outcome(t, store.OutcomeApplied)
		if got := r.links(t, incID(8)); len(got) != 0 {
			t.Fatalf("links %+v", got)
		}
		if k, d := r.kinds(t, incID(8)), r.lastData(t, incID(8)); k != "agent:"+EventFixNone ||
			d != `{"reason":"the image is pulled again"}` {
			t.Fatalf("timeline %s data %s", k, d)
		}
	})
	t.Run("timeout_writes_nothing_then_the_late_answer_applies", func(t *testing.T) {
		r := fixRig(t)
		r.tick(t, 1)
		tm := r.clock.next(t)
		c := r.agent.next(t)
		tm.fire()
		r.outcome(t, store.OutcomeTimeout)
		if got, k := r.links(t, incID(8)), r.kinds(t, incID(8)); len(got) != 0 || k != "" {
			t.Fatalf("the rules wrote links %+v timeline %q", got, k)
		}
		c.answer(proposedAnswer(fixChange, fixPR))
		r.outcome(t, store.OutcomeLateApplied)
		if got := r.links(t, incID(8)); !reflect.DeepEqual(got, []store.ChangeLink{wantLink}) {
			t.Fatalf("links %+v, want %+v", got, wantLink)
		}
		if k := r.kinds(t, incID(8)); k != "agent:"+EventLate+",agent:"+EventFixProposed {
			t.Fatalf("timeline %s", k)
		}
	})
	t.Run("pull_request_of_another_organization", func(t *testing.T) {
		r := fixRig(t)
		r.tick(t, 1)
		r.clock.next(t)
		r.agent.next(t).answer(proposedAnswer(fixChange, "https://gitea.t01.omani.works/beta/catalyst-tenant/pulls/7"))
		r.outcome(t, store.OutcomeRejectedInvalid)
		if got, k := r.links(t, incID(8)), r.kinds(t, incID(8)); len(got) != 0 || k != "" {
			t.Fatalf("links %+v timeline %q", got, k)
		}
	})
	t.Run("change_linked_already", func(t *testing.T) {
		nine := webDown
		nine.ID, nine.Title = incID(9), "api is down"
		r := fixRig(t, webDown, nine)
		err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			_, err := tx.AddChangeLink(ctx, store.ChangeLink{Organization: "acme", IncidentID: incID(9), ChangeID: fixChange,
				PullRequestURL: fixPR, State: store.ChangeOpen, ProposedBy: "a person", At: t0})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		asked := r.tick(t, 2)
		for range asked {
			r.clock.next(t)
		}
		for range asked {
			c := r.agent.next(t)
			if strings.Contains(c.text, incID(8)) {
				c.answer(proposedAnswer(fixChange, fixPR))
			} else {
				c.answer(fixNone)
			}
		}
		outcomes := map[string]string{}
		for range asked {
			select {
			case j := <-r.decided:
				outcomes[j.SubjectID] = j.Outcome
			case <-time.After(wait):
				t.Fatal("no outcome")
			}
		}
		if outcomes[incID(8)] != store.OutcomeRejectedInvalid || outcomes[incID(9)] != store.OutcomeApplied {
			t.Fatalf("outcomes %v", outcomes)
		}
		if got, k := r.links(t, incID(8)), r.kinds(t, incID(8)); len(got) != 0 || k != "" {
			t.Fatalf("links %+v timeline %q", got, k)
		}
		if got := r.links(t, incID(9)); len(got) != 1 || got[0].ProposedBy != "a person" {
			t.Fatalf("links of incident 9 %+v", got)
		}
	})
}

func TestFixerTickerAsksOpenRootIncidentsOnly(t *testing.T) {
	resolvedAt := t0.Add(-time.Minute)
	resolved := webDown
	resolved.ID, resolved.State, resolved.ResolvedAt = incID(10), store.IncidentResolved, &resolvedAt
	mitigated := webDown
	mitigated.ID, mitigated.State = incID(11), store.IncidentMitigated
	merged := webDown
	merged.ID, merged.ParentID = incID(12), incID(8)
	beta := webDown
	beta.ID, beta.Organization = incID(13), "beta"
	r := fixRig(t, webDown, resolved, mitigated, merged, beta)
	r.tick(t, 2)
	asked := map[string]bool{}
	for range 2 {
		r.clock.next(t)
		c := r.agent.next(t)
		var req FixRequest
		if err := json.Unmarshal([]byte(c.text), &req); err != nil {
			t.Fatal(err)
		}
		asked[req.Organization+"/"+req.Incident.IncidentID] = true
		c.answer(fixNone)
	}
	want := map[string]bool{"acme/" + incID(8): true, "beta/" + incID(13): true}
	if !reflect.DeepEqual(asked, want) {
		t.Fatalf("asked %v, want %v", asked, want)
	}
}

// failingReads is a store whose read of the judgements, or of the signals, of one incident fails.
type failingReads struct {
	store.Store
	judgements, signals string
}

func (f failingReads) ListJudgements(ctx context.Context, q store.JudgementFilter) ([]store.Judgement, error) {
	if q.SubjectID == f.judgements {
		return nil, errors.New("the judgements cannot be read")
	}
	return f.Store.ListJudgements(ctx, q)
}

func (f failingReads) ListSignals(ctx context.Context, q store.SignalFilter) ([]store.Signal, error) {
	if q.IncidentID == f.signals {
		return nil, errors.New("the signals cannot be read")
	}
	return f.Store.ListSignals(ctx, q)
}

// TestFixerTickerGoesOnAfterAFailedIncident: incident 9 is listed before incident 8 and fails, in
// each of the three ways an incident fails in Tick; incident 8 after it is still asked and
// answered, nothing is written about incident 9, and Tick returns the error of incident 9. A
// token refused after the question started is no error of Tick: its outcome is unavailable.
func TestFixerTickerGoesOnAfterAFailedIncident(t *testing.T) {
	for _, tc := range []struct {
		name, org string // org is the Organization of incident 9
		reads     failingReads
		err       string
	}{
		{name: "the judgements cannot be read", org: "acme", reads: failingReads{judgements: incID(9)},
			err: "the judgements cannot be read"},
		{name: "the signals cannot be read", org: "acme", reads: failingReads{signals: incID(9)},
			err: "the signals cannot be read"},
		{name: "the question is refused", org: "ab", err: `Organization "ab"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nine := webDown
			nine.ID, nine.Organization = incID(9), tc.org
			r := fixRig(t, webDown, nine)
			reads := tc.reads
			reads.Store = r.st
			asked, err := (&FixerTicker{Store: reads, Dispatcher: r.d}).Tick(context.Background())
			if len(asked) != 1 || err == nil || !strings.Contains(err.Error(), "incident "+incID(9)+": ") ||
				!strings.Contains(err.Error(), tc.err) {
				t.Fatalf("asked %v (%v), want incident 8 asked and the error of incident 9: %s", asked, err, tc.err)
			}
			r.clock.next(t)
			c := r.agent.next(t)
			var req FixRequest
			if err := json.Unmarshal([]byte(c.text), &req); err != nil || req.Incident.IncidentID != incID(8) {
				t.Fatalf("asked about %+v (%v), want incident 8", req.Incident, err)
			}
			c.answer(fixNone)
			r.outcome(t, store.OutcomeApplied)
			js, err := r.st.ListJudgements(context.Background(), store.JudgementFilter{Organization: tc.org, Judge: Fixer,
				SubjectKind: SubjectFix, SubjectID: incID(9), Limit: 1})
			if err != nil || len(js) != 0 {
				t.Fatalf("judgements of incident 9 %+v (%v), want none", js, err)
			}
		})
	}
	t.Run("the token is refused", func(t *testing.T) {
		r := fixRig(t)
		r.tokens.err = errors.New("no token")
		asked, err := (&FixerTicker{Store: r.st, Dispatcher: r.d}).Tick(context.Background())
		if len(asked) != 1 || err != nil {
			t.Fatalf("asked %v (%v)", asked, err)
		}
		r.clock.next(t)
		r.outcome(t, store.OutcomeUnavailable)
		if got, k := r.links(t, incID(8)), r.kinds(t, incID(8)); len(got) != 0 || k != "" {
			t.Fatalf("links %+v timeline %q", got, k)
		}
	})
}
