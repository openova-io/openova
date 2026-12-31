package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	g08Token = "agent-token-7f3a9c" //nolint:gosec // G101: a made-up token of the tests, never in the record
	g08List  = `{"kind":"ApplicationList","items":[{"kind":"Application","name":"blog","namespace":"","blueprint":"bp-wordpress","version":"1.2.0","phase":"Ready","environment":"conformance-prod"}],"total":1}`
)

// g08Reply is how the fake agent runtime answers one of the two turns.
type g08Reply struct {
	status      int    // the HTTP status of SendMessage; 0 is 200
	raw         string // the body of SendMessage as is
	hangUp      bool   // SendMessage closes the connection without an answer
	rpcErr      int    // SendMessage answers this JSON-RPC error
	notAccepted int    // SendMessage answers -32004 this many times first
	message     bool   // the result is a message, not a task
	working     int    // GetTask answers TASK_STATE_WORKING this many times first
	state       string // the state the task ends in
	answer      string // the text of the task's artifact
	getTaskID   string // GetTask answers a task of this id, when set
	cancelFails bool   // CancelTask answers HTTP 500
}

// g08World is the world of check AIP-G08: the Agent's Ready condition, the
// mint, the forward and the agent runtime's A2A address. The runtime tells
// the two turns apart by the Authorization header: the minted token's Bearer
// is the turn with the token, no header the turn without.
type g08World struct {
	mu        sync.Mutex
	missing   int    // kubectl answers NotFound this many times first
	notReady  int    // then the Agent is not Ready this many times
	ready     string // then this Ready condition
	mintErr   error
	forwarded error
	noAPI     bool
	noRegion  bool

	with, without g08Reply
	sends         map[string]int // SendMessage calls per turn
	cancels       map[string]int // CancelTask calls per turn
	bad           []string       // requests the runtime refused for a wrong field
	stops         int
}

func newG08World() *g08World {
	return &g08World{ready: "True|Ready|the agent is ready",
		with:    g08Reply{state: aipG08Completed, answer: "echo:" + g08List},
		without: g08Reply{state: aipG08Completed, answer: "echo:Error: the tool server answered 401 Unauthorized"},
		sends:   map[string]int{}, cancels: map[string]int{}}
}

func (w *g08World) a2a(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	turn, reply := "with", &w.with
	switch auth := r.Header.Get("Authorization"); auth {
	case "Bearer " + g08Token:
	case "":
		turn, reply = "without", &w.without
	default:
		w.bad = append(w.bad, "Authorization "+auth)
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/agents/conformance/conformance-probe" ||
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
			ID      string `json:"id"`
			Message struct {
				MessageID string `json:"messageId"`
				Role      string `json:"role"`
				Parts     []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
			Configuration struct {
				ReturnImmediately *bool `json:"returnImmediately"`
			} `json:"configuration"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JSONRPC != "2.0" || req.ID == "" {
		w.bad = append(w.bad, fmt.Sprintf("a request that is not JSON-RPC: %v", err))
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	answer := func(result any) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	fail := func(code int, msg string, data any) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
			"error": map[string]any{"code": code, "message": msg, "data": data}})
	}
	task := func(state string) map[string]any {
		t := map[string]any{"id": "task-" + turn, "contextId": "ctx-1",
			"status": map[string]any{"state": state, "message": map[string]any{"messageId": "m-2", "role": "ROLE_AGENT", "parts": []any{map[string]any{"text": "status of " + turn}}}}}
		if state == reply.state && reply.answer != "" {
			t["artifacts"] = []any{map[string]any{"artifactId": "a-1", "parts": []any{map[string]any{"data": map[string]any{"x": 1}}, map[string]any{"text": reply.answer}}}}
		}
		return t
	}
	switch req.Method {
	case "SendMessage":
		w.sends[turn]++
		m := req.Params.Message
		if m.MessageID == "" || m.Role != "ROLE_USER" || len(m.Parts) != 1 || m.Parts[0].Text != aipG08Ask ||
			req.Params.Configuration.ReturnImmediately == nil || *req.Params.Configuration.ReturnImmediately {
			w.bad = append(w.bad, fmt.Sprintf("SendMessage %+v", req.Params))
			fail(-32602, "invalid params", nil)
			return
		}
		switch {
		case reply.hangUp:
			conn, _, err := rw.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case reply.status != 0:
			rw.WriteHeader(reply.status)
			_, _ = io.WriteString(rw, `{"error":"no"}`)
		case reply.raw != "":
			_, _ = io.WriteString(rw, reply.raw)
		case reply.notAccepted > 0:
			reply.notAccepted--
			fail(aipG08NotAccepted, "input was not accepted; retry after the session becomes available",
				map[string]any{"metadata": map[string]any{"reason": "KAGENT_SEND_NOT_ACCEPTED", "retryAfterMs": "1"}})
		case reply.rpcErr != 0:
			fail(reply.rpcErr, "the caller is not authenticated", nil)
		case reply.message:
			answer(map[string]any{"message": map[string]any{"messageId": "m-2", "role": "ROLE_AGENT", "parts": []any{map[string]any{"text": reply.answer}}}})
		case reply.working > 0:
			answer(map[string]any{"task": task("TASK_STATE_WORKING")})
		default:
			answer(map[string]any{"task": task(reply.state)})
		}
	case "GetTask":
		if req.Params.ID != "task-"+turn {
			fail(-32001, "task not found", nil)
			return
		}
		t := task(reply.state)
		if reply.working > 0 {
			reply.working--
			t = task("TASK_STATE_WORKING")
		}
		if reply.getTaskID != "" {
			t["id"] = reply.getTaskID
		}
		answer(t)
	case "CancelTask":
		w.cancels[turn]++
		if req.Params.ID != "task-"+turn || reply.cancelFails {
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
		answer(task(aipG08Canceled))
	default:
		fail(-32601, "method not found", nil)
	}
}

func (w *g08World) run(t *testing.T) *Run {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(w.a2a))
	// Closed before run returns: Close waits for the handler of a request the
	// check gave up on, so the counts the test reads are final.
	defer srv.Close()
	want := "-n conformance get agents.api.kagent.dev conformance-probe -o " +
		`jsonpath={range .status.conditions[?(@.type=="Ready")]}{.status}|{.reason}|{.message}{end}`
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if line := strings.Join(args, " "); line != want {
			return nil, fmt.Errorf("unexpected kubectl %s", line)
		}
		switch {
		case w.missing > 0:
			w.missing--
			return nil, errors.New(`Error from server (NotFound): agents.api.kagent.dev "conformance-probe" not found`)
		case w.notReady > 0:
			w.notReady--
			return []byte("False|Reconciling|the deployment conformance-probe has no ready replica"), nil
		}
		return []byte(w.ready), nil
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "conformance" || svc != "kagent-controller" || port != 8083 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		if w.forwarded != nil {
			return "", nil, w.forwarded
		}
		return strings.TrimPrefix(srv.URL, "http://"), func() { w.stops++ }, nil
	}
	mint := func(_ context.Context, cc *CheckContext, r kube.Region, agent string) (string, error) {
		if cc.API == nil || r.ID != "region-a" || agent != "conformance-probe" {
			return "", errors.New("a mint of another run")
		}
		return g08Token, w.mintErr
	}
	c := aipG08Check{kubectl: kubectl, forward: forward, mint: mint, http: &http.Client{Timeout: 5 * time.Second},
		wait: 300 * time.Millisecond, every: 5 * time.Millisecond, tries: 4}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}, API: &api.Client{Base: "http://console.test"}}
	if w.noAPI {
		cc.API = &api.Client{}
	}
	if w.noRegion {
		cc.Regions = nil
	}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(aipG08ID, StateRequired, "cloud")}}, []Check{c}, cc, true)
	return r.run
}

func TestAIPG08Check(t *testing.T) {
	list := func(items, total string) string {
		return `echo:{"kind":"ApplicationList","items":[` + items + `],"total":` + total + `}`
	}
	app := func(env string) string {
		return `{"kind":"Application","name":"blog","namespace":"","environment":"` + env + `"}`
	}
	for _, c := range []struct {
		name    string
		mut     func(w *g08World)
		want    string // "" is PASS
		sends   [2]int // SendMessage calls with and without the token
		cancels [2]int
		stops   int
	}{
		{"the agent lists the Organization's applications with the token, and is refused without", func(*g08World) {}, "", [2]int{1, 1}, [2]int{}, 1},
		{"the Agent is not found at first", func(w *g08World) { w.missing = 3 }, "", [2]int{1, 1}, [2]int{}, 1},
		{"the Agent is not Ready at first", func(w *g08World) { w.missing, w.notReady = 2, 3 }, "", [2]int{1, 1}, [2]int{}, 1},
		{"the Agent never becomes Ready", func(w *g08World) { w.notReady = 1 << 30 }, "is not Ready: timed out after 300ms; last observed: Ready False (Reconciling): the deployment conformance-probe has no ready replica", [2]int{}, [2]int{}, 0},
		{"the Agent has no Ready condition", func(w *g08World) { w.ready = "" }, "last observed: the Agent has no Ready condition", [2]int{}, [2]int{}, 0},
		{"the Agent is never found", func(w *g08World) { w.missing = 1 << 30 }, `last observed: Error from server (NotFound)`, [2]int{}, [2]int{}, 0},
		{"the run has no region", func(w *g08World) { w.noRegion = true }, "the run has no region", [2]int{}, [2]int{}, 0},
		{"the run has no console address", func(w *g08World) { w.noAPI = true }, "the run has no console address", [2]int{}, [2]int{}, 0},
		{"the token cannot be minted", func(w *g08World) { w.mintErr = errors.New("the console answered 403") }, "the agent token: the console answered 403", [2]int{}, [2]int{}, 0},
		{"the forward fails", func(w *g08World) { w.forwarded = errors.New("no Pod of the Service") }, "no Pod of the Service", [2]int{}, [2]int{}, 0},
		{"the session is not available at first", func(w *g08World) { w.with.notAccepted = 2 }, "", [2]int{3, 1}, [2]int{}, 1},
		{"the session never becomes available", func(w *g08World) { w.with.notAccepted = 1 << 30 }, "error -32004: input was not accepted; retry after the session becomes available (still after 4 sends)", [2]int{4, 0}, [2]int{}, 1},
		{"the turn runs a while", func(w *g08World) { w.with.working = 5 }, "", [2]int{1, 1}, [2]int{}, 1},
		{"the turn never ends", func(w *g08World) { w.with.working = 1 << 30 }, "task task-with did not end: timed out after 300ms; last observed: TASK_STATE_WORKING", [2]int{1, 0}, [2]int{1, 0}, 1},
		{"the turn never ends and the cancel fails", func(w *g08World) { w.with.working, w.with.cancelFails = 1<<30, true }, "CancelTask failed: A2A CancelTask: HTTP 500", [2]int{1, 0}, [2]int{1, 0}, 1},
		{"GetTask answers another task", func(w *g08World) { w.with.working, w.with.getTaskID = 1, "task-9" }, `A2A GetTask task-with answered task "task-9"`, [2]int{1, 0}, [2]int{1, 0}, 1},
		{"the agent answers with a message", func(w *g08World) { w.with.message = true }, "", [2]int{1, 1}, [2]int{}, 1},
		{"the turn fails", func(w *g08World) { w.with.state = aipG08Failed }, `the turn ended TASK_STATE_FAILED (task task-with): "status of with"`, [2]int{1, 0}, [2]int{}, 1},
		{"the turn waits for input", func(w *g08World) { w.with.state = aipG08InputRequired }, "the turn ended TASK_STATE_INPUT_REQUIRED", [2]int{1, 0}, [2]int{1, 0}, 1},
		{"the agent runtime answers 500", func(w *g08World) { w.with.status = http.StatusInternalServerError }, "A2A SendMessage: HTTP 500", [2]int{1, 0}, [2]int{}, 1},
		{"the agent runtime answers no JSON-RPC", func(w *g08World) { w.with.raw = `<html>gateway</html>` }, "the answer is not JSON-RPC 2.0", [2]int{1, 0}, [2]int{}, 1},
		{"the agent runtime answers no result", func(w *g08World) { w.with.raw = `{"jsonrpc":"2.0","id":"1","result":null}` }, "the answer has no result", [2]int{1, 0}, [2]int{}, 1},
		{"the agent runtime answers neither task nor message", func(w *g08World) { w.with.raw = `{"jsonrpc":"2.0","id":"1","result":{"x":1}}` }, "neither a task nor a message", [2]int{1, 0}, [2]int{}, 1},
		{"the turn completes without text", func(w *g08World) { w.with.answer = "" }, `the answer "status of with" does not start with "echo:"`, [2]int{1, 0}, [2]int{}, 1},
		{"the agent called no tool", func(w *g08World) { w.with.answer = "echo:" + aipG08Ask }, "the agent called no tool", [2]int{1, 0}, [2]int{}, 1},
		{"another model answered", func(w *g08World) { w.with.answer = g08List }, `does not start with "echo:"`, [2]int{1, 0}, [2]int{}, 1},
		{"the tool result is MCP content", func(w *g08World) {
			b, _ := json.Marshal(g08List)
			w.with.answer = `echo:{"content":[{"type":"text","text":` + string(b) + `}],"isError":false}`
		}, "", [2]int{1, 1}, [2]int{}, 1},
		{"the tool answered an error", func(w *g08World) {
			w.with.answer = `echo:{"content":[{"type":"text","text":"forbidden"}],"isError":true}`
		}, "the tool answered an error", [2]int{1, 0}, [2]int{}, 1},
		{"an application of another Organization", func(w *g08World) { w.with.answer = list(app("conformance-prod")+","+app("acme-prod"), "2") }, `the environment "acme-prod", which is not of Organization conformance`, [2]int{1, 0}, [2]int{}, 1},
		{"a total that is not the items", func(w *g08World) { w.with.answer = list(app("conformance-prod"), "2") }, "holds 1 applications and says total 2", [2]int{1, 0}, [2]int{}, 1},
		{"a list cut to fit", func(w *g08World) {
			w.with.answer = list(app("conformance-dev")+`,"[... 40 of 41 entries dropped ...]"`, "41")
		}, "", [2]int{1, 1}, [2]int{}, 1},
		{"an empty list", func(w *g08World) { w.with.answer = list("", "0") }, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the agent lists the applications", func(w *g08World) { w.without = w.with }, "the turn without a token was answered an ApplicationList of 1 applications (task task-without)", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the agent lists an empty list", func(w *g08World) { w.without.answer = list("", "0") }, "an ApplicationList of 0 applications", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime answers 401", func(w *g08World) { w.without.status = http.StatusUnauthorized }, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime answers 403", func(w *g08World) { w.without.status = http.StatusForbidden }, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime answers a JSON-RPC error", func(w *g08World) { w.without.rpcErr = -32003 }, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the turn fails", func(w *g08World) { w.without.state = aipG08Failed }, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the turn asks for authentication", func(w *g08World) { w.without.state = aipG08AuthRequired }, "", [2]int{1, 1}, [2]int{0, 1}, 1},
		{"without the token the tool answers an error", func(w *g08World) {
			w.without.answer = `echo:{"content":[{"type":"text","text":"unauthorized"}],"isError":true}`
		}, "", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime answers 502", func(w *g08World) { w.without.status = http.StatusBadGateway }, "got no answer, which cannot be told from a refusal: A2A SendMessage: HTTP 502", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime hangs up", func(w *g08World) { w.without.hangUp = true }, "got no answer, which cannot be told from a refusal: A2A SendMessage:", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the runtime answers no JSON-RPC", func(w *g08World) { w.without.raw = "denied" }, "got no answer, which cannot be told from a refusal: A2A SendMessage: the answer is not JSON-RPC 2.0", [2]int{1, 1}, [2]int{}, 1},
		{"without the token the session never becomes available", func(w *g08World) { w.without.notAccepted = 1 << 30 }, "got no answer, which cannot be told from a refusal: A2A SendMessage: error -32004", [2]int{1, 4}, [2]int{}, 1},
		{"without the token the turn never ends", func(w *g08World) { w.without.working = 1 << 30 }, "got no answer, which cannot be told from a refusal: task task-without did not end", [2]int{1, 1}, [2]int{0, 1}, 1},
	} {
		w := newG08World()
		c.mut(w)
		run := w.run(t)
		got := run.Checks[0]
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if s := [2]int{w.sends["with"], w.sends["without"]}; s != c.sends {
			t.Errorf("%s: SendMessage was called %v times (with, without the token); want %v", c.name, s, c.sends)
		}
		if n := [2]int{w.cancels["with"], w.cancels["without"]}; n != c.cancels {
			t.Errorf("%s: CancelTask was called %v times (with, without the token); want %v", c.name, n, c.cancels)
		}
		if w.stops != c.stops {
			t.Errorf("%s: the forward was stopped %d times; want %d", c.name, w.stops, c.stops)
		}
		if len(w.bad) > 0 {
			t.Errorf("%s: the agent runtime refused %q", c.name, w.bad)
		}
		record, err := json.Marshal(run)
		if err != nil || strings.Contains(string(record), g08Token) {
			t.Errorf("%s: the record holds the agent token (%v)", c.name, err)
		}
	}
}

// TestAIPG08List is every combination of the four inputs of the judge: the
// answer's prefix, how the tool result is wrapped, its total and the
// Environment of its item. Only "echo:", a wrapping that is no error, the
// right total and an Environment of Organization conformance pass; every
// other cell refuses, an application that names no Environment among them.
func TestAIPG08List(t *testing.T) {
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	wraps := map[string]func(string) (string, bool){
		"as is":         func(l string) (string, bool) { return l, true },
		"a JSON string": func(l string) (string, bool) { return quote(l), true },
		"MCP content": func(l string) (string, bool) {
			return `{"content":[{"type":"text","text":` + quote(l) + `}],"isError":false}`, true
		},
		"MCP, split": func(l string) (string, bool) {
			return `{"content":[{"type":"text","text":` + quote(l[:9]) + `},{"type":"text","text":` + quote(l[9:]) + `}]}`, true
		},
		"under result": func(l string) (string, bool) { return `{"result":` + l + `}`, true },
		"result content": func(l string) (string, bool) {
			return `{"result":{"content":[{"type":"text","text":` + quote(l) + `}]}}`, true
		},
		"an MCP error": func(l string) (string, bool) {
			return `{"content":[{"type":"text","text":` + quote(l) + `}],"isError":true}`, false
		},
		"an error key": func(l string) (string, bool) { return `{"error":"denied","result":` + l + `}`, false },
		"plain text":   func(string) (string, bool) { return "Error: 401 Unauthorized", false },
	}
	envs := map[string]bool{"conformance-prod": true, "conformance-poc": true, "conformance": true,
		"": false, "acme-prod": false, "conformance-x-prod": false, "conformance-": false, "conformances-prod": false, "xconformance-prod": false}
	for _, prefix := range []string{"echo:", "echo: ", "  echo:", "Echo:", "echo", ""} {
		for wname, wrap := range wraps {
			for _, total := range []string{"1", "2", "0", `"1"`} {
				for env, envOK := range envs {
					l := `{"kind":"ApplicationList","items":[{"kind":"Application","name":"blog","namespace":"` + env + `","environment":"` + env + `"}],"total":` + total + `}`
					body, wrapOK := wrap(l)
					n, err := aipG08List(prefix+body, aipG08Ask)
					want := strings.HasPrefix(strings.TrimSpace(prefix), "echo:") && wrapOK && total == "1" && envOK
					if (err == nil) != want || (want && n != 1) {
						t.Errorf("prefix %q, %s, total %s, environment %q: %d, %v; want pass %v", prefix, wname, total, env, n, err, want)
					}
				}
			}
		}
	}
	for _, c := range []struct {
		name, answer string
		want         int // -1 refuses
	}{
		{"the sent text", "echo:" + aipG08Ask, -1},
		{"the sent text with spaces", "echo:  " + aipG08Ask + " ", -1},
		{"no items and total 0", `echo:{"kind":"ApplicationList","items":null,"total":0}`, 0},
		{"items missing and total 0", `echo:{"kind":"ApplicationList","total":0}`, 0},
		{"items that are no list", `echo:{"kind":"ApplicationList","items":{},"total":0}`, -1},
		{"no total", `echo:{"kind":"ApplicationList","items":[]}`, -1},
		{"a negative total", `echo:{"kind":"ApplicationList","items":[],"total":-1}`, -1},
		{"a total that is not whole", `echo:{"kind":"ApplicationList","items":[],"total":0.5}`, -1},
		{"another kind", `echo:{"kind":"EnvironmentList","items":[],"total":0}`, -1},
		{"items without kind", `echo:{"items":[],"total":0}`, -1},
		{"a marker", `echo:{"kind":"ApplicationList","items":[{"name":"a","namespace":"conformance-prod"},"[... 2 of 3 entries dropped ...]"],"total":3}`, 3},
		{"a marker of another length", `echo:{"kind":"ApplicationList","items":[{"name":"a","namespace":"conformance-prod"},"[... 2 of 4 entries dropped ...]"],"total":3}`, -1},
		{"a marker that drops too few", `echo:{"kind":"ApplicationList","items":[{"name":"a","namespace":"conformance-prod"},"[... 1 of 3 entries dropped ...]"],"total":3}`, -1},
		{"an application with neither key", `echo:{"kind":"ApplicationList","items":[{"name":"a"}],"total":1}`, -1},
		{"a text entry", `echo:{"kind":"ApplicationList","items":["blog"],"total":1}`, -1},
		{"a number entry", `echo:{"kind":"ApplicationList","items":[7],"total":1}`, -1},
		{"an Environment that is no text", `echo:{"kind":"ApplicationList","items":[{"name":"a","environment":7}],"total":1}`, -1},
		{"a namespace of another Organization", `echo:{"kind":"ApplicationList","items":[{"name":"a","namespace":"acme","environment":"conformance-prod"}],"total":1}`, -1},
		{"two documents", `echo:{"kind":"ApplicationList","items":[],"total":0}{"x":1}`, -1},
		{"other keys", `echo:{"applications":[]}`, -1},
		{"a list", `echo:[]`, -1},
		{"wrapped too often", `echo:{"result":{"result":{"result":{"result":{"result":{"result":{"kind":"ApplicationList","items":[],"total":0}}}}}}}`, -1},
		{"wrapped as often as opened", `echo:{"result":{"result":{"result":{"result":{"result":{"kind":"ApplicationList","items":[],"total":0}}}}}}`, 0},
	} {
		n, err := aipG08List(c.answer, aipG08Ask)
		if (err == nil) != (c.want >= 0) || (err == nil && n != c.want) {
			t.Errorf("%s: %d, %v; want %d (-1 refuses)", c.name, n, err, c.want)
		}
	}
}

func TestAIPG08RetryAfter(t *testing.T) {
	for _, c := range []struct {
		data string
		want time.Duration
	}{
		{``, aipG08RetryMin},
		{`null`, aipG08RetryMin},
		{`not json`, aipG08RetryMin},
		{`{"reason":"KAGENT_SEND_NOT_ACCEPTED"}`, aipG08RetryMin},
		{`{"retryAfterMs":250}`, 250 * time.Millisecond},
		{`{"retryAfterMs":" 300 "}`, 300 * time.Millisecond},
		{`{"retryAfterMs":"soon"}`, aipG08RetryMin},
		{`[{"@type":"ErrorInfo","metadata":{"retryAfterMs":"400"}}]`, 400 * time.Millisecond},
		{`{"details":[{"metadata":{"retryAfterMs":450}}]}`, 450 * time.Millisecond},
		{`{"a":{"b":{"c":{"d":{"retryAfterMs":450}}}}}`, aipG08RetryMin},
		{`{"retryAfterMs":1}`, aipG08RetryMin},
		{`{"retryAfterMs":60000}`, aipG08RetryMax},
		{`{"retryAfterMs":-5}`, aipG08RetryMin},
	} {
		if got := aipG08RetryAfter(json.RawMessage(c.data)); got != c.want {
			t.Errorf("%s: %s; want %s", c.data, got, c.want)
		}
	}
}

func TestAIPG08CheckIsRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() != aipG08ID {
			continue
		}
		g, ok := c.(aipG08Check)
		if !ok || g.kubectl == nil || g.forward == nil || g.mint == nil || g.http == nil || g.http.Timeout <= 0 ||
			g.wait != aipG08Ready || g.every <= 0 || g.tries < 2 {
			t.Errorf("%s is registered as %#v; want an aipG08Check wired to the cluster, the console and the agent runtime", aipG08ID, c)
		}
		return
	}
	t.Errorf("%s is not registered", aipG08ID)
}
