package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check AIP-G15, "Major incident and problem record" (AIP-244): two open
// incidents that share an entity are grouped under one parent within the
// coordinator's deadline, a severity a person set is never changed, and an
// incident that recurs after a resolved one links both to one open problem
// record, written with no approval.
//
//  1. bp-ops-records is Ready and deploy/ops-records has every replica
//     available (the readiness of AIP-G10).
//  2. The policy in configmap ops-records/ops-records-policy names the
//     operations Organization and bounds the coordinator and the
//     problem-manager judges it names. A judge the policy does not name is
//     decided by the rules alone, written by the actor rules correlate-rules.
//  3. The console port of ops-records/ops-records is forwarded.
//  4. One transaction in the operations Organization writes, for a name made
//     for the run: a resolved incident R with a cleared signal of fingerprint
//     alert/<name>/recurring; an incident A opened a minute ago with a
//     severity a person set, and an incident B opened now, each with an open
//     signal of entity Pod/<name>/shared; and an incident N with an open
//     signal of R's fingerprint.
//  5. Acknowledging N answers it and wakes the decider.
//  6. A and B are grouped within the coordinator's bound, counted from the
//     acknowledgement: one has the other as its parent, its last merged event
//     names that parent, the parent lists both signals and the child none, and
//     A keeps the severity its person set. Written by the rules, the parent is
//     A, the older; written by the coordinator agent, a judgement of the
//     coordinator about the cluster was applied. With a coordinator judge,
//     every judgement of the cluster is decided within its bounds.
//  7. N links to a problem record within the problem-manager's bound: its last
//     problem_linked event names the record, created by the link, and R; R
//     links to the same record; the record is open in the operations
//     Organization. With a problem-manager judge, every judgement of the
//     recurrence is decided within its bounds.
//  8. The run's incidents are resolved, its signals cleared and its problem
//     record closed. The console resolves the roots; the merged child, on
//     which the console refuses every action, is resolved in the database.
//
// Each bound is the judge's deadline and the grace when the policy names the
// judge, and the grace alone when the rules decide: the decider runs the
// rules at once when it is woken.
const (
	aipG15ID             = "AIP-G15"
	aipG15Coordinator    = "coordinator"
	aipG15ClusterKind    = "incident_cluster"
	aipG15ProblemManager = "problem-manager"
	aipG15RecurrenceKind = "incident_recurrence"
	aipG15User           = "acceptance-aip-g15"
	aipG15RulesActor     = "correlate-rules"
	aipG15Merged         = "merged"
	aipG15Linked         = "problem_linked"
	aipG15ByRules        = "rules"
	aipG15ByAgent        = "agent"
	aipG15ByPerson       = "person"
	aipG15Resolved       = "resolved"
	aipG15Open           = "open"
	aipG15Applied        = "applied"
	aipG15LateApplied    = "late_applied"
	aipG15Judged         = "judge"
	// Neither severity is urgent, so each judge asks with its deadline, not
	// its urgent deadline.
	aipG15PersonSeverity = 4
	aipG15RulesSeverity  = 3
)

// aipG15ProblemID is the form of a problem record's id; an id goes into SQL
// only after it matched.
var aipG15ProblemID = regexp.MustCompile(`^PRB-[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// aipG15Check shares the fields of aipG10Check, and its readiness and psql.
type aipG15Check aipG10Check

func init() {
	RegisterCheck(aipG15Check{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second},
		second: time.Second, grace: aipG10Grace, every: 5 * time.Second, now: time.Now})
}

func (aipG15Check) ID() string { return aipG15ID }

// aipG15Run is what the check wrote and opened: R, A, B and N are prior,
// older, newer and recurring.
type aipG15Run struct {
	aipG10Run
	name                                                   string
	prior, older, newer, recurring                         string
	priorSignal, olderSignal, newerSignal, recurringSignal string
	parent, child, problem                                 string
	seeded                                                 bool
}

// aipG15Event is what the check reads of a timeline entry.
type aipG15Event struct {
	ActorKind string          `json:"actorKind"`
	Actor     string          `json:"actor"`
	Kind      string          `json:"kind"`
	Data      json.RawMessage `json:"data"`
}

// aipG15Detail is what the check reads of an incident's detail.
type aipG15Detail struct {
	ID            string        `json:"id"`
	Severity      int           `json:"severity"`
	SeveritySetBy string        `json:"severitySetBy"`
	State         string        `json:"state"`
	ParentID      string        `json:"parentId"`
	ProblemID     string        `json:"problemId"`
	Events        []aipG15Event `json:"events"`
	Signals       []struct {
		ID string `json:"id"`
	} `json:"signals"`
}

func (c aipG15Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	run := &aipG15Run{aipG10Run: aipG10Run{region: cc.Regions[0]}}
	if !checkStep(rec, aipG15ID, 1, "bp-ops-records is Ready and deploy/ops-records has every replica available", func(ev Evidence) error {
		return aipG10Check(c).ready(ctx, run.region, ev)
	}) {
		return nil
	}
	var policy aipG10Policy
	if !checkStep(rec, aipG15ID, 2, "the service's policy names the operations Organization and bounds the coordinator and the problem-manager it names", func(ev Evidence) error {
		var err error
		if policy, err = c.policy(ctx, run.region); err != nil {
			return err
		}
		deciders := map[string]string{}
		for _, name := range []string{aipG15Coordinator, aipG15ProblemManager} {
			deciders[name] = aipG15ByRules
			if _, ok := policy.Judges[name]; ok {
				deciders[name] = aipG15Judged
			}
		}
		ev["operations_organization"], ev["judges"], ev["deciders"] = policy.OperationsOrganization, sortedJudgeNames(policy), deciders
		return aipG15PolicyBounded(policy)
	}) {
		return nil
	}
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, aipG15ID, 3, "the console port of ops-records/ops-records is forwarded", func(ev Evidence) error {
		addr, end, err := c.forward(ctx, run.region, aipG10NS, aipG10App, aipG10Port)
		if err != nil {
			return err
		}
		stop, run.base = end, "http://"+addr
		ev["address"] = addr
		return nil
	}) {
		return nil
	}
	defer func() {
		if !run.cleaned && run.seeded {
			_ = c.cleanup(context.WithoutCancel(ctx), run)
		}
	}()
	if !checkStep(rec, aipG15ID, 4, "a resolved incident, two open incidents sharing an entity and a recurrence of the resolved one are written in the operations Organization", func(ev Evidence) error {
		return c.seed(ctx, run, policy.OperationsOrganization, ev)
	}) {
		return nil
	}
	var start time.Time
	if !checkStep(rec, aipG15ID, 5, "acknowledging the recurrence answers it and wakes the decider", func(ev Evidence) error {
		var inc aipG15Detail
		status, err := c.call(ctx, run, http.MethodPost, "/api/v1/ops/incidents/"+url.PathEscape(run.recurring)+"/actions",
			map[string]string{"action": "acknowledge"}, &inc)
		ev["status"], ev["incident"] = status, inc.ID
		if err != nil {
			return err
		}
		if inc.ID != run.recurring {
			return fmt.Errorf("acknowledging incident %s answered incident %q", run.recurring, inc.ID)
		}
		start = time.Now()
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, aipG15ID, 6, "the two incidents sharing an entity are grouped under one parent within the coordinator's bound, and the person's severity is kept", func(ev Evidence) error {
		bound := c.bound(policy, aipG15Coordinator)
		ev["bound"] = bound.String()
		return c.grouped(ctx, run, policy, bound-time.Since(start), ev)
	}) {
		return nil
	}
	if !checkStep(rec, aipG15ID, 7, "the recurrence and the resolved incident link to one open problem record within the problem-manager's bound", func(ev Evidence) error {
		bound := c.bound(policy, aipG15ProblemManager)
		ev["bound"] = bound.String()
		return c.linked(ctx, run, policy, bound-time.Since(start), ev)
	}) {
		return nil
	}
	checkStep(rec, aipG15ID, 8, "the run's incidents are resolved, its signals cleared and its problem record closed", func(ev Evidence) error {
		ev["incidents"] = []string{run.prior, run.older, run.newer, run.recurring}
		return c.cleanup(ctx, run)
	})
	return nil
}

// policy reads the service's policy, as step 2 of AIP-G10 does.
func (c aipG15Check) policy(ctx context.Context, region kube.Region) (aipG10Policy, error) {
	var policy aipG10Policy
	out, err := c.kubectl(region, ctx, nil, "-n", aipG10NS, "get", "configmap", aipG10PolicyCM, "-o", "json")
	if err != nil {
		return policy, fmt.Errorf("configmap %s/%s: %v", aipG10NS, aipG10PolicyCM, err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &cm); err != nil {
		return policy, fmt.Errorf("configmap %s/%s is not JSON: %v", aipG10NS, aipG10PolicyCM, err)
	}
	if err := json.Unmarshal([]byte(cm.Data[aipG10PolicyKey]), &policy); err != nil {
		return policy, fmt.Errorf("%s of configmap %s/%s is not a policy: %v", aipG10PolicyKey, aipG10NS, aipG10PolicyCM, err)
	}
	return policy, nil
}

// bound is how long after the acknowledgement the decision of judge may come:
// its deadline and the grace when the policy names it, else the grace.
func (c aipG15Check) bound(p aipG10Policy, judge string) time.Duration {
	if j, ok := p.Judges[judge]; ok {
		return time.Duration(j.DeadlineSeconds)*c.second + c.grace
	}
	return c.grace
}

// seed is step 4: the primary, then one transaction with the four incidents
// and their signals.
func (c aipG15Check) seed(ctx context.Context, run *aipG15Run, org string, ev Evidence) error {
	out, err := c.kubectl(run.region, ctx, nil, "-n", aipG10NS, "get", "pods", "-l", "cnpg.io/cluster="+aipG10PG+",cnpg.io/instanceRole=primary",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	pods := strings.Fields(string(out))
	if err != nil || len(pods) != 1 {
		return fmt.Errorf("the running primary of cluster %s/%s: pods %v (%v)", aipG10NS, aipG10PG, pods, err)
	}
	now := c.now()
	run.primary, run.org = pods[0], org
	run.name = "acceptance-aip-g15-" + strings.ToLower(cldG04ChangeID(now)[20:])
	run.prior, run.older, run.newer, run.recurring = "INC-"+cldG04ChangeID(now), "INC-"+cldG04ChangeID(now), "INC-"+cldG04ChangeID(now), "INC-"+cldG04ChangeID(now)
	run.priorSignal, run.olderSignal, run.newerSignal, run.recurringSignal = cldG04ChangeID(now), cldG04ChangeID(now), cldG04ChangeID(now), cldG04ChangeID(now)
	ev["primary"], ev["organization"], ev["name"] = run.primary, org, run.name
	ev["incidents"] = map[string]string{"resolved": run.prior, "older": run.older, "newer": run.newer, "recurring": run.recurring}
	run.seeded = true
	if _, err := aipG10Check(c).psql(ctx, &run.aipG10Run, aipG15SeedSQL(run)); err != nil {
		// The exec can fail after the COMMIT (a dropped stream): the rows are
		// left to the cleanup unless a read finds they were not written.
		if out, lerr := aipG10Check(c).psql(ctx, &run.aipG10Run, "SELECT id FROM ops.incidents WHERE id = "+aipG15Lit(run.prior)); lerr == nil && strings.TrimSpace(out) == "" {
			run.seeded = false // nothing was written: the transaction rolled back
		}
		return fmt.Errorf("writing the incidents and the signals: %v", err)
	}
	return nil
}

// aipG15SeedSQL is the transaction of step 4. Every value is made by the check;
// the Organization comes from the policy and is quoted.
func aipG15SeedSQL(run *aipG15Run) string {
	org, name := aipG15Lit(run.org), run.name
	incident := "INSERT INTO ops.incidents (id, organization, title, severity, severity_set_by, state, opened_by, opened_at) VALUES ("
	signal := "INSERT INTO ops.signals (id, organization, source, kind, entity_kind, entity_ref, cluster, severity_floor, title, fingerprint, state, first_seen, last_seen, incident_id) VALUES ("
	shared, recurring := aipG15Lit(name+"/shared"), aipG15Lit(name+"/recurring")
	return "BEGIN;\n" +
		"INSERT INTO ops.incidents (id, organization, title, severity, severity_set_by, state, opened_by, opened_at, resolved_at) VALUES (" +
		aipG15Lit(run.prior) + ", " + org + ", " + aipG15Lit("acceptance AIP-G15 resolved incident of "+name) + ", " +
		fmt.Sprint(aipG15RulesSeverity) + ", 'rules', 'resolved', 'rules', now() - interval '20 minutes', now() - interval '10 minutes');\n" +
		incident + aipG15Lit(run.older) + ", " + org + ", " + aipG15Lit("acceptance AIP-G15 older incident of "+name) + ", " +
		fmt.Sprint(aipG15PersonSeverity) + ", 'person', 'open', 'rules', now() - interval '1 minute');\n" +
		incident + aipG15Lit(run.newer) + ", " + org + ", " + aipG15Lit("acceptance AIP-G15 newer incident of "+name) + ", " +
		fmt.Sprint(aipG15RulesSeverity) + ", 'rules', 'open', 'rules', now());\n" +
		incident + aipG15Lit(run.recurring) + ", " + org + ", " + aipG15Lit("acceptance AIP-G15 recurrence of "+name) + ", " +
		fmt.Sprint(aipG15RulesSeverity) + ", 'rules', 'open', 'rules', now());\n" +
		signal + aipG15Lit(run.priorSignal) + ", " + org + ", 'alert', 'AcceptanceProbe', 'Pod', " + recurring + ", " + aipG15Lit(name) +
		", 4, " + aipG15Lit("acceptance AIP-G15 signal of "+name) + ", " + aipG15Lit("alert/"+name+"/recurring") +
		", 'cleared', now() - interval '20 minutes', now() - interval '10 minutes', " + aipG15Lit(run.prior) + ");\n" +
		signal + aipG15Lit(run.olderSignal) + ", " + org + ", 'alert', 'AcceptanceProbe', 'Pod', " + shared + ", " + aipG15Lit(name) +
		", 4, " + aipG15Lit("acceptance AIP-G15 signal of "+name) + ", " + aipG15Lit("alert/"+name+"/older") +
		", 'open', now(), now(), " + aipG15Lit(run.older) + ");\n" +
		signal + aipG15Lit(run.newerSignal) + ", " + org + ", 'alert', 'AcceptanceProbe', 'Pod', " + shared + ", " + aipG15Lit(name) +
		", 4, " + aipG15Lit("acceptance AIP-G15 signal of "+name) + ", " + aipG15Lit("alert/"+name+"/newer") +
		", 'open', now(), now(), " + aipG15Lit(run.newer) + ");\n" +
		signal + aipG15Lit(run.recurringSignal) + ", " + org + ", 'alert', 'AcceptanceProbe', 'Pod', " + recurring + ", " + aipG15Lit(name) +
		", 4, " + aipG15Lit("acceptance AIP-G15 signal of "+name) + ", " + aipG15Lit("alert/"+name+"/recurring") +
		", 'open', now(), now(), " + aipG15Lit(run.recurring) + ");\n" +
		"COMMIT;\n"
}

// grouped is step 6. A failed read is "not yet"; two parents fail at once.
func (c aipG15Check) grouped(ctx context.Context, run *aipG15Run, policy aipG10Policy, bound time.Duration, ev Evidence) error {
	start := time.Now()
	var older, newer aipG15Detail
	_, err := poll(ctx, bound, c.every, func() (bool, string, error) {
		var err error
		if older, err = c.detail(ctx, run, run.older); err != nil {
			return false, "reading incident " + run.older + ": " + err.Error(), nil
		}
		if newer, err = c.detail(ctx, run, run.newer); err != nil {
			return false, "reading incident " + run.newer + ": " + err.Error(), nil
		}
		switch {
		case older.ParentID != "" && newer.ParentID != "":
			return false, "", fmt.Errorf("incidents %s and %s have the parents %s and %s; want one the parent of the other",
				older.ID, newer.ID, older.ParentID, newer.ParentID)
		case older.ParentID == "" && newer.ParentID == "":
			return false, fmt.Sprintf("incidents %s and %s, sharing entity Pod/%s/shared, are not grouped yet", older.ID, newer.ID, run.name), nil
		}
		return true, "", nil
	})
	if err != nil {
		return fmt.Errorf("the grouping of %s and %s: %w", run.older, run.newer, err)
	}
	parent, child := older, newer
	if older.ParentID != "" {
		parent, child = newer, older
	}
	run.parent, run.child = parent.ID, child.ID
	ev["parent"], ev["child"], ev["older_severity"] = parent.ID, child.ID, fmt.Sprintf("%d set by %s", older.Severity, older.SeveritySetBy)
	if child.ParentID != parent.ID {
		return fmt.Errorf("incident %s is grouped under %s; want the other incident of the run, %s", child.ID, child.ParentID, parent.ID)
	}
	merged, ok := aipG15Last(child.Events, aipG15Merged)
	if !ok {
		return fmt.Errorf("incident %s has the parent %s but no %s event", child.ID, parent.ID, aipG15Merged)
	}
	ev["actor"] = merged.ActorKind + " " + merged.Actor
	var data struct {
		Into string `json:"into"`
	}
	if err := json.Unmarshal(merged.Data, &data); err != nil || data.Into != parent.ID {
		return fmt.Errorf("the %s event of %s says %s; want into %s", aipG15Merged, child.ID, merged.Data, parent.ID)
	}
	_, judged := policy.Judges[aipG15Coordinator]
	if err := aipG15Decider(merged, judged, aipG15Coordinator); err != nil {
		return err
	}
	if merged.ActorKind == aipG15ByRules && parent.ID != run.older {
		return fmt.Errorf("the rules grouped under %s; the rules' parent is the older incident, %s", parent.ID, run.older)
	}
	if older.Severity != aipG15PersonSeverity || older.SeveritySetBy != aipG15ByPerson {
		return fmt.Errorf("incident %s has severity %d set by %s; its person set %d", older.ID, older.Severity, older.SeveritySetBy, aipG15PersonSeverity)
	}
	if got, want := aipG15SignalIDs(parent), []string{run.olderSignal, run.newerSignal}; !aipG15Same(got, want) {
		return fmt.Errorf("the parent %s lists signals %v; want both signals of the run's shared entity, %v", parent.ID, got, want)
	}
	if got := aipG15SignalIDs(child); len(got) != 0 {
		return fmt.Errorf("the child %s still lists signals %v; the grouping moves them to the parent", child.ID, got)
	}
	if !judged {
		return nil
	}
	return c.judged(ctx, run, policy, aipG15Coordinator, aipG15ClusterKind, run.newer, merged, bound-time.Since(start), ev)
}

// linked is step 7.
func (c aipG15Check) linked(ctx context.Context, run *aipG15Run, policy aipG10Policy, bound time.Duration, ev Evidence) error {
	start := time.Now()
	var x aipG15Detail
	_, err := poll(ctx, bound, c.every, func() (bool, string, error) {
		var err error
		if x, err = c.detail(ctx, run, run.recurring); err != nil {
			return false, "reading incident " + run.recurring + ": " + err.Error(), nil
		}
		return x.ProblemID != "", "incident " + run.recurring + ", a recurrence of the resolved incident " + run.prior + ", links to no problem record yet", nil
	})
	if err != nil {
		return fmt.Errorf("the problem record of %s: %w", run.recurring, err)
	}
	ev["problem"] = x.ProblemID
	if !aipG15ProblemID.MatchString(x.ProblemID) {
		return fmt.Errorf("incident %s links to %q, which is no problem record id", run.recurring, x.ProblemID)
	}
	run.problem = x.ProblemID
	link, ok := aipG15Last(x.Events, aipG15Linked)
	if !ok {
		return fmt.Errorf("incident %s links to %s but has no %s event", run.recurring, x.ProblemID, aipG15Linked)
	}
	ev["actor"] = link.ActorKind + " " + link.Actor
	var data struct {
		ProblemID    string `json:"problemId"`
		RecurrenceOf string `json:"recurrenceOf"`
		Created      bool   `json:"created"`
	}
	if err := json.Unmarshal(link.Data, &data); err != nil || data.ProblemID != x.ProblemID || data.RecurrenceOf != run.prior || !data.Created {
		return fmt.Errorf("the %s event of %s says %s; want problemId %s, created by the link, recurrenceOf %s",
			aipG15Linked, run.recurring, link.Data, x.ProblemID, run.prior)
	}
	_, judged := policy.Judges[aipG15ProblemManager]
	if err := aipG15Decider(link, judged, aipG15ProblemManager); err != nil {
		return err
	}
	prior, err := c.detail(ctx, run, run.prior)
	if err != nil {
		return err
	}
	if prior.ProblemID != x.ProblemID {
		return fmt.Errorf("the resolved incident %s links to %q and its recurrence %s to %s; want one problem record", run.prior, prior.ProblemID, run.recurring, x.ProblemID)
	}
	out, err := aipG10Check(c).psql(ctx, &run.aipG10Run, "SELECT state || '|' || organization FROM ops.problems WHERE id = "+aipG15Lit(x.ProblemID))
	if err != nil {
		return fmt.Errorf("reading problem record %s: %v", x.ProblemID, err)
	}
	if got, want := strings.TrimSpace(out), aipG15Open+"|"+run.org; got != want {
		return fmt.Errorf("problem record %s reads %q; want state and Organization %q", x.ProblemID, got, want)
	}
	if !judged {
		return nil
	}
	return c.judged(ctx, run, policy, aipG15ProblemManager, aipG15RecurrenceKind, run.recurring, link, bound-time.Since(start), ev)
}

// judged is the judge's part of steps 6 and 7: every judgement of subject is
// decided within bound and its own bounds, and an entry written by the agent
// had a judgement applied.
func (c aipG15Check) judged(ctx context.Context, run *aipG15Run, policy aipG10Policy, judge, kind, subject string, written aipG15Event, bound time.Duration, ev Evidence) error {
	mine, err := c.decided(ctx, run, judge, subject, bound)
	ev["judgements"] = mine
	if err != nil {
		return fmt.Errorf("the %s judgement of %s: %w", judge, subject, err)
	}
	applied := false
	for _, j := range mine {
		if err := aipG15Bounded(j, judge, kind, time.Duration(policy.Judges[judge].DeadlineSeconds)*time.Second); err != nil {
			return err
		}
		applied = applied || j.Outcome == aipG15Applied || j.Outcome == aipG15LateApplied
	}
	if written.ActorKind == aipG15ByAgent && !applied {
		return fmt.Errorf("the %s event was written by the agent %s, but no %s judgement of %s was applied", written.Kind, written.Actor, judge, subject)
	}
	return nil
}

// decided polls the judgements of judge until every one of subject is decided,
// as AIP-G10 does for the correlator.
func (c aipG15Check) decided(ctx context.Context, run *aipG15Run, judge, subject string, bound time.Duration) ([]aipG10Judgement, error) {
	var mine []aipG10Judgement
	_, err := poll(ctx, bound, c.every, func() (bool, string, error) {
		all, err := c.judgements(ctx, run, judge)
		if err != nil {
			return false, "reading the judgements: " + err.Error(), nil
		}
		if err := aipG10NoneOverdue(all, c.now(), c.grace); err != nil {
			return false, "", err
		}
		mine = aipG10Of(all, subject)
		if len(mine) == 0 {
			return false, "the decider asked the " + judge + " nothing about " + subject + " yet", nil
		}
		for _, j := range mine {
			if j.Outcome == "" || j.Outcome == aipG10Undecided {
				return false, fmt.Sprintf("judgement %s asked at %s is undecided; its deadline is %s",
					j.ID, j.AskedAt.Format(time.RFC3339), j.DeadlineAt.Format(time.RFC3339)), nil
			}
		}
		return true, "", nil
	})
	return mine, err
}

// judgements reads the newest judgements of judge in run.org.
func (c aipG15Check) judgements(ctx context.Context, run *aipG15Run, judge string) ([]aipG10Judgement, error) {
	var page struct {
		Items []aipG10Judgement `json:"items"`
	}
	_, err := c.call(ctx, run, http.MethodGet, fmt.Sprintf("/api/v1/ops/judgements?judge=%s&limit=%d", url.QueryEscape(judge), aipG10MaxLimit), nil, &page)
	return page.Items, err
}

// detail reads one incident's detail.
func (c aipG15Check) detail(ctx context.Context, run *aipG15Run, id string) (aipG15Detail, error) {
	var d aipG15Detail
	if _, err := c.call(ctx, run, http.MethodGet, "/api/v1/ops/incidents/"+url.PathEscape(id), nil, &d); err != nil {
		return d, err
	}
	if d.ID != id {
		return d, fmt.Errorf("incident %s answered as %q", id, d.ID)
	}
	return d, nil
}

// call makes one request of the console API as a person of tier aipG10Tier in run.org.
func (c aipG15Check) call(ctx context.Context, run *aipG15Run, method, path string, body, into any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, run.base+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("x-openova-organization", run.org)
	req.Header.Set("x-openova-user", aipG15User)
	req.Header.Set("x-openova-tier", aipG10Tier)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%s %s: %v", method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("%s %s answered %d: %.300s", method, path, resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return resp.StatusCode, fmt.Errorf("%s %s answered no JSON: %v", method, path, err)
	}
	return resp.StatusCode, nil
}

// cleanup is step 8. It reads the run's incidents, resolves the open roots
// through the console, then in one transaction resolves every incident of the
// run still open (the console refuses every action on a merged incident, and
// resolving its parent leaves it as it was), clears the run's open signals and
// closes the run's problem records.
func (c aipG15Check) cleanup(ctx context.Context, run *aipG15Run) error {
	run.cleaned = true
	var errs []error
	ids := []string{run.prior, run.older, run.newer, run.recurring}
	problems := []string{}
	if aipG15ProblemID.MatchString(run.problem) {
		problems = append(problems, run.problem)
	}
	out, err := aipG10Check(c).psql(ctx, &run.aipG10Run, "SELECT id || '|' || coalesce(parent_id, '') || '|' || state || '|' || coalesce(problem_id, '') FROM ops.incidents WHERE id IN ("+aipG15In(ids)+") ORDER BY id")
	if err != nil {
		errs = append(errs, fmt.Errorf("reading the run's incidents: %v", err))
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "|")
		if err != nil || len(f) != 4 {
			continue
		}
		if aipG15ProblemID.MatchString(f[3]) && !slices.Contains(problems, f[3]) {
			problems = append(problems, f[3])
		}
		if f[1] != "" || f[2] == aipG15Resolved {
			continue
		}
		var inc aipG15Detail
		if _, err := c.call(ctx, run, http.MethodPost, "/api/v1/ops/incidents/"+url.PathEscape(f[0])+"/actions",
			map[string]string{"action": "resolve"}, &inc); err != nil {
			errs = append(errs, err)
		} else if inc.State != aipG15Resolved {
			errs = append(errs, fmt.Errorf("resolving incident %s left it %q", f[0], inc.State))
		}
	}
	script := "BEGIN;\n" +
		"UPDATE ops.incidents SET state = 'resolved', resolved_at = now() WHERE id IN (" + aipG15In(ids) + ") AND state <> 'resolved';\n" +
		"UPDATE ops.signals SET state = 'cleared' WHERE id IN (" + aipG15In([]string{run.olderSignal, run.newerSignal, run.recurringSignal}) + ") AND state = 'open';\n"
	if len(problems) > 0 {
		script += "UPDATE ops.problems SET state = 'closed' WHERE id IN (" + aipG15In(problems) + ") AND state <> 'closed';\n"
	}
	if _, err := aipG10Check(c).psql(ctx, &run.aipG10Run, script+"COMMIT;\n"); err != nil {
		errs = append(errs, fmt.Errorf("resolving the merged incident, clearing the signals and closing the problem record: %v", err))
	}
	return errors.Join(errs...)
}

// aipG15PolicyBounded judges that the policy names the operations
// Organization and bounds the coordinator and the problem-manager when it
// names them, with the bounds AIP-G10 holds every judge to. A judge it does
// not name is decided by the rules.
func aipG15PolicyBounded(p aipG10Policy) error {
	if p.OperationsOrganization == "" {
		return errors.New("the policy names no operations Organization")
	}
	judged := false
	for _, name := range []string{aipG15Coordinator, aipG15ProblemManager} {
		j, ok := p.Judges[name]
		if !ok {
			continue
		}
		judged = true
		switch {
		case j.Agent == "":
			return fmt.Errorf("judge %s names no agent", name)
		case j.DeadlineSeconds < 10 || j.DeadlineSeconds > 1800:
			return fmt.Errorf("judge %s has deadlineSeconds %d; want 10..1800", name, j.DeadlineSeconds)
		case j.UrgentDeadlineSeconds != 0 && (j.UrgentDeadlineSeconds < 10 || j.UrgentDeadlineSeconds > j.DeadlineSeconds):
			return fmt.Errorf("judge %s has urgentDeadlineSeconds %d; want 0 or 10..%d", name, j.UrgentDeadlineSeconds, j.DeadlineSeconds)
		case p.Lanes[j.Lane] < 1:
			return fmt.Errorf("judge %s asks in lane %q, which has %d turns", name, j.Lane, p.Lanes[j.Lane])
		case !slices.Contains(aipG10Tiers[:2], j.TokenTier):
			return fmt.Errorf("judge %s asks for token tier %q; want viewer or developer", name, j.TokenTier)
		case j.TokenTTLSeconds < j.DeadlineSeconds:
			return fmt.Errorf("judge %s asks for a token of %d s, shorter than its deadline of %d s", name, j.TokenTTLSeconds, j.DeadlineSeconds)
		}
	}
	if judged && (p.TurnBudget.Turns < 1 || p.TurnBudget.WindowSeconds < 1) {
		return fmt.Errorf("the turn budget is %d turns per %d s; an unbounded or empty budget", p.TurnBudget.Turns, p.TurnBudget.WindowSeconds)
	}
	return nil
}

// aipG15Decider judges who wrote an entry: the rules, or the judge's agent when
// the policy names the judge.
func aipG15Decider(e aipG15Event, judged bool, judge string) error {
	switch {
	case e.ActorKind == aipG15ByRules && e.Actor == aipG15RulesActor:
		return nil
	case judged && e.ActorKind == aipG15ByAgent && e.Actor == judge:
		return nil
	case judged:
		return fmt.Errorf("the %s event was written by %s %s; want %s %s or %s %s", e.Kind, e.ActorKind, e.Actor, aipG15ByRules, aipG15RulesActor, aipG15ByAgent, judge)
	}
	return fmt.Errorf("the %s event was written by %s %s; the policy names no %s judge, so want %s %s", e.Kind, e.ActorKind, e.Actor, judge, aipG15ByRules, aipG15RulesActor)
}

// aipG15Bounded judges one decided judgement of judge about a subject of kind.
// It checks the judge and the kind, then holds the judgement to the outcome
// rules of aipG10Bounded, which every judge shares; that function checks the
// correlator's names, so the copy it reads carries them.
func aipG15Bounded(j aipG10Judgement, judge, kind string, deadline time.Duration) error {
	if j.Judge != judge || j.SubjectKind != kind {
		return fmt.Errorf("judgement %s is of judge %q and subject kind %q; want %s and %s", j.ID, j.Judge, j.SubjectKind, judge, kind)
	}
	j.Judge, j.SubjectKind = aipG10Judge, aipG10Subject
	return aipG10Bounded(j, deadline)
}

// aipG15Last returns the newest entry of kind; the timeline is oldest first.
func aipG15Last(events []aipG15Event, kind string) (aipG15Event, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == kind {
			return events[i], true
		}
	}
	return aipG15Event{}, false
}

func aipG15SignalIDs(d aipG15Detail) []string {
	ids := make([]string, 0, len(d.Signals))
	for _, s := range d.Signals {
		ids = append(ids, s.ID)
	}
	return ids
}

// aipG15Same reports whether got holds exactly the ids of want, in any order.
func aipG15Same(got, want []string) bool {
	a, b := slices.Clone(got), slices.Clone(want)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// aipG15Lit is s as an SQL string literal.
func aipG15Lit(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// aipG15In is ids as the list of an SQL IN.
func aipG15In(ids []string) string {
	lits := make([]string, 0, len(ids))
	for _, id := range ids {
		lits = append(lits, aipG15Lit(id))
	}
	return strings.Join(lits, ", ")
}
