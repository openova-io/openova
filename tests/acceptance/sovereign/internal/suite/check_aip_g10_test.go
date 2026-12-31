package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// aipG10Base is the time the world's judgement is asked; the check's clock
// reads aipG10Base plus 10 s.
var aipG10Base = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

const (
	aipG10TestPolicy = `{"operationsOrganization":"operations","agentRuntime":{"urlTemplate":"http://kagent-controller.{organization}.svc.cluster.local:8083/agents/{organization}/{agent}"},` +
		`"judges":{"correlator":{"agent":"correlator","lane":"deciding","deadlineSeconds":120,"urgentDeadlineSeconds":30,"tokenTier":"developer","tokenTTLSeconds":300}},` +
		`"lanes":{"deciding":1},"batchSeconds":60,"urgentBatchSeconds":10,"turnBudget":{"turns":200,"windowSeconds":3600}}`
	aipG10TestCallers = `[{"caller": "system:serviceaccount:catalyst-system:catalyst-conformance", "organizations": ["conformance"], "maxTier": "viewer", "agents": ["conformance-probe", "correlator", "investigator", "scribe"]}, ` +
		`{"caller": "system:serviceaccount:{organization}:agenity", "organizations": ["{organization}"], "maxTier": "developer", "agents": ["agenity"]}, ` +
		`{"caller": "system:serviceaccount:ops-records:ops-records", "organizations": ["operations"], "maxTier": "developer", "agents": ["correlator"]}]`
	aipG10Joined = "INC-7JOINED0000000000000000000"
)

var (
	aipG10SeedIncident = regexp.MustCompile(`INSERT INTO ops\.incidents \([^)]*\) VALUES \('(INC-[0-9A-Z]{26})', '([^']*)', [^;]*'open', 'rules', now\(\)\);`)
	aipG10SeedSignal   = regexp.MustCompile(`INSERT INTO ops\.signals \([^)]*\) VALUES \('([0-9A-Z]{26})', '([^']*)', 'alert', 'AcceptanceProbe', 'Pod', '([^']*)/probe', '([^']*)', ([1-4]), [^;]*'open', now\(\), now\(\)\);`)
)

// opsSignal is a signal the seed wrote: its id, cluster and severity floor.
type opsSignal struct {
	id, cluster string
	floor       int
}

// opsWorld is the world of check AIP-G10: the cluster objects, the CNPG
// primary and the console API of ops-records, with a decider that asks the
// correlator about each seeded batch once the carrier is acknowledged.
type opsWorld struct {
	mu           sync.Mutex
	hrReady      string // "" is no Ready condition
	replicas     string // the spec fragment of the Deployment
	available    int
	policy       string
	env          string // the name the callers are set under
	callers      string
	pods         string // the running primaries
	podsErr      bool   // listing the primaries fails after printing them
	forwardFails bool
	seedFails    bool
	seedLost     bool // the seed commits but its exec answers an error
	ackStatus    int  // the status the acknowledge answers; 0 is 200
	ackOther     bool

	readFails   int // the judgements reads after the wake that answer 500
	selectFails int // the reads of a signal that fail
	askAfter    int // the judgements are listed from this poll after the wake
	decideAfter int // and decided from this poll; never when < 0
	judgement   aipG10Judgement
	urgent      aipG10Judgement // the judgement of the urgent batch
	urgentLate  time.Duration   // the urgent judgement stays undecided this long after the wake
	others      []aipG10Judgement
	attach      bool   // the decision attaches the signal
	attachLate  int    // the signal reads before it is seen attached
	attachAny   bool   // the signal is attached without a decision
	incident    string // the incident the signals join; "" is the carrier
	unlisted    bool   // the incident's detail does not list the signals
	detailID    string // the id the incident's detail answers; "" is its own
	resolveFail bool
	resolveOpen bool

	org, carrier, seed    string
	scripts               []string // every script psql was given
	signals               []opsSignal
	decided               map[string]bool // by cluster
	woken                 time.Time
	polls, selects, stops int
	resolved              []string
	cleared               bool
	bad                   []string // requests the API refused
	steps                 []*Step  // the steps the check recorded
}

func newOpsWorld() *opsWorld {
	judgement := func(id string, deadline time.Duration) aipG10Judgement {
		return aipG10Judgement{ID: id, Judge: aipG10Judge, SubjectKind: aipG10Subject, Outcome: "unavailable", AskedAt: aipG10Base, DeadlineAt: aipG10Base.Add(deadline)}
	}
	return &opsWorld{hrReady: "True", replicas: `"replicas":1`, available: 1, policy: aipG10TestPolicy, env: aipG10Env,
		callers: aipG10TestCallers, pods: "ops-records-pg-1", askAfter: 2, decideAfter: 4, attach: true, incident: aipG10Joined,
		judgement: judgement("01JUDGEMENT0000000000000000", 120*time.Second), urgent: judgement("01URGENT0000000000000000000", 30*time.Second),
		decided: map[string]bool{}}
}

func (o *opsWorld) joined() string {
	if o.incident == "" {
		return o.carrier
	}
	return o.incident
}

func (o *opsWorld) attached(s opsSignal) bool {
	return o.attachAny || (o.decided[s.cluster] && o.attach && o.selects >= o.attachLate)
}

// listed is the ids of the signals that joined the incident.
func (o *opsWorld) listed() []string {
	var ids []string
	for _, s := range o.signals {
		if o.attached(s) {
			ids = append(ids, s.id)
		}
	}
	return ids
}

func (o *opsWorld) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch line := strings.Join(args, " "); line {
	case "-n flux-system get helmreleases.helm.toolkit.fluxcd.io bp-ops-records -o json":
		if o.hrReady == "" {
			return []byte(`{"status":{"conditions":[]}}`), nil
		}
		return fmt.Appendf(nil, `{"status":{"conditions":[{"type":"Released","status":"True"},{"type":"Ready","status":%q,"message":"m"}]}}`, o.hrReady), nil
	case "-n ops-records get deployment ops-records -o json":
		return fmt.Appendf(nil, `{"spec":{%s},"status":{"availableReplicas":%d}}`, o.replicas, o.available), nil
	case "-n ops-records get configmap ops-records-policy -o json":
		return json.Marshal(map[string]any{"data": map[string]string{"policy.json": o.policy}})
	case "-n catalyst-system get deployment catalyst-api -o json":
		return json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "sidecar"},
			map[string]any{"name": "api", "env": []any{map[string]string{"name": "OTHER", "value": "x"}, map[string]string{"name": o.env, "value": o.callers}}},
		}}}}})
	case "-n ops-records get pods -l cnpg.io/cluster=ops-records-pg,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		if o.podsErr {
			return []byte(o.pods), errors.New("the API server timed out")
		}
		return []byte(o.pods), nil
	case "-n ops-records exec -i ops-records-pg-1 -c postgres -- psql -X -q -tA -v ON_ERROR_STOP=1 -d ops_records":
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		return o.psql(string(raw))
	}
	return nil, fmt.Errorf("unexpected kubectl %v", args)
}

func (o *opsWorld) psql(script string) ([]byte, error) {
	o.scripts = append(o.scripts, script)
	switch {
	case strings.HasPrefix(script, "BEGIN;\n") && strings.HasSuffix(script, "COMMIT;\n"):
		// The seed is of the policy's operations Organization, whichever it is.
		var p struct {
			Org string `json:"operationsOrganization"`
		}
		inc, sigs := aipG10SeedIncident.FindStringSubmatch(script), aipG10SeedSignal.FindAllStringSubmatch(script, -1)
		if o.seedFails || json.Unmarshal([]byte(o.policy), &p) != nil || inc == nil || len(sigs) != strings.Count(script, "INSERT INTO ops.signals") || inc[2] != p.Org {
			return nil, errors.New("psql: ERROR: the seed")
		}
		o.signals = nil
		for _, sig := range sigs {
			if sig[2] != inc[2] || sig[3] != sig[4] {
				return nil, errors.New("psql: ERROR: the seed")
			}
			floor, _ := strconv.Atoi(sig[5])
			o.signals = append(o.signals, opsSignal{id: sig[1], cluster: sig[4], floor: floor})
		}
		o.carrier, o.org, o.seed = inc[1], inc[2], script
		if o.seedLost {
			return nil, errors.New("error: the stream was closed")
		}
		return nil, nil
	case strings.HasPrefix(script, "SELECT id FROM ops.incidents WHERE id = '"):
		if o.carrier != "" && script == "SELECT id FROM ops.incidents WHERE id = '"+o.carrier+"'" {
			return []byte(o.carrier + "\n"), nil
		}
		return []byte("\n"), nil
	}
	for _, s := range o.signals {
		switch script {
		case "SELECT coalesce(incident_id, '') FROM ops.signals WHERE id = '" + s.id + "'":
			o.selects++
			if o.selects <= o.selectFails {
				return nil, errors.New("psql: could not connect to the server")
			}
			if o.attached(s) {
				return []byte(o.joined() + "\n"), nil
			}
			return []byte("\n"), nil
		case "UPDATE ops.signals SET state = 'cleared' WHERE id = '" + s.id + "' AND incident_id IS NULL RETURNING id":
			if o.attached(s) {
				return nil, nil
			}
			o.cleared = true
			return []byte(s.id + "\n"), nil
		}
	}
	return nil, fmt.Errorf("psql: unexpected script %q", script)
}

func (o *opsWorld) api(rw http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.org == "" || r.Header.Get("x-openova-organization") != o.org || r.Header.Get("x-openova-user") == "" || r.Header.Get("x-openova-tier") != "operator" {
		o.bad = append(o.bad, r.Method+" "+r.URL.String())
		http.Error(rw, "forbidden", http.StatusForbidden)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	detail := func(id, state string, signals ...string) map[string]any {
		s := []any{}
		for _, sig := range signals {
			s = append(s, map[string]string{"id": sig})
		}
		return map[string]any{"id": id, "organization": o.org, "state": state, "events": []any{}, "signals": s}
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/api/v1/ops/judgements":
		if q := r.URL.Query(); q.Get("judge") != aipG10Judge || q.Get("limit") != "1000" || q.Get("outcome") != "" {
			o.bad = append(o.bad, r.URL.String())
			http.Error(rw, "query", http.StatusBadRequest)
			return
		}
		if !o.woken.IsZero() && o.readFails > 0 {
			o.readFails--
			http.Error(rw, "the store is down", http.StatusInternalServerError)
			return
		}
		var items []aipG10Judgement
		if !o.woken.IsZero() {
			o.polls++
			// One question per batch, urgent or not by the batch's most severe
			// floor; the urgent one may be decided late.
			for _, s := range o.signals {
				if o.polls < o.askAfter {
					break
				}
				j, late := o.judgement, time.Duration(0)
				if s.floor <= 2 {
					j, late = o.urgent, o.urgentLate
				}
				j.SubjectID = "cluster/" + s.cluster
				if o.decideAfter < 0 || o.polls < o.decideAfter || time.Since(o.woken) < late {
					j.Outcome, j.AnsweredAt = aipG10Undecided, nil
				} else {
					o.decided[s.cluster] = j.Outcome != "" && j.Outcome != aipG10Undecided
				}
				items = append(items, j)
			}
		}
		reply(map[string]any{"items": append(items, o.others...)})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v1/ops/incidents/") && strings.HasSuffix(path, "/actions"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/ops/incidents/"), "/actions")
		var body struct {
			Action          string `json:"action"`
			Severity        *int   `json:"severity"`
			OtherIncidentID string `json:"otherIncidentId"`
			SignalID        string `json:"signalId"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			o.bad = append(o.bad, err.Error())
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		switch {
		case id != o.carrier && (id != o.joined() || len(o.listed()) == 0):
			o.bad = append(o.bad, body.Action+" of an unknown incident "+id)
			http.Error(rw, "not found", http.StatusNotFound)
		case body.Action == "acknowledge" && id == o.carrier:
			if o.ackStatus != 0 {
				http.Error(rw, "the store is down", o.ackStatus)
				return
			}
			o.woken = time.Now()
			if o.ackOther {
				id = "INC-OTHER"
			}
			// The program keeps no acknowledged state: the incident stays open.
			reply(detail(id, "open"))
		case body.Action == "resolve":
			o.resolved = append(o.resolved, id)
			switch {
			case o.resolveFail:
				http.Error(rw, "the store is down", http.StatusInternalServerError)
			case o.resolveOpen:
				reply(detail(id, "open"))
			default:
				reply(detail(id, "resolved"))
			}
		default:
			o.bad = append(o.bad, body.Action+" "+id)
			http.Error(rw, "action", http.StatusBadRequest)
		}
	case r.Method == http.MethodGet && path == "/api/v1/ops/incidents/"+o.joined() && len(o.listed()) > 0:
		id := o.joined()
		if o.detailID != "" {
			id = o.detailID
		}
		if o.unlisted {
			reply(detail(id, "open"))
			return
		}
		reply(detail(id, "open", o.listed()...))
	default:
		o.bad = append(o.bad, r.Method+" "+path)
		http.Error(rw, "not found", http.StatusNotFound)
	}
}

func (o *opsWorld) run(t *testing.T) CheckResult {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(o.api))
	t.Cleanup(srv.Close)
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if o.forwardFails {
			return "", nil, errors.New("port-forward: the service has no endpoints")
		}
		if ns != "ops-records" || svc != "ops-records" || port != 8081 {
			return "", nil, fmt.Errorf("a forward refused: %s/%s:%d", ns, svc, port)
		}
		return strings.TrimPrefix(srv.URL, "http://"), func() { o.stops++ }, nil
	}
	c := aipG10Check{kubectl: o.kubectl, forward: forward, http: srv.Client(), second: time.Millisecond, grace: 100 * time.Millisecond,
		every: 2 * time.Millisecond, now: func() time.Time { return aipG10Base.Add(10 * time.Second) }}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(aipG10ID, StateRequired, "cloud")}}, []Check{c}, cc, true)
	o.steps = r.run.Steps
	return r.run.Checks[0]
}

// waits is the bound of each subject step 7 recorded; nil when the check did
// not reach it.
func (o *opsWorld) waits() map[string]string {
	for _, s := range o.steps {
		if s.ID == aipG10ID+".7" {
			w, _ := s.Evidence["waits"].(map[string]string)
			return w
		}
	}
	return nil
}

func TestAIPG10Check(t *testing.T) {
	at := func(d time.Duration) *time.Time { v := aipG10Base.Add(d); return &v }
	policy := func(from, to string) func(o *opsWorld) {
		return func(o *opsWorld) { o.policy = strings.Replace(o.policy, from, to, 1) }
	}
	const ours = `"system:serviceaccount:ops-records:ops-records", "organizations": ["operations"], "maxTier": "developer", "agents": ["correlator"]`
	mine := func(to string) func(o *opsWorld) {
		return func(o *opsWorld) {
			o.callers = strings.Replace(o.callers, ours, `"system:serviceaccount:ops-records:ops-records", `+to, 1)
		}
	}
	verdict := func(outcome string, answered *time.Time) func(o *opsWorld) {
		return func(o *opsWorld) { o.judgement.Outcome, o.judgement.AnsweredAt = outcome, answered }
	}
	other := func(outcome string, deadline time.Time) func(o *opsWorld) {
		return func(o *opsWorld) {
			o.others = []aipG10Judgement{{ID: "01OTHER", Judge: aipG10Judge, SubjectKind: aipG10Subject, SubjectID: "cluster/elsewhere",
				Outcome: outcome, AskedAt: deadline.Add(-120 * time.Second), DeadlineAt: deadline}}
		}
	}
	now := aipG10Base.Add(10 * time.Second)
	for _, c := range []struct {
		name     string
		mut      func(o *opsWorld)
		want     string // "" is PASS
		stops    int    // the forward was stopped this many times
		resolved int    // POST resolve calls
		cleared  bool   // the pending signal was cleared
	}{
		{"the decided batch joins an incident within its bounds", func(*opsWorld) {}, "", 1, 2, false},
		{"the agent answered in time and it applied", verdict("applied", at(30*time.Second)), "", 1, 2, false},
		{"the agent answered at the deadline exactly", verdict("rejected_invalid", at(120*time.Second)), "", 1, 2, false},
		{"the agent answered late and it was revised", verdict("late_applied", at(121*time.Second)), "", 1, 2, false},
		{"the agent answered late and it was refused", verdict("late_rejected", at(200*time.Second)), "", 1, 2, false},
		{"the agent did not answer by the deadline", verdict("timeout", nil), "", 1, 2, false},
		{"the urgent question answered in time and it applied", func(o *opsWorld) { o.urgent.Outcome, o.urgent.AnsweredAt = "applied", at(20*time.Second) }, "", 1, 2, false},
		{"the urgent question is decided late within its bound", func(o *opsWorld) { o.urgentLate = 60 * time.Millisecond }, "", 1, 2, false},
		{"no urgent deadline: the urgent question takes the deadline", func(o *opsWorld) {
			policy(`"urgentDeadlineSeconds":30`, `"urgentDeadlineSeconds":0`)(o)
			o.urgent.DeadlineAt = aipG10Base.Add(120 * time.Second)
		}, "", 1, 2, false},
		{"the signal joins the carrier", func(o *opsWorld) { o.incident = "" }, "", 1, 1, false},
		{"the signal joins after a while", func(o *opsWorld) { o.attachLate = 3 }, "", 1, 2, false},
		{"another question is undecided within its deadline and grace", other(aipG10Undecided, now.Add(-50*time.Millisecond)), "", 1, 2, false},
		{"another question decided long ago", other("timeout", aipG10Base.Add(-time.Hour)), "", 1, 2, false},
		{"one replica of one, no replicas field", func(o *opsWorld) { o.replicas = `"strategy":{}` }, "", 1, 2, false},
		{"a token as long as the deadline", policy(`"tokenTTLSeconds":300`, `"tokenTTLSeconds":120`), "", 1, 2, false},
		{"another operations Organization", func(o *opsWorld) {
			policy(`"operationsOrganization":"operations"`, `"operationsOrganization":"platform-ops"`)(o)
			mine(`"organizations": ["platform-ops"], "maxTier": "developer", "agents": ["correlator"]`)(o)
		}, "", 1, 2, false},
		{"the judgements read fails and then answers", func(o *opsWorld) { o.readFails = 2 }, "", 1, 2, false},
		{"the signal read fails and then answers", func(o *opsWorld) { o.selectFails = 2 }, "", 1, 2, false},

		{"the release is not Ready", func(o *opsWorld) { o.hrReady = "False" }, `is not Ready (Ready="False")`, 0, 0, false},
		{"the release has no Ready condition", func(o *opsWorld) { o.hrReady = "" }, `Ready=""`, 0, 0, false},
		{"no replica is available", func(o *opsWorld) { o.available = 0 }, "has 0 of 1 replicas available", 0, 0, false},
		{"scaled to zero", func(o *opsWorld) { o.replicas, o.available = `"replicas":0`, 0 }, "has 0 of 0 replicas available", 0, 0, false},
		{"one of two replicas", func(o *opsWorld) { o.replicas = `"replicas":2` }, "has 1 of 2 replicas available", 0, 0, false},

		{"the policy is not JSON", func(o *opsWorld) { o.policy = "{" }, "is not a policy", 0, 0, false},
		{"no correlator judge", policy(`"correlator":{"agent"`, `"other":{"agent"`), "has no correlator judge", 0, 0, false},
		{"no operations Organization", policy(`"operationsOrganization":"operations"`, `"operationsOrganization":""`), "names no operations Organization", 0, 0, false},
		{"a judge without an agent", policy(`"agent":"correlator"`, `"agent":""`), "names no agent", 0, 0, false},
		{"a question without a deadline", policy(`"deadlineSeconds":120`, `"deadlineSeconds":0`), "deadlineSeconds 0; want 10..1800", 0, 0, false},
		{"a deadline shorter than ten seconds", policy(`"deadlineSeconds":120`, `"deadlineSeconds":9`), "deadlineSeconds 9; want 10..1800", 0, 0, false},
		{"a deadline longer than half an hour", policy(`"deadlineSeconds":120`, `"deadlineSeconds":1801`), "deadlineSeconds 1801; want 10..1800", 0, 0, false},
		{"an urgent deadline beyond the deadline", policy(`"urgentDeadlineSeconds":30`, `"urgentDeadlineSeconds":121`), "urgentDeadlineSeconds 121; want 0 or 10..120", 0, 0, false},
		{"an urgent deadline shorter than ten seconds", policy(`"urgentDeadlineSeconds":30`, `"urgentDeadlineSeconds":9`), "urgentDeadlineSeconds 9; want 0 or 10..120", 0, 0, false},
		{"a negative urgent deadline", policy(`"urgentDeadlineSeconds":30`, `"urgentDeadlineSeconds":-1`), "urgentDeadlineSeconds -1", 0, 0, false},
		{"a lane without turns", policy(`"deciding":1`, `"deciding":0`), `lane "deciding", which has 0 turns`, 0, 0, false},
		{"a lane the policy lacks", policy(`"lane":"deciding"`, `"lane":"background"`), `lane "background", which has 0 turns`, 0, 0, false},
		{"a tier catalyst-api does not know", policy(`"tokenTier":"developer"`, `"tokenTier":"root"`), `token tier "root"; want viewer or developer`, 0, 0, false},
		{"a judge with the console's tier", policy(`"tokenTier":"developer"`, `"tokenTier":"operator"`), `token tier "operator"; want viewer or developer`, 0, 0, false},
		{"a token shorter than the deadline", policy(`"tokenTTLSeconds":300`, `"tokenTTLSeconds":119`), "shorter than its deadline", 0, 0, false},
		{"no batch wait", policy(`"batchSeconds":60`, `"batchSeconds":0`), "waits 0 s for a batch", 0, 0, false},
		{"no urgent batch wait", policy(`"urgentBatchSeconds":10`, `"urgentBatchSeconds":0`), "and 0 s for an urgent one", 0, 0, false},
		{"an urgent batch wait beyond the batch wait", policy(`"urgentBatchSeconds":10`, `"urgentBatchSeconds":61`), "and 61 s for an urgent one", 0, 0, false},
		{"no turn budget", policy(`"turns":200`, `"turns":0`), "0 turns per 3600 s", 0, 0, false},
		{"a turn budget without a window", policy(`"windowSeconds":3600`, `"windowSeconds":0`), "200 turns per 0 s", 0, 0, false},

		{"the callers are not set", func(o *opsWorld) { o.env = "OTHER_CALLERS" }, "sets no CATALYST_AGENT_TOKEN_CALLERS", 0, 0, false},
		{"the callers are not JSON", func(o *opsWorld) { o.callers = "[" }, "is not a list of callers", 0, 0, false},
		{"no entry for ops-records", func(o *opsWorld) {
			o.callers = strings.Replace(o.callers, "ops-records:ops-records", "ops-records:other", 1)
		}, "has 0 entries", 0, 0, false},
		{"two entries for ops-records", func(o *opsWorld) { o.callers = strings.Replace(o.callers, "]}]", "]}, {\"caller\": "+ours+"}]", 1) }, "has 2 entries", 0, 0, false},
		{"the wildcard Organization", mine(`"organizations": ["*"], "maxTier": "developer", "agents": ["correlator"]`), `["*"]; want only the operations Organization "operations", never a wildcard`, 0, 0, false},
		{"the placeholder Organization", mine(`"organizations": ["{organization}"], "maxTier": "developer", "agents": ["correlator"]`), `["{organization}"]`, 0, 0, false},
		{"another Organization", mine(`"organizations": ["acme"], "maxTier": "developer", "agents": ["correlator"]`), `["acme"]`, 0, 0, false},
		{"one Organization more", mine(`"organizations": ["operations", "acme"], "maxTier": "developer", "agents": ["correlator"]`), `["operations" "acme"]`, 0, 0, false},
		{"no Organization", mine(`"organizations": [], "maxTier": "developer", "agents": ["correlator"]`), `Organizations []`, 0, 0, false},
		{"an agent no judge asks", mine(`"organizations": ["operations"], "maxTier": "developer", "agents": ["correlator", "agenity"]`), `names agents ["correlator" "agenity"]`, 0, 0, false},
		{"another agent", mine(`"organizations": ["operations"], "maxTier": "developer", "agents": ["agenity"]`), `names agents ["agenity"]`, 0, 0, false},
		{"every agent", mine(`"organizations": ["operations"], "maxTier": "developer", "agents": ["*"]`), `names agents ["*"]`, 0, 0, false},
		{"a tier wider than the judges ask", mine(`"organizations": ["operations"], "maxTier": "operator", "agents": ["correlator"]`), `allows tier "operator"; want "developer"`, 0, 0, false},
		{"a tier narrower than the judges ask", mine(`"organizations": ["operations"], "maxTier": "viewer", "agents": ["correlator"]`), `allows tier "viewer"; want "developer"`, 0, 0, false},

		{"the forward fails", func(o *opsWorld) { o.forwardFails = true }, "the service has no endpoints", 0, 0, false},
		{"no running primary", func(o *opsWorld) { o.pods = "" }, "the running primary of cluster ops-records/ops-records-pg: pods []", 1, 0, false},
		{"two running primaries", func(o *opsWorld) { o.pods = "ops-records-pg-1 ops-records-pg-2" }, "pods [ops-records-pg-1 ops-records-pg-2]", 1, 0, false},
		{"listing the primary fails", func(o *opsWorld) { o.podsErr = true }, "pods [ops-records-pg-1] (the API server timed out)", 1, 0, false},
		{"the seed fails", func(o *opsWorld) { o.seedFails = true }, "writing the carrier and the signals: psql: ERROR: the seed", 1, 0, false},
		{"the seed commits but its exec answers an error", func(o *opsWorld) { o.seedLost = true }, "writing the carrier and the signals: error: the stream was closed", 1, 1, true},
		{"the acknowledge fails", func(o *opsWorld) { o.ackStatus = http.StatusInternalServerError }, "answered 500", 1, 1, true},
		{"the acknowledge answers another incident", func(o *opsWorld) { o.ackOther = true }, `answered incident "INC-OTHER"`, 1, 1, true},

		{"the decider never asks", func(o *opsWorld) { o.askAfter = 1 << 30 }, "asked the correlator nothing about cluster/acceptance-aip-g10-", 1, 1, true},
		{"the question stays undecided", func(o *opsWorld) { o.decideAfter = -1 }, "01URGENT0000000000000000000 asked at 2026-12-10T09:00:00Z is undecided; its deadline is 2026-12-10T09:00:30Z", 1, 1, true},
		{"the urgent question is decided past its bound", func(o *opsWorld) { o.urgentLate = 250 * time.Millisecond },
			"01URGENT0000000000000000000 asked at 2026-12-10T09:00:00Z is undecided", 1, 2, true},
		{"an urgent question open longer than the urgent deadline", func(o *opsWorld) { o.urgent.DeadlineAt = aipG10Base.Add(31 * time.Second) },
			"judgement 01URGENT0000000000000000000 is open for 31s; the policy bounds it at 30s", 1, 2, false},
		{"the outcome is empty", verdict("", nil), "01JUDGEMENT0000000000000000 asked at 2026-12-10T09:00:00Z is undecided; its deadline is 2026-12-10T09:02:00Z", 1, 2, true},
		{"the judgements stay unreadable", func(o *opsWorld) { o.readFails = 1 << 30 }, "last observed: reading the judgements: GET /api/v1/ops/judgements", 1, 1, true},
		{"the signal stays unreadable", func(o *opsWorld) { o.selectFails = 1 << 30 }, "last observed: reading signal", 1, 1, false},
		{"the question stays undecided but the signal joined", func(o *opsWorld) { o.decideAfter, o.attachAny = -1, true }, "is undecided", 1, 2, false},
		{"another question is undecided past its deadline", other(aipG10Undecided, aipG10Base.Add(-time.Hour)), "judgement 01OTHER of signal_batch cluster/elsewhere is undecided", 1, 1, true},
		{"another question is undecided just past the grace", other(aipG10Undecided, now.Add(-150*time.Millisecond)), "a judge is unbounded", 1, 1, true},
		{"another question has no outcome past its deadline", other("", aipG10Base.Add(-time.Hour)), "a judge is unbounded", 1, 1, true},
		{"a question about another subject kind", func(o *opsWorld) { o.judgement.SubjectKind = "incident" }, `subject kind "incident"`, 1, 2, false},
		{"a question of another judge", func(o *opsWorld) { o.judgement.Judge = "triage" }, `is of judge "triage"`, 1, 2, false},
		{"a question open longer than the deadline", func(o *opsWorld) { o.judgement.DeadlineAt = aipG10Base.Add(121 * time.Second) }, "is open for 2m1s; the policy bounds it at 2m0s", 1, 2, false},
		{"a deadline before the question", func(o *opsWorld) { o.judgement.DeadlineAt, o.decideAfter = aipG10Base.Add(-time.Second), 2 }, "is open for -1s", 1, 2, false},
		{"an undecided question past its deadline", func(o *opsWorld) { o.judgement.DeadlineAt = aipG10Base.Add(-time.Second) }, "is undecided at 2026-12-10T09:00:10Z, past its deadline", 1, 1, true},
		{"applied from an answer after the deadline", verdict("applied", at(121*time.Second)), "has outcome applied but no answer by its deadline", 1, 2, false},
		{"applied without an answer", verdict("applied", nil), "has outcome applied but no answer by its deadline", 1, 2, false},
		{"refused from an answer after the deadline", verdict("rejected_invalid", at(121*time.Second)), "has outcome rejected_invalid but no answer by", 1, 2, false},
		{"late from an answer in time", verdict("late_applied", at(120*time.Second)), "has outcome late_applied but no answer after its deadline", 1, 2, false},
		{"late without an answer", verdict("late_rejected", nil), "has outcome late_rejected but no answer after", 1, 2, false},
		{"a timeout with an answer in time", verdict("timeout", at(time.Second)), "has outcome timeout but was answered in time", 1, 2, false},
		{"unavailable with an answer in time", verdict("unavailable", at(time.Second)), "has outcome unavailable but was answered in time", 1, 2, false},
		{"an outcome the service does not write", verdict("watch", nil), `has outcome "watch"`, 1, 2, false},

		{"the decision leaves the signal pending", func(o *opsWorld) { o.attach = false }, "the decided batch of cluster acceptance-aip-g10-", 1, 1, true},
		{"the signal joins later than the grace", func(o *opsWorld) { o.attachLate = 1 << 30 }, "is still pending", 1, 1, true},
		{"the incident does not list the signal", func(o *opsWorld) { o.unlisted = true }, "lists signals []; want signal", 1, 2, false},
		{"the incident answers another id", func(o *opsWorld) { o.detailID = "INC-ELSEWHERE" }, `answered as "INC-ELSEWHERE"`, 1, 2, false},
		{"the resolve fails", func(o *opsWorld) { o.resolveFail = true }, "answered 500", 1, 2, false},
		{"the resolve leaves the incident open", func(o *opsWorld) { o.resolveOpen = true }, `left it "open"`, 1, 2, false},
		{"the resolve of the carrier alone fails", func(o *opsWorld) { o.incident, o.resolveFail = "", true }, "answered 500", 1, 1, false},
	} {
		o := newOpsWorld()
		c.mut(o)
		got := o.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if o.stops != c.stops || len(o.resolved) != c.resolved || o.cleared != c.cleared {
			t.Errorf("%s: the forward was stopped %d times, incidents resolved %v, cleared %v; want %d, %d, %v",
				c.name, o.stops, o.resolved, o.cleared, c.stops, c.resolved, c.cleared)
		}
		if len(o.bad) != 0 {
			t.Errorf("%s: the API refused %v", c.name, o.bad)
		}
		if c.resolved > 0 && o.resolved[0] != o.carrier {
			t.Errorf("%s: resolved %v first; want the carrier %s", c.name, o.resolved, o.carrier)
		}
		// The bound of step 7 is the batch wait plus the deadline, in the
		// world's seconds of 1 ms, plus the grace: (60+120) ms + 100 ms for
		// the batch, (10+30) ms + 100 ms for the urgent batch, whose deadline
		// is the deadline when the policy sets no urgent deadline.
		waits := o.waits()
		for subject, w := range waits {
			want := "280ms"
			if strings.HasSuffix(subject, "-urgent") {
				want = map[bool]string{false: "140ms", true: "230ms"}[strings.HasPrefix(c.name, "no urgent deadline")]
			}
			if w != want {
				t.Errorf("%s: step 7 waits %s for %s; want %s", c.name, w, subject, want)
			}
		}
		if c.want != "" {
			continue
		}
		if len(waits) != 2 {
			t.Errorf("%s: step 7 waited for %v; want the urgent batch and the batch", c.name, waits)
		}
		if len(o.signals) != 2 || o.signals[0].floor > 2 || !strings.HasSuffix(o.signals[0].cluster, "-urgent") || o.signals[1].floor <= 2 {
			t.Errorf("%s: the seed wrote %+v; want an urgent signal first, then a signal above the urgent floor", c.name, o.signals)
		}
	}
}

// TestAIPG10Callers holds the tier of the entry at the HIGHEST tier any judge
// asks for, whatever the order of the judges' names.
func TestAIPG10Callers(t *testing.T) {
	p := aipG10Policy{OperationsOrganization: "operations", Judges: map[string]aipG10JudgePolicy{
		"correlator": {Agent: "correlator", TokenTier: "developer"},
		"triage":     {Agent: "triage", TokenTier: "viewer"},
	}}
	callers := func(tier string) string {
		return `[{"caller": "` + aipG10Caller + `", "organizations": ["operations"], "maxTier": "` + tier + `", "agents": ["triage", "correlator"]}]`
	}
	if err := aipG10Callers(callers("developer"), p); err != nil {
		t.Errorf("the highest tier: %v", err)
	}
	for _, tier := range []string{"viewer", "operator", "admin"} {
		if err := aipG10Callers(callers(tier), p); err == nil || !strings.Contains(err.Error(), `want "developer"`) {
			t.Errorf("tier %s: %v; want the highest tier developer", tier, err)
		}
	}
}

// TestAIPG10SeedMatchesMigration holds the rows the check writes against the
// tables of the migration: every column exists, every required column is
// written, every column CHECK holds and the incident's state agrees with its
// resolved_at. A seed the database would refuse fails here, not on a
// Sovereign.
func TestAIPG10SeedMatchesMigration(t *testing.T) {
	o := newOpsWorld()
	if got := o.run(t); got.Status != Pass {
		t.Fatalf("the check: %s %s", got.Status, got.Reason)
	}
	if !strings.HasPrefix(o.seed, "BEGIN;") || !strings.HasSuffix(strings.TrimSpace(o.seed), "COMMIT;") {
		t.Errorf("the seed is not one transaction:\n%s", o.seed)
	}
	raw, err := os.ReadFile("../../../../../products/ops-records/internal/store/migrations/0001_ops_records.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	tables := aipG10Tables(t, string(raw))
	insert := regexp.MustCompile(`INSERT INTO (ops\.\w+) \(([^)]*)\) VALUES \((.*)\);`)
	value := regexp.MustCompile(`'(?:[^']|'')*'|[^,\s][^,]*`)
	count := map[string]int{}
	for _, m := range insert.FindAllStringSubmatch(o.seed, -1) {
		cols, ok := tables[m[1]]
		if !ok {
			t.Errorf("the seed writes %s; the migration has no such table", m[1])
			continue
		}
		count[m[1]]++
		names := strings.Split(m[2], ", ")
		values := value.FindAllString(m[3], -1)
		if len(names) != len(values) {
			t.Errorf("%s: %d columns, %d values in %s", m[1], len(names), len(values), m[0])
			continue
		}
		row := map[string]string{}
		for i, n := range names {
			row[n] = values[i]
		}
		for _, n := range names {
			col, ok := cols[n]
			if !ok {
				t.Errorf("%s has no column %s", m[1], n)
				continue
			}
			if msg := aipG10Holds(col, n, row); msg != "" {
				t.Errorf("%s.%s = %s: %s", m[1], n, row[n], msg)
			}
		}
		for n, col := range cols {
			if _, ok := row[n]; !ok && col.required {
				t.Errorf("%s: the seed leaves the required column %s unwritten", m[1], n)
			}
		}
		if m[1] == "ops.incidents" && (row["state"] == "'resolved'") != (row["resolved_at"] != "" && row["resolved_at"] != "NULL") {
			t.Errorf("ops.incidents: state %s with resolved_at %q", row["state"], row["resolved_at"])
		}
	}
	if count["ops.incidents"] != 1 || count["ops.signals"] != 2 {
		t.Errorf("the seed writes %v; want one incident and two signals", count)
	}

	// The cleanup clears the signals no incident took; it runs when the
	// decider never asks, and its UPDATE must hold against the same tables.
	o = newOpsWorld()
	o.askAfter = 1 << 30
	if got := o.run(t); got.Status != Fail {
		t.Fatalf("the check with a silent decider: %s %s", got.Status, got.Reason)
	}
	update := regexp.MustCompile(`^UPDATE (ops\.\w+) SET (\w+) = ('[^']*') WHERE (\w+) = '[^']*' AND (\w+) IS NULL RETURNING (\w+)$`)
	updates := 0
	for _, s := range o.scripts {
		if !strings.HasPrefix(s, "UPDATE") {
			continue
		}
		updates++
		m := update.FindStringSubmatch(s)
		if m == nil {
			t.Errorf("the cleanup runs an UPDATE this test cannot read: %s", s)
			continue
		}
		cols, ok := tables[m[1]]
		if !ok {
			t.Errorf("the cleanup writes %s; the migration has no such table", m[1])
			continue
		}
		for _, n := range m[4:] {
			if _, ok := cols[n]; !ok {
				t.Errorf("the cleanup names %s.%s; the migration has no such column", m[1], n)
			}
		}
		if col, ok := cols[m[2]]; !ok {
			t.Errorf("the cleanup sets %s.%s; the migration has no such column", m[1], m[2])
		} else if msg := aipG10Holds(col, m[2], map[string]string{m[2]: m[3]}); msg != "" {
			t.Errorf("%s.%s = %s: %s", m[1], m[2], m[3], msg)
		}
	}
	if updates != 2 {
		t.Errorf("the cleanup ran %d UPDATEs; want one for each of the two pending signals", updates)
	}
}

// aipG10Column is one column of a migration table: its type, whether an
// insert must write it, and its CHECK expression.
type aipG10Column struct {
	kind     string
	required bool
	check    string
}

func aipG10Tables(t *testing.T, sql string) map[string]map[string]aipG10Column {
	t.Helper()
	table := regexp.MustCompile(`(?s)CREATE TABLE (ops\.\w+) \((.*?)\n\);`)
	column := regexp.MustCompile(`^    ([a-z_]+)\s+(text|integer|timestamptz|jsonb|bigserial)\s*(.*?),?$`)
	check := regexp.MustCompile(`CHECK \((.*)\)$`)
	tables := map[string]map[string]aipG10Column{}
	for _, m := range table.FindAllStringSubmatch(sql, -1) {
		cols := map[string]aipG10Column{}
		for _, line := range strings.Split(m[2], "\n") {
			c := column.FindStringSubmatch(line)
			if c == nil {
				continue
			}
			rest := c[3]
			col := aipG10Column{kind: c[2], required: (strings.Contains(rest, "NOT NULL") || strings.Contains(rest, "PRIMARY KEY")) && !strings.Contains(rest, "DEFAULT")}
			if k := check.FindStringSubmatch(rest); k != nil {
				col.check = k[1]
			}
			cols[c[1]] = col
		}
		if len(cols) == 0 {
			t.Fatalf("%s: no column parsed", m[1])
		}
		tables[m[1]] = cols
	}
	if len(tables) < 2 {
		t.Fatalf("the migration parsed into %d tables", len(tables))
	}
	return tables
}

// aipG10Holds judges one written value against its column: the type and the
// column CHECK. A CHECK it cannot judge is a failure, so a new CHECK in the
// migration makes this test say so.
func aipG10Holds(col aipG10Column, name string, row map[string]string) string {
	v := row[name]
	text := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'"), "''", "'")
	switch col.kind {
	case "timestamptz":
		if v != "now()" {
			return "want now()"
		}
	case "integer", "bigserial":
		if !regexp.MustCompile(`^[0-9]+$`).MatchString(v) {
			return "want an integer"
		}
		text = v
	default:
		if !strings.HasPrefix(v, "'") {
			return "want a quoted literal"
		}
	}
	k := col.check
	switch {
	case k == "":
		return ""
	case strings.HasPrefix(k, name+" ~ '"):
		re := strings.TrimSuffix(strings.TrimPrefix(k, name+" ~ '"), "'")
		if !regexp.MustCompile(re).MatchString(text) {
			return "breaks CHECK " + k
		}
	case strings.HasPrefix(k, name+" IN ("):
		if !strings.Contains(k, "'"+text+"'") {
			return "breaks CHECK " + k
		}
	case strings.HasPrefix(k, name+" BETWEEN "):
		var lo, hi, n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(k, name+" BETWEEN "), "%d AND %d", &lo, &hi); err != nil {
			return "an unjudged CHECK " + k
		}
		if _, err := fmt.Sscanf(text, "%d", &n); err != nil || n < lo || n > hi {
			return "breaks CHECK " + k
		}
	case k == name+" <> ''":
		if text == "" {
			return "breaks CHECK " + k
		}
	case strings.HasPrefix(k, name+" >= "):
		if other := row[strings.TrimPrefix(k, name+" >= ")]; v != "now()" || other != "now()" {
			return "breaks CHECK " + k
		}
	default:
		return "an unjudged CHECK " + k
	}
	return ""
}

// TestAIPG10Gate holds the gate row: AIP-226 delivers AIP-G10 required, run by this check.
func TestAIPG10Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	start := slices.Index(lines, "- id: "+aipG10ID)
	if start < 0 {
		t.Fatalf("docs/ledger/gates.yaml has no gate %s", aipG10ID)
	}
	fields := map[string]string{}
	for _, l := range lines[start+1:] {
		if !strings.HasPrefix(l, "  ") {
			break
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ": "); ok {
			fields[k] = v
		}
	}
	for k, want := range map[string]string{"state": "required", "implementation": "tests/acceptance/sovereign/internal/suite/check_aip_g10.go", "delivered_by": "AIP-226"} {
		if fields[k] != want {
			t.Errorf("gate %s has %s %q; want %q", aipG10ID, k, fields[k], want)
		}
	}
}

// TestAIPG10Bounded walks every outcome with every answer time, every length
// of the question and every subject, against a table written apart from
// aipG10Bounded.
func TestAIPG10Bounded(t *testing.T) {
	const deadline = 120 * time.Second
	offset := func(d time.Duration) *time.Duration { return &d }
	// answers are the answer times, from the question's deadline.
	answers := map[string]*time.Duration{"none": nil, "early": offset(-time.Second), "at the deadline": offset(0), "late": offset(time.Nanosecond)}
	// accepts is the set of answer times each outcome holds; an unknown outcome holds none.
	accepts := map[string][]string{
		"applied":          {"early", "at the deadline"},
		"rejected_invalid": {"early", "at the deadline"},
		"late_applied":     {"late"},
		"late_rejected":    {"late"},
		"timeout":          {"none", "late"},
		"unavailable":      {"none", "late"},
		"undecided":        nil,
		"":                 nil,
		"watch":            nil,
	}
	opens := map[time.Duration]bool{deadline: true, time.Second: true, 30 * time.Second: true, 0: false, -time.Second: false, deadline + time.Nanosecond: false}
	subjects := map[[2]string]bool{{aipG10Judge, aipG10Subject}: true, {aipG10Judge, "incident"}: false, {"triage", aipG10Subject}: false}
	n := 0
	for outcome, holds := range accepts {
		for answer, d := range answers {
			for open, openOK := range opens {
				for subject, subjectOK := range subjects {
					j := aipG10Judgement{ID: "01J", Judge: subject[0], SubjectKind: subject[1], Outcome: outcome, AskedAt: aipG10Base, DeadlineAt: aipG10Base.Add(open)}
					if d != nil {
						v := j.DeadlineAt.Add(*d)
						j.AnsweredAt = &v
					}
					want := subjectOK && openOK && slices.Contains(holds, answer)
					if err := aipG10Bounded(j, deadline); (err == nil) != want {
						t.Errorf("outcome %q answered %s, open %s, %v: %v; want bounded %v", outcome, answer, open, subject, err, want)
					}
					n++
				}
			}
		}
	}
	if n != 648 {
		t.Errorf("walked %d combinations; want 648", n)
	}
}

// TestAIPG10NoneOverdue walks undecided and decided judgements around their
// deadline and the grace.
func TestAIPG10NoneOverdue(t *testing.T) {
	const grace = time.Minute
	for _, c := range []struct {
		outcome string
		past    time.Duration // now minus the deadline
		ok      bool
	}{
		{aipG10Undecided, -time.Hour, true}, {aipG10Undecided, 0, true}, {aipG10Undecided, grace, true},
		{aipG10Undecided, grace + time.Nanosecond, false}, {"", grace + time.Second, false},
		{"timeout", time.Hour, true}, {"applied", time.Hour, true},
	} {
		j := aipG10Judgement{ID: "01J", Outcome: c.outcome, AskedAt: aipG10Base.Add(-time.Minute), DeadlineAt: aipG10Base}
		decided := aipG10Judgement{ID: "01OK", Outcome: "timeout", DeadlineAt: aipG10Base.Add(-time.Hour)}
		if err := aipG10NoneOverdue([]aipG10Judgement{decided, j}, aipG10Base.Add(c.past), grace); (err == nil) != c.ok {
			t.Errorf("%q %s past the deadline: %v; want ok %v", c.outcome, c.past, err, c.ok)
		}
	}
}

// TestAIPG10Shipped judges the policy the chart ships and the callers slot 13
// ships: the check passes on what a fresh Sovereign installs.
func TestAIPG10Shipped(t *testing.T) {
	raw, err := os.ReadFile("../../../../../products/ops-records/chart/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(aipG10YAMLBlock(t, string(raw), "policy"))
	if err != nil {
		t.Fatal(err)
	}
	var p aipG10Policy
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if err := aipG10PolicyBounded(p); err != nil {
		t.Errorf("the chart's policy: %v", err)
	}
	if p.OperationsOrganization != "operations" {
		t.Errorf("the chart's policy names operations Organization %q; want operations", p.OperationsOrganization)
	}
	kit, err := os.ReadFile("../../../../../clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(kit), "\n")
	i := slices.Index(lines, "    agentTokens:")
	const prefix = "      callers: '"
	if i < 0 || i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], prefix) || !strings.HasSuffix(lines[i+1], "'") {
		t.Fatalf("slot 13 sets no agentTokens.callers as one quoted line")
	}
	value := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(lines[i+1], prefix), "'"), "''", "'")
	if err := aipG10Callers(value, p); err != nil {
		t.Errorf("the callers of slot 13: %v", err)
	}
}

// aipG10YAMLBlock reads the mapping under a top-level key of a values file:
// nested mappings and plain scalars only, which is all the policy holds.
func aipG10YAMLBlock(t *testing.T, raw, key string) map[string]any {
	t.Helper()
	lines := strings.Split(raw, "\n")
	start := slices.Index(lines, key+":")
	if start < 0 {
		t.Fatalf("no top-level %s", key)
	}
	type frame struct {
		indent int
		m      map[string]any
	}
	root := map[string]any{}
	stack := []frame{{0, root}}
	for _, line := range lines[start+1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			break
		}
		for len(stack) > 1 && indent <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		k, v, ok := strings.Cut(trimmed, ":")
		v = strings.TrimSpace(v)
		if !ok || strings.HasPrefix(trimmed, "- ") || strings.Contains(v, " #") || (v != "" && strings.ContainsRune(`"'[{|>&*!`, rune(v[0]))) {
			t.Fatalf("%s holds %q, which this reader does not read", key, line)
		}
		parent := stack[len(stack)-1].m
		if v == "" {
			child := map[string]any{}
			parent[k] = child
			stack = append(stack, frame{indent, child})
			continue
		}
		if n, err := strconv.Atoi(v); err == nil {
			parent[k] = n
		} else {
			parent[k] = v
		}
	}
	return root
}

func TestAIPG10CheckIsRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() != aipG10ID {
			continue
		}
		g, ok := c.(aipG10Check)
		if !ok || g.kubectl == nil || g.forward == nil || g.http == nil || g.now == nil || g.second != time.Second || g.grace != aipG10Grace || g.every <= 0 {
			t.Errorf("%s is registered as %#v; want an aipG10Check wired to the cluster and the real clock", aipG10ID, c)
		}
		return
	}
	t.Errorf("%s is not registered", aipG10ID)
}
