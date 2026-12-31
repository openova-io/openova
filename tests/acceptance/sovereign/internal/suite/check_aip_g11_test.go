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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	// g11Minted begins every token the fake console mints, before the agent it
	// is for; the record must never hold it.
	g11Minted = "minted-for-conformance"
	g11Ready  = `jsonpath={range .status.conditions[?(@.type=="Ready")]}{.status}|{.reason}|{.message}{end}`
)

// g11Names are the agents bp-agents-service-management installs, written
// apart from aipG11Agents.
var g11Names = []string{"correlator", "investigator", "scribe"}

// g11Agent is one agent of the world: its Ready condition, how the agent
// runtime answers its turn, and how agent-eval ends for its set.
type g11Agent struct {
	missing  int    // kubectl answers NotFound this many times first
	notReady int    // then the Agent is not Ready this many times
	ready    string // then this Ready condition
	status   int    // the HTTP status of SendMessage; 0 is 200
	state    string // the state the turn ends in
	code     int    // the exit code of agent-eval for the set
	out      string // what agent-eval wrote
	evalErr  error  // agent-eval did not run
}

// g11World is the world of checks AIP-G22 and AIP-G11: the Agents, the mint,
// the forward, the agent runtime, the build and the runs of agent-eval.
type g11World struct {
	mu        sync.Mutex
	agents    map[string]*g11Agent
	mintErr   error
	forwarded error
	buildErr  error
	noAPI     bool
	noRegion  bool
	noRoot    bool
	renewErr  error         // every mint after the first of each agent fails with this
	renew     time.Duration // how often the token is minted again; 0 is aipG11Renew
	until     int           // agent-eval runs once the token was minted this many times
	hangs     string        // every mint after the first of this agent answers only when its context ends

	mints  int            // calls of the mint
	sends  map[string]int // SendMessage calls per agent
	evals  map[string]int // agent-eval runs per agent
	builds int
	stops  int
	bin    string   // the file agent-eval was built into
	dirs   []string // the folders agent-eval was built in
	bad    []string // calls the world refused for a wrong field
}

func newG11World() *g11World {
	w := &g11World{agents: map[string]*g11Agent{}, sends: map[string]int{}, evals: map[string]int{}}
	for _, name := range g11Names {
		w.agents[name] = &g11Agent{ready: "True|Ready|the agent is ready", state: aipG08Completed,
			out: "PASS 001-a.json: 3 of 3 runs accepted\nthe set passed: 22 of 22 cases\n"}
	}
	return w
}

// a2a is the agent runtime: one turn per agent, with the token minted
// for the agent that is asked.
func (w *g11World) a2a(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	name, _ := strings.CutPrefix(r.URL.Path, "/agents/conformance/")
	a := w.agents[name]
	if a == nil || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+g11Minted+"-"+name ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("A2A-Version") != "1.0" || r.Header.Get("X-User-Id") != aipG08User {
		w.bad = append(w.bad, fmt.Sprintf("%s %s %v", r.Method, r.URL.Path, r.Header))
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  struct {
			Message struct {
				MessageID string `json:"messageId"`
				Role      string `json:"role"`
				Parts     []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	m := req.Params.Message
	if err != nil || req.JSONRPC != "2.0" || req.ID == "" || req.Method != "SendMessage" ||
		m.MessageID == "" || m.Role != "ROLE_USER" || len(m.Parts) != 1 || m.Parts[0].Text != "conformance: answer one turn" {
		w.bad = append(w.bad, fmt.Sprintf("%s %+v (%v)", req.Method, req.Params, err))
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	w.sends[name]++
	if a.status != 0 {
		rw.WriteHeader(a.status)
		return
	}
	text := func(s string) []any { return []any{map[string]any{"text": s}} }
	task := map[string]any{"id": "task-" + name, "contextId": "ctx-" + name,
		"status":    map[string]any{"state": a.state, "message": map[string]any{"messageId": "m-2", "role": "ROLE_AGENT", "parts": text("status of " + name)}},
		"artifacts": []any{map[string]any{"artifactId": "a-1", "parts": text("answer of " + name)}}}
	_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"task": task}})
}

// run runs check id against the world and returns the record.
func (w *g11World) run(t *testing.T, id string) *Run {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(w.a2a))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	root := t.TempDir()
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		line := strings.Join(args, " ")
		for _, name := range g11Names {
			if line != "-n conformance get agents.api.kagent.dev "+name+" -o "+g11Ready {
				continue
			}
			a := w.agents[name]
			switch {
			case a.missing > 0:
				a.missing--
				return nil, fmt.Errorf(`Error from server (NotFound): agents.api.kagent.dev %q not found`, name)
			case a.notReady > 0:
				a.notReady--
				return []byte("False|Reconciling|the deployment " + name + " has no ready replica"), nil
			}
			return []byte(a.ready), nil
		}
		w.bad = append(w.bad, "kubectl "+line)
		return nil, fmt.Errorf("unexpected kubectl %s", line)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "conformance" || svc != "kagent-controller" || port != 8083 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		if w.forwarded != nil {
			return "", nil, w.forwarded
		}
		return addr, func() { w.mu.Lock(); w.stops++; w.mu.Unlock() }, nil
	}
	mint := func(ctx context.Context, cc *CheckContext, r kube.Region, agent string) (string, error) {
		if cc.API == nil || r.ID != "region-a" || !slices.Contains(g11Names, agent) {
			return "", errors.New("a mint of another run")
		}
		w.mu.Lock()
		hangs := agent == w.hangs && w.mints >= len(g11Names)
		w.mu.Unlock()
		if hangs {
			<-ctx.Done()
			return "", ctx.Err()
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.mints++
		switch {
		case w.mints <= len(g11Names):
			return g11Minted + "-" + agent, w.mintErr
		case w.renewErr != nil:
			return "", w.renewErr
		}
		return fmt.Sprintf("%s-%s-%d", g11Minted, agent, w.mints), nil
	}
	build := func(_ context.Context, got, bin string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.builds++
		if got != root || filepath.Base(bin) != "agent-eval" {
			w.bad = append(w.bad, "build "+got+" "+bin)
		}
		w.bin, w.dirs = bin, append(w.dirs, filepath.Dir(bin))
		return w.buildErr
	}
	eval := func(_ context.Context, bin string, args ...string) (int, string, error) {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			w.mu.Lock()
			minted := w.mints
			w.mu.Unlock()
			if minted >= w.until {
				break
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(args) != 8 || bin != w.bin || filepath.Dir(args[5]) != filepath.Dir(bin) {
			w.bad = append(w.bad, "agent-eval "+bin+" "+strings.Join(args, " "))
			return 2, "", nil
		}
		held, err := os.ReadFile(args[5])
		info, serr := os.Stat(args[5])
		if err != nil || serr != nil || !strings.HasPrefix(string(held), g11Minted+"-"+filepath.Base(args[1])) || info.Mode().Perm() != 0o600 {
			w.bad = append(w.bad, fmt.Sprintf("the token file %s is not the token minted for the agent alone with mode 0600 (%v, %v)", args[5], err, serr))
		}
		for _, name := range g11Names {
			want := []string{"--run", filepath.Join(root, "products", "agents-service-management", "evals", name),
				"--url", "http://" + addr + "/agents/conformance/" + name, "--token-file", args[5], "--user", "catalyst-conformance"}
			if slices.Equal(args, want) {
				w.evals[name]++
				a := w.agents[name]
				return a.code, a.out, a.evalErr
			}
		}
		w.bad = append(w.bad, "agent-eval "+strings.Join(args, " "))
		return 2, "", nil
	}
	a2a := aipG08Check{kubectl: kubectl, forward: forward, mint: mint, http: &http.Client{Timeout: 5 * time.Second},
		wait: 300 * time.Millisecond, every: 5 * time.Millisecond, tries: 4}
	var c Check = aipG22Check{a2a: a2a}
	if id == aipG11ID {
		c = aipG11Check{a2a: a2a, build: build, eval: eval, renew: w.renew}
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{RepoRoot: root, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}, API: &api.Client{Base: "http://console.test"}}
	if w.noAPI {
		cc.API = &api.Client{}
	}
	if w.noRegion {
		cc.Regions = nil
	}
	if w.noRoot {
		cc.RepoRoot = ""
	}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(id, StateRequired, "cloud")}}, []Check{c}, cc, true)
	return r.run
}

// g11Common is what every case of both checks must hold: the world refused
// no call, the forward was stopped as often as it was opened, and the record
// does not hold the token.
func g11Common(t *testing.T, name string, w *g11World, run *Run, stops int) {
	t.Helper()
	if w.stops != stops {
		t.Errorf("%s: the forward was stopped %d times; want %d", name, w.stops, stops)
	}
	if len(w.bad) > 0 {
		t.Errorf("%s: the world refused %q", name, w.bad)
	}
	record, err := json.Marshal(run)
	if err != nil || strings.Contains(string(record), g11Minted) {
		t.Errorf("%s: the record holds the agent token (%v)", name, err)
	}
}

// g11Step is the step id of the run, or nil.
func g11Step(run *Run, id string) *Step {
	for _, s := range run.Steps {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func TestAIPG22Check(t *testing.T) {
	for _, c := range []struct {
		name  string
		mut   func(w *g11World)
		want  string // "" is PASS
		sends int    // SendMessage calls of the three agents
		stops int
	}{
		{"every agent completes a turn", func(*g11World) {}, "", 3, 1},
		{"the scribe is not found at first", func(w *g11World) { w.agents["scribe"].missing = 3 }, "", 3, 1},
		{"the investigator is not Ready at first", func(w *g11World) { w.agents["investigator"].missing, w.agents["investigator"].notReady = 1, 3 }, "", 3, 1},
		{"the scribe is never found", func(w *g11World) { w.agents["scribe"].missing = 1 << 30 },
			`the Agent conformance/scribe is not Ready: timed out after 300ms; last observed: Error from server (NotFound): agents.api.kagent.dev "scribe" not found`, 0, 0},
		{"the correlator never becomes Ready", func(w *g11World) { w.agents["correlator"].notReady = 1 << 30 },
			"the Agent conformance/correlator is not Ready: timed out after 300ms; last observed: Ready False (Reconciling): the deployment correlator has no ready replica", 0, 0},
		{"the investigator has no Ready condition", func(w *g11World) { w.agents["investigator"].ready = "" },
			"the Agent conformance/investigator is not Ready: timed out after 300ms; last observed: the Agent has no Ready condition", 0, 0},
		{"the run has no region", func(w *g11World) { w.noRegion = true }, "the run has no region", 0, 0},
		{"the run has no console address", func(w *g11World) { w.noAPI = true }, "the run has no console address, which mints the agent token", 0, 0},
		{"the token cannot be minted", func(w *g11World) { w.mintErr = errors.New("the console answered 403") }, "the agent token of correlator: the console answered 403", 0, 0},
		{"the forward fails", func(w *g11World) { w.forwarded = errors.New("no Pod of the Service") }, "no Pod of the Service", 0, 0},
		{"the turn of the investigator fails", func(w *g11World) { w.agents["investigator"].state = aipG08Failed },
			`the turn of investigator ended TASK_STATE_FAILED (task task-investigator): "status of investigator"`, 3, 1},
		{"the agent runtime answers the correlator 500", func(w *g11World) { w.agents["correlator"].status = http.StatusInternalServerError },
			"A2A SendMessage: HTTP 500", 3, 1},
	} {
		w := newG11World()
		c.mut(w)
		run := w.run(t, aipG22ID)
		got := run.Checks[0]
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if n := w.sends["correlator"] + w.sends["investigator"] + w.sends["scribe"]; n != c.sends {
			t.Errorf("%s: SendMessage was called %d times (%v); want %d", c.name, n, w.sends, c.sends)
		}
		g11Common(t, c.name, w, run, c.stops)
		if c.want != "" {
			continue
		}
		for i, name := range g11Names {
			s := g11Step(run, fmt.Sprintf("%s.%d", aipG22ID, 4+i))
			if s == nil || s.Status != Pass || s.Evidence["answer"] != "answer of "+name || s.Evidence["state"] != aipG08Completed || s.Evidence["task"] != "task-"+name {
				t.Errorf("%s: the step of the turn of %s is %+v", c.name, name, s)
			}
		}
	}
}

func TestAIPG11Check(t *testing.T) {
	for _, c := range []struct {
		name   string
		mut    func(w *g11World)
		want   string // "" is PASS
		builds int
		evals  [3]int // agent-eval runs for the correlator, the investigator and the scribe
		stops  int
	}{
		{"every agent passes its set", func(*g11World) {}, "", 1, [3]int{1, 1, 1}, 1},
		{"the run has no region", func(w *g11World) { w.noRegion = true }, "the run has no region", 0, [3]int{}, 0},
		{"the run has no console address", func(w *g11World) { w.noAPI = true }, "the run has no console address, which mints the agent token", 0, [3]int{}, 0},
		{"the run has no checkout", func(w *g11World) { w.noRoot = true }, "the run has no checkout of the tree to build agent-eval from and read the evaluation sets", 0, [3]int{}, 0},
		{"agent-eval does not build", func(w *g11World) {
			w.buildErr = errors.New("go build ./cmd/agent-eval in tools/guards: exit status 1: undefined: x")
		},
			"go build ./cmd/agent-eval in tools/guards: exit status 1: undefined: x", 1, [3]int{}, 0},
		{"the scribe is never found", func(w *g11World) { w.agents["scribe"].missing = 1 << 30 }, "the Agent conformance/scribe is not Ready", 1, [3]int{}, 0},
		{"the token cannot be minted", func(w *g11World) { w.mintErr = errors.New("the console answered 403") }, "the agent token of correlator: the console answered 403", 1, [3]int{}, 0},
		{"the forward fails", func(w *g11World) { w.forwarded = errors.New("no Pod of the Service") }, "no Pod of the Service", 1, [3]int{}, 0},
		{"the investigator fails its set", func(w *g11World) {
			w.agents["investigator"].code, w.agents["investigator"].out = 1, "FAIL 004-b.json: 1 of 3 runs accepted\nthe set failed: 18 of 22 cases passed\n"
		}, "agent-eval --run exited 1 for the investigator: the set failed: 18 of 22 cases passed", 1, [3]int{1, 1, 1}, 1},
		{"agent-eval refuses the command line for the correlator", func(w *g11World) {
			w.agents["correlator"].code, w.agents["correlator"].out = 2, "agent-eval: --url is required with --run\n"
		}, "agent-eval --run exited 2 for the correlator: agent-eval: --url is required with --run", 1, [3]int{1, 1, 1}, 1},
		{"agent-eval writes nothing and fails for the scribe", func(w *g11World) { w.agents["scribe"].code, w.agents["scribe"].out = 1, "" },
			"agent-eval --run exited 1 for the scribe: (no output)", 1, [3]int{1, 1, 1}, 1},
		{"agent-eval does not run for the scribe", func(w *g11World) {
			w.agents["scribe"].evalErr = errors.New("agent-eval did not run: permission denied")
		},
			"agent-eval did not run: permission denied", 1, [3]int{1, 1, 1}, 1},
	} {
		w := newG11World()
		c.mut(w)
		run := w.run(t, aipG11ID)
		got := run.Checks[0]
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if w.builds != c.builds {
			t.Errorf("%s: agent-eval was built %d times; want %d", c.name, w.builds, c.builds)
		}
		if n := [3]int{w.evals["correlator"], w.evals["investigator"], w.evals["scribe"]}; n != c.evals {
			t.Errorf("%s: agent-eval ran %v times; want %v", c.name, n, c.evals)
		}
		if n := w.sends["correlator"] + w.sends["investigator"] + w.sends["scribe"]; n != 0 {
			t.Errorf("%s: the check sent the agents %d turns itself; want none", c.name, n)
		}
		for _, d := range w.dirs {
			if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: the folder %s of agent-eval and the token is left (%v)", c.name, d, err)
			}
		}
		g11Common(t, c.name, w, run, c.stops)
		if c.want != "" {
			continue
		}
		for i, name := range g11Names {
			s := g11Step(run, fmt.Sprintf("%s.%d", aipG11ID, 5+i))
			if s == nil || s.Status != Pass || s.Evidence["exit"] != 0 || s.Evidence["result"] != "the set passed: 22 of 22 cases" ||
				s.Evidence["set"] != "products/agents-service-management/evals/"+name {
				t.Errorf("%s: the step of the set of %s is %+v", c.name, name, s)
			}
		}
	}

	// A token lives 30 minutes: the check mints it again while agent-eval
	// runs, and never once the check ended.
	w := newG11World()
	w.renew, w.until = time.Millisecond, 40
	run := w.run(t, aipG11ID)
	w.mu.Lock()
	during := w.mints
	w.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	w.mu.Lock()
	after := w.mints
	w.mu.Unlock()
	if got := run.Checks[0]; got.Status != Pass {
		t.Errorf("the token is renewed: %s %q; want PASS", got.Status, got.Reason)
	}
	if during < 40 || after != during {
		t.Errorf("the token is renewed: minted %d times by the end of the check and %d after; want at least 40 and no more after", during, after)
	}
	for i, name := range g11Names {
		var renewed int
		if s := g11Step(run, fmt.Sprintf("%s.%d", aipG11ID, 5+i)); s != nil {
			renewed, _ = s.Evidence["token_renewals"].(int)
		}
		if renewed < 1 {
			t.Errorf("the token is renewed: the step of the set of %s records %d renewals; want at least 1", name, renewed)
		}
	}
	for _, d := range w.dirs {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the token is renewed: the folder %s of agent-eval and the token is left (%v)", d, err)
		}
	}
	g11Common(t, "the token is renewed", w, run, 1)

	// A renewal that failed is named next to the set that failed.
	w = newG11World()
	w.renew, w.until, w.renewErr = time.Millisecond, 40, errors.New("the console answered 503")
	w.agents["correlator"].code, w.agents["correlator"].out = 1, "FAIL 001-a.json: 0 of 3 runs accepted\nthe set failed: 0 of 22 cases passed\n"
	run = w.run(t, aipG11ID)
	want := "agent-eval --run exited 1 for the correlator: the set failed: 0 of 22 cases passed; the agent token could not be renewed: the console answered 503"
	if got := run.Checks[0]; got.Status == Pass || !strings.Contains(got.Reason, want) {
		t.Errorf("a renewal fails: %s %q; want a reason that holds %q", got.Status, got.Reason, want)
	}
	g11Common(t, "a renewal fails", w, run, 1)

	// One goroutine renews every token: the first agent's mint that hangs does
	// not keep the others from theirs.
	w = newG11World()
	w.renew, w.until, w.hangs = 3*time.Millisecond, 20, g11Names[0]
	run = w.run(t, aipG11ID)
	for i, name := range g11Names {
		renewed := -1
		if s := g11Step(run, fmt.Sprintf("%s.%d", aipG11ID, 5+i)); s != nil {
			renewed, _ = s.Evidence["token_renewals"].(int)
		}
		if renewed < 0 || (renewed == 0) != (name == w.hangs) {
			t.Errorf("a renewal hangs: the step of the set of %s records %d renewals; want none for %s and at least 1 for each other", name, renewed, w.hangs)
		}
	}
	g11Common(t, "a renewal hangs", w, run, 1)
}

// TestAIPG11AgentEval builds agent-eval from this tree as the check does and
// runs it as the check does: the three evaluation sets are where the check
// reads them and are valid, and the command line of aipG11Args reaches the
// agent at the check's URL with the bearer of the file and the check's
// caller. An agent that answers nothing fails the set with exit 1, never 2,
// a command line agent-eval refuses.
func TestAIPG11AgentEval(t *testing.T) {
	root, err := filepath.Abs("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-eval")
	if err := aipG11GoBuild(ctx, root, bin); err != nil {
		t.Fatal(err)
	}
	sets := filepath.Join(root, filepath.FromSlash(aipG11Evals))
	valid := regexp.MustCompile(`: (\d+) valid cases; the rules alone pass`)
	for _, name := range g11Names {
		code, out, err := aipG11Exec(ctx, bin, "--validate", filepath.Join(sets, name))
		var n int
		if m := valid.FindStringSubmatch(out); m != nil {
			n, _ = strconv.Atoi(m[1])
		}
		if err != nil || code != 0 || n < 20 {
			t.Errorf("agent-eval --validate of the set of %s: exit %d, %v, %d valid cases (at least 20): %s", name, code, err, n, out)
		}
	}
	var mu sync.Mutex
	asked, bad := 0, []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if r.URL.Path != "/agents/conformance/scribe" || r.Header.Get("Authorization") != "Bearer "+g11Minted || r.Header.Get("X-User-Id") != "catalyst-conformance" {
			bad = append(bad, r.URL.Path+" "+fmt.Sprint(r.Header))
		}
		rw.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	held := filepath.Join(dir, "bearer")
	if err := os.WriteFile(held, []byte(g11Minted), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, err := aipG11Exec(ctx, bin, aipG11Args(filepath.Join(sets, "scribe"), aipG11Base(strings.TrimPrefix(srv.URL, "http://"), "scribe"), held)...)
	if err != nil || code != 1 {
		t.Errorf("agent-eval --run against an agent that answers 503: exit %d, %v: %s; want exit 1", code, err, lastLine(out))
	}
	mu.Lock()
	defer mu.Unlock()
	if asked == 0 || len(bad) > 0 {
		t.Errorf("agent-eval --run asked %d times, %d with a wrong address, bearer or caller: %q", asked, len(bad), bad)
	}
}

// TestAIPG11Exec runs real programs: the exit code is in the result, what
// the program wrote is returned, and a program that does not exist is an
// error. The program is this test binary, which runs no test with -test.run
// '^$' and refuses a flag it does not know with exit 2.
func TestAIPG11Exec(t *testing.T) {
	ctx := context.Background()
	code, out, err := aipG11Exec(ctx, os.Args[0], "-test.run=^$")
	if err != nil || code != 0 || !strings.Contains(out, "PASS") {
		t.Errorf("a program that passes: exit %d, %v: %q", code, err, out)
	}
	code, out, err = aipG11Exec(ctx, os.Args[0], "-test.no-such-flag")
	if err != nil || code != 2 || !strings.Contains(out, "flag provided but not defined") {
		t.Errorf("a program that refuses its command line: exit %d, %v: %q", code, err, lastLine(out))
	}
	if _, _, err := aipG11Exec(ctx, filepath.Join(t.TempDir(), "absent")); err == nil || !strings.HasPrefix(err.Error(), "agent-eval did not run: ") {
		t.Errorf("a program that does not exist: %v; want an error", err)
	}
}

// TestAIPG11GoBuild refuses a tree that has no agent-eval with the sentence
// the step records.
func TestAIPG11GoBuild(t *testing.T) {
	root := t.TempDir()
	err := aipG11GoBuild(context.Background(), root, filepath.Join(root, "agent-eval"))
	if err == nil || !strings.HasPrefix(err.Error(), "go build ./cmd/agent-eval in tools/guards: ") {
		t.Errorf("a tree without tools/guards: %v; want the error of the build", err)
	}
}

func TestAIPG11ChecksAreRegistered(t *testing.T) {
	wired := func(a aipG08Check) bool {
		return a.kubectl != nil && a.forward != nil && a.mint != nil && a.http != nil && a.http.Timeout > 0 &&
			a.wait == aipG08Ready && a.every > 0 && a.tries >= 2
	}
	found := map[string]bool{}
	for _, c := range RegisteredChecks() {
		switch g := c.(type) {
		case aipG22Check:
			found[c.ID()] = c.ID() == aipG22ID && wired(g.a2a)
		case aipG11Check:
			found[c.ID()] = c.ID() == aipG11ID && wired(g.a2a) && g.build != nil && g.eval != nil && g.renew == aipG11Renew
		}
	}
	for _, id := range []string{aipG22ID, aipG11ID} {
		if !found[id] {
			t.Errorf("%s is not registered as a check wired to the cluster, the console, the agent runtime and agent-eval (%v)", id, found)
		}
	}
	if !slices.Equal(aipG11Agents, g11Names) {
		t.Errorf("the checks ask the agents %v; bp-agents-service-management installs %v", aipG11Agents, g11Names)
	}
}

// TestAIPG22Gate: this story makes AIP-G22 required and implements it here;
// AIP-G11 stays not-built until the story that delivers it.
func TestAIPG22Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for id, want := range map[string]map[string]string{
		aipG22ID: {"state": "required", "implementation": "tests/acceptance/sovereign/internal/suite/check_aip_g11.go", "delivered_by": "AIP-243"},
		aipG11ID: {"state": "not-built", "implementation": "", "delivered_by": "AIP-320"},
	} {
		start := slices.Index(lines, "- id: "+id)
		if start < 0 {
			t.Errorf("docs/ledger/gates.yaml has no gate %s", id)
			continue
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
		for k, v := range want {
			if fields[k] != v {
				t.Errorf("gate %s has %s %q; want %q", id, k, fields[k], v)
			}
		}
	}
}
