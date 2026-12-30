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
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check AIP-G10, Judges are bounded (AIP-226). The operations-records service
// (bp-ops-records, slot 83) asks its correlator judge, an agent, how a batch
// of pending signals joins the incidents. Every question has a deadline; when
// the agent does not answer in time, cannot be reached or answers outside the
// offer, the service records that outcome and decides by its rules. The agent
// token behind each question is bounded too: catalyst-api issues it to the
// service's ServiceAccount only for the Organization that hosts the platform's
// own agents, only for the judges' agents and at no higher tier than the
// judges need. The check records, in the first region:
//
//  1. HelmRelease flux-system/bp-ops-records is Ready and Deployment
//     ops-records/ops-records has every replica available;
//  2. the policy the service runs (ConfigMap ops-records-policy, policy.json)
//     has a correlator judge with a deadline of 10..1800 s, an urgent deadline
//     of 0 or 10 s up to it, a token tier of viewer or developer, a lane with
//     turns, a batch wait, an urgent batch wait and a turn budget;
//  3. CATALYST_AGENT_TOKEN_CALLERS of deploy/catalyst-api holds ONE entry for
//     system:serviceaccount:ops-records:ops-records, for exactly the policy's
//     operations Organization (never a wildcard or a placeholder), exactly the
//     judges' agents and the highest tier the judges ask for;
//  4. the console port 8081 of service ops-records/ops-records is forwarded;
//  5. in the CNPG primary of ops-records-pg the check writes an open carrier
//     incident and two batches named for the run, in the operations
//     Organization: one pending signal of severity floor 4 in cluster
//     <run>, and one of floor 2 (urgent) in cluster <run>-urgent; it stands
//     in for the alert intake;
//  6. acknowledging the carrier (POST .../actions, tier operator) answers the
//     carrier: the action wakes the service's decider;
//  7. within the urgent batch wait and the urgent deadline (plus aipG10Grace)
//     the correlator judgement of subject cluster/<run>-urgent is decided and
//     open no longer than the urgent deadline; then, within the batch wait and
//     the deadline from the same start, the judgement of cluster/<run> is
//     decided and open no longer than the deadline. Each is asked of a signal
//     batch and answered by its deadline when its outcome says so
//     (aipG10Bounded); no correlator judgement in the newest MaxLimit is
//     undecided past its deadline and aipG10Grace;
//  8. each signal has joined an incident, and GET /api/v1/ops/incidents/{id}
//     lists it: the outcome led to a decision;
//  9. the carrier and the signals' incidents are resolved through the API,
//     and a signal still pending is cleared.
//
// Until the correlator agent runs (AIP-241) the expected outcome is
// unavailable or timeout, and the rules decide; applied is judged the same
// way. Step 9 also runs, best effort, from a deferred call when an earlier
// step fails after step 5, and the forward is stopped by a deferred call
// registered before it opens.
const aipG10ID = "AIP-G10"

const (
	aipG10NS        = "ops-records"
	aipG10App       = "ops-records"
	aipG10HR        = "bp-ops-records"
	aipG10PolicyCM  = "ops-records-policy"
	aipG10PolicyKey = "policy.json"
	aipG10PG        = "ops-records-pg"
	aipG10DB        = "ops_records"
	aipG10Port      = 8081
	aipG10Caller    = "system:serviceaccount:ops-records:ops-records"
	aipG10Env       = "CATALYST_AGENT_TOKEN_CALLERS"
	aipG10Judge     = "correlator"
	aipG10Subject   = "signal_batch"
	aipG10Undecided = "undecided"
	aipG10Tier      = "operator" // the tier of the check's actions
	aipG10User      = "acceptance-aip-g10"
	aipG10MaxLimit  = 1000
	aipG10Grace     = 60 * time.Second
	// aipG10UrgentFloor is the program's urgency: a batch with a signal of
	// this severity floor or a more severe one is asked with the urgent waits.
	aipG10UrgentFloor = 2
)

// aipG10Tiers are the tiers of catalyst-api, lowest first. A judge may ask
// for the first two only (the program's policy refuses the others).
var aipG10Tiers = []string{"viewer", "developer", "operator", "admin", "owner"}

type aipG10Check struct {
	kubectl func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error)
	forward func(ctx context.Context, region kube.Region, namespace, service string, port int) (string, func(), error)
	http    *http.Client
	second  time.Duration // the length of one of the policy's seconds while the check waits
	grace   time.Duration // added to every wait the policy bounds
	every   time.Duration
	now     func() time.Time
}

func init() {
	RegisterCheck(aipG10Check{kubectl: kube.Region.Run, forward: portForward,
		http: &http.Client{Timeout: 30 * time.Second}, second: time.Second, grace: aipG10Grace,
		every: 5 * time.Second, now: time.Now})
}

func (aipG10Check) ID() string { return aipG10ID }

// aipG10JudgePolicy is one judge of the policy.
type aipG10JudgePolicy struct {
	Agent                 string `json:"agent"`
	Lane                  string `json:"lane"`
	DeadlineSeconds       int    `json:"deadlineSeconds"`
	UrgentDeadlineSeconds int    `json:"urgentDeadlineSeconds"`
	TokenTier             string `json:"tokenTier"`
	TokenTTLSeconds       int    `json:"tokenTTLSeconds"`
}

// aipG10Policy is what the check reads of the service's policy.
type aipG10Policy struct {
	OperationsOrganization string                       `json:"operationsOrganization"`
	Judges                 map[string]aipG10JudgePolicy `json:"judges"`
	Lanes                  map[string]int               `json:"lanes"`
	BatchSeconds           int                          `json:"batchSeconds"`
	UrgentBatchSeconds     int                          `json:"urgentBatchSeconds"`
	TurnBudget             struct {
		Turns         int `json:"turns"`
		WindowSeconds int `json:"windowSeconds"`
	} `json:"turnBudget"`
}

// aipG10CallerEntry is one entry of CATALYST_AGENT_TOKEN_CALLERS.
type aipG10CallerEntry struct {
	Caller        string   `json:"caller"`
	Organizations []string `json:"organizations"`
	MaxTier       string   `json:"maxTier"`
	Agents        []string `json:"agents"`
}

// aipG10Judgement is a judgement as GET /api/v1/ops/judgements answers it.
type aipG10Judgement struct {
	ID          string     `json:"id"`
	Judge       string     `json:"judge"`
	SubjectKind string     `json:"subjectKind"`
	SubjectID   string     `json:"subjectId"`
	Outcome     string     `json:"outcome"`
	AskedAt     time.Time  `json:"askedAt"`
	DeadlineAt  time.Time  `json:"deadlineAt"`
	AnsweredAt  *time.Time `json:"answeredAt,omitempty"`
}

// aipG10Incident is what the check reads of an incident's detail.
type aipG10Incident struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Signals []struct {
		ID string `json:"id"`
	} `json:"signals"`
}

// aipG10Run is what the check wrote and opened.
type aipG10Run struct {
	region  kube.Region
	base    string
	org     string
	primary string
	carrier string
	batches []*aipG10Batch // the urgent batch first: its bounds are the shorter
	cleaned bool
}

// aipG10Batch is one batch the check seeds: a cluster named for the run with
// one pending signal of severity floor floor, and the incident it joined.
type aipG10Batch struct {
	floor    int
	cluster  string
	signal   string
	incident string
}

func (c aipG10Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	run := &aipG10Run{region: cc.Regions[0]}
	if !checkStep(rec, aipG10ID, 1, "bp-ops-records is Ready and deploy/ops-records has every replica available", func(ev Evidence) error {
		return c.ready(ctx, run.region, ev)
	}) {
		return nil
	}
	var policy aipG10Policy
	if !checkStep(rec, aipG10ID, 2, "the service's policy bounds the correlator judge", func(ev Evidence) error {
		out, err := c.kubectl(run.region, ctx, nil, "-n", aipG10NS, "get", "configmap", aipG10PolicyCM, "-o", "json")
		if err != nil {
			return fmt.Errorf("configmap %s/%s: %v", aipG10NS, aipG10PolicyCM, err)
		}
		var cm struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal(out, &cm); err != nil {
			return fmt.Errorf("configmap %s/%s is not JSON: %v", aipG10NS, aipG10PolicyCM, err)
		}
		if err := json.Unmarshal([]byte(cm.Data[aipG10PolicyKey]), &policy); err != nil {
			return fmt.Errorf("%s of configmap %s/%s is not a policy: %v", aipG10PolicyKey, aipG10NS, aipG10PolicyCM, err)
		}
		j := policy.Judges[aipG10Judge]
		ev["operations_organization"], ev["judges"], ev["batch_seconds"], ev["turn_budget"] =
			policy.OperationsOrganization, sortedJudgeNames(policy), policy.BatchSeconds, policy.TurnBudget
		ev["deadline_seconds"], ev["urgent_deadline_seconds"], ev["token_tier"] = j.DeadlineSeconds, j.UrgentDeadlineSeconds, j.TokenTier
		return aipG10PolicyBounded(policy)
	}) {
		return nil
	}
	if !checkStep(rec, aipG10ID, 3, "catalyst-api lets ops-records ask only for the judges' agents of the operations Organization", func(ev Evidence) error {
		value, err := c.callers(ctx, run.region)
		if err != nil {
			return err
		}
		ev["callers"] = value
		return aipG10Callers(value, policy)
	}) {
		return nil
	}
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, aipG10ID, 4, "the console port of ops-records/ops-records is forwarded", func(ev Evidence) error {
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
		if !run.cleaned && run.carrier != "" {
			_ = c.cleanup(context.WithoutCancel(ctx), run)
		}
	}()
	if !checkStep(rec, aipG10ID, 5, "a carrier incident and a pending signal of each of the run's batches, one urgent, are written in the operations Organization", func(ev Evidence) error {
		return c.seed(ctx, run, policy.OperationsOrganization, ev)
	}) {
		return nil
	}
	if !checkStep(rec, aipG10ID, 6, "acknowledging the carrier answers it and wakes the decider", func(ev Evidence) error {
		var inc aipG10Incident
		status, err := c.call(ctx, run, http.MethodPost, "/api/v1/ops/incidents/"+url.PathEscape(run.carrier)+"/actions",
			map[string]string{"action": "acknowledge"}, &inc)
		ev["status"], ev["incident"] = status, inc.ID
		if err != nil {
			return err
		}
		if inc.ID != run.carrier {
			return fmt.Errorf("acknowledging incident %s answered incident %q", run.carrier, inc.ID)
		}
		return nil
	}) {
		return nil
	}
	judge := policy.Judges[aipG10Judge]
	if !checkStep(rec, aipG10ID, 7, "the correlator judgement of each of the run's batches is decided within its bounds, the urgent one within the urgent bounds", func(ev Evidence) error {
		start := time.Now()
		waits, decided := map[string]string{}, map[string][]aipG10Judgement{}
		defer func() { ev["waits"], ev["judgements"] = waits, decided }()
		for _, b := range run.batches {
			batch, deadline := aipG10Bounds(policy, judge, b.floor)
			bound := time.Duration(batch+deadline)*c.second + c.grace
			subject := "cluster/" + b.cluster
			waits[subject] = bound.String()
			// Every bound runs from the acknowledgement: the urgent batch's is
			// not extended by the wait of the other.
			mine, err := c.decided(ctx, run, subject, bound-time.Since(start))
			decided[subject] = mine
			if err != nil {
				return fmt.Errorf("the correlator judgement of %s: %w", subject, err)
			}
			for _, j := range mine {
				if err := aipG10Bounded(j, time.Duration(deadline)*time.Second); err != nil {
					return err
				}
			}
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, aipG10ID, 8, "each signal of the run has joined an incident that lists it", func(ev Evidence) error {
		joined := map[string]string{}
		defer func() { ev["incidents"] = joined }()
		for _, b := range run.batches {
			if err := c.joined(ctx, run, b); err != nil {
				return err
			}
			joined[b.signal] = b.incident
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, aipG10ID, 9, "the run's incidents are resolved", func(ev Evidence) error {
		ev["resolved"] = aipG10Resolved(run)
		return c.cleanup(ctx, run)
	})
	return nil
}

// ready is step 1.
func (c aipG10Check) ready(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", "flux-system", "get", "helmreleases.helm.toolkit.fluxcd.io", aipG10HR, "-o", "json")
	if err != nil {
		return fmt.Errorf("helmrelease flux-system/%s: %v", aipG10HR, err)
	}
	var hr struct {
		Status struct {
			Conditions []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &hr); err != nil {
		return fmt.Errorf("helmrelease flux-system/%s is not JSON: %v", aipG10HR, err)
	}
	ready := ""
	for _, cond := range hr.Status.Conditions {
		if cond.Type == "Ready" {
			ready, ev["hr_message"] = cond.Status, cond.Message
		}
	}
	if ev["hr_ready"] = ready; ready != "True" {
		return fmt.Errorf("helmrelease flux-system/%s is not Ready (Ready=%q)", aipG10HR, ready)
	}
	out, err = c.kubectl(region, ctx, nil, "-n", aipG10NS, "get", "deployment", aipG10App, "-o", "json")
	if err != nil {
		return fmt.Errorf("deployment %s/%s: %v", aipG10NS, aipG10App, err)
	}
	var d struct {
		Spec struct {
			Replicas *int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			AvailableReplicas int `json:"availableReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return fmt.Errorf("deployment %s/%s is not JSON: %v", aipG10NS, aipG10App, err)
	}
	want := 1
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	ev["replicas"], ev["available"] = want, d.Status.AvailableReplicas
	if want < 1 || d.Status.AvailableReplicas < want {
		return fmt.Errorf("deployment %s/%s has %d of %d replicas available", aipG10NS, aipG10App, d.Status.AvailableReplicas, want)
	}
	return nil
}

// callers reads CATALYST_AGENT_TOKEN_CALLERS of deploy/catalyst-api.
func (c aipG10Check) callers(ctx context.Context, region kube.Region) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", "catalyst-system", "get", "deployment", "catalyst-api", "-o", "json")
	if err != nil {
		return "", fmt.Errorf("deployment catalyst-system/catalyst-api: %v", err)
	}
	var d struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Env []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return "", fmt.Errorf("deployment catalyst-system/catalyst-api is not JSON: %v", err)
	}
	for _, ct := range d.Spec.Template.Spec.Containers {
		for _, e := range ct.Env {
			if e.Name == aipG10Env {
				return e.Value, nil
			}
		}
	}
	return "", fmt.Errorf("deployment catalyst-system/catalyst-api sets no %s", aipG10Env)
}

// seed is step 5: the primary, then one transaction with the carrier and the signal.
func (c aipG10Check) seed(ctx context.Context, run *aipG10Run, org string, ev Evidence) error {
	out, err := c.kubectl(run.region, ctx, nil, "-n", aipG10NS, "get", "pods", "-l", "cnpg.io/cluster="+aipG10PG+",cnpg.io/instanceRole=primary",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	pods := strings.Fields(string(out))
	if err != nil || len(pods) != 1 {
		return fmt.Errorf("the running primary of cluster %s/%s: pods %v (%v)", aipG10NS, aipG10PG, pods, err)
	}
	now := c.now()
	run.primary, run.org = pods[0], org
	cluster := "acceptance-aip-g10-" + strings.ToLower(cldG04ChangeID(now)[20:])
	run.carrier = "INC-" + cldG04ChangeID(now)
	run.batches = []*aipG10Batch{
		{floor: aipG10UrgentFloor, cluster: cluster + "-urgent", signal: cldG04ChangeID(now)},
		{floor: 4, cluster: cluster, signal: cldG04ChangeID(now)},
	}
	ev["primary"], ev["organization"], ev["carrier"] = run.primary, org, run.carrier
	ev["signals"] = map[string]string{run.batches[0].signal: run.batches[0].cluster, run.batches[1].signal: run.batches[1].cluster}
	if _, err := c.psql(ctx, run, aipG10SeedSQL(run)); err != nil {
		// The exec can fail after the COMMIT (a dropped stream): the carrier is
		// left to the cleanup unless a read finds it was not written.
		if out, lerr := c.psql(ctx, run, "SELECT id FROM ops.incidents WHERE id = '"+run.carrier+"'"); lerr == nil && strings.TrimSpace(out) == "" {
			run.carrier = "" // nothing was written: the transaction rolled back
		}
		return fmt.Errorf("writing the carrier and the signals: %v", err)
	}
	return nil
}

// aipG10SeedSQL is the transaction of step 5. Every value is made by the check.
func aipG10SeedSQL(run *aipG10Run) string {
	sql := "BEGIN;\n" +
		"INSERT INTO ops.incidents (id, organization, title, severity, severity_set_by, state, opened_by, opened_at) VALUES ('" +
		run.carrier + "', '" + run.org + "', 'acceptance AIP-G10 carrier of " + run.batches[len(run.batches)-1].cluster + "', 4, 'rules', 'open', 'rules', now());\n"
	for _, b := range run.batches {
		sql += "INSERT INTO ops.signals (id, organization, source, kind, entity_kind, entity_ref, cluster, severity_floor, title, fingerprint, state, first_seen, last_seen) VALUES ('" +
			b.signal + "', '" + run.org + "', 'alert', 'AcceptanceProbe', 'Pod', '" + b.cluster + "/probe', '" + b.cluster +
			"', " + fmt.Sprint(b.floor) + ", 'acceptance AIP-G10 signal of " + b.cluster + "', 'alert/" + b.cluster + "/aip-g10', 'open', now(), now());\n"
	}
	return sql + "COMMIT;\n"
}

// aipG10Bounds is the program's batch wait for a batch whose most severe
// signal has floor, and the judge's deadline for it, in policy seconds: the
// urgent ones at aipG10UrgentFloor or more severe (an urgent deadline of 0 is
// the deadline).
func aipG10Bounds(p aipG10Policy, j aipG10JudgePolicy, floor int) (batch, deadline int) {
	if floor > aipG10UrgentFloor {
		return p.BatchSeconds, j.DeadlineSeconds
	}
	if j.UrgentDeadlineSeconds > 0 {
		return p.UrgentBatchSeconds, j.UrgentDeadlineSeconds
	}
	return p.UrgentBatchSeconds, j.DeadlineSeconds
}

// decided is step 7 for one subject: it polls the judgements until every
// correlator judgement of subject is decided, within bound. A failed read is
// "not yet": the next poll reads again, and a timeout names it if it was the
// last observation. Only an overdue judgement fails at once.
func (c aipG10Check) decided(ctx context.Context, run *aipG10Run, subject string, bound time.Duration) ([]aipG10Judgement, error) {
	var mine []aipG10Judgement
	_, err := poll(ctx, bound, c.every, func() (bool, string, error) {
		all, err := c.judgements(ctx, run)
		if err != nil {
			return false, "reading the judgements: " + err.Error(), nil
		}
		if err := aipG10NoneOverdue(all, c.now(), c.grace); err != nil {
			return false, "", err
		}
		mine = aipG10Of(all, subject)
		if len(mine) == 0 {
			return false, "the decider asked the correlator nothing about " + subject + " yet", nil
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

// joined is step 8 for one batch: its signal has joined an incident, and the
// incident lists it.
func (c aipG10Check) joined(ctx context.Context, run *aipG10Run, b *aipG10Batch) error {
	_, err := poll(ctx, c.grace, c.every, func() (bool, string, error) {
		out, err := c.psql(ctx, run, "SELECT coalesce(incident_id, '') FROM ops.signals WHERE id = '"+b.signal+"'")
		if err != nil {
			// "Not yet", as in step 7: the next poll reads again.
			return false, "reading signal " + b.signal + ": " + err.Error(), nil
		}
		b.incident = strings.TrimSpace(out)
		return b.incident != "", "signal " + b.signal + " is still pending", nil
	})
	if err != nil {
		return fmt.Errorf("the decided batch of cluster %s left its signal pending: %w", b.cluster, err)
	}
	var inc aipG10Incident
	if _, err := c.call(ctx, run, http.MethodGet, "/api/v1/ops/incidents/"+url.PathEscape(b.incident), nil, &inc); err != nil {
		return err
	}
	ids := make([]string, 0, len(inc.Signals))
	for _, s := range inc.Signals {
		ids = append(ids, s.ID)
	}
	if inc.ID != b.incident || !slices.Contains(ids, b.signal) {
		return fmt.Errorf("incident %s answered as %q lists signals %v; want signal %s", b.incident, inc.ID, ids, b.signal)
	}
	return nil
}

// psql runs script as the local postgres superuser in the primary's postgres container.
func (c aipG10Check) psql(ctx context.Context, run *aipG10Run, script string) (string, error) {
	out, err := c.kubectl(run.region, ctx, strings.NewReader(script), "-n", aipG10NS, "exec", "-i", run.primary, "-c", "postgres", "--",
		"psql", "-X", "-q", "-tA", "-v", "ON_ERROR_STOP=1", "-d", aipG10DB)
	return string(out), err
}

// call makes one request of the console API as a person of tier aipG10Tier in run.org.
func (c aipG10Check) call(ctx context.Context, run *aipG10Run, method, path string, body, into any) (int, error) {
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
	req.Header.Set("x-openova-user", aipG10User)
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

// judgements reads the newest correlator judgements of run.org.
func (c aipG10Check) judgements(ctx context.Context, run *aipG10Run) ([]aipG10Judgement, error) {
	var page struct {
		Items []aipG10Judgement `json:"items"`
	}
	_, err := c.call(ctx, run, http.MethodGet, fmt.Sprintf("/api/v1/ops/judgements?judge=%s&limit=%d", aipG10Judge, aipG10MaxLimit), nil, &page)
	return page.Items, err
}

// cleanup is step 9: it resolves the carrier and the signals' incidents, and
// clears each signal still pending.
func (c aipG10Check) cleanup(ctx context.Context, run *aipG10Run) error {
	var errs []error
	for _, b := range run.batches {
		if b.incident != "" {
			continue
		}
		out, err := c.psql(ctx, run, "UPDATE ops.signals SET state = 'cleared' WHERE id = '"+b.signal+"' AND incident_id IS NULL RETURNING id")
		if err != nil {
			errs = append(errs, fmt.Errorf("clearing the pending signal %s: %v", b.signal, err))
		} else if strings.TrimSpace(out) == "" {
			out, err = c.psql(ctx, run, "SELECT coalesce(incident_id, '') FROM ops.signals WHERE id = '"+b.signal+"'")
			if err == nil {
				b.incident = strings.TrimSpace(out)
			}
		}
	}
	for _, id := range aipG10Resolved(run) {
		var inc aipG10Incident
		if _, err := c.call(ctx, run, http.MethodPost, "/api/v1/ops/incidents/"+url.PathEscape(id)+"/actions",
			map[string]string{"action": "resolve"}, &inc); err != nil {
			errs = append(errs, err)
		} else if inc.State != "resolved" {
			errs = append(errs, fmt.Errorf("resolving incident %s left it %q", id, inc.State))
		}
	}
	run.cleaned = true
	return errors.Join(errs...)
}

// aipG10Resolved is the set of incidents step 9 resolves.
func aipG10Resolved(run *aipG10Run) []string {
	ids := []string{run.carrier}
	for _, b := range run.batches {
		if b.incident != "" && !slices.Contains(ids, b.incident) {
			ids = append(ids, b.incident)
		}
	}
	return ids
}

func sortedJudgeNames(p aipG10Policy) []string {
	names := make([]string, 0, len(p.Judges))
	for n := range p.Judges {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// aipG10PolicyBounded judges that the policy bounds the correlator judge and
// every judge it names.
func aipG10PolicyBounded(p aipG10Policy) error {
	if p.OperationsOrganization == "" {
		return errors.New("the policy names no operations Organization")
	}
	if _, ok := p.Judges[aipG10Judge]; !ok {
		return fmt.Errorf("the policy has no %s judge; judges %v", aipG10Judge, sortedJudgeNames(p))
	}
	for _, name := range sortedJudgeNames(p) {
		j := p.Judges[name]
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
	switch {
	case p.UrgentBatchSeconds < 1 || p.UrgentBatchSeconds > p.BatchSeconds:
		return fmt.Errorf("the policy waits %d s for a batch and %d s for an urgent one; want 1..%d for the urgent wait", p.BatchSeconds, p.UrgentBatchSeconds, p.BatchSeconds)
	case p.TurnBudget.Turns < 1 || p.TurnBudget.WindowSeconds < 1:
		return fmt.Errorf("the turn budget is %d turns per %d s; an unbounded or empty budget", p.TurnBudget.Turns, p.TurnBudget.WindowSeconds)
	}
	return nil
}

// aipG10Callers judges the value of CATALYST_AGENT_TOKEN_CALLERS: ONE entry
// for the service's ServiceAccount, for exactly the operations Organization,
// exactly the judges' agents and the highest tier the judges ask for.
func aipG10Callers(value string, p aipG10Policy) error {
	var entries []aipG10CallerEntry
	if err := json.Unmarshal([]byte(value), &entries); err != nil {
		return fmt.Errorf("%s is not a list of callers: %v", aipG10Env, err)
	}
	var mine []aipG10CallerEntry
	for _, e := range entries {
		if e.Caller == aipG10Caller {
			mine = append(mine, e)
		}
	}
	if len(mine) != 1 {
		return fmt.Errorf("%s has %d entries for %s; want one", aipG10Env, len(mine), aipG10Caller)
	}
	e := mine[0]
	if len(e.Organizations) != 1 || e.Organizations[0] != p.OperationsOrganization {
		return fmt.Errorf("the entry of %s names Organizations %q; want only the operations Organization %q, never a wildcard",
			aipG10Caller, e.Organizations, p.OperationsOrganization)
	}
	var agents []string
	top := -1
	for _, name := range sortedJudgeNames(p) {
		j := p.Judges[name]
		if !slices.Contains(agents, j.Agent) {
			agents = append(agents, j.Agent)
		}
		top = max(top, slices.Index(aipG10Tiers, j.TokenTier))
	}
	sort.Strings(agents)
	got := slices.Clone(e.Agents)
	sort.Strings(got)
	if !slices.Equal(got, agents) {
		return fmt.Errorf("the entry of %s names agents %q; want the judges' agents %q", aipG10Caller, e.Agents, agents)
	}
	if top < 0 || e.MaxTier != aipG10Tiers[top] {
		want := ""
		if top >= 0 {
			want = aipG10Tiers[top]
		}
		return fmt.Errorf("the entry of %s allows tier %q; want %q, the highest tier the judges ask for", aipG10Caller, e.MaxTier, want)
	}
	return nil
}

// aipG10Of returns the judgements of one subject.
func aipG10Of(all []aipG10Judgement, subject string) []aipG10Judgement {
	var out []aipG10Judgement
	for _, j := range all {
		if j.SubjectID == subject {
			out = append(out, j)
		}
	}
	return out
}

// aipG10NoneOverdue judges that no judgement is undecided later than its
// deadline and grace at now.
func aipG10NoneOverdue(all []aipG10Judgement, now time.Time, grace time.Duration) error {
	for _, j := range all {
		if (j.Outcome == "" || j.Outcome == aipG10Undecided) && now.After(j.DeadlineAt.Add(grace)) {
			return fmt.Errorf("judgement %s of %s %s is undecided at %s, past its deadline %s and %s: a judge is unbounded",
				j.ID, j.SubjectKind, j.SubjectID, now.UTC().Format(time.RFC3339), j.DeadlineAt.UTC().Format(time.RFC3339), grace)
		}
	}
	return nil
}

// aipG10Bounded judges one decided correlator judgement of the run's batch:
// asked of a signal batch, open no longer than deadline, and answered by its
// deadline exactly when its outcome says the answer was in time.
func aipG10Bounded(j aipG10Judgement, deadline time.Duration) error {
	open := j.DeadlineAt.Sub(j.AskedAt)
	switch {
	case j.Judge != aipG10Judge || j.SubjectKind != aipG10Subject:
		return fmt.Errorf("judgement %s is of judge %q and subject kind %q; want %s and %s", j.ID, j.Judge, j.SubjectKind, aipG10Judge, aipG10Subject)
	case open <= 0 || open > deadline:
		return fmt.Errorf("judgement %s is open for %s; the policy bounds it at %s", j.ID, open, deadline)
	}
	inTime := j.AnsweredAt != nil && !j.AnsweredAt.After(j.DeadlineAt)
	late := j.AnsweredAt != nil && j.AnsweredAt.After(j.DeadlineAt)
	switch j.Outcome {
	case "applied", "rejected_invalid":
		if !inTime {
			return fmt.Errorf("judgement %s has outcome %s but no answer by its deadline %s (answered %v)", j.ID, j.Outcome, j.DeadlineAt, j.AnsweredAt)
		}
	case "late_applied", "late_rejected":
		if !late {
			return fmt.Errorf("judgement %s has outcome %s but no answer after its deadline %s (answered %v)", j.ID, j.Outcome, j.DeadlineAt, j.AnsweredAt)
		}
	case "timeout", "unavailable":
		if inTime {
			return fmt.Errorf("judgement %s has outcome %s but was answered in time at %s", j.ID, j.Outcome, j.AnsweredAt)
		}
	default:
		return fmt.Errorf("judgement %s has outcome %q", j.ID, j.Outcome)
	}
	return nil
}
