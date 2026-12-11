package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// pollEvery is how often run asks the suite about a module, and wait about an address.
var pollEvery = 2 * time.Second

const testPlan = "fapi1-advanced-final-test-plan"

// moduleName is what a module's name must look like before it names an evidence file.
var moduleName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// suite is a client of the conformance suite's API.
type suite struct {
	base string
	http *http.Client
}

func (s *suite) call(ctx context.Context, method, path string, query url.Values, body []byte, out any) ([]byte, error) {
	u := strings.TrimRight(s.base, "/") + "/" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s %s: %s: %.300s", method, path, resp.Status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return raw, nil
}

type planModule struct {
	TestModule string            `json:"testModule"`
	Variant    map[string]string `json:"variant"`
}

type createdPlan struct {
	ID      string       `json:"id"`
	Modules []planModule `json:"modules"`
}

func (s *suite) createPlan(ctx context.Context, p plan) (*createdPlan, error) {
	variant, err := json.Marshal(p.Variant)
	if err != nil {
		return nil, err
	}
	config, err := json.Marshal(p.Config)
	if err != nil {
		return nil, err
	}
	var c createdPlan
	q := url.Values{"planName": {testPlan}, "variant": {string(variant)}}
	if _, err := s.call(ctx, http.MethodPost, "api/plan", q, config, &c); err != nil {
		return nil, err
	}
	if c.ID == "" || len(c.Modules) == 0 {
		return nil, fmt.Errorf("plan %s: the suite returned no plan id or no module", p.Name)
	}
	return &c, nil
}

// moduleInfo is what the suite says about a module that runs.
type moduleInfo struct {
	Status string `json:"status"`
	Result string `json:"result"`
}

// logEntry is one entry of a module's log.
type logEntry struct {
	Result string `json:"result"`
	Src    string `json:"src"`
	Msg    string `json:"msg"`
}

// moduleResult is how one module of a plan ended.
type moduleResult struct {
	Module   string   `json:"module"`
	ID       string   `json:"id,omitempty"`
	Status   string   `json:"status"`
	Result   string   `json:"result"`
	Warnings []string `json:"warnings,omitempty"` // the src of every WARNING entry of the log
	Error    string   `json:"error,omitempty"`
}

// runModule runs one module to its end and returns its result and its log.
func (s *suite) runModule(ctx context.Context, planID string, m planModule, deadline time.Duration) (moduleResult, []byte) {
	res := moduleResult{Module: m.TestModule, Status: "TIMEOUT"}
	q := url.Values{"test": {m.TestModule}, "plan": {planID}}
	if len(m.Variant) > 0 {
		v, err := json.Marshal(m.Variant)
		if err != nil {
			res.Error = err.Error()
			return res, nil
		}
		q.Set("variant", string(v))
	}
	var created struct {
		ID string `json:"id"`
	}
	if _, err := s.call(ctx, http.MethodPost, "api/runner", q, nil, &created); err != nil || created.ID == "" {
		res.Error = fmt.Sprintf("start: %v", err)
		return res, nil
	}
	res.ID = created.ID
	mctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	started := false
	for {
		var info moduleInfo
		if _, err := s.call(mctx, http.MethodGet, "api/info/"+created.ID, nil, nil, &info); err != nil {
			res.Error = err.Error()
		} else {
			res.Status, res.Result = info.Status, info.Result
			if info.Status == "CONFIGURED" && !started {
				if _, err := s.call(mctx, http.MethodPost, "api/runner/"+created.ID, nil, nil, nil); err != nil {
					res.Error = err.Error()
				} else {
					started = true
				}
			}
			if info.Status == "FINISHED" || info.Status == "INTERRUPTED" {
				res.Error = ""
				break
			}
		}
		select {
		case <-mctx.Done():
			if res.Status != "FINISHED" && res.Status != "INTERRUPTED" {
				res.Status = "TIMEOUT"
				// Stop the module on the suite, so that it does not run beside the next one.
				if _, err := s.call(ctx, http.MethodDelete, "api/runner/"+created.ID, nil, nil, nil); err != nil {
					res.Error = strings.TrimSpace(res.Error + " stop: " + err.Error())
				}
			}
		case <-time.After(pollEvery):
			continue
		}
		break
	}
	raw, err := s.call(ctx, http.MethodGet, "api/log/"+created.ID, nil, nil, nil)
	if err != nil {
		res.Error = strings.TrimSpace(res.Error + " log: " + err.Error())
		return res, nil
	}
	var entries []logEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		res.Error = strings.TrimSpace(res.Error + " log: " + err.Error())
		return res, raw
	}
	for _, e := range entries {
		if e.Result == "WARNING" && !slices.Contains(res.Warnings, e.Src) {
			res.Warnings = append(res.Warnings, e.Src)
		}
	}
	return res, raw
}

// expectation is what PRD-040 recorded for one plan.
type expectation struct {
	Modules          int      `yaml:"modules" json:"modules"`
	Passed           int      `yaml:"passed" json:"passed"`
	Review           int      `yaml:"review" json:"review"`
	Warning          int      `yaml:"warning" json:"warning"`
	Failed           int      `yaml:"failed" json:"failed"`
	ExpectedFailures []string `yaml:"expectedFailures" json:"expectedFailures"`
	AllowedWarnings  []string `yaml:"allowedWarnings" json:"allowedWarnings"`
}

type expectations struct {
	Plans map[string]expectation `yaml:"plans"`
}

func loadExpectations(path string) (*expectations, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var e expectations
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&e); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(e.Plans) == 0 {
		return nil, fmt.Errorf("%s: no plan", path)
	}
	return &e, nil
}

// verdict is the judgement of one plan.
type verdict struct {
	Plan    string         `json:"plan"`
	Green   bool           `json:"green"`
	Reasons []string       `json:"reasons,omitempty"` // why the plan is red
	Notes   []string       `json:"notes,omitempty"`   // differences that do not make it red
	Tally   map[string]int `json:"tally"`
	Modules []moduleResult `json:"modules"`
}

// judge compares how a plan's modules ended with what PRD-040 recorded. A plan is red for a
// module that did not finish (the suite interrupts a module when a condition fails, so a failure
// PRD-040 expected may end FINISHED or INTERRUPTED), a failure not expected, a warning from a
// condition not allowed or whose log was not read, or another number of modules; other
// differences in the tally are notes.
func judge(name string, exp expectation, results []moduleResult) verdict {
	v := verdict{Plan: name, Tally: map[string]int{}, Modules: results}
	for _, r := range results {
		v.Tally[r.Result]++
		before := len(v.Reasons)
		switch {
		case r.Result == "FAILED" && slices.Contains(exp.ExpectedFailures, r.Module) && (r.Status == "FINISHED" || r.Status == "INTERRUPTED"):
		case r.Status != "FINISHED":
			v.Reasons = append(v.Reasons, strings.TrimSpace(fmt.Sprintf("%s ended %s %s", r.Module, r.Status, r.Error)))
		case r.Result == "FAILED":
			v.Reasons = append(v.Reasons, r.Module+" failed, not expected")
		case r.Result == "WARNING" && r.Error != "":
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s warned, but its log was not read: %s", r.Module, r.Error))
		case r.Result == "WARNING" && len(r.Warnings) == 0:
			v.Reasons = append(v.Reasons, r.Module+" warned, but its log names no warning")
		case r.Result == "WARNING":
			for _, w := range r.Warnings {
				if !slices.Contains(exp.AllowedWarnings, w) {
					v.Reasons = append(v.Reasons, fmt.Sprintf("%s warned by %s, not allowed", r.Module, w))
				}
			}
		}
		if len(v.Reasons) == before && r.Error != "" {
			v.Notes = append(v.Notes, fmt.Sprintf("%s: %s", r.Module, r.Error))
		}
	}
	if len(results) != exp.Modules {
		v.Reasons = append(v.Reasons, fmt.Sprintf("%d modules, PRD-040 ran %d", len(results), exp.Modules))
	}
	for _, f := range exp.ExpectedFailures {
		if !slices.ContainsFunc(results, func(r moduleResult) bool { return r.Module == f && r.Result == "FAILED" }) {
			v.Notes = append(v.Notes, f+" did not fail as PRD-040 recorded")
		}
	}
	for _, t := range []struct {
		result string
		want   int
	}{{"PASSED", exp.Passed}, {"REVIEW", exp.Review}, {"WARNING", exp.Warning}, {"FAILED", exp.Failed}} {
		if v.Tally[t.result] != t.want {
			v.Notes = append(v.Notes, fmt.Sprintf("%s %d, PRD-040 recorded %d", t.result, v.Tally[t.result], t.want))
		}
	}
	sort.Strings(v.Reasons)
	v.Green = len(v.Reasons) == 0
	return v
}

func runCommand(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "the folder setup wrote")
	base := fs.String("suite", "", "the conformance suite's address, for example http://127.0.0.1:8080")
	expFile := fs.String("expectations", "", "the expectations of PRD-040 (expectations.yaml)")
	evidence := fs.String("evidence", "", "the folder to keep the logs, the exports and the summary in")
	only := fs.String("plans", "", "the plans to run, separated by commas (all four by default)")
	deadline := fs.Duration("module-timeout", 10*time.Minute, "how long one module may run")
	if err := fs.Parse(args); err != nil || *out == "" || *base == "" || *expFile == "" || *evidence == "" || fs.NArg() > 0 || *deadline <= 0 {
		return fmt.Errorf("%w: run needs --out, --suite, --expectations and --evidence", errUsage)
	}
	exp, err := loadExpectations(*expFile)
	if err != nil {
		return err
	}
	var names []string
	for _, s := range planSpecs {
		names = append(names, s.Name)
	}
	if *only != "" {
		names = nil
		for _, n := range strings.Split(*only, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		if len(names) == 0 {
			return fmt.Errorf("%w: --plans names no plan", errUsage)
		}
	}
	for _, n := range names {
		if _, ok := exp.Plans[n]; !ok {
			return fmt.Errorf("%w: plan %q has no expectation", errUsage, n)
		}
	}
	if err := os.MkdirAll(*evidence, 0o750); err != nil {
		return err
	}
	s := &suite{base: *base, http: &http.Client{Timeout: time.Minute}}
	var verdicts []verdict
	red := false
	for _, n := range names {
		v, err := runPlan(ctx, s, *out, *evidence, n, exp.Plans[n], *deadline)
		if err != nil {
			v = verdict{Plan: n, Reasons: []string{err.Error()}, Tally: map[string]int{}}
		}
		verdicts = append(verdicts, v)
		state := "as expected"
		if !v.Green {
			state, red = "NOT as expected", true
		}
		_, _ = fmt.Fprintf(stdout, "plan %s: %s; passed %d, review %d, warning %d, failed %d, skipped %d\n", n, state,
			v.Tally["PASSED"], v.Tally["REVIEW"], v.Tally["WARNING"], v.Tally["FAILED"], v.Tally["SKIPPED"])
		for _, r := range v.Reasons {
			_, _ = fmt.Fprintf(stdout, "  red: %s\n", r)
		}
		for _, r := range v.Notes {
			_, _ = fmt.Fprintf(stdout, "  note: %s\n", r)
		}
		// The summary is written after each plan, so that a run cut short keeps the verdicts so far.
		if err := writeJSON(filepath.Join(*evidence, "summary.json"), verdicts); err != nil {
			return err
		}
	}
	if red {
		return errRed
	}
	return nil
}

// runPlan creates one plan on the suite, runs its modules one after another and keeps their
// logs and the plan's export under evidence.
func runPlan(ctx context.Context, s *suite, out, evidence, name string, exp expectation, deadline time.Duration) (verdict, error) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(out, "plans", name+".json")))
	if err != nil {
		return verdict{}, err
	}
	var p plan
	if err := json.Unmarshal(raw, &p); err != nil {
		return verdict{}, fmt.Errorf("plan %s: %w", name, err)
	}
	created, err := s.createPlan(ctx, p)
	if err != nil {
		return verdict{}, err
	}
	dir := filepath.Join(evidence, name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return verdict{}, err
	}
	var results []moduleResult
	for _, m := range created.Modules {
		if !moduleName.MatchString(m.TestModule) {
			return verdict{}, fmt.Errorf("plan %s: the suite named a module %q", name, m.TestModule)
		}
		res, log := s.runModule(ctx, created.ID, m, deadline)
		results = append(results, res)
		if err := writeJSON(filepath.Join(dir, m.TestModule+".json"), map[string]any{"result": res, "log": json.RawMessage(orNull(log))}); err != nil {
			return verdict{}, err
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return verdict{}, ctx.Err()
		}
	}
	zip, err := s.call(ctx, http.MethodGet, "api/plan/exporthtml/"+created.ID, nil, nil, nil)
	v := judge(name, exp, results)
	if err != nil {
		v.Notes = append(v.Notes, "no export: "+err.Error())
	} else if err := os.WriteFile(filepath.Join(evidence, name+".zip"), zip, 0o600); err != nil {
		return verdict{}, err
	}
	return v, nil
}

func orNull(raw []byte) []byte {
	if len(raw) == 0 || !json.Valid(raw) {
		return []byte("null")
	}
	return raw
}
