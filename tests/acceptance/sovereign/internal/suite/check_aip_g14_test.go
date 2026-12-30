package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// aipG14View is an incident as the fake operations routes answer it.
type aipG14View struct {
	ID            string        `json:"id"`
	Organization  string        `json:"organization"`
	Title         string        `json:"title"`
	Severity      int           `json:"severity"`
	SeveritySetBy string        `json:"severitySetBy"`
	State         string        `json:"state"`
	ParentID      string        `json:"parentId,omitempty"`
	Events        []aipG14Event `json:"events"`
	Signals       []aipG14Sig   `json:"signals"`
}

type aipG14Event struct {
	ActorKind string          `json:"actorKind"`
	Kind      string          `json:"kind"`
	Data      json.RawMessage `json:"data,omitempty"`
}

type aipG14Sig struct {
	ID         string `json:"id"`
	IncidentID string `json:"incidentId"`
}

// aipG14Fake is catalyst-api's menu and operations routes over one incident
// the seed writes, and kubectl of the ops-records namespace: the policy, the
// primary and psql in it. A route answers codes[key] with bodies[key] when the
// key has a code, bodies[key] with 200 when it has only a body, else the model.
// mu orders a request and a kubectl call: a stopped run cleans up while the
// request it was stopped in is still being answered.
type aipG14Fake struct {
	mu sync.Mutex

	codes  map[string]int
	bodies map[string]string
	alter  func(key string, v *aipG14View) // changes the model's answer of key

	release   string // the HelmRelease read: "" there, "missing" NotFound, else that error
	policy    string // the JSON of policy.json; "": the read fails
	primary   string // the running primary pods
	psqlFails bool   // the seed's exec fails
	written   bool   // with psqlFails: the transaction was written before the exec failed

	incident, signal, org string // the model: set when the seed is written
	severity              int
	setBy, state          string
	events                []aipG14Event

	cancelAt string             // the key whose request stops the run
	cancel   context.CancelFunc // set by aipG14Run

	calls   []string // <method> <path?query> <body> <session cookie>
	scripts []string // every psql script
	regions []string // the region of every kubectl call
}

var (
	// id, Organization (its quotes doubled), severity, severity_set_by and state, as the seed writes them.
	aipG14IncidentRE = regexp.MustCompile(`VALUES \('(INC-[0-9A-Z]{26})', '((?:[^']|'')*)', '(?:[^']|'')*', ([0-9]+), '([a-z]+)', '([a-z]+)', '`)
	aipG14SignalRE   = regexp.MustCompile(`VALUES \('([0-9A-Z]{26})', '((?:[^']|'')*)'.*, '(INC-[0-9A-Z]{26})'\);`)
	aipG14IDRE       = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
)

const aipG14Menu = "/api/v1/sovereigns/dep-1/console-ui/sidebar-entries"

// aipG14Key is the key of a request of the check, "" for any other request.
func aipG14Key(req *http.Request, body string) string {
	p := req.URL.Path
	switch {
	case req.Method == http.MethodGet && p == aipG14Menu:
		return "menu"
	case req.Method == http.MethodGet && p == "/api/v1/ops/incidents" && req.URL.Query().Get("state") == "open":
		return "open"
	case req.Method == http.MethodGet && p == "/api/v1/ops/incidents":
		return "list"
	case req.Method == http.MethodGet && p == "/api/v1/ops/judgements":
		return "judgements"
	case req.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/ops/incidents/"):
		return "detail"
	case req.Method == http.MethodPost && strings.HasPrefix(p, "/api/v1/ops/incidents/") && strings.HasSuffix(p, "/actions"):
		var a struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal([]byte(body), &a)
		switch a.Action {
		case "set_severity":
			return "severity"
		case "resolve":
			return "resolve"
		}
	}
	return ""
}

func (f *aipG14Fake) view(key string) aipG14View {
	v := aipG14View{
		ID: f.incident, Organization: f.org, Title: "acceptance", Severity: f.severity, SeveritySetBy: f.setBy, State: f.state,
		Events: append([]aipG14Event{{ActorKind: "rules", Kind: "opened"}}, f.events...), Signals: []aipG14Sig{{ID: f.signal, IncidentID: f.incident}},
	}
	if f.alter != nil {
		f.alter(key, &v)
	}
	return v
}

func (f *aipG14Fake) answer(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func (f *aipG14Fake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		session := ""
		if c, err := req.Cookie("catalyst_session"); err == nil {
			session = c.Value
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, strings.Join([]string{req.Method, req.URL.RequestURI(), string(b), session}, " "))
		key := aipG14Key(req, string(b))
		if key != "" && key == f.cancelAt && f.cancel != nil {
			f.cancel() // the run is stopped while this request is answered
		}
		if code, ok := f.codes[key]; ok {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, f.bodies[key])
			return
		}
		if body, ok := f.bodies[key]; ok {
			_, _ = io.WriteString(w, body)
			return
		}
		mine := f.incident != "" && strings.HasPrefix(req.URL.Path, "/api/v1/ops/incidents/"+f.incident)
		switch key {
		case "menu":
			_, _ = io.WriteString(w, `{"entries": [{"id": "bp-wordpress", "source": "blueprint", "defaultRoute": "/apps/bp-wordpress", "enabled": true},`+
				` {"id": "bp-ops-records", "source": "blueprint", "defaultRoute": "/ops", "enabled": false}]}`)
		case "judgements":
			_, _ = io.WriteString(w, `{"items": [{"id": "J-1", "outcome": "undecided"}, {"id": "J-2", "outcome": "late_rejected"}]}`)
		case "list", "open":
			items := []aipG14View{{ID: "INC-0000000000000000000000000A", Organization: "acme", Severity: 2, SeveritySetBy: "rules", State: "open"}}
			if f.incident != "" && (key == "list" || f.state == "open") {
				items = append(items, f.view(key))
			}
			f.answer(w, http.StatusOK, map[string]any{"items": items})
		case "detail":
			if !mine {
				f.answer(w, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
			f.answer(w, http.StatusOK, f.view(key))
		case "severity", "resolve":
			if !mine {
				f.answer(w, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
			if f.state == "resolved" {
				f.answer(w, http.StatusConflict, map[string]string{"error": "invalid_state", "detail": "the incident is resolved"})
				return
			}
			if key == "resolve" {
				f.state = "resolved"
				f.events = append(f.events, aipG14Event{ActorKind: "person", Kind: "resolve"})
			} else {
				var a struct {
					Severity int `json:"severity"`
				}
				_ = json.Unmarshal(b, &a)
				f.events = append(f.events, aipG14Event{ActorKind: "person", Kind: "severity", Data: json.RawMessage(fmt.Sprintf(`{"from": %d, "to": %d}`, f.severity, a.Severity))})
				f.severity, f.setBy = a.Severity, "person"
			}
			f.answer(w, http.StatusOK, f.view(key))
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const aipG14Exec = "-n ops-records exec -i ops-records-pg-1 -c postgres -- psql -X -q -tA -v ON_ERROR_STOP=1 -d ops_records"

func (f *aipG14Fake) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regions = append(f.regions, r.ID)
	if err := ctx.Err(); err != nil {
		return nil, err // kubectl is never started under a cancelled context
	}
	switch got := strings.Join(args, " "); got {
	case "-n flux-system get helmreleases.helm.toolkit.fluxcd.io bp-ops-records -o name":
		switch f.release {
		case "":
			return []byte("helmrelease.helm.toolkit.fluxcd.io/bp-ops-records\n"), nil
		case "missing":
			return nil, fmt.Errorf(`[%s] kubectl %s: exit status 1: Error from server (NotFound): helmreleases.helm.toolkit.fluxcd.io "bp-ops-records" not found`, r.ID, got)
		}
		return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, got, f.release)
	case "-n ops-records get configmap ops-records-policy -o json":
		if f.policy == "" {
			return nil, fmt.Errorf("[%s] configmaps \"ops-records-policy\" is forbidden", r.ID)
		}
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"policy.json": f.policy}})
		return b, nil
	case "-n ops-records get pods -l cnpg.io/cluster=ops-records-pg,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		return []byte(f.primary), nil
	case aipG14Exec:
		b, _ := io.ReadAll(stdin)
		script := string(b)
		f.scripts = append(f.scripts, script)
		switch {
		case strings.HasPrefix(script, "BEGIN;\nINSERT INTO ops.incidents "):
			if !f.psqlFails || f.written {
				in, sig := aipG14IncidentRE.FindStringSubmatch(script), aipG14SignalRE.FindStringSubmatch(script)
				if in == nil || sig == nil {
					return nil, fmt.Errorf("ERROR: the fake reads no incident and signal in %q", script)
				}
				sev, _ := strconv.Atoi(in[3])
				f.incident, f.org, f.signal, f.severity, f.setBy, f.state = in[1], strings.ReplaceAll(in[2], "''", "'"), sig[1], sev, in[4], in[5]
				if sig[2] != in[2] || sig[3] != in[1] {
					return nil, fmt.Errorf("ERROR: the signal %v is not of the incident %v", sig[1:], in[1:])
				}
			}
			if f.psqlFails {
				return nil, fmt.Errorf("[%s] error: unexpected EOF", r.ID)
			}
			return nil, nil
		case strings.HasPrefix(script, "SELECT id FROM ops.incidents WHERE id = "):
			if f.incident != "" && strings.Contains(script, f.incident) {
				return []byte(f.incident + "\n"), nil
			}
			return []byte("\n"), nil
		case strings.HasPrefix(script, "BEGIN;\nUPDATE ops.signals "):
			f.state = "resolved"
			return nil, nil
		}
		return nil, fmt.Errorf("ERROR: unexpected script %q", script)
	default:
		return nil, fmt.Errorf("unexpected kubectl %q", got)
	}
}

// aipG14Good is a Sovereign where every clause holds: the menu lists the
// candidate, the lists answer, the policy names the operations Organization
// and one primary runs.
func aipG14Good() *aipG14Fake {
	return &aipG14Fake{
		policy:  `{"operationsOrganization": "agents", "judges": {"triage": {"deadlineSeconds": 30}}}`,
		primary: "ops-records-pg-1",
	}
}

var aipG14Now = time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)

// aipG14Run runs check AIP-G14 the way the runner does, with the console
// session "owner" and the deployment dep-1. It fails the test unless the check
// passed (want is empty) or failed with a reason that holds want.
func aipG14Run(t *testing.T, f *aipG14Fake, cc *CheckContext, want string) *runner {
	t.Helper()
	if cc == nil {
		cc = &CheckContext{Regions: twoRegions(), API: api.New(f.server(t).URL, "owner"), Deploy: &DeploymentInfo{ID: "dep-1"}}
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := aipG14Check{kubectl: f.kubectl, now: func() time.Time { return aipG14Now }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cancel = cancel
	r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, cc, true)
	if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
		t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
	}
	return r
}

// aipG14Cleaned fails the test unless the check sent one cleanup exactly when
// the seed was written, as its last script, clearing the seeded signal and
// resolving the seeded incident; a seed that was not written gets none.
func aipG14Cleaned(t *testing.T, f *aipG14Fake) {
	t.Helper()
	cleanups, last := 0, ""
	for _, s := range f.scripts {
		if strings.HasPrefix(s, "BEGIN;\nUPDATE ops.signals ") {
			cleanups++
		}
		last = s
	}
	seeded := f.incident != ""
	if want := map[bool]int{true: 1, false: 0}[seeded]; cleanups != want {
		t.Fatalf("seeded %v, %d cleanups; want %d", seeded, cleanups, want)
	}
	if seeded && (!strings.HasPrefix(last, "BEGIN;\nUPDATE ops.signals SET state = 'cleared' WHERE id = '"+f.signal+"';") ||
		!strings.Contains(last, "UPDATE ops.incidents SET state = 'resolved', resolved_at = now() WHERE id = '"+f.incident+"' AND state <> 'resolved';")) {
		t.Errorf("the last script %q does not clear the signal %s and resolve the incident %s", last, f.signal, f.incident)
	}
}

// TestAipG14Check: with every clause true the check passes in eight steps. It
// reads the menu and both lists, writes the incident and its signal in the
// policy's operations Organization in the first region, reads the incident,
// sets its severity, reads the open list, resolves it and cleans up.
func TestAipG14Check(t *testing.T) {
	f := aipG14Good()
	r := aipG14Run(t, f, nil, "")
	if n := len(r.run.Steps); n != 8 {
		t.Errorf("%d steps, want 8", n)
	}
	one := "/api/v1/ops/incidents/" + f.incident
	want := strings.Join([]string{
		"GET " + aipG14Menu + "  owner",
		"GET /api/v1/ops/incidents?limit=200  owner",
		"GET /api/v1/ops/judgements?limit=200  owner",
		"GET " + one + "  owner",
		"POST " + one + `/actions {"action":"set_severity","severity":1} owner`,
		"GET /api/v1/ops/incidents?state=open&limit=200  owner",
		"POST " + one + `/actions {"action":"resolve"} owner`,
	}, "|")
	if got := strings.Join(f.calls, "|"); got != want {
		t.Errorf("calls %q, want %q", got, want)
	}
	if !strings.HasPrefix(f.incident, "INC-") || !aipG14IDRE.MatchString(f.incident[4:]) || !aipG14IDRE.MatchString(f.signal) {
		t.Errorf("incident %q and signal %q are no identifiers of the schema", f.incident, f.signal)
	}
	if f.org != "agents" {
		t.Errorf("the seed wrote the Organization %q, want the policy's agents", f.org)
	}
	if len(f.scripts) != 2 {
		t.Errorf("%d scripts, want the seed and the cleanup: %q", len(f.scripts), f.scripts)
	}
	aipG14Cleaned(t, f)
	if got := strings.Join(f.regions, " "); strings.Trim(strings.ReplaceAll(got, "region-a", ""), " ") != "" {
		t.Errorf("kubectl ran in %q, want only region-a", got)
	}
	ev := r.run.Steps[3].Evidence
	if ev["incident"] != f.incident || ev["signal"] != f.signal || ev["organization"] != "agents" || ev["primary"] != "ops-records-pg-1" {
		t.Errorf("evidence of the seed %v", ev)
	}
}

// TestAipG14CheckFails: each clause false fails the check with its reason, and
// whatever fails after the seed, the seeded incident is cleaned up.
func TestAipG14CheckFails(t *testing.T) {
	code := func(key string, c int, body string) func(f *aipG14Fake) {
		return func(f *aipG14Fake) {
			f.codes, f.bodies = map[string]int{key: c}, map[string]string{key: body}
		}
	}
	body := func(key, b string) func(f *aipG14Fake) {
		return func(f *aipG14Fake) { f.bodies = map[string]string{key: b} }
	}
	alter := func(key string, fn func(v *aipG14View)) func(f *aipG14Fake) {
		return func(f *aipG14Fake) {
			f.alter = func(k string, v *aipG14View) {
				if k == key {
					fn(v)
				}
			}
		}
	}
	for _, tc := range []struct {
		name, want string
		change     func(f *aipG14Fake)
	}{
		{"release unread", "helmrelease flux-system/bp-ops-records: [region-a] kubectl", func(f *aipG14Fake) {
			f.release = `Error from server (Forbidden): helmreleases.helm.toolkit.fluxcd.io "bp-ops-records" is forbidden`
		}},
		{"no menu candidate", "the menu lists no candidate bp-ops-records among 1 entries",
			body("menu", `{"entries": [{"id": "bp-wordpress", "source": "blueprint", "defaultRoute": "/apps/bp-wordpress"}]}`)},
		{"another route", `has source "blueprint" and route "/operations", want blueprint and /ops`,
			body("menu", `{"entries": [{"id": "bp-ops-records", "source": "blueprint", "defaultRoute": "/operations"}]}`)},
		{"another source", `has source "page" and route "/ops"`,
			body("menu", `{"entries": [{"id": "bp-ops-records", "source": "page", "defaultRoute": "/ops"}]}`)},
		{"menu refused", `sidebar-entries answered 401 "unauthenticated", want 200`, code("menu", http.StatusUnauthorized, `{"error": "unauthenticated"}`)},
		{"records unreachable", `GET /api/v1/ops/incidents?limit=200 answered 502 "ops-records-unavailable", want 200`,
			code("list", http.StatusBadGateway, `{"error": "ops-records-unavailable"}`)},
		{"list items null", "GET /api/v1/ops/incidents?limit=200 answered no list items", body("list", `{"items": null}`)},
		{"list no record", "GET /api/v1/ops/incidents?limit=200 answered 200 with what is not the record", body("list", `<html>console</html>`)},
		{"judgements no items", "GET /api/v1/ops/judgements?limit=200 answered no list items", body("judgements", `{}`)},
		{"judgement empty outcome", `lists a judgement "J-9" with the outcome "", which is no outcome`,
			body("judgements", `{"items": [{"id": "J-1", "outcome": "applied"}, {"id": "J-9", "outcome": ""}]}`)},
		{"judgement no id", `lists a judgement "" with the outcome "timeout"`, body("judgements", `{"items": [{"outcome": "timeout"}]}`)},
		{"policy without organization", "names no operations Organization", func(f *aipG14Fake) { f.policy = `{"judges": []}` }},
		{"policy unread", `configmap ops-records/ops-records-policy: [region-a] configmaps "ops-records-policy" is forbidden`, func(f *aipG14Fake) { f.policy = "" }},
		{"no primary", "the running primary of cluster ops-records/ops-records-pg: pods []", func(f *aipG14Fake) { f.primary = "" }},
		{"two primaries", "pods [ops-records-pg-1 ops-records-pg-2]", func(f *aipG14Fake) { f.primary = "ops-records-pg-1 ops-records-pg-2" }},
		{"seed not written", "writing the incident and its signal: [region-a] error: unexpected EOF", func(f *aipG14Fake) { f.psqlFails = true }},
		{"seed written, exec failed", "writing the incident and its signal", func(f *aipG14Fake) { f.psqlFails, f.written = true, true }},
		{"detail refused", `answered 404 "not_found", want 200`, code("detail", http.StatusNotFound, `{"error": "not_found"}`)},
		{"detail of another incident", "the answer is the incident \"INC-0000000000000000000000000A\"",
			alter("detail", func(v *aipG14View) { v.ID = "INC-0000000000000000000000000A" })},
		{"detail of another organization", `of "acme", want`, alter("detail", func(v *aipG14View) { v.Organization = "acme" })},
		{"detail without the signal", "the incident lists 0 signals, want only", alter("detail", func(v *aipG14View) { v.Signals = nil })},
		{"detail signal of another incident", "the incident lists 1 signals, want only",
			alter("detail", func(v *aipG14View) { v.Signals[0].IncidentID = "INC-0000000000000000000000000A" })},
		{"detail merged", `the incident is "open" (merged into "INC-0000000000000000000000000A"), want open and not merged`,
			alter("detail", func(v *aipG14View) { v.ParentID = "INC-0000000000000000000000000A" })},
		{"detail at another severity", `the incident is at severity 2 set by "rules", want 4 set by rules`, alter("detail", func(v *aipG14View) { v.Severity = 2 })},
		{"set severity refused", `answered 409 "invalid_state", want 200`,
			code("severity", http.StatusConflict, `{"error": "invalid_state", "detail": "the incident is resolved"}`)},
		{"severity still by the rules", `the incident is at severity 1 set by "rules", want 1 set by person`,
			alter("severity", func(v *aipG14View) { v.SeveritySetBy = "rules" })},
		{"severity not changed", `the incident is at severity 4 set by "person", want 1 set by person`,
			alter("severity", func(v *aipG14View) { v.Severity = 4 })},
		{"no timeline entry", "the timeline (1 entries) has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events = v.Events[:1] })},
		{"timeline entry by an agent", "has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events[len(v.Events)-1].ActorKind = "agent" })},
		{"timeline entry of another change", "has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events[len(v.Events)-1].Data = json.RawMessage(`{"from": 4, "to": 2}`) })},
		{"timeline entry without data", "has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events[len(v.Events)-1].Data = nil })},
		{"timeline entry without from", "has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events[len(v.Events)-1].Data = json.RawMessage(`{"to": 1}`) })},
		{"timeline entry without to", "has no entry severity by a person from 4 to 1",
			alter("severity", func(v *aipG14View) { v.Events[len(v.Events)-1].Data = json.RawMessage(`{"from": 4}`) })},
		{"open list misses it", "the open incidents (2) do not list", alter("open", func(v *aipG14View) { v.ID = "INC-0000000000000000000000000B" })},
		{"open list stale", "at severity 4, want open at 1", alter("open", func(v *aipG14View) { v.Severity = 4 })},
		{"open list mitigated", "mitigated at severity 1, want open at 1", alter("open", func(v *aipG14View) { v.State = "mitigated" })},
		{"open list refused", `answered 503 "ops-records-unconfigured", want 200`, code("open", http.StatusServiceUnavailable, `{"error": "ops-records-unconfigured"}`)},
		{"resolve answers open", `the incident is "open" (merged into ""), want resolved and not merged`,
			alter("resolve", func(v *aipG14View) { v.State = "open" })},
		{"resolve refused", `answered 409 "invalid_state", want 200`,
			code("resolve", http.StatusConflict, `{"error": "invalid_state", "detail": "the incident was merged into INC-0000000000000000000000000A; act on that one"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := aipG14Good()
			tc.change(f)
			aipG14Run(t, f, nil, tc.want)
			aipG14Cleaned(t, f)
		})
	}
}

// TestAipG14SeedMatchesMigration holds the seed and the cleanup the check
// writes against the tables of the migration: every column exists, every
// required column is written, every column CHECK holds and the incident's state
// agrees with its resolved_at. A script the database would refuse fails here,
// not on a Sovereign.
func TestAipG14SeedMatchesMigration(t *testing.T) {
	f := aipG14Good()
	aipG14Run(t, f, nil, "")
	if len(f.scripts) != 2 {
		t.Fatalf("%d scripts, want the seed and the cleanup: %q", len(f.scripts), f.scripts)
	}
	seed, cleanup := f.scripts[0], f.scripts[1]
	for _, s := range f.scripts {
		if !strings.HasPrefix(s, "BEGIN;\n") || !strings.HasSuffix(s, "COMMIT;\n") {
			t.Errorf("the script is not one transaction:\n%s", s)
		}
	}
	raw, err := os.ReadFile("../../../../../products/ops-records/internal/store/migrations/0001_ops_records.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	tables := aipG10Tables(t, string(raw))
	insert := regexp.MustCompile(`INSERT INTO (ops\.\w+) \(([^)]*)\) VALUES \((.*)\);`)
	value := regexp.MustCompile(`'(?:[^']|'')*'|[^,\s][^,]*`)
	count := map[string]int{}
	for _, m := range insert.FindAllStringSubmatch(seed, -1) {
		cols, ok := tables[m[1]]
		if !ok {
			t.Errorf("the seed writes %s; the migration has no such table", m[1])
			continue
		}
		count[m[1]]++
		names, values := strings.Split(m[2], ", "), value.FindAllString(m[3], -1)
		if len(names) != len(values) {
			t.Errorf("%s: %d columns, %d values in %s", m[1], len(names), len(values), m[0])
			continue
		}
		row := map[string]string{}
		for i, n := range names {
			row[n] = values[i]
		}
		for _, n := range names {
			if col, ok := cols[n]; !ok {
				t.Errorf("%s has no column %s", m[1], n)
			} else if msg := aipG10Holds(col, n, row); msg != "" {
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
	if count["ops.incidents"] != 1 || count["ops.signals"] != 1 {
		t.Errorf("the seed writes %v; want one incident and one signal", count)
	}

	update := regexp.MustCompile(`UPDATE (ops\.\w+) SET (.+?) WHERE (\w+) = '[^']*'(?: AND (\w+) <> '[^']*')?;`)
	set := regexp.MustCompile(`^(\w+) = (.+)$`)
	updates := 0
	for _, m := range update.FindAllStringSubmatch(cleanup, -1) {
		updates++
		cols, ok := tables[m[1]]
		if !ok {
			t.Errorf("the cleanup writes %s; the migration has no such table", m[1])
			continue
		}
		for _, n := range m[3:] {
			if _, ok := cols[n]; n != "" && !ok {
				t.Errorf("the cleanup names %s.%s; the migration has no such column", m[1], n)
			}
		}
		row := map[string]string{}
		for _, pair := range strings.Split(m[2], ", ") {
			p := set.FindStringSubmatch(pair)
			if p == nil {
				t.Errorf("the cleanup sets %q, which this test cannot read", pair)
				continue
			}
			row[p[1]] = p[2]
		}
		for n, v := range row {
			if col, ok := cols[n]; !ok {
				t.Errorf("the cleanup sets %s.%s; the migration has no such column", m[1], n)
			} else if msg := aipG10Holds(col, n, row); msg != "" {
				t.Errorf("%s.%s = %s: %s", m[1], n, v, msg)
			}
		}
		if m[1] == "ops.incidents" && (row["state"] == "'resolved'") != (row["resolved_at"] != "" && row["resolved_at"] != "NULL") {
			t.Errorf("ops.incidents: the cleanup sets state %s with resolved_at %q", row["state"], row["resolved_at"])
		}
	}
	if updates != 2 || strings.Count(cleanup, "UPDATE ") != 2 {
		t.Errorf("the cleanup %q runs %d UPDATEs this test reads; want the signal's and the incident's", cleanup, updates)
	}
}

// TestAipG14Stopped: a run stopped after the seed was written still clears the
// signal and resolves the incident it wrote; the cleanup does not inherit the
// stop.
func TestAipG14Stopped(t *testing.T) {
	f := aipG14Good()
	f.cancelAt = "detail"
	aipG14Run(t, f, nil, "context canceled")
	if f.incident == "" {
		t.Fatal("the run stopped before the seed was written")
	}
	aipG14Cleaned(t, f)
}

// TestAipG14QuotedOrganization: an operations Organization holding a quote is
// written as one SQL literal and read back as itself.
func TestAipG14QuotedOrganization(t *testing.T) {
	f := aipG14Good()
	f.policy = `{"operationsOrganization": "o'hara", "judges": {"triage": {"deadlineSeconds": 30}}}`
	aipG14Run(t, f, nil, "")
	if f.org != "o'hara" || len(f.scripts) == 0 || strings.Count(f.scripts[0], "'o''hara'") != 2 {
		t.Errorf("the seed wrote the Organization %q; want o'hara as 'o''hara' in both rows", f.org)
	}
	aipG14Cleaned(t, f)
}

// TestAipG14NoRun: a run without a console address, a deployment or a region
// fails before any call, and a Sovereign without the HelmRelease
// flux-system/bp-ops-records is SKIP after that one read, with no call made.
func TestAipG14NoRun(t *testing.T) {
	t.Run("not installed", func(t *testing.T) {
		f := aipG14Good()
		f.release = "missing"
		r := aipG14Run(t, f, nil, "the HelmRelease flux-system/bp-ops-records is not installed in region region-a")
		if res := r.run.Checks[0]; res.Status != Skip {
			t.Errorf("status %s, want SKIP", res.Status)
		}
		if len(r.run.Steps) != 1 || r.run.Steps[0].Status != Skip || r.run.Steps[0].ID != "AIP-G14.1" {
			t.Errorf("steps %+v, want the one SKIP step AIP-G14.1", r.run.Steps)
		}
		if len(f.calls) != 0 || len(f.scripts) != 0 || strings.Join(f.regions, " ") != "region-a" {
			t.Errorf("calls %q, scripts %q and kubectl in %q, want only the read of the release in region-a", f.calls, f.scripts, f.regions)
		}
	})
	for _, tc := range []struct {
		name, want string
		cc         func(url string) *CheckContext
	}{
		{"no console", "the run has no console address", func(string) *CheckContext {
			return &CheckContext{Regions: twoRegions(), Deploy: &DeploymentInfo{ID: "dep-1"}}
		}},
		{"no deployment", "the run has no deployment id", func(url string) *CheckContext {
			return &CheckContext{Regions: twoRegions(), API: api.New(url, "owner"), Deploy: &DeploymentInfo{}}
		}},
		{"no region", "the run has no region", func(url string) *CheckContext {
			return &CheckContext{API: api.New(url, "owner"), Deploy: &DeploymentInfo{ID: "dep-1"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := aipG14Good()
			aipG14Run(t, f, tc.cc(f.server(t).URL), tc.want)
			if len(f.calls) != 0 || len(f.regions) != 0 {
				t.Errorf("calls %q and kubectl in %q, want none", f.calls, f.regions)
			}
		})
	}
}
