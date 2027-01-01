package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const trialKey = "the-key-of-the-trial"

var anyTime = regexp.MustCompile(`\| \d+ s \|`)

// TestMain lets the test program stand in for the coding agent.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "stand-in" {
		if err := standIn(os.Args[2:]); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// standIn calls its model once and solves the task, unless the model is "weak".
func standIn(args []string) error {
	if args[0] == "--version" {
		fmt.Println("stand-in v1")
		return nil
	}
	prompt, name := args[len(args)-1], strings.TrimPrefix(args[len(args)-2], "trial/")
	for _, v := range os.Environ() {
		if strings.Contains(v, trialKey) || strings.HasPrefix(v, "TRIAL_TEST_") {
			return errors.New("the agent sees the variables of the container")
		}
	}
	b, err := os.ReadFile(os.Getenv("OPENCODE_CONFIG"))
	if err != nil {
		return err
	}
	var config struct {
		Provider map[string]struct {
			Options struct{ BaseURL, APIKey string }
		}
	}
	if err := json.Unmarshal(b, &config); err != nil {
		return err
	}
	options := config.Provider["trial"].Options
	resp, err := chat(context.Background(), directClient(), options.BaseURL, options.APIKey, []byte(`{"model":"`+name+`","stream":true}`))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !strings.HasSuffix(string(answer), "data: [DONE]\n\n") {
		return fmt.Errorf("%d %q %v", resp.StatusCode, answer, err)
	}
	tasks, err := loadTasks()
	if err != nil {
		return err
	}
	for _, k := range tasks {
		if k.Prompt == prompt && name != "weak" {
			return writeFiles(".", k.Reference)
		}
	}
	return nil
}

// gateway stands in for the platform's model gateway.
type gateway struct {
	mu        sync.Mutex
	withdrawn bool
	open      bool // accepts every key
	noCost    bool
	bodies    []string
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	if !g.open && (g.withdrawn || r.Header.Get("Authorization") != "Bearer "+trialKey) {
		http.Error(w, `{"error":{"code":"invalid_token"}}`, http.StatusUnauthorized)
		return
	}
	g.bodies = append(g.bodies, string(b))
	var body struct {
		Model  string
		Stream bool
	}
	_ = json.Unmarshal(b, &body)
	switch {
	case r.URL.Path != "/v1/chat/completions" || body.Model == noSuchModel:
		http.Error(w, `{"error":{"code":"model_not_found"}}`, http.StatusNotFound)
	case body.Model == "down":
		http.Error(w, `{"error":{"code":"provider_key_missing"}}`, http.StatusServiceUnavailable)
	case body.Stream:
		w.Header().Set("Content-Type", "text/event-stream")
		cost := `,"cost":0.002`
		if g.noCost {
			cost = ""
		}
		_, _ = fmt.Fprintf(w, "data: {\"model\":\"%[1]s-2026-11\",\"choices\":[{}]}\n\ndata: {\"model\":\"%[1]s-2026-11\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4%[2]s}}\n\ndata: [DONE]\n\n", body.Model, cost)
	default:
		_, _ = fmt.Fprint(w, `{"model":"`+body.Model+`","usage":{"prompt_tokens":3,"completion_tokens":2,"cost":0.5}}`)
	}
}

// withdrawing withdraws the key when the trial asks for it.
type withdrawing struct {
	bytes.Buffer
	g *gateway
}

func (l *withdrawing) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "withdraw the trial's key now") {
		l.g.mu.Lock()
		l.g.withdrawn = true
		l.g.mu.Unlock()
	}
	return l.Buffer.Write(p)
}

func keyFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(trialKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTrial(t *testing.T, g *gateway, models ...model) (*trial, *bytes.Buffer) {
	t.Helper()
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	rl := httptest.NewServer(newRelay(gw.URL+"/v1", keyFile(t)).handler())
	t.Cleanup(rl.Close)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(t.TempDir(), "agent")
	err = os.WriteFile(agent, []byte("#!/bin/sh\nexec '"+self+"' stand-in \"$@\"\n"), 0o700) // #nosec G306 -- a program the test runs
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRIAL_TEST_VARIABLE", "1")
	var out bytes.Buffer
	return &trial{
		gateway: gw.URL + "/v1", relay: rl.URL, agent: agent, dir: t.TempDir(),
		models: models, closed: []string{"closed.test:443"}, repeats: 1,
		taskTimeout: time.Minute, withdrawalWait: 50 * time.Millisecond, pollEvery: 10 * time.Millisecond,
		out: &out, log: &withdrawing{g: g},
		now:  func() time.Time { return time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC) },
		dial: func(context.Context, string) error { return errors.New("i/o timeout") },
	}, &out
}

func TestEveryTaskCanBeSolvedAndIsNotSolvedAtTheStart(t *testing.T) {
	tasks, err := loadTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) < 6 {
		t.Fatalf("%d tasks", len(tasks))
	}
	for _, k := range tasks {
		t.Run(k.ID, func(t *testing.T) {
			dir := t.TempDir()
			if err := writeFiles(dir, k.Files); err != nil {
				t.Fatal(err)
			}
			if k.judge(context.Background(), dir, environment(t.TempDir())) == nil {
				t.Error("the checks hold before any work")
			}
			if err := writeFiles(dir, k.Files); err != nil {
				t.Fatal(err)
			}
			if err := writeFiles(dir, k.Reference); err != nil {
				t.Fatal(err)
			}
			if err := k.judge(context.Background(), dir, environment(t.TempDir())); err != nil {
				t.Errorf("the reference: %v", err)
			}
		})
	}
}

func TestTrialPrintsTheTableAndTheProofs(t *testing.T) {
	g := &gateway{}
	tr, out := newTrial(t, g, model{Name: "good"}, model{Name: "weak", Stated: "9"})
	if err := tr.run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, tr.log)
	}
	for _, want := range []string{
		"measured on 2026-12-28", "Coding agent: stand-in v1.",
		"| good | good-2026-11 | 100 % (6 of 6) | T | 0.0120 USD | 0 |",
		"| weak | weak-2026-11 | 0 % (0 of 6) | T | 0.0120 USD | 0 |",
		"| 002-repair-a-fault: find and repair the faults behind a failing test | 1 of 1 | 0 of 1 |",
		"- Proven: the gateway accepts the trial's key.",
		"- Proven: the gateway refuses a made-up key with 401.",
		"- Proven: a call to closed.test:443 fails: i/o timeout.",
		"- Proven: the gateway refuses the trial's key with 401 once it is withdrawn.",
		`{"date":"2026-12-28"`,
	} {
		if !strings.Contains(anyTime.ReplaceAllString(out.String(), "| T |"), want) {
			t.Errorf("the report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), trialKey) {
		t.Error("the report holds the key")
	}
	left, err := os.ReadDir(tr.dir)
	if err != nil || len(left) != 0 {
		t.Errorf("the runs left %v %v", left, err)
	}
}

func TestTrialSaysWhatItDidNotMeasure(t *testing.T) {
	g := &gateway{noCost: true}
	tr, out := newTrial(t, g, model{Name: "good"}, model{Name: "down", Stated: "3"})
	tr.log = io.Discard // nobody withdraws the key
	err := tr.run(context.Background())
	if err == nil {
		t.Fatal("an incomplete trial ends well")
	}
	for _, want := range []string{
		"the key was not withdrawn while the trial waited (last answer: 404)",
		"down: 6 of 6 runs were not measured (no answer of the gateway, last status 503)",
		"good: the gateway named no cost for some answers",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	for _, want := range []string{
		"| down | 3 (stated) | not measured | not measured | not measured | 6 |",
		"| good | good-2026-11 | 100 % (6 of 6) | T | unknown | 0 |",
	} {
		if !strings.Contains(anyTime.ReplaceAllString(out.String(), "| T |"), want) {
			t.Errorf("the table lacks %q:\n%s", want, out)
		}
	}
}

func TestTrialRunsNoTaskBeforeItIsProvenClosed(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*trial, *gateway)
		want   string
	}{
		"another address answers": {func(tr *trial, _ *gateway) {
			tr.dial = func(context.Context, string) error { return nil }
		}, "closed.test:443 answers"},
		"another address refuses": {func(tr *trial, _ *gateway) {
			tr.dial = func(context.Context, string) error {
				return &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
			}
		}, "refuses the connection itself"},
		"another address has no name": {func(tr *trial, _ *gateway) {
			tr.dial = func(context.Context, string) error { return &net.DNSError{Err: "no such host"} }
		}, "proves nothing"},
		"every key is accepted": {func(_ *trial, g *gateway) { g.open = true }, "made-up key with 404"},
		"the key is refused":    {func(_ *trial, g *gateway) { g.withdrawn = true }, "trial's key with 401"},
		"no address is named":   {func(tr *trial, _ *gateway) { tr.closed = nil }, "-closed"},
		"no agent":              {func(tr *trial, _ *gateway) { tr.agent = "/no/such/agent" }, "does not start"},
	} {
		t.Run(name, func(t *testing.T) {
			g := &gateway{}
			tr, out := newTrial(t, g, model{Name: "good"})
			c.change(tr, g)
			err := tr.run(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if out.Len() != 0 {
				t.Errorf("a report was printed:\n%s", out)
			}
			for _, b := range g.bodies {
				if !strings.Contains(b, noSuchModel) {
					t.Errorf("a model was called: %s", b)
				}
			}
		})
	}
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body)) // #nosec G107 -- a server of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func TestRelayPassesOnlyTheModelOfTheRun(t *testing.T) {
	g := &gateway{}
	gw := httptest.NewServer(g)
	defer gw.Close()
	rl := httptest.NewServer(newRelay(gw.URL+"/v1/", keyFile(t)).handler())
	defer rl.Close()
	calls := rl.URL + "/runs/r1/good/v1/chat/completions"

	for _, body := range []string{`{"model":"dear"}`, `{}`, `[]`, `{"model":"good","stream":1}`} {
		if status, _ := post(t, calls, body); status != http.StatusBadRequest {
			t.Errorf("%s: %d", body, status)
		}
	}
	if status, _ := post(t, rl.URL+"/runs/r1/good/v1/embeddings", `{"model":"good"}`); status != http.StatusNotFound {
		t.Errorf("another route of the gateway: %d", status)
	}
	if len(g.bodies) != 0 {
		t.Fatalf("the gateway was called: %v", g.bodies)
	}

	if status, body := post(t, calls, `{"model":"good","stream":true,"stream_options":{"x":1},"n":12345678901234567890}`); status != 200 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("%d %q", status, body)
	}
	if want := `{"model":"good","n":12345678901234567890,"stream":true,"stream_options":{"include_usage":true,"x":1}}`; g.bodies[0] != want {
		t.Errorf("the gateway got %s, want %s", g.bodies[0], want)
	}
	post(t, calls, `{"model":"good"}`)

	resp, err := http.Get(rl.URL + "/runs/r1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got usage
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if want := (usage{Answers: 2, LastStatus: 200, InputTokens: 13, OutputTokens: 6, CostUSD: 0.502, Reported: "good"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestRelayReadsAnAnswerToItsEndWhenTheAgentHasLeft(t *testing.T) {
	left := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{}]}\n\n")
		w.(http.Flusher).Flush()
		<-left
		time.Sleep(100 * time.Millisecond)
		for range 100 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{}]}\n\n")
			w.(http.Flusher).Flush()
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"cost\":0.25}}\n\ndata: [DONE]\n\n")
	}))
	defer gw.Close()
	rl := httptest.NewServer(newRelay(gw.URL, keyFile(t)).handler())
	defer rl.Close()
	resp, err := http.Post(rl.URL+"/runs/r1/good/v1/chat/completions", "application/json", strings.NewReader(`{"model":"good","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	close(left)
	var got usage
	if err := (&trial{relay: rl.URL}).fromRelay(context.Background(), "/runs/r1", &got); err != nil {
		t.Fatal(err)
	}
	if got.CostUSD != 0.25 || got.CostUnknown || got.Answers != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestRelayListensOnLoopbackOnly(t *testing.T) {
	err := serveRelay(context.Background(), "0.0.0.0:0", newRelay("http://gateway.test/v1", keyFile(t)))
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Errorf("got %v", err)
	}
}

func TestARunIsCutWithAllItStarted(t *testing.T) {
	start := time.Now()
	_, err := inGroup(context.Background(), 200*time.Millisecond, t.TempDir(), environment(t.TempDir()), "", "sh", "-c", "sleep 30 & sleep 30")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

func TestModelsOfTheCommandLine(t *testing.T) {
	got, err := parseModels([]string{"a-1", "b.2=v3 of May"})
	if err != nil || len(got) != 2 || got[1] != (model{"b.2", "v3 of May"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range [][]string{nil, {"A"}, {"a/b"}, {"a", "a=1"}, {""}} {
		if _, err := parseModels(bad); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}
