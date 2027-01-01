package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// maxBody is the largest request the relay takes from the agent.
const maxBody = 32 << 20

// afterTheAgent is how long the relay reads on when the agent has left a call: the
// use of an answer stands at its end, and the gateway charges it all the same.
const afterTheAgent = 2 * time.Minute

// noSuchModel is asked for when only the key is tested: the gateway judges the key
// before the model, so the call costs nothing.
const noSuchModel = "agent-model-trial-no-such-model"

// usage is what the calls of one run used.
type usage struct {
	// Answers counts the calls that were answered with 2xx to the end.
	Answers int `json:"answers"`
	// LastStatus is the status of the last call, 0 when the gateway did not answer.
	LastStatus   int     `json:"lastStatus"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
	// CostUnknown says that an answer named no cost, so CostUSD is not the whole.
	CostUnknown bool `json:"costUnknown"`
	// Reported is the name of the model that the answers gave.
	Reported string `json:"reported,omitempty"`
}

// relay adds the trial's key to the agent's calls, so that the container in which
// the agent works never holds it.
type relay struct {
	gateway, keyFile string
	client           *http.Client

	mu   sync.Mutex
	runs map[string]*usage
	open map[string]int
	// ended is closed, and replaced, each time a call ends.
	ended chan struct{}
}

func newRelay(gateway, keyFile string) *relay {
	return &relay{gateway: strings.TrimRight(gateway, "/"), keyFile: keyFile, client: directClient(),
		runs: map[string]*usage{}, open: map[string]int{}, ended: make(chan struct{})}
}

func serveRelay(ctx context.Context, listen string, r *relay) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-listen %s: the relay adds the key to every call, so it listens on a loopback address only", listen)
	}
	if _, err := r.key(); err != nil {
		return err
	}
	server := &http.Server{Addr: listen, Handler: r.handler(), ReadHeaderTimeout: 10 * time.Second}
	stopped := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stopped()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// handler has three routes: the agent's calls, the use of a run, and the test of
// the key. Nothing else of the gateway can be reached through it.
func (r *relay) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs/{run}/{model}/v1/chat/completions", r.complete)
	mux.HandleFunc("GET /runs/{run}", r.usageOf)
	mux.HandleFunc("GET /key", r.testKey)
	return mux
}

// key reads the file for each call, so a renewed key counts at once.
func (r *relay) key() (string, error) {
	b, err := os.ReadFile(r.keyFile)
	if err != nil {
		return "", fmt.Errorf("the trial's key: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", errors.New("the trial's key: the file is empty")
	}
	return key, nil
}

func (r *relay) call(ctx context.Context, body []byte) (*http.Response, error) {
	key, err := r.key()
	if err != nil {
		return nil, err
	}
	return chat(ctx, r.client, r.gateway, key, body)
}

func chat(ctx context.Context, client *http.Client, gateway, key string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	return client.Do(req)
}

// keyStatus is the status with which the gateway answers a call with this key.
func keyStatus(resp *http.Response, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

func keyTest() []byte {
	return []byte(`{"model":"` + noSuchModel + `","max_tokens":1,"messages":[{"role":"user","content":"."}]}`)
}

func (r *relay) testKey(w http.ResponseWriter, req *http.Request) {
	status, err := keyStatus(r.call(req.Context(), keyTest()))
	if err != nil {
		http.Error(w, "the gateway did not answer: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]int{"status": status})
}

func (r *relay) usageOf(w http.ResponseWriter, req *http.Request) {
	run := req.PathValue("run")
	// The agent has ended, a call it left open is read to its end here.
	limit := time.NewTimer(afterTheAgent + time.Second)
	defer limit.Stop()
	for late := false; ; {
		r.mu.Lock()
		open, ended, u := r.open[run], r.ended, usage{}
		if r.runs[run] != nil {
			u = *r.runs[run]
		}
		r.mu.Unlock()
		if open == 0 || late {
			u.CostUnknown = u.CostUnknown || open > 0
			writeJSON(w, u)
			return
		}
		select {
		case <-ended:
		case <-limit.C:
			late = true
		case <-req.Context().Done():
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (r *relay) complete(w http.ResponseWriter, req *http.Request) {
	run, model := req.PathValue("run"), req.PathValue("model")
	body, err := prepare(http.MaxBytesReader(w, req.Body, maxBody), model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.open[run]++
	r.mu.Unlock()
	var a answer
	defer func() { r.record(run, a) }()

	ctx, cancel := context.WithCancel(context.WithoutCancel(req.Context()))
	defer cancel()
	left := context.AfterFunc(req.Context(), func() { time.AfterFunc(afterTheAgent, cancel) })
	defer left()
	resp, err := r.call(ctx, body)
	if err != nil {
		http.Error(w, "the gateway did not answer: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	a.status = resp.StatusCode
	for _, name := range []string{"Content-Type", "Retry-After", "X-Request-Id"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	a.copy(w, resp.Body, strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"))
}

// prepare holds the agent to the model of its run, and asks for the usage of a
// streamed answer, which is where the cost stands.
func prepare(body io.Reader, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(body).Decode(&fields); err != nil {
		return nil, fmt.Errorf("the request is not a JSON object: %w", err)
	}
	var asked string
	if err := json.Unmarshal(fields["model"], &asked); err != nil || asked != model {
		return nil, fmt.Errorf("this run measures %s, the request names %q", model, asked)
	}
	var stream bool
	if raw, ok := fields["stream"]; ok {
		if err := json.Unmarshal(raw, &stream); err != nil {
			return nil, fmt.Errorf("stream: %w", err)
		}
	}
	if stream {
		options := map[string]json.RawMessage{}
		if raw, ok := fields["stream_options"]; ok {
			if err := json.Unmarshal(raw, &options); err != nil {
				return nil, fmt.Errorf("stream_options: %w", err)
			}
		}
		if options == nil {
			options = map[string]json.RawMessage{}
		}
		options["include_usage"] = json.RawMessage("true")
		b, err := json.Marshal(options)
		if err != nil {
			return nil, err
		}
		fields["stream_options"] = b
	}
	return json.Marshal(fields)
}

// answer is what the relay read of one call while it passed it on.
type answer struct {
	status        int
	whole         bool
	model         string
	input, output int64
	cost          *float64
}

// copy passes the body on as it comes and reads the model and the usage from it,
// also when the agent takes no more of it.
func (a *answer) copy(w http.ResponseWriter, body io.Reader, stream bool) {
	if !stream {
		b, err := io.ReadAll(body)
		_, _ = w.Write(b)
		a.whole = err == nil
		a.read(b)
		return
	}
	flush := http.NewResponseController(w)
	for lines := bufio.NewReader(body); ; {
		line, err := lines.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			_ = flush.Flush()
			if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
				a.read(data)
			}
		}
		if err != nil {
			a.whole = errors.Is(err, io.EOF)
			return
		}
	}
}

func (a *answer) read(b []byte) {
	var part struct {
		Model string `json:"model"`
		Usage *struct {
			Input  int64    `json:"prompt_tokens"`
			Output int64    `json:"completion_tokens"`
			Cost   *float64 `json:"cost"`
		} `json:"usage"`
	}
	if json.Unmarshal(b, &part) != nil {
		return // the closing "[DONE]" of a stream
	}
	if part.Model != "" {
		a.model = part.Model
	}
	// The usage of a stream is the running total: the last one is the whole.
	if u := part.Usage; u != nil {
		a.input, a.output, a.cost = u.Input, u.Output, u.Cost
	}
}

func (r *relay) record(run string, a answer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open[run]--
	close(r.ended)
	r.ended = make(chan struct{})
	u := r.runs[run]
	if u == nil {
		u = &usage{}
		r.runs[run] = u
	}
	u.LastStatus = a.status
	u.InputTokens += a.input
	u.OutputTokens += a.output
	if a.cost != nil {
		u.CostUSD += *a.cost
	}
	if a.status/100 != 2 {
		return
	}
	u.CostUnknown = u.CostUnknown || a.cost == nil
	if a.whole {
		u.Answers++
	}
	if a.model != "" {
		u.Reported = a.model
	}
}
