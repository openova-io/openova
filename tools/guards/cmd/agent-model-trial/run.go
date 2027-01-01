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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// model is one model under trial. Stated is the version its gateway entry stands
// for, as the values state it; the answers win where they name one.
type model struct{ Name, Stated string }

var modelName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func parseModels(args []string) ([]model, error) {
	var out []model
	seen := map[string]bool{}
	for _, a := range args {
		name, stated, _ := strings.Cut(a, "=")
		if !modelName.MatchString(name) {
			return nil, fmt.Errorf("-model %q: the name has to match %s", a, modelName)
		}
		if seen[name] {
			return nil, fmt.Errorf("-model %s is given twice", name)
		}
		seen[name] = true
		out = append(out, model{name, stated})
	}
	if len(out) == 0 {
		return nil, errors.New("no -model is given")
	}
	return out, nil
}

type trial struct {
	gateway, relay, agent, dir  string
	models                      []model
	closed                      []string
	repeats                     int
	taskTimeout, withdrawalWait time.Duration

	out, log io.Writer
	now      func() time.Time
	// The tests replace these two.
	dial      func(ctx context.Context, address string) error
	pollEvery time.Duration
}

func (t *trial) run(ctx context.Context) error {
	if t.dial == nil {
		t.dial = dialTCP
	}
	if t.pollEvery == 0 {
		t.pollEvery = 10 * time.Second
	}
	t.gateway = strings.TrimRight(t.gateway, "/")
	if t.gateway == "" || t.repeats < 1 || len(t.closed) == 0 {
		return errors.New("-gateway, at least one -closed and a -repeats of 1 or more are needed")
	}
	tasks, err := loadTasks()
	if err != nil {
		return err
	}
	rep := report{Date: t.now().UTC().Format("2006-01-02"), Repeats: t.repeats}
	if rep.Agent, err = t.agentVersion(ctx); err != nil {
		return err
	}
	if rep.Proofs, err = t.prove(ctx); err != nil {
		return fmt.Errorf("no task was run: %w", err)
	}

	for _, k := range tasks {
		rep.Tasks = append(rep.Tasks, taskName{k.ID, k.Title})
	}
	for _, m := range t.models {
		result := modelResult{Model: m.Name, Stated: m.Stated}
		for _, k := range tasks {
			for n := 1; n <= t.repeats; n++ {
				o, err := t.once(ctx, m, k, n)
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(t.log, "%s %s %d/%d: %s in %.0f s %s\n", m.Name, k.ID, n, t.repeats, o.Result, o.Seconds, o.Why)
				result.Runs = append(result.Runs, o)
			}
		}
		result.sum()
		rep.Models = append(rep.Models, result)
	}
	// The table goes out before the wait, so that a wait cut short does not lose it.
	rep.markdown(t.out)

	withdrawn, err := t.provenWithdrawal(ctx)
	if err != nil {
		rep.Missing = append(rep.Missing, err.Error())
	} else {
		rep.Proofs = append(rep.Proofs, withdrawn)
	}
	for _, m := range rep.Models {
		if m.NotMeasured > 0 {
			rep.Missing = append(rep.Missing, fmt.Sprintf("%s: %d of %d runs were not measured (%s)", m.Model, m.NotMeasured, len(m.Runs), m.firstUnmeasured()))
		}
		if m.CostUSD == nil && m.NotMeasured < len(m.Runs) {
			rep.Missing = append(rep.Missing, m.Model+": the gateway named no cost for some answers")
		}
	}
	rep.closing(t.out)
	line, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(t.out, "%s\n", line)
	if len(rep.Missing) > 0 {
		return fmt.Errorf("the trial is not complete: %s", strings.Join(rep.Missing, "; "))
	}
	return nil
}

func (t *trial) agentVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	home, err := os.MkdirTemp(t.dir, "version-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(home) }()
	cmd := exec.CommandContext(ctx, t.agent, "--version") // #nosec G204 -- the agent the caller names
	cmd.Dir, cmd.Env = home, environment(home)
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("the coding agent %s does not start: %w", t.agent, err)
	}
	return strings.TrimSpace(string(b)), nil
}

// prove shows that the trial is closed before a model sees a task. The refused
// made-up key also shows that the gateway is reached, without which a failed call
// to another address would say nothing.
func (t *trial) prove(ctx context.Context) ([]string, error) {
	var proofs []string
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// The relay starts beside this container, and a network policy takes a moment
	// to hold for a new Pod.
	var status int
	err := retry(ctx, 90*time.Second, func() (err error) {
		status, err = t.withTrialKey(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("the relay: %w", err)
	}
	if status != http.StatusNotFound {
		return nil, fmt.Errorf("the gateway answers the trial's key with %d where 404 for an unknown model is expected", status)
	}
	proofs = append(proofs, "the gateway accepts the trial's key")

	status, err = keyStatus(chat(ctx, directClient(), t.gateway, "agent-model-trial-made-up-key", keyTest()))
	if err != nil {
		return nil, fmt.Errorf("the gateway did not answer a call without the relay: %w", err)
	}
	if status != http.StatusUnauthorized {
		return nil, fmt.Errorf("the gateway answers a made-up key with %d, not with 401", status)
	}
	proofs = append(proofs, "the gateway refuses a made-up key with 401")

	for _, address := range t.closed {
		err := t.dial(ctx, address)
		var name *net.DNSError
		switch {
		case err == nil:
			return nil, fmt.Errorf("%s answers: the trial reaches more than the gateway", address)
		case errors.Is(err, syscall.ECONNREFUSED):
			return nil, fmt.Errorf("%s refuses the connection itself, so the trial reaches it", address)
		case errors.As(err, &name):
			return nil, fmt.Errorf("%s has no address, so the failed call proves nothing: %w", address, err)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		proofs = append(proofs, fmt.Sprintf("a call to %s fails: %v", address, err))
	}
	return proofs, nil
}

func dialTCP(ctx context.Context, address string) error {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

func retry(ctx context.Context, limit time.Duration, f func() error) error {
	deadline := time.Now().Add(limit)
	for {
		err := f()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// withTrialKey is the status with which the gateway answers the trial's key.
func (t *trial) withTrialKey(ctx context.Context) (int, error) {
	var got struct {
		Status int `json:"status"`
	}
	err := t.fromRelay(ctx, "/key", &got)
	return got.Status, err
}

func (t *trial) fromRelay(ctx context.Context, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, afterTheAgent+30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.relay+path, nil)
	if err != nil {
		return err
	}
	resp, err := directClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%d %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	return json.Unmarshal(b, v)
}

// provenWithdrawal waits until the gateway refuses the key it accepted before.
func (t *trial) provenWithdrawal(ctx context.Context) (string, error) {
	_, _ = fmt.Fprintf(t.log, "all runs have ended: withdraw the trial's key now, the trial waits %s for it\n", t.withdrawalWait)
	var last string
	for deadline := time.Now().Add(t.withdrawalWait); ; {
		status, err := t.withTrialKey(ctx)
		switch {
		case err != nil:
			last = err.Error()
		case status == http.StatusUnauthorized:
			return "the gateway refuses the trial's key with 401 once it is withdrawn", nil
		default:
			last = fmt.Sprint(status)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the key was not withdrawn while the trial waited (last answer: %s)", last)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the trial was ended before the key was withdrawn (last answer: %s)", last)
		case <-time.After(t.pollEvery):
		}
	}
}

// The three results of a run. A run is not measured when the gateway did not serve
// it: that says nothing about the model and stays out of its share.
const (
	solved      = "solved"
	unsolved    = "unsolved"
	notMeasured = "not measured"
)

type outcome struct {
	Task    string  `json:"task"`
	Run     int     `json:"run"`
	Result  string  `json:"result"`
	Why     string  `json:"why,omitempty"`
	Seconds float64 `json:"seconds"`
	Usage   usage   `json:"usage"`
}

// once gives one task to the agent with one model, in an empty folder and with an
// empty home, and judges what lies in the folder afterwards.
func (t *trial) once(ctx context.Context, m model, k task, n int) (outcome, error) {
	o := outcome{Task: k.ID, Run: n}
	base, err := os.MkdirTemp(t.dir, "run-")
	if err != nil {
		return o, err
	}
	defer func() { _ = os.RemoveAll(base) }()
	work, home := filepath.Join(base, "work"), filepath.Join(base, "home")
	for _, d := range []string{work, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return o, err
		}
	}
	if err := writeFiles(work, k.Files); err != nil {
		return o, err
	}
	run := fmt.Sprintf("%s-%s-%d", m.Name, k.ID, n)
	config, err := agentConfig(m.Name, fmt.Sprintf("%s/runs/%s/%s/v1", t.relay, run, m.Name))
	if err != nil {
		return o, err
	}
	configFile := filepath.Join(home, "agent.json")
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		return o, err
	}

	env := append(environment(home),
		"OPENCODE_CONFIG="+configFile,
		// The trial reaches nothing but the gateway, so nothing is looked up or loaded.
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_LSP_DOWNLOAD=1")
	start := time.Now()
	said, agentErr := inGroup(ctx, t.taskTimeout, work, env, "",
		t.agent, "run", "--standalone", "--auto", "--model", "trial/"+m.Name, k.Prompt)
	o.Seconds = time.Since(start).Seconds()
	if ctx.Err() != nil {
		return o, ctx.Err()
	}
	if err := t.fromRelay(ctx, "/runs/"+run, &o.Usage); err != nil {
		return o, fmt.Errorf("the use of run %s: %w", run, err)
	}

	failed := k.judge(ctx, work, environment(home))
	switch {
	case o.Usage.Answers == 0:
		o.Result, o.Why = notMeasured, fmt.Sprintf("no answer of the gateway, last status %d", o.Usage.LastStatus)
		if o.Usage.LastStatus == 0 && agentErr != nil {
			o.Why = fmt.Sprintf("the agent made no call: %v: %s", agentErr, tail(said))
		}
	case failed == nil:
		o.Result = solved
	// A run cut at its time limit ends with an open call, which is the model's own time.
	case o.Usage.LastStatus/100 != 2 && !errors.Is(agentErr, context.DeadlineExceeded):
		o.Result, o.Why = notMeasured, fmt.Sprintf("the gateway stopped serving, last status %d", o.Usage.LastStatus)
	default:
		o.Result, o.Why = unsolved, failed.Error()
		if agentErr != nil {
			o.Why = fmt.Sprintf("%v; the agent: %v", failed, agentErr)
		}
	}
	return o, nil
}

// environment is all that a program of the trial gets: nothing of the container's
// own variables but the search path.
func environment(home string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1"}
}

// agentConfig points the coding agent at the relay and at one model, for its large
// and its small work, and lets it act without questions inside its empty folder.
func agentConfig(name, url string) ([]byte, error) {
	return json.MarshalIndent(map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{"trial": map[string]any{
			"npm":  "@ai-sdk/openai-compatible",
			"name": "Model gateway",
			// The relay puts the key in; the agent never has it.
			"options": map[string]any{"baseURL": url, "apiKey": "held-by-the-relay"},
			"models": map[string]any{name: map[string]any{
				"name": name,
				// A model that reasons gets its own reasoning back with the result of a tool.
				"interleaved": map[string]any{"field": "reasoning_content"},
			}},
		}},
		"model":       "trial/" + name,
		"small_model": "trial/" + name,
		"autoupdate":  false,
		"share":       "disabled",
		"permission":  "allow",
	}, "", "  ")
}

// inGroup runs a program in its own process group and ends the whole group with it,
// so that nothing a run started is left for the next one.
func inGroup(ctx context.Context, limit time.Duration, dir string, env []string, stdin string, argv ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- the agent, or the check of a task of this program
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return out.Bytes(), err
}

func tail(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if r := []rune(s); len(r) > 300 {
		return string(r[len(r)-300:])
	}
	return s
}
