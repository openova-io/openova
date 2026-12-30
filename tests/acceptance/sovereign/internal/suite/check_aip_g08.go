package suite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check AIP-G08, An agent calls a platform tool (AIP-203,
// docs/adr/0030-model-plane.md). The Organization release of bp-kagent
// (platform/kagent) holds the agent conformance-probe: the model alias
// conformance-echo and one tool, list_applications of the platform's tool
// server (the RemoteMCPServer openova-mcp), each passed the caller's token.
// The scripted back end of conformance-echo answers a turn that offers tools
// with one call of the first tool, and a turn that ends with a tool result
// with "echo:" and that result. In the first region:
//  1. the Agent conformance-probe of the namespace conformance is Ready
//     within wait; a missing Agent is waited for like one that is not Ready,
//     since the Organization's release may not be applied yet;
//  2. an agent token of Organization conformance for that agent is minted,
//     as check AIP-G07 does; it is never recorded;
//  3. a port forward reaches the A2A address of the Organization's kagent
//     controller, conformance/kagent-controller:8083;
//  4. one turn with the token as Bearer ends COMPLETED, and its answer is
//     "echo:" and the result of list_applications: an ApplicationList whose
//     total equals its items and the entries the tool server dropped to fit
//     the answer, every item of Organization conformance (aipG08List). The
//     answer "echo:" and the sent text means the agent called no tool;
//  5. the same turn without a token is refused: HTTP 401 or 403, a JSON-RPC
//     error, a task that ends in another state than COMPLETED and a completed
//     answer that aipG08List refuses are refusals; an ApplicationList, even
//     an empty one, fails the step, and so do no answer, any other HTTP
//     status, a body that is not JSON-RPC and an A2A -32004 that never
//     clears, since they cannot be told from an outage.
//
// A SendMessage that kagent answers with A2A error -32004 (the session is
// not available yet, right after the Agent became Ready) is sent again after
// the retryAfterMs it names, at most tries times. A turn that has not ended
// is read with GetTask until it ends; one that waits for input or for
// authentication, or has not ended within wait, is cancelled with
// CancelTask. The check creates nothing; the forward is stopped by a
// deferred call registered before it opens, so also when a later step fails.
const aipG08ID = "AIP-G08"

const (
	aipG08Service     = "kagent-controller" // the A2A Service of the Organization release
	aipG08Port        = 8083
	aipG08User        = "catalyst-conformance" // the header X-User-Id
	aipG08Ask         = "list my applications"
	aipG08MaxBody     = 1 << 20
	aipG08Ready       = 3 * time.Minute
	aipG08Cancel      = 10 * time.Second // how long a CancelTask may take
	aipG08RetryMin    = 100 * time.Millisecond
	aipG08RetryMax    = 5 * time.Second
	aipG08NotAccepted = -32004 // KAGENT_SEND_NOT_ACCEPTED
	aipG08Unwrap      = 6      // the most wrappings of a tool result that are opened
)

// The A2A 1.0 task states the check tells apart.
const (
	aipG08Completed     = "TASK_STATE_COMPLETED"
	aipG08Failed        = "TASK_STATE_FAILED"
	aipG08Canceled      = "TASK_STATE_CANCELED"
	aipG08Rejected      = "TASK_STATE_REJECTED"
	aipG08InputRequired = "TASK_STATE_INPUT_REQUIRED"
	aipG08AuthRequired  = "TASK_STATE_AUTH_REQUIRED"
)

// aipG08Dropped is the entry the tool server puts in a list it cut to fit
// an answer: the entries dropped and the length of the list.
var aipG08Dropped = regexp.MustCompile(`^\[\.\.\. (\d+) of (\d+) entries dropped \.\.\.\]$`)

// aipG08EnvType is what follows "<organization>-" in the name of an
// Environment or a namespace of the Organization: one env type.
var aipG08EnvType = regexp.MustCompile(`^[a-z0-9]+$`)

type aipG08Check struct {
	kubectl kubectlFunc
	forward forwardFunc
	mint    func(ctx context.Context, cc *CheckContext, region kube.Region, agent string) (string, error)
	http    *http.Client
	wait    time.Duration // how long a turn may take to end, read with GetTask
	every   time.Duration // between two reads
	tries   int           // SendMessage calls while kagent answers -32004
}

func init() {
	RegisterCheck(aipG08Check{kubectl: kube.Region.Run, forward: portForward, mint: mintAgentToken,
		http: &http.Client{Timeout: 120 * time.Second}, wait: aipG08Ready, every: 2 * time.Second, tries: 10})
}

func (aipG08Check) ID() string { return aipG08ID }

type aipG08Part struct {
	Text *string         `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

type aipG08Message struct {
	MessageID string       `json:"messageId,omitempty"`
	Role      string       `json:"role,omitempty"`
	Parts     []aipG08Part `json:"parts"`
}

type aipG08Task struct {
	ID     string `json:"id"`
	Status struct {
		State   string         `json:"state"`
		Message *aipG08Message `json:"message"`
	} `json:"status"`
	Artifacts []struct {
		Parts []aipG08Part `json:"parts"`
	} `json:"artifacts"`
}

// aipG08Turn is what one turn of the agent answered.
type aipG08Turn struct {
	task   string // the task id; empty when the agent answered with a message
	state  string
	answer string // the last text of the task's artifacts, else of its status message
	status string // the text of the task's status message
	sends  int    // SendMessage calls, those answered -32004 included
}

// aipG08RPCError is a JSON-RPC error answer.
type aipG08RPCError struct {
	method  string
	code    int
	message string
	data    json.RawMessage
}

func (e *aipG08RPCError) Error() string {
	return fmt.Sprintf("A2A %s: error %d: %s", e.method, e.code, e.message)
}

// aipG08HTTPError is an answer with another HTTP status than 200.
type aipG08HTTPError struct {
	method string
	status int
}

func (e *aipG08HTTPError) Error() string {
	return fmt.Sprintf("A2A %s: HTTP %d", e.method, e.status)
}

func (c aipG08Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address, which mints the agent token")
	}
	region := cc.Regions[0]
	agent := aipG07Org + "/" + aipG07Agent
	if !checkStep(rec, aipG08ID, 1, "the Agent "+agent+" is Ready", func(ev Evidence) error {
		last, err := poll(ctx, c.wait, c.every, func() (bool, string, error) {
			out, err := c.kubectl(region, ctx, nil, "-n", aipG07Org, "get", "agents.api.kagent.dev", aipG07Agent, "-o",
				`jsonpath={range .status.conditions[?(@.type=="Ready")]}{.status}|{.reason}|{.message}{end}`)
			if err != nil {
				return false, strings.TrimSpace(err.Error()), nil
			}
			f := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
			if f[0] == "" {
				return false, "the Agent has no Ready condition", nil
			}
			f = append(f, "", "")
			return f[0] == "True", fmt.Sprintf("Ready %s (%s): %s", f[0], f[1], f[2]), nil
		})
		ev["ready"] = last
		if err != nil {
			return fmt.Errorf("the Agent %s is not Ready: %v", agent, err)
		}
		return nil
	}) {
		return nil
	}
	var token string
	if !checkStep(rec, aipG08ID, 2, "an agent token of Organization "+aipG07Org+" is minted for "+aipG07Agent, func(ev Evidence) error {
		var err error
		if token, err = c.mint(ctx, cc, region, aipG07Agent); err != nil {
			return fmt.Errorf("the agent token: %v", err)
		}
		ev["token_minted"] = true
		return nil
	}) {
		return nil
	}
	var base string
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, aipG08ID, 3, "the A2A address of the Organization's agent runtime is reached", func(ev Evidence) error {
		addr, end, err := c.forward(ctx, region, aipG07Org, aipG08Service, aipG08Port)
		if err != nil {
			return err
		}
		stop, base = end, "http://"+addr+"/agents/"+aipG07Org+"/"+aipG07Agent
		ev["service"], ev["port"] = aipG07Org+"/"+aipG08Service, aipG08Port
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, aipG08ID, 4, "a turn with the caller's token calls list_applications and answers the Organization's applications", func(ev Evidence) error {
		t, err := c.turn(ctx, base, token, aipG08Ask)
		ev["task"], ev["state"], ev["sends"], ev["answer"] = t.task, t.state, t.sends, aipG08Short(t.answer)
		if err != nil {
			return err
		}
		if t.state != aipG08Completed {
			return fmt.Errorf("the turn ended %s (task %s): %q", t.state, t.task, aipG08Short(t.status))
		}
		n, err := aipG08List(t.answer, aipG08Ask)
		ev["applications"] = n
		return err
	}) {
		return nil
	}
	checkStep(rec, aipG08ID, 5, "the same turn without a token is refused", func(ev Evidence) error {
		t, err := c.turn(ctx, base, "", aipG08Ask)
		ev["task"], ev["state"], ev["sends"], ev["answer"] = t.task, t.state, t.sends, aipG08Short(t.answer)
		why, err := aipG08Refused(t, err)
		ev["refused"] = why
		return err
	})
	return nil
}

// aipG08Refused judges the turn without a token: it returns how the turn
// was refused, or an error when it was not refused or the answer cannot be
// told from an outage.
func aipG08Refused(t aipG08Turn, err error) (string, error) {
	var he *aipG08HTTPError
	var re *aipG08RPCError
	switch {
	case errors.As(err, &he) && (he.status == http.StatusUnauthorized || he.status == http.StatusForbidden):
		return he.Error(), nil
	case errors.As(err, &re) && re.code != aipG08NotAccepted:
		return re.Error(), nil
	case err != nil:
		return "", fmt.Errorf("the turn without a token got no answer, which cannot be told from a refusal: %v", err)
	case t.state != aipG08Completed:
		return "the turn ended " + t.state, nil
	}
	n, lerr := aipG08List(t.answer, aipG08Ask)
	if lerr != nil {
		return "the answer is no list: " + lerr.Error(), nil
	}
	return "", fmt.Errorf("the turn without a token was answered an ApplicationList of %d applications (task %s)", n, t.task)
}

// turn sends text as one user message and returns the turn once it ended,
// or was cancelled. An empty bearer sends no Authorization header.
func (c aipG08Check) turn(ctx context.Context, base, bearer, text string) (aipG08Turn, error) {
	var t aipG08Turn
	id, err := aipG08NewID()
	if err != nil {
		return t, err
	}
	params := map[string]any{
		"message":       aipG08Message{MessageID: id, Role: "ROLE_USER", Parts: []aipG08Part{{Text: &text}}},
		"configuration": map[string]any{"returnImmediately": false},
	}
	var result json.RawMessage
	for {
		t.sends++
		result, err = c.call(ctx, base, bearer, "SendMessage", params)
		var re *aipG08RPCError
		if !errors.As(err, &re) || re.code != aipG08NotAccepted {
			break
		}
		if t.sends >= c.tries {
			return t, fmt.Errorf("%w (still after %d sends)", err, t.sends)
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(aipG08RetryAfter(re.data)):
		}
	}
	if err != nil {
		return t, err
	}
	var outer struct {
		Task    *aipG08Task    `json:"task"`
		Message *aipG08Message `json:"message"`
		Status  *struct{}      `json:"status"`
		Parts   []aipG08Part   `json:"parts"`
	}
	if err := json.Unmarshal(result, &outer); err != nil {
		return t, fmt.Errorf("A2A SendMessage: the result is not a task or a message: %v", err)
	}
	var task aipG08Task
	switch {
	case outer.Task != nil:
		task = *outer.Task
	case outer.Message != nil:
		t.state, t.answer = aipG08Completed, aipG08Text(outer.Message.Parts)
		return t, nil
	case outer.Status != nil:
		if err := json.Unmarshal(result, &task); err != nil {
			return t, fmt.Errorf("A2A SendMessage: %v", err)
		}
	case outer.Parts != nil:
		t.state, t.answer = aipG08Completed, aipG08Text(outer.Parts)
		return t, nil
	default:
		return t, errors.New("A2A SendMessage: the result is neither a task nor a message")
	}
	return c.end(ctx, base, bearer, task, t)
}

// end reads task with GetTask until it ended, cancels it when it waits for
// input or authentication or has not ended within wait, and returns the turn.
func (c aipG08Check) end(ctx context.Context, base, bearer string, task aipG08Task, t aipG08Turn) (aipG08Turn, error) {
	t.task, t.state = task.ID, task.Status.State
	if t.task == "" {
		return t, fmt.Errorf("A2A SendMessage: a task in state %q without an id", t.state)
	}
	if !aipG08Ended(t.state) && !aipG08Interrupted(t.state) {
		_, err := poll(ctx, c.wait, c.every, func() (bool, string, error) {
			r, err := c.call(ctx, base, bearer, "GetTask", map[string]any{"id": t.task})
			if err != nil {
				return false, "", err
			}
			var next aipG08Task
			if err := json.Unmarshal(r, &next); err != nil {
				return false, "", fmt.Errorf("A2A GetTask: the result is not a task: %v", err)
			}
			if next.ID != t.task {
				return false, "", fmt.Errorf("A2A GetTask %s answered task %q", t.task, next.ID)
			}
			task, t.state = next, next.Status.State
			return aipG08Ended(t.state) || aipG08Interrupted(t.state), t.state, nil
		})
		if err != nil {
			return t, c.cancel(ctx, base, bearer, t, fmt.Errorf("task %s did not end: %v", t.task, err))
		}
	}
	if aipG08Interrupted(t.state) {
		return t, c.cancel(ctx, base, bearer, t, nil)
	}
	var parts []aipG08Part
	for _, a := range task.Artifacts {
		parts = append(parts, a.Parts...)
	}
	if task.Status.Message != nil {
		t.status = aipG08Text(task.Status.Message.Parts)
	}
	if t.answer = aipG08Text(parts); t.answer == "" {
		t.answer = t.status
	}
	return t, nil
}

// cancel sends CancelTask for the turn's task and returns cause, or the
// failed cancel with it.
func (c aipG08Check) cancel(ctx context.Context, base, bearer string, t aipG08Turn, cause error) error {
	cctx, done := context.WithTimeout(context.WithoutCancel(ctx), aipG08Cancel)
	defer done()
	if _, err := c.call(cctx, base, bearer, "CancelTask", map[string]any{"id": t.task}); err != nil {
		return fmt.Errorf("task %s is %s and CancelTask failed: %v (%v)", t.task, t.state, err, cause)
	}
	return cause
}

func aipG08Ended(state string) bool {
	return slices.Contains([]string{aipG08Completed, aipG08Failed, aipG08Canceled, aipG08Rejected}, state)
}

func aipG08Interrupted(state string) bool {
	return state == aipG08InputRequired || state == aipG08AuthRequired
}

// aipG08Text is the last text part that is not blank, or "".
func aipG08Text(parts []aipG08Part) string {
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i].Text != nil && strings.TrimSpace(*parts[i].Text) != "" {
			return strings.TrimSpace(*parts[i].Text)
		}
	}
	return ""
}

// call sends one JSON-RPC request and returns its result.
func (c aipG08Check) call(ctx context.Context, url, bearer, method string, params any) (json.RawMessage, error) {
	id, err := aipG08NewID()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %v", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("X-User-Id", aipG08User)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, aipG08MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %v", method, err)
	}
	if len(data) > aipG08MaxBody {
		return nil, fmt.Errorf("A2A %s: the answer is longer than %d bytes", method, aipG08MaxBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &aipG08HTTPError{method: method, status: resp.StatusCode}
	}
	var r struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &r); err != nil || r.JSONRPC != "2.0" {
		return nil, fmt.Errorf("A2A %s: the answer is not JSON-RPC 2.0: %q", method, aipG08Short(string(data)))
	}
	if r.Error != nil {
		return nil, &aipG08RPCError{method: method, code: r.Error.Code, message: r.Error.Message, data: r.Error.Data}
	}
	if len(r.Result) == 0 || string(r.Result) == "null" {
		return nil, fmt.Errorf("A2A %s: the answer has no result", method)
	}
	return r.Result, nil
}

// aipG08RetryAfter is the wait that the data of an A2A -32004 names in
// retryAfterMs, a number or a numeric string, found in the data itself or
// in an object or a list within it. It is aipG08RetryMin when none is found,
// and kept within aipG08RetryMin and aipG08RetryMax.
func aipG08RetryAfter(data json.RawMessage) time.Duration {
	d := aipG08RetryMin
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if len(bytes.TrimSpace(data)) > 0 && dec.Decode(&v) == nil {
		if ms, ok := aipG08FindRetry(v, 0); ok {
			d = time.Duration(ms * float64(time.Millisecond))
		}
	}
	return min(max(d, aipG08RetryMin), aipG08RetryMax)
}

func aipG08FindRetry(v any, depth int) (float64, bool) {
	if depth > 3 {
		return 0, false
	}
	switch t := v.(type) {
	case map[string]any:
		if r, ok := t["retryAfterMs"]; ok {
			var s string
			switch n := r.(type) {
			case json.Number:
				s = n.String()
			case string:
				s = n
			}
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return f, true
			}
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if f, ok := aipG08FindRetry(t[k], depth+1); ok {
				return f, true
			}
		}
	case []any:
		for _, e := range t {
			if f, ok := aipG08FindRetry(e, depth+1); ok {
				return f, true
			}
		}
	}
	return 0, false
}

// aipG08List judges the answer of a turn that sent the text sent: "echo:"
// and the result of list_applications. The result may reach the model as
// the tool server's JSON, as a JSON string of it, as the MCP tool result
// that holds it in text content, or under a key "result"; up to
// aipG08Unwrap of these wrappings are opened. A tool result that is an
// error refuses. The list must be an ApplicationList whose total equals its
// items and the entries the tool server dropped to fit the answer, every
// item of Organization conformance. It returns the total.
func aipG08List(answer, sent string) (int, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(answer), "echo:")
	if !ok {
		return 0, fmt.Errorf("the answer %q does not start with \"echo:\": the alias conformance-echo did not write it", aipG08Short(answer))
	}
	if rest = strings.TrimSpace(rest); rest == strings.TrimSpace(sent) {
		return 0, errors.New("the answer echoes the sent text: the agent called no tool")
	}
	v, err := aipG08Decode(rest)
	if err != nil {
		return 0, fmt.Errorf("the tool result %q is not JSON: %v", aipG08Short(rest), err)
	}
	for range aipG08Unwrap {
		switch t := v.(type) {
		case string:
			if v, err = aipG08Decode(t); err != nil {
				return 0, fmt.Errorf("the tool result is the text %q, not an ApplicationList", aipG08Short(t))
			}
			continue
		case map[string]any:
			if isErr, _ := t["isError"].(bool); isErr || t["error"] != nil {
				return 0, fmt.Errorf("the tool answered an error: %q", aipG08Short(rest))
			}
			if _, ok := t["items"]; ok || t["kind"] != nil {
				return aipG08Items(t)
			}
			if content, ok := t["content"].([]any); ok {
				var b strings.Builder
				for _, p := range content {
					if m, ok := p.(map[string]any); ok && m["type"] == "text" {
						s, _ := m["text"].(string)
						b.WriteString(s)
					}
				}
				v = b.String()
				continue
			}
			if r, ok := t["result"]; ok {
				v = r
				continue
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			return 0, fmt.Errorf("the tool result has the keys %v, not an ApplicationList", keys)
		default:
			return 0, fmt.Errorf("the tool result is %v, not an ApplicationList", t)
		}
	}
	return 0, fmt.Errorf("the tool result is wrapped more than %d times", aipG08Unwrap)
}

// aipG08Items judges one ApplicationList of the tool server.
func aipG08Items(list map[string]any) (int, error) {
	if kind, _ := list["kind"].(string); kind != "ApplicationList" {
		return 0, fmt.Errorf("the tool result is of kind %v, not an ApplicationList", list["kind"])
	}
	items, ok := list["items"].([]any)
	if !ok && list["items"] != nil {
		return 0, fmt.Errorf("the ApplicationList's items are %T, not a list", list["items"])
	}
	n, ok := list["total"].(json.Number)
	total, err := n.Int64()
	if !ok || err != nil || total < 0 {
		return 0, fmt.Errorf("the ApplicationList's total is %v, not a count", list["total"])
	}
	count := int64(0)
	for i, it := range items {
		switch e := it.(type) {
		case map[string]any:
			count++
			scoped := false
			for _, key := range []string{"environment", "namespace"} {
				s, isText := e[key].(string)
				if e[key] != nil && !isText {
					return 0, fmt.Errorf("application %v has the %s %v", e["name"], key, e[key])
				}
				if s != "" {
					scoped = true
				}
				if org, env, _ := strings.Cut(s, "-"); s != "" && (org != aipG07Org || (env != "" && !aipG08EnvType.MatchString(env)) || strings.HasSuffix(s, "-")) {
					return 0, fmt.Errorf("application %v is in the %s %q, which is not of Organization %s", e["name"], key, s, aipG07Org)
				}
			}
			if !scoped {
				return 0, fmt.Errorf("application %v names neither an Environment nor a namespace", e["name"])
			}
		case string:
			m := aipG08Dropped.FindStringSubmatch(e)
			if m == nil {
				return 0, fmt.Errorf("entry %d of the ApplicationList is the text %q", i, aipG08Short(e))
			}
			dropped, err1 := strconv.ParseInt(m[1], 10, 64)
			of, err2 := strconv.ParseInt(m[2], 10, 64)
			if err1 != nil || err2 != nil || of != total {
				return 0, fmt.Errorf("entry %d of the ApplicationList drops entries of a list of %s, its total is %d", i, m[2], total)
			}
			count += dropped
		default:
			return 0, fmt.Errorf("entry %d of the ApplicationList is %v", i, it)
		}
	}
	if count != total {
		return 0, fmt.Errorf("the ApplicationList holds %d applications and says total %d", count, total)
	}
	return int(total), nil
}

// aipG08Decode decodes one JSON document, numbers kept as json.Number.
func aipG08Decode(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON document")
	}
	return v, nil
}

// aipG08Short is s cut to 300 characters for a reason or the evidence.
func aipG08Short(s string) string {
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "..."
	}
	return s
}

// aipG08NewID is a random id of a message or a request.
func aipG08NewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
