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
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g15TestProblem is the problem record id the fake service links to.
var g15TestProblem = "PRB-0" + strings.Repeat("1", 25)

var (
	g15Insert = regexp.MustCompile(`^INSERT INTO (ops\.\w+) \(([^)]*)\) VALUES \((.*)\);$`)
	g15Value  = regexp.MustCompile(`now\(\) - interval '[^']*'|'(?:[^']|'')*'|[^,\s][^,]*`)
	g15Update = regexp.MustCompile(`^UPDATE (ops\.\w+) SET (.+?) WHERE id IN \(([^)]*)\) AND state (<>|=) '([^']*)';$`)
	g15Roles  = []string{"prior", "older", "newer", "recurring"}
)

const (
	g15RecoveryRead = "SELECT id FROM ops.incidents WHERE id = "
	g15ProblemRead  = "SELECT state || '|' || organization FROM ops.problems WHERE id = "
	g15CleanupRead  = "SELECT id || '|' || coalesce(parent_id, '') || '|' || state || '|' || coalesce(problem_id, '') FROM ops.incidents WHERE id IN ("
)

// g15Judge is a judge of the policy, bounded as the chart bounds the correlator.
func g15Judge(name string) map[string]any {
	return map[string]any{"agent": name, "lane": "deciding", "deadlineSeconds": 120, "urgentDeadlineSeconds": 30, "tokenTier": "developer", "tokenTTLSeconds": 300}
}

// g15Policy is the test policy of AIP-G10 with the named judges added, then edited.
func g15Policy(t *testing.T, named []string, edit func(map[string]any)) string {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal([]byte(aipG10TestPolicy), &p); err != nil {
		t.Fatal(err)
	}
	for _, n := range named {
		p["judges"].(map[string]any)[n] = g15Judge(n)
	}
	if edit != nil {
		edit(p)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func g15Or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func g15Unquote(v string) string {
	return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'"), "''", "'")
}

func g15Lits(list string) []string {
	var out []string
	for _, v := range g15Value.FindAllString(list, -1) {
		out = append(out, g15Unquote(v))
	}
	return out
}

func g15At(s int) *time.Time {
	at := aipG10Base.Add(time.Duration(s) * time.Second)
	return &at
}

// g15J is a judgement asked, due and answered so many seconds after aipG10Base.
// A subject named by a role ("newer", "recurring") is answered as that
// incident's id.
func g15J(judge, kind, subject, outcome string, asked, deadline int, answered *time.Time) aipG10Judgement {
	return aipG10Judgement{ID: "JDG-" + subject + "-" + outcome, Judge: judge, SubjectKind: kind, SubjectID: subject, Outcome: outcome,
		AskedAt: aipG10Base.Add(time.Duration(asked) * time.Second), DeadlineAt: aipG10Base.Add(time.Duration(deadline) * time.Second), AnsweredAt: answered}
}

type g15Inc struct {
	title, setBy, state, parent, problem string
	severity                             int
	events                               []map[string]any
}

type g15Problem struct{ state, org string }

// g15World is the cluster, the database and the console API of ops-records as
// the check sees them. The rules group the two incidents sharing an entity and
// link the recurrence lazily, on a read after the acknowledgement.
type g15World struct {
	mu sync.Mutex

	hrReady, replicas, policy, pods string
	available                       int
	podsErr, forwardFails           bool

	seedFails, seedLost         bool
	ackStatus                   int
	ackOther                    bool
	readFails                   int
	priorReadFails, detailOther bool

	ungroupedReads                             int
	neverGroup                                 bool
	groupUnder                                 string // "", "newer", "both", "third"
	mergeKind, mergeActor, mergeInto           string
	noMerged, staleMerge, unmoved, keepSignals bool
	severity                                   int
	setBy                                      string

	unlinkedReads                     int
	neverLink                         bool
	problem, priorProblem             string // priorProblem "-": the resolved incident links to none
	linkKind, linkActor, recurrenceOf string
	noLinked, notCreated              bool
	problemState, problemOrg          string
	problemReadFails                  bool

	judgements     map[string][]aipG10Judgement
	undecidedReads int

	resolveFails, resolveOpen, cleanupReadFails, cleanupFails bool

	org, name                                               string
	ids, roles, sigs, sigInc, sigState, sigEntity, sigPrint map[string]string
	incs                                                    map[string]*g15Inc
	problems                                                map[string]*g15Problem
	acked, grouped, linked                                  bool
	child                                                   string
	reads, judgeReads                                       map[string]int
	nextEvent                                               int
	resolved                                                []string
	cleanupTried, cleanupApplied                            bool
	forwards, stops                                         int
	bad                                                     []string
	steps                                                   []*Step
}

func newG15World(policy string) *g15World {
	return &g15World{hrReady: "True", replicas: `"replicas":1`, available: 1, policy: policy, pods: "ops-records-pg-1",
		judgements: map[string][]aipG10Judgement{}, ids: map[string]string{}, roles: map[string]string{}, sigs: map[string]string{},
		sigInc: map[string]string{}, sigState: map[string]string{}, sigEntity: map[string]string{}, sigPrint: map[string]string{},
		incs: map[string]*g15Inc{}, problems: map[string]*g15Problem{}, reads: map[string]int{}, judgeReads: map[string]int{}}
}

func (w *g15World) all() []string {
	ids := []string{}
	for _, r := range g15Roles {
		ids = append(ids, w.ids[r])
	}
	return ids
}

func (w *g15World) fill(s string) string {
	return strings.NewReplacer("{prior}", w.ids["prior"], "{older}", w.ids["older"], "{newer}", w.ids["newer"], "{recurring}", w.ids["recurring"],
		"{problem}", g15TestProblem, "{name}", w.name, "{olderSig}", w.sigs["older"], "{newerSig}", w.sigs["newer"]).Replace(s)
}

func (w *g15World) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch strings.Join(args, " ") {
	case "-n flux-system get helmreleases.helm.toolkit.fluxcd.io bp-ops-records -o json":
		return fmt.Appendf(nil, `{"status":{"conditions":[{"type":"Released","status":"True"},{"type":"Ready","status":%q,"message":"m"}]}}`, w.hrReady), nil
	case "-n ops-records get deployment ops-records -o json":
		return fmt.Appendf(nil, `{"spec":{%s},"status":{"availableReplicas":%d}}`, w.replicas, w.available), nil
	case "-n ops-records get configmap ops-records-policy -o json":
		return json.Marshal(map[string]any{"data": map[string]string{"policy.json": w.policy}})
	case "-n ops-records get pods -l cnpg.io/cluster=ops-records-pg,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		if w.podsErr {
			return []byte(w.pods), errors.New("the API server timed out")
		}
		return []byte(w.pods), nil
	case "-n ops-records exec -i ops-records-pg-1 -c postgres -- psql -X -q -tA -v ON_ERROR_STOP=1 -d ops_records":
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		return w.psql(string(b))
	}
	w.bad = append(w.bad, "kubectl "+strings.Join(args, " "))
	return nil, fmt.Errorf("unexpected kubectl %v", args)
}

func (w *g15World) psql(script string) ([]byte, error) {
	s := strings.TrimSuffix(strings.TrimSpace(script), ";")
	switch {
	case strings.HasPrefix(s, "BEGIN;\nINSERT INTO ops.incidents"):
		if w.seedFails {
			return nil, errors.New("psql: ERROR: the seed")
		}
		if err := w.seed(s); err != nil {
			w.bad = append(w.bad, err.Error())
			return nil, err
		}
		if w.seedLost {
			return nil, errors.New("error: the stream was closed")
		}
		return nil, nil
	case strings.HasPrefix(s, g15RecoveryRead):
		if id := g15Unquote(strings.TrimPrefix(s, g15RecoveryRead)); w.roles[id] != "" {
			return []byte(id + "\n"), nil
		}
		return nil, nil
	case strings.HasPrefix(s, g15ProblemRead):
		if w.problemReadFails {
			return nil, errors.New("psql: ERROR: the read")
		}
		if p, ok := w.problems[g15Unquote(strings.TrimPrefix(s, g15ProblemRead))]; ok {
			return []byte(p.state + "|" + p.org + "\n"), nil
		}
		return nil, nil
	case strings.HasPrefix(s, g15CleanupRead) && strings.HasSuffix(s, ") ORDER BY id"):
		ids := g15Lits(strings.TrimSuffix(strings.TrimPrefix(s, g15CleanupRead), ") ORDER BY id"))
		if !aipG15Same(ids, w.all()) {
			w.bad = append(w.bad, "the cleanup reads "+strings.Join(ids, ","))
		}
		if w.cleanupReadFails {
			return nil, errors.New("psql: ERROR: the read")
		}
		slices.Sort(ids)
		var out strings.Builder
		for _, id := range ids {
			if in := w.incs[w.roles[id]]; in != nil {
				fmt.Fprintf(&out, "%s|%s|%s|%s\n", id, in.parent, in.state, in.problem)
			}
		}
		return []byte(out.String()), nil
	case strings.HasPrefix(s, "BEGIN;\nUPDATE "):
		w.cleanupTried = true
		if w.cleanupFails {
			return nil, errors.New("psql: ERROR: the cleanup")
		}
		w.cleanup(s)
		return nil, nil
	}
	w.bad = append(w.bad, "psql "+s)
	return nil, errors.New("psql: ERROR: an unexpected statement")
}

// seed writes the transaction of step 4, reading each role from its title.
func (w *g15World) seed(s string) error {
	var p aipG10Policy
	if err := json.Unmarshal([]byte(w.policy), &p); err != nil {
		return err
	}
	w.org = p.OperationsOrganization
	lines := strings.Split(s, "\n")
	if lines[len(lines)-1] != "COMMIT" {
		return fmt.Errorf("the seed ends %q", lines[len(lines)-1])
	}
	var incs, sigs []map[string]string
	for _, l := range lines[1 : len(lines)-1] {
		m := g15Insert.FindStringSubmatch(l)
		if m == nil {
			return fmt.Errorf("a seed line %q", l)
		}
		cols, vals := strings.Split(m[2], ", "), g15Value.FindAllString(m[3], -1)
		if len(cols) != len(vals) {
			return fmt.Errorf("a seed line of %d columns and %d values: %q", len(cols), len(vals), l)
		}
		r := map[string]string{}
		for i, c := range cols {
			r[c] = vals[i]
		}
		if r["organization"] != aipG15Lit(w.org) {
			return fmt.Errorf("a seed line in organization %s", r["organization"])
		}
		switch m[1] {
		case "ops.incidents":
			incs = append(incs, r)
		case "ops.signals":
			sigs = append(sigs, r)
		default:
			return fmt.Errorf("a seed line into %s", m[1])
		}
	}
	if len(incs) != 4 || len(sigs) != 4 {
		return fmt.Errorf("the seed writes %d incidents and %d signals", len(incs), len(sigs))
	}
	for _, r := range incs {
		title := g15Unquote(r["title"])
		role := ""
		switch {
		case strings.Contains(title, "resolved incident of "):
			role = "prior"
		case strings.Contains(title, "older incident of "):
			role = "older"
		case strings.Contains(title, "newer incident of "):
			role = "newer"
		case strings.Contains(title, "recurrence of "):
			role = "recurring"
		}
		_, name, _ := strings.Cut(title, " of ")
		if role == "" || w.ids[role] != "" || (w.name != "" && w.name != name) {
			return fmt.Errorf("a seeded incident titled %q", title)
		}
		w.name = name
		severity, err := strconv.Atoi(r["severity"])
		if err != nil {
			return err
		}
		id := g15Unquote(r["id"])
		w.ids[role], w.roles[id] = id, role
		w.incs[role] = &g15Inc{title: title, severity: severity, setBy: g15Unquote(r["severity_set_by"]), state: g15Unquote(r["state"]),
			events: []map[string]any{w.event(aipG15ByRules, aipG15RulesActor, "opened", map[string]any{})}}
	}
	for _, r := range sigs {
		inc := g15Unquote(r["incident_id"])
		role := w.roles[inc]
		if role == "" || w.sigs[role] != "" {
			return fmt.Errorf("a seeded signal of incident %q", inc)
		}
		id := g15Unquote(r["id"])
		w.sigs[role], w.sigInc[id], w.sigState[id] = id, inc, g15Unquote(r["state"])
		w.sigEntity[role] = g15Unquote(r["entity_kind"]) + "/" + g15Unquote(r["entity_ref"])
		w.sigPrint[role] = g15Unquote(r["fingerprint"])
	}
	return nil
}

// cleanup applies the cleanup transaction of step 8.
func (w *g15World) cleanup(s string) {
	lines := strings.Split(s, "\n")
	if lines[len(lines)-1] != "COMMIT" {
		w.bad = append(w.bad, "the cleanup ends "+lines[len(lines)-1])
		return
	}
	seen := map[string]bool{}
	for _, l := range lines[1 : len(lines)-1] {
		m := g15Update.FindStringSubmatch(l)
		if m == nil {
			w.bad = append(w.bad, "a cleanup line "+l)
			continue
		}
		ids := g15Lits(m[3])
		seen[m[1]] = true
		switch m[1] + " SET " + m[2] + " WHERE state " + m[4] + " " + m[5] {
		case "ops.incidents SET state = 'resolved', resolved_at = now() WHERE state <> resolved":
			if !aipG15Same(ids, w.all()) {
				w.bad = append(w.bad, "the cleanup resolves "+strings.Join(ids, ","))
			}
			for _, id := range ids {
				if in := w.incs[w.roles[id]]; in != nil {
					in.state = aipG15Resolved
				}
			}
		case "ops.signals SET state = 'cleared' WHERE state = open":
			if !aipG15Same(ids, []string{w.sigs["older"], w.sigs["newer"], w.sigs["recurring"]}) {
				w.bad = append(w.bad, "the cleanup clears "+strings.Join(ids, ","))
			}
			for _, id := range ids {
				if w.sigState[id] == "open" {
					w.sigState[id] = "cleared"
				}
			}
		case "ops.problems SET state = 'closed' WHERE state <> closed":
			for _, id := range ids {
				if p, ok := w.problems[id]; ok {
					p.state = "closed"
				} else {
					w.bad = append(w.bad, "the cleanup closes "+id)
				}
			}
		default:
			w.bad = append(w.bad, "a cleanup line "+l)
		}
	}
	if !seen["ops.incidents"] || !seen["ops.signals"] {
		w.bad = append(w.bad, "the cleanup misses the incidents or the signals")
	}
	w.cleanupApplied = true
}

func (w *g15World) event(kind, actor, what string, data map[string]any) map[string]any {
	w.nextEvent++
	return map[string]any{"id": w.nextEvent, "at": aipG10Base.Add(time.Duration(w.nextEvent) * time.Second), "actorKind": kind, "actor": actor, "kind": what, "data": data}
}

// settle runs the rules on a read after the acknowledgement.
func (w *g15World) settle() {
	if !w.acked {
		return
	}
	if !w.grouped && !w.neverGroup && w.reads["older"] > w.ungroupedReads && w.sigEntity["older"] == w.sigEntity["newer"] {
		w.group()
	}
	if !w.linked && !w.neverLink && w.reads["recurring"] > w.unlinkedReads && w.incs["prior"].state == aipG15Resolved &&
		w.sigEntity["prior"] == w.sigEntity["recurring"] && w.sigPrint["prior"] == w.sigPrint["recurring"] {
		w.link()
	}
}

func (w *g15World) group() {
	w.grouped = true
	parent, child := "older", "newer"
	if w.groupUnder == "newer" {
		parent, child = "newer", "older"
	}
	w.child = child
	pid, cid := w.ids[parent], w.ids[child]
	w.incs[child].parent = pid
	switch w.groupUnder {
	case "both":
		w.incs[parent].parent = cid
	case "third":
		w.incs[child].parent = w.ids["recurring"]
	}
	if !w.noMerged {
		if w.staleMerge {
			w.incs[child].events = append(w.incs[child].events, w.event(aipG15ByRules, aipG15RulesActor, aipG15Merged, map[string]any{"into": "INC-STALE"}))
		}
		w.incs[child].events = append(w.incs[child].events, w.event(g15Or(w.mergeKind, aipG15ByRules), g15Or(w.mergeActor, aipG15RulesActor), aipG15Merged,
			map[string]any{"into": g15Or(w.mergeInto, pid), "reason": "the same entity"}))
	}
	if !w.unmoved {
		for id, inc := range w.sigInc {
			if inc == cid {
				w.sigInc[id] = pid
			}
		}
	}
	if w.severity != 0 {
		w.incs["older"].severity, w.incs["older"].setBy = w.severity, w.setBy
	}
}

func (w *g15World) link() {
	w.linked = true
	p := g15Or(w.problem, g15TestProblem)
	rec, prior := w.incs["recurring"], w.incs["prior"]
	rec.problem = p
	if w.priorProblem == "" {
		prior.problem = p
	}
	if aipG15ProblemID.MatchString(p) {
		w.problems[p] = &g15Problem{state: g15Or(w.problemState, aipG15Open), org: g15Or(w.problemOrg, w.org)}
	}
	if !w.noLinked {
		rec.events = append(rec.events, w.event(g15Or(w.linkKind, aipG15ByRules), g15Or(w.linkActor, aipG15RulesActor), aipG15Linked,
			map[string]any{"problemId": p, "recurrenceOf": g15Or(w.recurrenceOf, w.ids["prior"]), "created": !w.notCreated, "reason": "the same fingerprint"}))
	}
	prior.events = append(prior.events, w.event(g15Or(w.linkKind, aipG15ByRules), g15Or(w.linkActor, aipG15RulesActor), aipG15Linked,
		map[string]any{"problemId": p, "recurrence": w.ids["recurring"], "created": !w.notCreated}))
}

func (w *g15World) detail(role string) map[string]any {
	in, id := w.incs[role], w.ids[role]
	sigs := []map[string]string{}
	for _, r := range g15Roles {
		if s := w.sigs[r]; w.sigInc[s] == id || (w.keepSignals && w.grouped && role == w.child && r == role) {
			sigs = append(sigs, map[string]string{"id": s})
		}
	}
	d := map[string]any{"id": id, "organization": w.org, "title": in.title, "severity": in.severity, "severitySetBy": in.setBy, "state": in.state,
		"openedBy": aipG15ByRules, "openedAt": aipG10Base, "events": in.events, "signals": sigs}
	if in.parent != "" {
		d["parentId"] = in.parent
	}
	if in.problem != "" {
		d["problemId"] = in.problem
	}
	return d
}

func (w *g15World) api(rw http.ResponseWriter, req *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reply := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			w.bad = append(w.bad, err.Error())
		}
		_, _ = rw.Write(b)
	}
	refuse := func(why string, status int) {
		w.bad = append(w.bad, fmt.Sprintf("%s %s: %s", req.Method, req.URL, why))
		http.Error(rw, why, status)
	}
	if req.Header.Get("x-openova-organization") != w.org || req.Header.Get("x-openova-user") != "acceptance-aip-g15" || req.Header.Get("x-openova-tier") != "operator" ||
		(req.Header.Get("Content-Type") == "application/json") != (req.Method == http.MethodPost) {
		refuse(fmt.Sprintf("the headers %v", req.Header), http.StatusForbidden)
		return
	}
	if req.Method == http.MethodGet && req.URL.Path == "/api/v1/ops/judgements" {
		q := req.URL.Query()
		if q.Get("limit") != "1000" {
			refuse("limit "+q.Get("limit"), http.StatusBadRequest)
			return
		}
		judge := q.Get("judge")
		w.judgeReads[judge]++
		items := []aipG10Judgement{}
		for _, j := range w.judgements[judge] {
			if id, ok := w.ids[j.SubjectID]; ok {
				j.SubjectID = id
			}
			if w.judgeReads[judge] <= w.undecidedReads {
				j.Outcome, j.AnsweredAt = aipG10Undecided, nil
			}
			items = append(items, j)
		}
		reply(map[string]any{"items": items})
		return
	}
	rest, isIncident := strings.CutPrefix(req.URL.Path, "/api/v1/ops/incidents/")
	id, action, _ := strings.Cut(rest, "/")
	role := w.roles[id]
	switch {
	case !isIncident || role == "":
		refuse("no such path", http.StatusNotFound)
	case req.Method == http.MethodGet && action == "":
		w.reads[role]++
		w.settle()
		switch {
		case role == "prior" && w.priorReadFails, role != "prior" && w.reads[role] <= w.readFails:
			http.Error(rw, "the store is busy", http.StatusInternalServerError)
		case role == "older" && w.detailOther:
			reply(w.detail("newer"))
		default:
			reply(w.detail(role))
		}
	case req.Method == http.MethodPost && action == "actions":
		w.act(rw, role, req.Body, reply, refuse)
	default:
		refuse("no such path", http.StatusNotFound)
	}
}

func (w *g15World) act(rw http.ResponseWriter, role string, body io.Reader, reply func(any), refuse func(string, int)) {
	var a struct {
		Action string `json:"action"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		refuse(err.Error(), http.StatusBadRequest)
		return
	}
	in := w.incs[role]
	switch {
	case a.Action == "acknowledge" && role == "recurring" && !w.acked:
		if w.ackStatus != 0 {
			http.Error(rw, "the action is refused", w.ackStatus)
			return
		}
		w.acked = true
		in.events = append(in.events, w.event(aipG15ByPerson, "acceptance-aip-g15", "acknowledged", map[string]any{}))
		if w.ackOther {
			reply(map[string]string{"id": "INC-OTHER"})
			return
		}
		reply(w.detail(role))
	case a.Action == "resolve" && in.parent == "" && in.state != aipG15Resolved:
		w.resolved = append(w.resolved, role)
		switch {
		case w.resolveFails:
			http.Error(rw, "the store is busy", http.StatusInternalServerError)
		case w.resolveOpen:
			reply(w.detail(role))
		default:
			in.state = aipG15Resolved
			in.events = append(in.events, w.event(aipG15ByPerson, "acceptance-aip-g15", "resolved", map[string]any{}))
			reply(w.detail(role))
		}
	default:
		refuse(fmt.Sprintf("action %q on the %s incident", a.Action, role), http.StatusConflict)
	}
}

// g15Run runs the check once against the world with the waits shortened: one
// policy second is a millisecond and the grace 300ms.
func g15Run(t *testing.T, w *g15World) CheckResult {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(w.api))
	t.Cleanup(srv.Close)
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.forwardFails {
			return "", nil, errors.New("port-forward: the service has no endpoints")
		}
		if ns != "ops-records" || svc != "ops-records" || port != 8081 {
			w.bad = append(w.bad, fmt.Sprintf("a forward of %s/%s:%d", ns, svc, port))
			return "", nil, fmt.Errorf("a forward refused: %s/%s:%d", ns, svc, port)
		}
		w.forwards++
		return strings.TrimPrefix(srv.URL, "http://"), func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.stops++
		}, nil
	}
	c := aipG15Check{kubectl: w.kubectl, forward: forward, http: srv.Client(), second: time.Millisecond, grace: 300 * time.Millisecond,
		every: 2 * time.Millisecond, now: func() time.Time { return aipG10Base.Add(10 * time.Second) }}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(aipG15ID, StateRequired, "cloud")}}, []Check{c}, cc, true)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.steps = r.run.Steps
	return r.run.Checks[0]
}

type g15Case struct {
	name     string
	named    []string // the judges the policy names besides the correlator
	policy   func(map[string]any)
	set      func(w *g15World)
	want     string   // "" passes; placeholders as in fill
	cleanup  int      // 0 nothing to clean, 1 cleaned, 2 the cleanup refused
	resolved []string // the roles the console is asked to resolve, sorted
}

const (
	cleanNone, cleanDone, cleanRefused = 0, 1, 2
)

func g15Cases() []g15Case {
	co, pm := "coordinator", "problem-manager"
	roots := []string{"older", "recurring"}
	all := []string{"newer", "older", "recurring"}
	coAgent := func(w *g15World) { w.mergeKind, w.mergeActor = "agent", co }
	pmAgent := func(w *g15World) { w.linkKind, w.linkActor = "agent", pm }
	coJudged := func(js ...aipG10Judgement) func(w *g15World) {
		return func(w *g15World) { w.judgements[co] = js }
	}
	return []g15Case{
		// The rules decide.
		{name: "the rules group the two incidents and link the recurrence", cleanup: cleanDone, resolved: roots},
		{name: "a read that fails is not yet", set: func(w *g15World) { w.readFails = 2 }, cleanup: cleanDone, resolved: roots},
		{name: "the grouping and the link come later", set: func(w *g15World) { w.ungroupedReads, w.unlinkedReads = 5, 5 }, cleanup: cleanDone, resolved: roots},
		{name: "the newest merged event is read", set: func(w *g15World) { w.staleMerge = true }, cleanup: cleanDone, resolved: roots},
		// The agents decide.
		{name: "the coordinator's agent groups under the newer incident", named: []string{co}, set: func(w *g15World) {
			coAgent(w)
			w.groupUnder = "newer"
			coJudged(g15J(co, "incident_cluster", "newer", "applied", 0, 120, g15At(30)),
				g15J(co, "incident_cluster", "INC-DECOY", "timeout", -200, -80, nil))(w)
		}, cleanup: cleanDone, resolved: []string{"newer", "recurring"}},
		{name: "the problem-manager's late answer revises the rules", named: []string{pm}, set: func(w *g15World) {
			pmAgent(w)
			w.undecidedReads = 3
			w.judgements[pm] = []aipG10Judgement{g15J(pm, "incident_recurrence", "recurring", "late_applied", 0, 120, g15At(121))}
		}, cleanup: cleanDone, resolved: roots},
		{name: "the rules group after the coordinator timed out", named: []string{co},
			set: coJudged(g15J(co, "incident_cluster", "newer", "timeout", 0, 120, nil)), cleanup: cleanDone, resolved: roots},
		{name: "the rules link after an invalid answer", named: []string{pm}, set: func(w *g15World) {
			w.judgements[pm] = []aipG10Judgement{g15J(pm, "incident_recurrence", "recurring", "rejected_invalid", 0, 120, g15At(30))}
		}, cleanup: cleanDone, resolved: roots},

		// Readiness and the policy.
		{name: "the release is not Ready", set: func(w *g15World) { w.hrReady = "False" }, want: `helmrelease flux-system/bp-ops-records is not Ready (Ready="False")`},
		{name: "a replica is missing", set: func(w *g15World) { w.available = 0 }, want: "deployment ops-records/ops-records has 0 of 1 replicas available"},
		{name: "no operations Organization", policy: func(p map[string]any) { delete(p, "operationsOrganization") }, want: "the policy names no operations Organization"},
		{name: "the policy is no policy", set: func(w *g15World) { w.policy = "[]" }, want: "policy.json of configmap ops-records/ops-records-policy is not a policy"},
		{name: "the coordinator's deadline is too short", named: []string{co}, policy: func(p map[string]any) {
			p["judges"].(map[string]any)[co].(map[string]any)["deadlineSeconds"] = 5
		}, want: "judge coordinator has deadlineSeconds 5; want 10..1800"},
		{name: "the forward fails", set: func(w *g15World) { w.forwardFails = true }, want: "port-forward: the service has no endpoints"},

		// The seed.
		{name: "the pods cannot be listed", set: func(w *g15World) { w.podsErr = true }, want: "pods [ops-records-pg-1] (the API server timed out)"},
		{name: "two primaries", set: func(w *g15World) { w.pods = "ops-records-pg-1 ops-records-pg-2" },
			want: "the running primary of cluster ops-records/ops-records-pg: pods [ops-records-pg-1 ops-records-pg-2]"},
		{name: "the seed is refused", set: func(w *g15World) { w.seedFails = true }, want: "writing the incidents and the signals: psql: ERROR: the seed"},
		{name: "the seed's stream is lost after the commit", set: func(w *g15World) { w.seedLost = true },
			want: "writing the incidents and the signals: error: the stream was closed", cleanup: cleanDone, resolved: all},

		// The acknowledgement.
		{name: "the acknowledgement is refused", set: func(w *g15World) { w.ackStatus = http.StatusConflict },
			want: "/actions answered 409: the action is refused", cleanup: cleanDone, resolved: all},
		{name: "the acknowledgement answers another incident", set: func(w *g15World) { w.ackOther = true },
			want: `acknowledging incident {recurring} answered incident "INC-OTHER"`, cleanup: cleanDone, resolved: all},

		// The grouping.
		{name: "the incidents are never grouped", set: func(w *g15World) { w.neverGroup = true },
			want: "incidents {older} and {newer}, sharing entity Pod/{name}/shared, are not grouped yet", cleanup: cleanDone, resolved: all},
		{name: "each incident the parent of the other", set: func(w *g15World) { w.groupUnder = "both" },
			want: "incidents {older} and {newer} have the parents {newer} and {older}", cleanup: cleanDone, resolved: []string{"recurring"}},
		{name: "the newer incident is grouped under a third", set: func(w *g15World) { w.groupUnder = "third" },
			want: "incident {newer} is grouped under {recurring}; want the other incident of the run, {older}", cleanup: cleanDone, resolved: roots},
		{name: "no merged event", set: func(w *g15World) { w.noMerged = true },
			want: "incident {newer} has the parent {older} but no merged event", cleanup: cleanDone, resolved: roots},
		{name: "the merged event names another parent", set: func(w *g15World) { w.mergeInto = "INC-ELSEWHERE" },
			want: "the merged event of {newer} says {\"into\":\"INC-ELSEWHERE\",\"reason\":\"the same entity\"}; want into {older}", cleanup: cleanDone, resolved: roots},
		{name: "the rules group under the newer incident", set: func(w *g15World) { w.groupUnder = "newer" },
			want: "the rules grouped under {newer}; the rules' parent is the older incident, {older}", cleanup: cleanDone, resolved: []string{"newer", "recurring"}},
		{name: "the person's severity is changed", set: func(w *g15World) { w.severity, w.setBy = 3, "rules" },
			want: "incident {older} has severity 3 set by rules; its person set 4", cleanup: cleanDone, resolved: roots},
		{name: "the signals stay where they were", set: func(w *g15World) { w.unmoved = true },
			want: "the parent {older} lists signals [{olderSig}]", cleanup: cleanDone, resolved: roots},
		{name: "the child keeps its signal", set: func(w *g15World) { w.keepSignals = true },
			want: "the child {newer} still lists signals [{newerSig}]", cleanup: cleanDone, resolved: roots},
		{name: "a read answers another incident", set: func(w *g15World) { w.detailOther = true },
			want: `incident {older} answered as "{newer}"`, cleanup: cleanDone, resolved: roots},
		{name: "an agent groups though the policy names no coordinator", set: coAgent,
			want: "the merged event was written by agent coordinator; the policy names no coordinator judge, so want rules correlate-rules", cleanup: cleanDone, resolved: roots},
		{name: "another agent groups", named: []string{co}, set: func(w *g15World) { w.mergeKind, w.mergeActor = "agent", "correlator" },
			want: "the merged event was written by agent correlator; want rules correlate-rules or agent coordinator", cleanup: cleanDone, resolved: roots},

		// The link.
		{name: "the recurrence is never linked", set: func(w *g15World) { w.neverLink = true },
			want: "incident {recurring}, a recurrence of the resolved incident {prior}, links to no problem record yet", cleanup: cleanDone, resolved: roots},
		{name: "a link to no problem record id", set: func(w *g15World) { w.problem = "PRB-1" },
			want: `incident {recurring} links to "PRB-1", which is no problem record id`, cleanup: cleanDone, resolved: roots},
		{name: "no problem_linked event", set: func(w *g15World) { w.noLinked = true },
			want: "incident {recurring} links to {problem} but has no problem_linked event", cleanup: cleanDone, resolved: roots},
		{name: "the link did not create the record", set: func(w *g15World) { w.notCreated = true },
			want: "want problemId {problem}, created by the link, recurrenceOf {prior}", cleanup: cleanDone, resolved: roots},
		{name: "the link names another resolved incident", set: func(w *g15World) { w.recurrenceOf = "INC-ELSEWHERE" },
			want: "want problemId {problem}, created by the link, recurrenceOf {prior}", cleanup: cleanDone, resolved: roots},
		{name: "an agent links though the policy names no problem-manager", set: pmAgent,
			want: "the problem_linked event was written by agent problem-manager; the policy names no problem-manager judge, so want rules correlate-rules", cleanup: cleanDone, resolved: roots},
		{name: "another agent links", named: []string{pm}, set: func(w *g15World) { w.linkKind, w.linkActor = "agent", co },
			want: "the problem_linked event was written by agent coordinator; want rules correlate-rules or agent problem-manager", cleanup: cleanDone, resolved: roots},
		{name: "the resolved incident links to nothing", set: func(w *g15World) { w.priorProblem = "-" },
			want: `the resolved incident {prior} links to "" and its recurrence {recurring} to {problem}; want one problem record`, cleanup: cleanDone, resolved: roots},
		{name: "the resolved incident cannot be read", set: func(w *g15World) { w.priorReadFails = true },
			want: "GET /api/v1/ops/incidents/{prior} answered 500: the store is busy", cleanup: cleanDone, resolved: roots},
		{name: "the problem record is known", set: func(w *g15World) { w.problemState = "known" },
			want: `problem record {problem} reads "known|operations"; want state and Organization "open|operations"`, cleanup: cleanDone, resolved: roots},
		{name: "the problem record is another Organization's", set: func(w *g15World) { w.problemOrg = "other" },
			want: `problem record {problem} reads "open|other"`, cleanup: cleanDone, resolved: roots},
		{name: "the problem record cannot be read", set: func(w *g15World) { w.problemReadFails = true },
			want: "reading problem record {problem}: psql: ERROR: the read", cleanup: cleanDone, resolved: roots},

		// The judges.
		{name: "the agent groups but its judgement timed out", named: []string{co}, set: func(w *g15World) {
			coAgent(w)
			coJudged(g15J(co, "incident_cluster", "newer", "timeout", 0, 120, nil))(w)
		}, want: "the merged event was written by the agent coordinator, but no coordinator judgement of {newer} was applied", cleanup: cleanDone, resolved: roots},
		{name: "a judgement stays undecided", named: []string{co}, set: coJudged(g15J(co, "incident_cluster", "newer", "", 0, 120, nil)),
			want: "is undecided; its deadline is 2026-12-10T09:02:00Z", cleanup: cleanDone, resolved: roots},
		{name: "the coordinator is never asked", named: []string{co},
			want: "the decider asked the coordinator nothing about {newer} yet", cleanup: cleanDone, resolved: roots},
		{name: "a judgement is undecided past its deadline", named: []string{co}, set: coJudged(g15J(co, "incident_cluster", "newer", "", -100, 5, nil)),
			want: "past its deadline 2026-12-10T09:00:05Z and 300ms: a judge is unbounded", cleanup: cleanDone, resolved: roots},
		{name: "a question is open too long", named: []string{co}, set: coJudged(g15J(co, "incident_cluster", "newer", "applied", 0, 300, g15At(30))),
			want: "is open for 5m0s; the policy bounds it at 2m0s", cleanup: cleanDone, resolved: roots},
		{name: "a judgement of another kind", named: []string{co}, set: coJudged(g15J(co, "signal_batch", "newer", "applied", 0, 120, g15At(30))),
			want: `is of judge "coordinator" and subject kind "signal_batch"; want coordinator and incident_cluster`, cleanup: cleanDone, resolved: roots},
		{name: "applied after the deadline", named: []string{co}, set: coJudged(g15J(co, "incident_cluster", "newer", "applied", 0, 120, g15At(121))),
			want: "has outcome applied but no answer by its deadline", cleanup: cleanDone, resolved: roots},
		{name: "late_applied in time", named: []string{co}, set: coJudged(g15J(co, "incident_cluster", "newer", "late_applied", 0, 120, g15At(30))),
			want: "has outcome late_applied but no answer after its deadline", cleanup: cleanDone, resolved: roots},

		// The cleanup.
		{name: "the console refuses a resolve", set: func(w *g15World) { w.resolveFails = true },
			want: "/actions answered 500: the store is busy", cleanup: cleanDone, resolved: roots},
		{name: "the console leaves an incident open", set: func(w *g15World) { w.resolveOpen = true },
			want: `left it "open"`, cleanup: cleanDone, resolved: roots},
		{name: "the incidents cannot be read at the cleanup", set: func(w *g15World) { w.cleanupReadFails = true },
			want: "reading the run's incidents: psql: ERROR: the read", cleanup: cleanDone},
		{name: "the cleanup transaction is refused", set: func(w *g15World) { w.cleanupFails = true },
			want: "resolving the merged incident, clearing the signals and closing the problem record: psql: ERROR: the cleanup", cleanup: cleanRefused, resolved: roots},
	}
}

// TestAIPG15Check runs the check against a fake ops-records: it passes when
// the rules or a bounded agent group and link, and names each way it fails.
func TestAIPG15Check(t *testing.T) {
	for _, tc := range g15Cases() {
		t.Run(tc.name, func(t *testing.T) {
			w := newG15World(g15Policy(t, tc.named, tc.policy))
			if tc.set != nil {
				tc.set(w)
			}
			res := g15Run(t, w)
			w.mu.Lock()
			defer w.mu.Unlock()
			want := w.fill(tc.want)
			if (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("the check is %s (%s); want %q", res.Status, res.Reason, want)
			}
			if want == "" && len(w.steps) != 8 {
				t.Errorf("a passing run recorded %d steps; want 8", len(w.steps))
			}
			if len(w.bad) > 0 {
				t.Errorf("the fakes saw unexpected calls: %q", w.bad)
			}
			if w.stops != w.forwards {
				t.Errorf("%d forwards and %d stops", w.forwards, w.stops)
			}
			switch tc.cleanup {
			case cleanNone:
				if w.cleanupTried || len(w.resolved) > 0 {
					t.Errorf("a run that wrote nothing cleaned up (resolved %v, transaction %v)", w.resolved, w.cleanupTried)
				}
			case cleanDone:
				if !w.cleanupApplied {
					t.Errorf("the cleanup transaction was not applied")
				}
				for _, r := range g15Roles {
					if in := w.incs[r]; in == nil || in.state != "resolved" {
						t.Errorf("the %s incident is left %+v", r, in)
					}
				}
				for id, s := range w.sigState {
					if s != "cleared" {
						t.Errorf("signal %s is left %s", id, s)
					}
				}
				for id, p := range w.problems {
					if p.state != "closed" {
						t.Errorf("problem record %s is left %s", id, p.state)
					}
				}
			case cleanRefused:
				if !w.cleanupTried || w.cleanupApplied {
					t.Errorf("the cleanup transaction: tried %v, applied %v; want tried and refused", w.cleanupTried, w.cleanupApplied)
				}
			}
			if got := slices.Sorted(slices.Values(w.resolved)); !slices.Equal(got, tc.resolved) {
				t.Errorf("the console was asked to resolve %v; want %v", got, tc.resolved)
			}
			named := map[string]bool{}
			for _, n := range tc.named {
				named[n] = true
			}
			decider := func(n string) string {
				if named[n] {
					return "judge"
				}
				return "rules"
			}
			for _, s := range w.steps {
				switch s.ID {
				case aipG15ID + ".2":
					if want := map[string]string{"coordinator": decider("coordinator"), "problem-manager": decider("problem-manager")}; s.Status == Pass && !reflect.DeepEqual(s.Evidence["deciders"], want) {
						t.Errorf("step 2 records the deciders %v; want %v", s.Evidence["deciders"], want)
					}
				case aipG15ID + ".6", aipG15ID + ".7":
					judge := map[string]string{aipG15ID + ".6": "coordinator", aipG15ID + ".7": "problem-manager"}[s.ID]
					want := "300ms"
					if named[judge] {
						want = "420ms"
					}
					if s.Evidence["bound"] != want {
						t.Errorf("step %s waits %v; want %s", s.ID, s.Evidence["bound"], want)
					}
				}
			}
		})
	}
}

// TestAIPG15SeedMatchesMigration holds the seed and the cleanup to the
// migration: every column they write exists, every required column is written
// and every value keeps its column's CHECK and the table's CHECKs.
func TestAIPG15SeedMatchesMigration(t *testing.T) {
	raw, err := os.ReadFile("../../../../../products/ops-records/internal/store/migrations/0001_ops_records.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	tables := aipG10Tables(t, string(raw))
	now := aipG10Base
	run := &aipG15Run{aipG10Run: aipG10Run{org: "operations", primary: "ops-records-pg-1"}, name: "acceptance-aip-g15-o'k",
		prior: "INC-" + cldG04ChangeID(now), older: "INC-" + cldG04ChangeID(now), newer: "INC-" + cldG04ChangeID(now), recurring: "INC-" + cldG04ChangeID(now),
		priorSignal: cldG04ChangeID(now), olderSignal: cldG04ChangeID(now), newerSignal: cldG04ChangeID(now), recurringSignal: cldG04ChangeID(now), problem: g15TestProblem}
	lines := strings.Split(strings.TrimSuffix(aipG15SeedSQL(run), "\n"), "\n")
	if lines[0] != "BEGIN;" || lines[len(lines)-1] != "COMMIT;" {
		t.Fatalf("the seed is not one transaction: %q ... %q", lines[0], lines[len(lines)-1])
	}
	ts := regexp.MustCompile(`^now\(\)(?: - interval '(\d+) minutes?')?$`)
	rows := map[string][]map[string]string{}
	for _, l := range lines[1 : len(lines)-1] {
		m := g15Insert.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("a seed line is no INSERT: %q", l)
		}
		cols, vals := strings.Split(m[2], ", "), g15Value.FindAllString(m[3], -1)
		if len(cols) != len(vals) {
			t.Fatalf("a seed line has %d columns and %d values: %q", len(cols), len(vals), l)
		}
		row := map[string]string{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		table := tables[m[1]]
		if table == nil {
			t.Fatalf("the seed writes %s, which the migration has not", m[1])
		}
		for name, col := range table {
			if _, ok := row[name]; col.required && !ok {
				t.Errorf("a row of %s leaves the required column %s", m[1], name)
			}
		}
		ago := map[string]int{}
		for name, v := range row {
			col, ok := table[name]
			switch {
			case !ok:
				t.Errorf("%s has no column %s", m[1], name)
			case col.kind == "timestamptz":
				tm := ts.FindStringSubmatch(v)
				if tm == nil {
					t.Errorf("%s.%s is written %q; want now() or now() less whole minutes", m[1], name, v)
					continue
				}
				ago[name], _ = strconv.Atoi(g15Or(tm[1], "0"))
			default:
				if why := aipG10Holds(col, name, row); why != "" {
					t.Errorf("%s.%s = %s: %s", m[1], name, v, why)
				}
			}
		}
		switch m[1] {
		case "ops.incidents":
			_, resolvedAt := row["resolved_at"]
			if (row["state"] == "'resolved'") != resolvedAt {
				t.Errorf("incident %s is %s with resolved_at %v; the table wants a resolved_at exactly when resolved", row["id"], row["state"], resolvedAt)
			}
			if resolvedAt && ago["resolved_at"] > ago["opened_at"] {
				t.Errorf("incident %s is resolved before it opened", row["id"])
			}
		case "ops.signals":
			if ago["last_seen"] > ago["first_seen"] {
				t.Errorf("signal %s is last seen before it was first seen", row["id"])
			}
		}
		rows[m[1]] = append(rows[m[1]], row)
	}
	if len(rows["ops.incidents"]) != 4 || len(rows["ops.signals"]) != 4 {
		t.Fatalf("the seed writes %d incidents and %d signals; want 4 and 4", len(rows["ops.incidents"]), len(rows["ops.signals"]))
	}
	incs := map[string]map[string]string{}
	for _, r := range rows["ops.incidents"] {
		incs[g15Unquote(r["id"])] = r
	}
	sigOf := map[string]map[string]string{}
	for _, r := range rows["ops.signals"] {
		inc := g15Unquote(r["incident_id"])
		if incs[inc] == nil || sigOf[inc] != nil {
			t.Errorf("signal %s refers to %s, which is no seeded incident or has a signal already", r["id"], inc)
		}
		sigOf[inc] = r
	}
	entity := func(id string) string { return sigOf[id]["entity_kind"] + "/" + sigOf[id]["entity_ref"] }
	switch {
	case entity(run.older) != entity(run.newer) || sigOf[run.older]["fingerprint"] == sigOf[run.newer]["fingerprint"]:
		t.Errorf("the older and the newer incident share no entity, or share a fingerprint")
	case entity(run.prior) != entity(run.recurring) || sigOf[run.prior]["fingerprint"] != sigOf[run.recurring]["fingerprint"]:
		t.Errorf("the recurrence does not share the resolved incident's entity and fingerprint")
	case entity(run.prior) == entity(run.older):
		t.Errorf("the recurrence shares the entity of the incidents to group")
	case incs[run.older]["severity_set_by"] != "'person'" || incs[run.newer]["severity_set_by"] != "'rules'":
		t.Errorf("the older incident's severity is not set by a person, or the newer's not by the rules")
	}

	var script string
	c := aipG15Check{kubectl: func(_ kube.Region, _ context.Context, stdin io.Reader, _ ...string) ([]byte, error) {
		b, err := io.ReadAll(stdin)
		if strings.HasPrefix(string(b), "BEGIN;") {
			script = string(b)
		}
		return nil, err
	}, now: func() time.Time { return now }}
	if err := c.cleanup(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	if len(lines) != 5 || lines[0] != "BEGIN;" || lines[4] != "COMMIT;" {
		t.Fatalf("the cleanup is not one transaction of three updates: %q", lines)
	}
	updated := []string{}
	for _, l := range lines[1:4] {
		m := g15Update.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("a cleanup line is no UPDATE: %q", l)
		}
		table := tables[m[1]]
		updated = append(updated, m[1])
		for _, a := range strings.Split(m[2], ", ") {
			name, v, _ := strings.Cut(a, " = ")
			col, ok := table[name]
			switch {
			case !ok:
				t.Errorf("%s has no column %s", m[1], name)
			case col.kind == "timestamptz":
				if v != "now()" {
					t.Errorf("%s.%s is set %q; want now()", m[1], name, v)
				}
			default:
				if why := aipG10Holds(col, name, map[string]string{name: v}); why != "" {
					t.Errorf("%s.%s = %s: %s", m[1], name, v, why)
				}
			}
		}
		if why := aipG10Holds(table["state"], "state", map[string]string{"state": "'" + m[5] + "'"}); why != "" {
			t.Errorf("%s is filtered on state %q: %s", m[1], m[5], why)
		}
	}
	if want := []string{"ops.incidents", "ops.signals", "ops.problems"}; !slices.Equal(updated, want) {
		t.Errorf("the cleanup updates %v; want %v", updated, want)
	}
}

// TestAIPG15Gate holds the gate row: AIP-244 delivers AIP-G15 required, run by this check.
func TestAIPG15Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	start := slices.Index(lines, "- id: "+aipG15ID)
	if start < 0 {
		t.Fatalf("docs/ledger/gates.yaml has no gate %s", aipG15ID)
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
	for k, want := range map[string]string{"state": "required", "runs_in": "[cloud]", "implementation": "tests/acceptance/sovereign/internal/suite/check_aip_g15.go", "delivered_by": "AIP-244"} {
		if fields[k] != want {
			t.Errorf("gate %s has %s %q; want %q", aipG15ID, k, fields[k], want)
		}
	}
}

// TestAIPG15Shipped holds the check to what the product ships: the chart's
// policy passes step 2, the two agents are templates with their prompt and
// schema, the names the check reads are the product's constants and the fields
// it reads are the console API's.
func TestAIPG15Shipped(t *testing.T) {
	const root = "../../../../../products/"
	raw, err := os.ReadFile(root + "ops-records/chart/values.yaml")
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
	if err := aipG15PolicyBounded(p); err != nil {
		t.Errorf("the chart's policy: %v", err)
	}

	for _, agent := range []string{"coordinator", "problem-manager"} {
		tpl, err := os.ReadFile(filepath.Clean(root + "agents-service-management/chart/templates/" + agent + ".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"kind: AgentTemplate", "  name: " + agent, "    name: agent-prompts", "    key: " + agent + ".md",
			"    name: agent-schemas", "    key: " + agent + ".json", "  outputSchemaStrict: true"}
		i := 0
		for _, l := range strings.Split(string(tpl), "\n") {
			if i < len(want) && l == want[i] {
				i++
			}
		}
		if i < len(want) {
			t.Errorf("the template of %s lacks %q in order", agent, want[i])
		}
		for _, ext := range []string{".md", ".json"} {
			f, err := os.ReadFile(filepath.Clean(root + "agents-service-management/chart/files/" + agent + ext))
			if err != nil || len(strings.TrimSpace(string(f))) == 0 {
				t.Errorf("the chart ships no %s%s (%v)", agent, ext, err)
			}
			if ext == ".json" && !json.Valid(f) {
				t.Errorf("the schema of %s is no JSON", agent)
			}
		}
	}

	for file, consts := range map[string]map[string]string{
		"judge/coordinator.go":     {"Coordinator": aipG15Coordinator, "SubjectCluster": aipG15ClusterKind},
		"judge/problem_manager.go": {"ProblemManager": aipG15ProblemManager, "SubjectRecurrence": aipG15RecurrenceKind},
		"correlate/apply.go":       {"RuleActor": aipG15RulesActor},
		"correlate/coordinate.go":  {"EventMerged": aipG15Merged},
		"correlate/problems.go":    {"EventProblemLinked": aipG15Linked},
		"store/store.go": {"IncidentOpen": aipG15Open, "IncidentResolved": aipG15Resolved, "ByRules": aipG15ByRules, "ByAgent": aipG15ByAgent,
			"ByPerson": aipG15ByPerson, "ProblemOpen": aipG15Open, "OutcomeApplied": aipG15Applied, "OutcomeLateApplied": aipG15LateApplied},
		"api/actions.go": {"ActionAcknowledge": "acknowledge", "ActionResolve": "resolve"},
	} {
		src, err := os.ReadFile(filepath.Clean(root + "ops-records/internal/" + file))
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range consts {
			m := regexp.MustCompile(`(?m)^\s*(?:const\s+)?` + name + `\s*=\s*"([^"]*)"`).FindSubmatch(src)
			if m == nil || string(m[1]) != want {
				t.Errorf("%s: %s is %q; the check reads %q", file, name, m, want)
			}
		}
	}

	views, err := os.ReadFile(root + "ops-records/internal/api/views.go")
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, m := range regexp.MustCompile(`json:"([^",]+)`).FindAllStringSubmatch(string(views), -1) {
		tags[m[1]] = true
	}
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !tags[name] {
				t.Errorf("the check reads field %q, which the console API does not answer", name)
			}
			if f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() == reflect.Struct {
				walk(f.Type.Elem())
			}
		}
	}
	walk(reflect.TypeFor[aipG15Detail]())

	for file, keys := range map[string][]string{"correlate/coordinate.go": {`"into":`}, "correlate/problems.go": {`"problemId":`, `"recurrenceOf":`, `"created":`}} {
		src, err := os.ReadFile(filepath.Clean(root + "ops-records/internal/" + file))
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if !strings.Contains(string(src), k) {
				t.Errorf("%s writes no %s, which the check reads", file, k)
			}
		}
	}
}

// TestAIPG15PolicyBounded walks every bound of a named judge, a judge the
// policy does not name and the turn budget.
func TestAIPG15PolicyBounded(t *testing.T) {
	judge := func(name string, set func(j map[string]any)) func(map[string]any) {
		return func(p map[string]any) {
			j := g15Judge(name)
			if set != nil {
				set(j)
			}
			p["judges"].(map[string]any)[name] = j
		}
	}
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{"no judge named", nil, ""},
		{"no operations Organization", func(p map[string]any) { delete(p, "operationsOrganization") }, "the policy names no operations Organization"},
		{"the coordinator named", judge("coordinator", nil), ""},
		{"the problem-manager named", judge("problem-manager", nil), ""},
		{"no agent", judge("coordinator", func(j map[string]any) { j["agent"] = "" }), "judge coordinator names no agent"},
		{"a deadline of 9", judge("coordinator", func(j map[string]any) { j["deadlineSeconds"] = 9 }), "judge coordinator has deadlineSeconds 9; want 10..1800"},
		{"a deadline of 10", judge("coordinator", func(j map[string]any) { j["deadlineSeconds"], j["urgentDeadlineSeconds"] = 10, 0 }), ""},
		{"a deadline of 1800", judge("problem-manager", func(j map[string]any) { j["deadlineSeconds"], j["tokenTTLSeconds"] = 1800, 1800 }), ""},
		{"a deadline of 1801", judge("problem-manager", func(j map[string]any) { j["deadlineSeconds"] = 1801 }), "judge problem-manager has deadlineSeconds 1801; want 10..1800"},
		{"an urgent deadline of 9", judge("coordinator", func(j map[string]any) { j["urgentDeadlineSeconds"] = 9 }), "judge coordinator has urgentDeadlineSeconds 9; want 0 or 10..120"},
		{"an urgent deadline past the deadline", judge("coordinator", func(j map[string]any) { j["urgentDeadlineSeconds"] = 121 }), "urgentDeadlineSeconds 121; want 0 or 10..120"},
		{"an urgent deadline equal to the deadline", judge("coordinator", func(j map[string]any) { j["urgentDeadlineSeconds"] = 120 }), ""},
		{"a lane without turns", judge("coordinator", func(j map[string]any) { j["lane"] = "slow" }), `judge coordinator asks in lane "slow", which has 0 turns`},
		{"tier operator", judge("problem-manager", func(j map[string]any) { j["tokenTier"] = "operator" }), `judge problem-manager asks for token tier "operator"; want viewer or developer`},
		{"tier viewer", judge("problem-manager", func(j map[string]any) { j["tokenTier"] = "viewer" }), ""},
		{"a token shorter than the deadline", judge("coordinator", func(j map[string]any) { j["tokenTTLSeconds"] = 119 }), "judge coordinator asks for a token of 119 s, shorter than its deadline of 120 s"},
		{"no turns with a judge named", func(p map[string]any) {
			judge("problem-manager", nil)(p)
			p["turnBudget"] = map[string]any{"turns": 0, "windowSeconds": 3600}
		}, "the turn budget is 0 turns per 3600 s"},
		{"no window with a judge named", func(p map[string]any) {
			judge("coordinator", nil)(p)
			p["turnBudget"] = map[string]any{"turns": 200, "windowSeconds": 0}
		}, "the turn budget is 200 turns per 0 s"},
		{"no turns and no judge named", func(p map[string]any) { p["turnBudget"] = map[string]any{"turns": 0, "windowSeconds": 0} }, ""},
		{"the correlator is AIP-G10's", func(p map[string]any) {
			p["judges"].(map[string]any)["correlator"].(map[string]any)["deadlineSeconds"] = 5
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p aipG10Policy
			if err := json.Unmarshal([]byte(g15Policy(t, nil, tc.edit)), &p); err != nil {
				t.Fatal(err)
			}
			err := aipG15PolicyBounded(p)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("aipG15PolicyBounded = %v; want %q", err, tc.want)
			}
		})
	}
}

// TestAIPG15Decider walks who may write an entry, with the judge named and not.
func TestAIPG15Decider(t *testing.T) {
	for _, tc := range []struct {
		kind, actor, judge string
		judged             bool
		want               string
	}{
		{"rules", "correlate-rules", "coordinator", false, ""},
		{"rules", "correlate-rules", "coordinator", true, ""},
		{"agent", "coordinator", "coordinator", true, ""},
		{"agent", "problem-manager", "problem-manager", true, ""},
		{"agent", "coordinator", "coordinator", false, "the merged event was written by agent coordinator; the policy names no coordinator judge, so want rules correlate-rules"},
		{"agent", "correlator", "coordinator", true, "the merged event was written by agent correlator; want rules correlate-rules or agent coordinator"},
		{"agent", "problem-manager", "coordinator", true, "want rules correlate-rules or agent coordinator"},
		{"rules", "coordinator", "coordinator", true, "written by rules coordinator; want rules correlate-rules or agent coordinator"},
		{"rules", "someone", "problem-manager", false, "the policy names no problem-manager judge"},
		{"person", "coordinator", "coordinator", true, "written by person coordinator; want rules correlate-rules"},
		{"agent", "correlate-rules", "coordinator", true, "written by agent correlate-rules"},
	} {
		err := aipG15Decider(aipG15Event{ActorKind: tc.kind, Actor: tc.actor, Kind: "merged"}, tc.judged, tc.judge)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("aipG15Decider(%s %s, judged %v, %s) = %v; want %q", tc.kind, tc.actor, tc.judged, tc.judge, err, tc.want)
		}
	}
}

// TestAIPG15Bounded walks the judge, the kind and the outcome rules every judge shares.
func TestAIPG15Bounded(t *testing.T) {
	co, pm := "coordinator", "problem-manager"
	for _, tc := range []struct {
		name        string
		j           aipG10Judgement
		judge, kind string
		want        string
	}{
		{"applied in time", g15J(co, "incident_cluster", "INC-A", "applied", 0, 120, g15At(120)), co, "incident_cluster", ""},
		{"rejected_invalid in time", g15J(co, "incident_cluster", "INC-A", "rejected_invalid", 0, 120, g15At(1)), co, "incident_cluster", ""},
		{"late_applied late", g15J(pm, "incident_recurrence", "INC-A", "late_applied", 0, 120, g15At(121)), pm, "incident_recurrence", ""},
		{"late_rejected late", g15J(pm, "incident_recurrence", "INC-A", "late_rejected", 0, 120, g15At(500)), pm, "incident_recurrence", ""},
		{"timeout unanswered", g15J(pm, "incident_recurrence", "INC-A", "timeout", 0, 120, nil), pm, "incident_recurrence", ""},
		{"unavailable late", g15J(co, "incident_cluster", "INC-A", "unavailable", 0, 120, g15At(130)), co, "incident_cluster", ""},
		{"another judge", g15J("correlator", "incident_cluster", "INC-A", "applied", 0, 120, g15At(30)), co, "incident_cluster", `is of judge "correlator" and subject kind "incident_cluster"; want coordinator and incident_cluster`},
		{"another kind", g15J(pm, "incident_cluster", "INC-A", "applied", 0, 120, g15At(30)), pm, "incident_recurrence", `subject kind "incident_cluster"; want problem-manager and incident_recurrence`},
		{"applied late", g15J(co, "incident_cluster", "INC-A", "applied", 0, 120, g15At(121)), co, "incident_cluster", "has outcome applied but no answer by its deadline"},
		{"applied unanswered", g15J(co, "incident_cluster", "INC-A", "applied", 0, 120, nil), co, "incident_cluster", "has outcome applied but no answer by its deadline"},
		{"late_applied in time", g15J(pm, "incident_recurrence", "INC-A", "late_applied", 0, 120, g15At(120)), pm, "incident_recurrence", "has outcome late_applied but no answer after its deadline"},
		{"timeout answered in time", g15J(co, "incident_cluster", "INC-A", "timeout", 0, 120, g15At(60)), co, "incident_cluster", "but was answered in time"},
		{"open for nothing", g15J(co, "incident_cluster", "INC-A", "timeout", 0, 0, nil), co, "incident_cluster", "is open for 0s; the policy bounds it at 2m0s"},
		{"open too long", g15J(co, "incident_cluster", "INC-A", "timeout", 0, 121, nil), co, "incident_cluster", "is open for 2m1s; the policy bounds it at 2m0s"},
		{"an unknown outcome", g15J(co, "incident_cluster", "INC-A", "bogus", 0, 120, nil), co, "incident_cluster", `has outcome "bogus"`},
	} {
		err := aipG15Bounded(tc.j, tc.judge, tc.kind, 120*time.Second)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: aipG15Bounded = %v; want %q", tc.name, err, tc.want)
		}
	}
}

// TestAIPG15Bound holds the waits of steps 6 and 7: the named judge's deadline
// and the grace, else the grace alone.
func TestAIPG15Bound(t *testing.T) {
	c := aipG15Check{second: time.Second, grace: time.Minute}
	var p aipG10Policy
	if err := json.Unmarshal([]byte(g15Policy(t, []string{"coordinator"}, nil)), &p); err != nil {
		t.Fatal(err)
	}
	if got := c.bound(p, "coordinator"); got != 3*time.Minute {
		t.Errorf("the coordinator's bound is %s; want 3m0s", got)
	}
	if got := c.bound(p, "problem-manager"); got != time.Minute {
		t.Errorf("the bound of a judge the policy does not name is %s; want 1m0s", got)
	}
}

func TestAIPG15CheckIsRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() != aipG15ID {
			continue
		}
		g, ok := c.(aipG15Check)
		if !ok || g.kubectl == nil || g.forward == nil || g.http == nil || g.now == nil || g.second != time.Second || g.grace != aipG10Grace || g.every <= 0 {
			t.Errorf("%s is registered as %#v; want an aipG15Check wired to the cluster and the real clock", aipG15ID, c)
		}
		return
	}
	t.Errorf("%s is not registered", aipG15ID)
}
