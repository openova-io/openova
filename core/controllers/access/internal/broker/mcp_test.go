package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// toolRules is the rule file of the review tests with a redaction of what
// follows PASSWORD=.
const toolRules = reviewRules + "redactions:\n" + `- {id: password, pattern: '(PASSWORD=)\S+', replace: '${1}[redacted]'}` + "\n"

// reviewAgent is the user name of the review agent's service account.
const reviewAgent = "system:serviceaccount:access-review:review-agent"

// modelStore is the API reader with the model gateway's alias review in
// model-gateway, of the backend given ("" for no such alias, "-" for an alias
// of no label at all), or failing with err; a read of a target fails with
// targetErr when set. It counts the reads of a model and the lists of sessions.
type modelStore struct {
	client.Reader
	backend     string
	err         error
	targetErr   error
	gets, lists int
}

func (m *modelStore) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*accessv1.AccessTarget); ok && m.targetErr != nil {
		return m.targetErr
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return m.Reader.Get(ctx, key, obj, opts...)
	}
	m.gets++
	switch {
	case u.GroupVersionKind() != modelKind:
		return errors.New("not the kind of a model: " + u.GroupVersionKind().String())
	case m.err != nil:
		return m.err
	case m.backend == "" || key != (client.ObjectKey{Namespace: "model-gateway", Name: "review"}):
		return apierrors.NewNotFound(schema.GroupResource{Group: "agentgateway.dev", Resource: "agentgatewaymodels"}, key.Name)
	}
	if m.backend != "-" {
		u.SetLabels(map[string]string{ModelBackendLabel: m.backend})
	}
	return nil
}

func (m *modelStore) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	m.lists++
	return m.Reader.List(ctx, list, opts...)
}

// reviewOn is the review tools on the rig's broker, the alias review of the
// backend given; the token agent is the review agent, other another service
// account, down an API server that does not answer.
func reviewOn(t *testing.T, g *rig, backend string) (*Review, *modelStore) {
	t.Helper()
	rules, err := review.Parse([]byte(toolRules))
	if err != nil {
		t.Fatal(err)
	}
	rv, err := NewReview(g.b, rules, "review", "model-gateway", "access-review", "review-agent")
	if err != nil {
		t.Fatal(err)
	}
	m := &modelStore{Reader: g.b.Reader, backend: backend}
	g.b.Reader = m
	rv.Authenticate = func(_ context.Context, token string) (string, error) {
		switch token {
		case "agent":
			return reviewAgent, nil
		case "other":
			return "system:serviceaccount:acme:default", nil
		case "elsewhere":
			return "system:serviceaccount:acme:review-agent", nil
		case "neighbour":
			return "system:serviceaccount:access-review:default", nil
		case "down":
			return "", errors.New("the API server does not answer")
		}
		return "", errUnauthenticated
	}
	return rv, m
}

// mcpDo is one request to the review tools; auth is the Authorization header.
func mcpDo(rv *Review, method, path, auth, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	rv.ServeHTTP(w, r)
	return w
}

// mcpPost is a POST of body to /mcp with the bearer token given.
func mcpPost(rv *Review, token, body string) *httptest.ResponseRecorder {
	auth := ""
	if token != "" {
		auth = "Bearer " + token
	}
	return mcpDo(rv, http.MethodPost, "/mcp", auth, body)
}

// rpcOf is the JSON-RPC answer of w, which is always 200, JSON and not kept.
func rpcOf(t *testing.T, w *httptest.ResponseRecorder) rpcResponse {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("answer %d %q %q: %s", w.Code, w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"), w.Body.String())
	}
	var resp rpcResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.JSONRPC != "2.0" {
		t.Fatalf("not a JSON-RPC answer (%v): %s", err, w.Body.String())
	}
	return resp
}

// failOf is the code of an answer refused before JSON-RPC, with its status.
func failOf(t *testing.T, w *httptest.ResponseRecorder, status int) string {
	t.Helper()
	var e map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil || w.Code != status || w.Header().Get("Content-Type") != "application/json" || e["message"] == "" {
		t.Fatalf("answer %d %q, want %d (%v): %s", w.Code, w.Header().Get("Content-Type"), status, err, w.Body.String())
	}
	return e["error"]
}

// callTool calls the tool name with args as the review agent: the text of the
// tool's answer and whether it is a refusal.
func callTool(t *testing.T, rv *Review, name string, args any) (string, bool) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	resp := rpcOf(t, mcpPost(rv, "agent", string(b)))
	var r toolResult
	if resp.Error != nil || string(resp.ID) != "7" || json.Unmarshal(resp.Result, &r) != nil || len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Fatalf("tools/call %s: %+v %s", name, resp.Error, resp.Result)
	}
	return r.Content[0].Text, r.IsError
}

// toolCall is callTool with the code of a refusal, "" for an answer.
func toolCall(t *testing.T, rv *Review, name string, args any) (string, string) {
	t.Helper()
	text, isErr := callTool(t, rv, name, args)
	if !isErr {
		return "", text
	}
	var e map[string]string
	if err := json.Unmarshal([]byte(text), &e); err != nil || e["error"] == "" || e["message"] == "" {
		t.Fatalf("a refusal of %s without a code and a sentence: %s", name, text)
	}
	return e["error"], text
}

// sendThen is the rig's sender that runs then after its second send.
type sendThen struct {
	*sender
	then func()
	n    int
}

func (s *sendThen) SendCloudEvent(ctx context.Context, ce natsbus.CloudEvent) error {
	if err := s.sender.SendCloudEvent(ctx, ce); err != nil {
		return err
	}
	if s.n++; s.n == 2 {
		s.then()
	}
	return nil
}

// scriptA and timingA are a terminal stream of s-1 and its timing: ls at 0.5
// seconds, the export at 2, and the rest at 700.
var scriptA, timingA = []string{"Script started\nls\r\n", "export DB_PASSWORD=hunter2\r\n", "late\r\ntail"}, []string{"0.5 4\n1.5 28\n698 6\n"}

// textRig is the sealed recording of s-1 with typescript-0 and its timing, and
// the review tools on it with a model kept in the Sovereign.
func textRig(t *testing.T, script, timing []string) (*rig, *watched, *Review, *modelStore) {
	t.Helper()
	g, w := sealedRig(t, map[string][]string{"typescript-0": script, "typescript-timing-0": timing}, nil)
	rv, m := reviewOn(t, g, "selfhosted")
	return g, w, rv, m
}

// readText is the answer of access_session_text.
type readText struct {
	UID         string     `json:"uid"`
	Stream      string     `json:"stream"`
	FromSeconds int64      `json:"fromSeconds"`
	ToSeconds   int64      `json:"toSeconds"`
	Live        bool       `json:"live"`
	Truncated   bool       `json:"truncated"`
	Lines       []textLine `json:"lines"`
}

func readOf(t *testing.T, rv *Review, args map[string]any) readText {
	t.Helper()
	code, text := toolCall(t, rv, "access_session_text", args)
	var r readText
	if code != "" || json.Unmarshal([]byte(text), &r) != nil {
		t.Fatalf("access_session_text: %s %s", code, text)
	}
	return r
}

func window(from, to int64) map[string]any {
	return map[string]any{"uid": recUID, "stream": "typescript-0", "fromSeconds": from, "toSeconds": to}
}

func chunkGet(name string, n int) string {
	return "get " + strings.TrimPrefix(recording.ChunkKey(recPrefix, name, n), recPrefix)
}

// TestTools_TextOfAWindow: the lines of a window, redacted, each with the
// second it was shown; each stream read is an event sent before its first
// chunk is read, and a chunk after the window is never read.
func TestTools_TextOfAWindow(t *testing.T) {
	g, _, rv, _ := textRig(t, scriptA, timingA)
	code, text := toolCall(t, rv, "access_session_text", window(0, 600))
	var got readText
	if code != "" || json.Unmarshal([]byte(text), &got) != nil {
		t.Fatalf("access_session_text: %s %s", code, text)
	}
	want := []textLine{{0, "ls"}, {2, "export DB_PASSWORD=[redacted]"}}
	if got.UID != recUID || got.Stream != "typescript-0" || got.FromSeconds != 0 || got.ToSeconds != 600 || got.Live || got.Truncated || !reflect.DeepEqual(got.Lines, want) {
		t.Fatalf("the window: %+v", got)
	}
	if strings.Contains(text, "hunter2") {
		t.Fatalf("an unredacted line: %s", text)
	}
	tail := []string{"list typescript-0/", "list typescript-timing-0/", "send " + replayed, "send " + replayed,
		chunkGet("typescript-0", 1), chunkGet("typescript-timing-0", 1), chunkGet("typescript-0", 2)}
	if len(g.log) < len(tail) || !reflect.DeepEqual(g.log[len(g.log)-len(tail):], tail) {
		t.Fatalf("the reads: %q, want the tail %q", g.log, tail)
	}
	sent := g.ev.data(replayed)
	if len(sent) != 2 || sent[0]["stream"] != "typescript-0" || sent[1]["stream"] != "typescript-timing-0" {
		t.Fatalf("the events: %v", sent)
	}
	for _, d := range sent {
		if d["by"] != reviewAgent || d["live"] != false || d["sessionUID"] != recUID || d["prefix"] != recPrefix || d["session"] != "s-1" || d["namespace"] != "acme" {
			t.Fatalf("an event: %v", d)
		}
	}
}

func TestTools_TextWindows(t *testing.T) {
	export, ls := textLine{2, "export DB_PASSWORD=[redacted]"}, textLine{0, "ls"}
	for _, c := range []struct {
		name     string
		timing   string
		from, to int64
		want     []textLine
	}{
		{"from the second second", "0.5 4\n1.5 28\n698 6\n", 1, 600, []textLine{export}},
		{"one second", "0.5 4\n1.5 28\n698 6\n", 2, 2, []textLine{export}},
		{"the first second", "0.5 4\n1.5 28\n698 6\n", 0, 0, []textLine{ls}},
		{"between", "0.5 4\n1.5 28\n698 6\n", 3, 600, nil},
		{"the rest at the last time", "0.5 4\n1.5 28\n", 0, 600, []textLine{ls, export, {2, "late"}, {2, "tail"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, rv, _ := textRig(t, scriptA, []string{c.timing})
			got := readOf(t, rv, window(c.from, c.to))
			if len(got.Lines) != len(c.want) || (len(c.want) > 0 && !reflect.DeepEqual(got.Lines, c.want)) || got.Truncated {
				t.Fatalf("lines %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestTools_TextTruncated(t *testing.T) {
	ten := strings.Repeat(strings.Repeat("a", 1000)+"\r\n", 10)
	script := []string{"Script started\n" + ten, ten, ten, ten, ten, ten, ten}
	_, _, rv, _ := textRig(t, script, []string{"0.5 70140\n"})
	got := readOf(t, rv, window(0, 600))
	if !got.Truncated || len(got.Lines) != 65 || got.Lines[64].Text != strings.Repeat("a", 1000) {
		t.Fatalf("truncated %v after %d lines", got.Truncated, len(got.Lines))
	}
}

// TestTools_TextWhileRecording: a session still recording is read as stored,
// its last timing line not yet whole, and the events say live.
func TestTools_TextWhileRecording(t *testing.T) {
	g, w := sealedRig(t, map[string][]string{"typescript-0": {"Script started\nls\r\nexport DB_PASSWORD=hunter2\r\n"}, "typescript-timing-0": {"0.5 4\n1.5 28\n0.2"}}, nil)
	unseal(w)
	g.put(liveSession())
	rv, _ := reviewOn(t, g, "stub")
	got := readOf(t, rv, window(0, 600))
	if !got.Live || !reflect.DeepEqual(got.Lines, []textLine{{0, "ls"}, {2, "export DB_PASSWORD=[redacted]"}}) {
		t.Fatalf("the live window: %+v", got)
	}
	if sent := g.ev.data(replayed); len(sent) != 2 || sent[0]["live"] != true || sent[1]["live"] != true {
		t.Fatalf("the events: %v", sent)
	}
}

// TestTools_TextLiveBehindTiming: a session still recording whose typescript
// is stored behind its timing is read to the bytes stored so far.
func TestTools_TextLiveBehindTiming(t *testing.T) {
	g, w := sealedRig(t, map[string][]string{"typescript-0": {"Script started\nls\r\nexport DB_PASSWORD=hunter2\r\n"}, "typescript-timing-0": {"0.5 4\n1.5 60\n"}}, nil)
	unseal(w)
	g.put(liveSession())
	rv, _ := reviewOn(t, g, "stub")
	got := readOf(t, rv, window(0, 600))
	if !got.Live || got.Truncated || !reflect.DeepEqual(got.Lines, []textLine{{0, "ls"}, {2, "export DB_PASSWORD=[redacted]"}}) {
		t.Fatalf("the live window behind its timing: %+v", got)
	}
}

// TestTools_TextArgumentsRefused: arguments outside the schema are refused
// before any session is read or event sent.
func TestTools_TextArgumentsRefused(t *testing.T) {
	_, _, rv, m := textRig(t, scriptA, timingA)
	g := rv.B
	for name, args := range map[string]map[string]any{
		"a screen stream":        {"uid": recUID, "stream": "screen-0", "fromSeconds": 0, "toSeconds": 60},
		"a timing stream":        {"uid": recUID, "stream": "typescript-timing-0", "fromSeconds": 0, "toSeconds": 60},
		"no number":              {"uid": recUID, "stream": "typescript-x", "fromSeconds": 0, "toSeconds": 60},
		"no end":                 {"uid": recUID, "stream": "typescript-0", "fromSeconds": 0},
		"before the start":       {"uid": recUID, "stream": "typescript-0", "fromSeconds": -1, "toSeconds": 60},
		"ending before":          {"uid": recUID, "stream": "typescript-0", "fromSeconds": 5, "toSeconds": 4},
		"over ten minutes":       {"uid": recUID, "stream": "typescript-0", "fromSeconds": 0, "toSeconds": 601},
		"a field of no schema":   {"uid": recUID, "stream": "typescript-0", "fromSeconds": 0, "toSeconds": 60, "bytes": 9},
		"no session":             {"stream": "typescript-0", "fromSeconds": 0, "toSeconds": 60},
		"a window as a string":   {"uid": recUID, "stream": "typescript-0", "fromSeconds": "0", "toSeconds": 60},
		"a window of a fraction": {"uid": recUID, "stream": "typescript-0", "fromSeconds": 0.5, "toSeconds": 60},
	} {
		if code, text := toolCall(t, rv, "access_session_text", args); code != "invalid-arguments" {
			t.Errorf("%s: %s %s", name, code, text)
		}
	}
	if m.lists != 0 || len(g.Events.(*sender).sent) != 0 {
		t.Fatalf("read %d times and sent %d events on arguments refused", m.lists, len(g.Events.(*sender).sent))
	}
}

// TestTools_TextRefused: a row per state of the session and of the store; a
// read that does not verify is refused, before the events when the seal says
// so and after them when a chunk changes as it is read.
func TestTools_TextRefused(t *testing.T) {
	for _, c := range []struct {
		name, code string
		script     []string
		timing     []string // nil for no timing stream
		args       map[string]any
		setup      func(g *rig, w *watched, m *modelStore)
		sends      int
	}{
		{name: "a timing line that is not one", code: "integrity-failed", timing: []string{"x y\n"}, sends: 2},
		{name: "a sealed typescript shorter than its timing", code: "integrity-failed", timing: []string{"0.5 4\n1.5 60\n"}, sends: 2},
		{name: "a chunk changed before", code: "integrity-failed", setup: func(_ *rig, w *watched, _ *modelStore) {
			w.Rewrite(recording.ChunkKey(recPrefix, "typescript-0", 2), 0, []byte("export DB_PASSWORD=hunter3\r\n"), nil)
		}},
		{name: "a chunk changed as it is read", code: "integrity-failed", sends: 2, setup: func(g *rig, w *watched, _ *modelStore) {
			g.b.Events = &sendThen{sender: g.ev, then: func() {
				w.Rewrite(recording.ChunkKey(recPrefix, "typescript-0", 2), 0, []byte("export DB_PASSWORD=hunter3\r\n"), nil)
			}}
		}},
		{name: "no audit", code: "audit-unavailable", setup: func(g *rig, _ *watched, _ *modelStore) { g.ev.fail[replayed] = errors.New("no stream") }},
		{name: "the store failing", code: "unavailable", setup: func(_ *rig, w *watched, _ *modelStore) { w.Fail = errors.New("the bucket does not answer") }},
		{name: "no store", code: "unavailable", setup: func(g *rig, _ *watched, _ *modelStore) { g.b.Store = nil }},
		{name: "no verifier", code: "unavailable", setup: func(g *rig, _ *watched, _ *modelStore) { g.b.Verifier = nil }},
		{name: "the sessions not listed", code: "unavailable", setup: func(_ *rig, _ *watched, m *modelStore) {
			m.Reader = listFails{Reader: m.Reader, err: errors.New("the API server does not answer")}
		}},
		{name: "another session's place", code: "not-recorded", args: map[string]any{"uid": "uid-3", "stream": "typescript-0", "fromSeconds": 0, "toSeconds": 60},
			setup: func(g *rig, _ *watched, _ *modelStore) {
				s := recorded("s-3", "uid-3")
				s.Status.Recording.Prefix = recPrefix
				g.put(s)
			}},
		{name: "no recording", code: "not-recorded", args: map[string]any{"uid": "uid-s-2", "stream": "typescript-0", "fromSeconds": 0, "toSeconds": 60},
			setup: func(g *rig, _ *watched, _ *modelStore) { g.put(session("s-2", jane, accessv1.PhaseClosed)) }},
		{name: "a failed recording", code: "not-readable", setup: func(g *rig, _ *watched, _ *modelStore) { g.put(sessionIn(accessv1.RecordingFailed)) }},
		{name: "a seal written, the state not yet", code: "not-readable", setup: func(g *rig, w *watched, _ *modelStore) {
			unseal(w)
			s := sessionIn(accessv1.RecordingStreaming)
			now := metav1.Now()
			s.Status.Recording.SealedAt = &now
			g.put(s)
		}},
		{name: "no such stream", code: "no-stream", args: map[string]any{"uid": recUID, "stream": "typescript-1", "fromSeconds": 0, "toSeconds": 60}},
		{name: "no timing sealed", code: "no-stream", timing: []string{}},
		{name: "no timing yet", code: "not-timed", timing: []string{}, setup: func(g *rig, w *watched, _ *modelStore) {
			unseal(w)
			g.put(liveSession())
		}},
		{name: "no such session", code: "not-found", args: map[string]any{"uid": "uid-9", "stream": "typescript-0", "fromSeconds": 0, "toSeconds": 60}},
	} {
		t.Run(c.name, func(t *testing.T) {
			streams := map[string][]string{"typescript-0": scriptA}
			if c.script != nil {
				streams["typescript-0"] = c.script
			}
			switch {
			case c.timing == nil:
				streams["typescript-timing-0"] = timingA
			case len(c.timing) > 0:
				streams["typescript-timing-0"] = c.timing
			}
			g, w := sealedRig(t, streams, nil)
			rv, m := reviewOn(t, g, "selfhosted")
			if c.setup != nil {
				c.setup(g, w, m)
			}
			args := c.args
			if args == nil {
				args = window(0, 600)
			}
			if code, text := toolCall(t, rv, "access_session_text", args); code != c.code {
				t.Fatalf("%s %s, want %s", code, text, c.code)
			}
			if len(g.ev.sent) != c.sends {
				t.Fatalf("%d events, want %d", len(g.ev.sent), c.sends)
			}
		})
	}
}

// TestTools_TokenReview: the bearer token is reviewed by the API server for
// the audience access-review, and only a token of that audience is taken.
func TestTools_TokenReview(t *testing.T) {
	g := newRig(t)
	rv, m := reviewOn(t, g, "selfhosted")
	var asked [][]string
	g.b.Client = interceptor.NewClient(g.c, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
		tr, ok := o.(*authenticationv1.TokenReview)
		if !ok {
			return c.Create(ctx, o, opts...)
		}
		asked = append(asked, tr.Spec.Audiences)
		switch tr.Spec.Token {
		case "agent":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{ReviewAudience}, User: authenticationv1.UserInfo{Username: reviewAgent}}
		case "wrongaud":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"https://kubernetes.default.svc"}, User: authenticationv1.UserInfo{Username: reviewAgent}}
		case "unauthenticated":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: false, Audiences: []string{ReviewAudience}, User: authenticationv1.UserInfo{Username: reviewAgent}}
		case "boom":
			return errors.New("the API server does not answer")
		}
		return nil
	}})
	rv.Authenticate = nil
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if resp := rpcOf(t, mcpPost(rv, "agent", ping)); resp.Error != nil || string(resp.Result) != "{}" {
		t.Fatalf("the agent's ping: %+v %s", resp.Error, resp.Result)
	}
	for token, status := range map[string]int{"wrongaud": 401, "unauthenticated": 401, "nope": 401, "boom": 503} {
		w := mcpPost(rv, token, ping)
		failOf(t, w, status)
		if status == 401 && w.Header().Get("WWW-Authenticate") != `Bearer realm="access-review", error="invalid_token"` {
			t.Fatalf("%s: %q", token, w.Header().Get("WWW-Authenticate"))
		}
	}
	if len(asked) != 5 {
		t.Fatalf("%d token reviews, want 5", len(asked))
	}
	for _, a := range asked {
		if !reflect.DeepEqual(a, []string{ReviewAudience}) {
			t.Fatalf("a review for the audiences %q", a)
		}
	}
	if m.gets != 0 {
		t.Fatalf("a model read for a ping")
	}
}

// TestTools_Authorize: only the review agent's service account is answered.
func TestTools_Authorize(t *testing.T) {
	g := newRig(t)
	rv, m := reviewOn(t, g, "selfhosted")
	ping := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"access_session_get","arguments":{"uid":"uid-1"}}}`
	for _, c := range []struct {
		name, auth, code, challenge string
		status                      int
	}{
		{"no token", "", "unauthenticated", `Bearer realm="access-review"`, 401},
		{"another scheme", "Basic YWdlbnQ=", "unauthenticated", `Bearer realm="access-review"`, 401},
		{"an empty token", "Bearer ", "unauthenticated", `Bearer realm="access-review"`, 401},
		{"a token not taken", "Bearer x", "unauthenticated", `Bearer realm="access-review", error="invalid_token"`, 401},
		{"the API server down", "Bearer down", "unavailable", "", 503},
		{"another service account", "Bearer other", "not-agent", "", 403},
		{"the agent's name in another namespace", "Bearer elsewhere", "not-agent", "", 403},
		{"another name in the agent's namespace", "Bearer neighbour", "not-agent", "", 403},
	} {
		w := mcpDo(rv, http.MethodPost, "/mcp", c.auth, ping)
		if code := failOf(t, w, c.status); code != c.code || w.Header().Get("WWW-Authenticate") != c.challenge {
			t.Errorf("%s: %s %q", c.name, code, w.Header().Get("WWW-Authenticate"))
		}
	}
	rv.AgentServiceAccount = ""
	if code := failOf(t, mcpPost(rv, "agent", ping), 403); code != "no-agent" {
		t.Fatalf("no agent account name configured: %s", code)
	}
	rv.AgentNamespace, rv.AgentServiceAccount = "", "review-agent"
	if code := failOf(t, mcpPost(rv, "agent", ping), 403); code != "no-agent" {
		t.Fatalf("no agent namespace configured: %s", code)
	}
	if m.gets != 0 || m.lists != 0 {
		t.Fatalf("a caller refused reached the tools: %d %d", m.gets, m.lists)
	}
}

// TestTools_Fence: no tool runs unless the model alias is served by a backend
// that keeps data in the Sovereign.
func TestTools_Fence(t *testing.T) {
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "agentgateway.dev", Kind: "AgentgatewayModel"}, SearchedVersions: []string{"v1alpha1"}}
	for _, c := range []struct {
		name, alias, backend, code string
		err                        error
		gets                       int
	}{
		{name: "no alias", code: "model-not-in-sovereign"},
		{name: "no such alias", alias: "review", code: "model-not-in-sovereign", gets: 1},
		{name: "no model kind", alias: "review", backend: "selfhosted", err: noMatch, code: "model-not-in-sovereign", gets: 1},
		{name: "the API server failing", alias: "review", backend: "selfhosted", err: errors.New("the API server does not answer"), code: "model-unknown", gets: 1},
		{name: "a provider outside", alias: "review", backend: "upstream", code: "model-not-in-sovereign", gets: 1},
		{name: "a simulation", alias: "review", backend: "simulation", code: "model-not-in-sovereign", gets: 1},
		{name: "no backend label", alias: "review", backend: " ", code: "model-not-in-sovereign", gets: 1},
		{name: "no label at all", alias: "review", backend: "-", code: "model-not-in-sovereign", gets: 1},
		{name: "self-hosted", alias: "review", backend: "selfhosted", gets: 1},
		{name: "a stub", alias: "review", backend: "stub", gets: 1},
		{name: "embedding", alias: "review", backend: "embedding", gets: 1},
		{name: "rerank", alias: "review", backend: "rerank", gets: 1},
		{name: "transcription", alias: "review", backend: "transcription", gets: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t)
			g.put(sealedSession())
			rv, m := reviewOn(t, g, c.backend)
			rv.Alias, m.err = c.alias, c.err
			code, text := toolCall(t, rv, "access_session_get", map[string]any{"uid": recUID})
			if code != c.code || m.gets != c.gets {
				t.Fatalf("%s %s after %d reads of the model", code, text, m.gets)
			}
			if c.code != "" && m.lists != 0 {
				t.Fatalf("a tool ran behind the fence")
			}
			if c.code != "" {
				if code, _ := toolCall(t, rv, "no_such_tool", map[string]any{}); code != c.code {
					t.Fatalf("an unknown tool behind the fence: %s", code)
				}
			}
		})
	}
}

// TestTools_Protocol: the JSON-RPC and MCP answers.
func TestTools_Protocol(t *testing.T) {
	g := newRig(t)
	rv, _ := reviewOn(t, g, "selfhosted")
	if code := failOf(t, mcpDo(rv, http.MethodPost, "/other", "", "{}"), 404); code != "not-found" {
		t.Fatalf("another path: %s", code)
	}
	w := mcpDo(rv, http.MethodGet, "/mcp", "Bearer agent", "")
	if code := failOf(t, w, 405); code != "method-not-allowed" || w.Header().Get("Allow") != "POST" {
		t.Fatalf("a GET: %s %q", code, w.Header().Get("Allow"))
	}
	if code := failOf(t, mcpPost(rv, "agent", `{"jsonrpc":"2.0","id":1,"method":"ping","params":"`+strings.Repeat("a", 1<<20)+`"}`), 413); code != "too-large" {
		t.Fatalf("a large body: %s", code)
	}
	for body, want := range map[string]struct {
		code int
		id   string
	}{
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`: {-32600, "null"},
		`{`: {-32700, "null"},
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`:                                        {-32600, "1"},
		`{"jsonrpc":"2.0","id":"a","method":""}`:                                          {-32600, `"a"`},
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`:                                       {-32600, "null"},
		`{"jsonrpc":"2.0","id":true,"method":"ping"}`:                                     {-32600, "null"},
		`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`:                              {-32601, "2"},
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":3}`:                       {-32602, "3"},
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":""}}`:             {-32602, "4"},
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"no_such_tool"}}`: {-32602, "5"},
	} {
		resp := rpcOf(t, mcpPost(rv, "agent", body))
		if resp.Error == nil || resp.Error.Code != want.code || resp.Error.Message == "" || string(resp.ID) != want.id || resp.Result != nil {
			t.Errorf("%s: %+v %s", body, resp.Error, resp.ID)
		}
	}
	if w := mcpPost(rv, "agent", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"access_session_set_review"}}`); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Fatalf("a notification: %d %s", w.Code, w.Body.String())
	}
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "2024-11-05": "2024-11-05", "1999-01-01": "2025-06-18"} {
		resp := rpcOf(t, mcpPost(rv, "agent", `{"jsonrpc":"2.0","id":"i","method":"initialize","params":{"protocolVersion":"`+asked+`"}}`))
		var init struct {
			ProtocolVersion string                     `json:"protocolVersion"`
			Capabilities    map[string]json.RawMessage `json:"capabilities"`
			ServerInfo      map[string]string          `json:"serverInfo"`
		}
		if resp.Error != nil || json.Unmarshal(resp.Result, &init) != nil || init.ProtocolVersion != want || string(init.Capabilities["tools"]) != "{}" || init.ServerInfo["name"] != "access-review" {
			t.Fatalf("initialize %s: %s", asked, resp.Result)
		}
	}
	resp := rpcOf(t, mcpPost(rv, "agent", `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`))
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if resp.Error != nil || json.Unmarshal(resp.Result, &list) != nil {
		t.Fatalf("tools/list: %s", resp.Result)
	}
	names := []string{}
	for _, tl := range list.Tools {
		if tl.Description == "" || tl.InputSchema["type"] != "object" {
			t.Fatalf("a tool without a description or schema: %+v", tl)
		}
		names = append(names, tl.Name)
	}
	if !reflect.DeepEqual(names, []string{"access_session_get", "access_session_text", "access_session_frame", "access_session_rule_matches", "access_session_add_finding", "access_session_set_review"}) {
		t.Fatalf("the tools: %q", names)
	}
}

// reviewing is a closed session of jane with the review given.
func reviewing(name string, st *accessv1.ReviewStatus) *accessv1.AccessSession {
	s := session(name, jane, accessv1.PhaseClosed)
	s.Status.Review = st
	return s
}

// reviewOf is the review stored for the session name.
func reviewOf(t *testing.T, g *rig, name string) *accessv1.ReviewStatus {
	t.Helper()
	s := &accessv1.AccessSession{}
	if err := g.c.Get(context.Background(), client.ObjectKey{Namespace: "acme", Name: name}, s); err != nil {
		t.Fatal(err)
	}
	return s.Status.Review
}

// targetReview is the ready target shell with the review mode given.
func targetReview(mode string) *accessv1.AccessTarget {
	t := target(true)
	t.Spec.Policy.Review.Mode = mode
	return t
}

// ruleFinding is a finding of the review rules.
var ruleFinding = accessv1.ReviewFinding{ID: "history-wiped-3", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 3, Clock: accessv1.ClockSession, Evidence: "keys", Source: "rule", Action: "none", Excerpt: "history -c"}

func TestTools_SessionGet(t *testing.T) {
	g := newRig(t)
	s := session("s-2", jane, accessv1.PhaseActive)
	s.Spec.ClientAddress, s.Status.TokenAccessor = "203.0.113.9", "accessor-of-the-pod"
	g.put(s)
	rv, _ := reviewOn(t, g, "selfhosted")
	code, text := toolCall(t, rv, "access_session_get", map[string]any{"uid": "uid-s-2"})
	var got struct {
		Namespace, Name, UID string
		Spec                 accessv1.AccessSessionSpec
		Status               accessv1.AccessSessionStatus
	}
	if code != "" || json.Unmarshal([]byte(text), &got) != nil || got.Namespace != "acme" || got.Name != "s-2" || got.UID != "uid-s-2" ||
		got.Spec.Subject.Email != jane || got.Status.Phase != accessv1.PhaseActive || got.Status.PodIP != "10.0.0.7" {
		t.Fatalf("the session: %s %s", code, text)
	}
	if strings.Contains(text, "203.0.113.9") || strings.Contains(text, "accessor-of-the-pod") {
		t.Fatalf("the client address or token accessor shown: %s", text)
	}
	if code, _ := toolCall(t, rv, "access_session_get", map[string]any{"uid": "uid-9"}); code != "not-found" {
		t.Fatalf("no such session: %s", code)
	}
	if code, _ := toolCall(t, rv, "access_session_get", map[string]any{"uid": "uid-s-2", "name": "s-2"}); code != "invalid-arguments" {
		t.Fatalf("a field of no schema: %s", code)
	}
}

func TestTools_RuleMatches(t *testing.T) {
	g := newRig(t)
	model := accessv1.ReviewFinding{ID: "model-9", RuleID: ModelRuleID, Severity: "high", OffsetSeconds: 9, Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none", Excerpt: "rm -rf"}
	g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "high", Findings: []accessv1.ReviewFinding{ruleFinding, model}}),
		reviewing("s-3", nil), reviewing("s-4", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}))
	rv, _ := reviewOn(t, g, "selfhosted")
	for uid, want := range map[string]string{
		"uid-s-2": `{"findings":[{"id":"history-wiped-3","ruleId":"history-wiped","severity":"medium","offsetSeconds":3,"clock":"session","evidence":"keys","source":"rule","excerpt":"history -c","action":"none"}],"state":"pending","verdict":"high"}`,
		"uid-s-3": `{"findings":[],"state":"pending","verdict":"none"}`,
		"uid-s-4": `{"findings":[],"state":"pending","verdict":"none"}`,
	} {
		code, text := toolCall(t, rv, "access_session_rule_matches", map[string]any{"uid": uid})
		var a, b any
		if code != "" || json.Unmarshal([]byte(text), &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: %s %s", uid, code, text)
		}
	}
}

func TestTools_AddFinding(t *testing.T) {
	g := newRig(t)
	g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "medium", Findings: []accessv1.ReviewFinding{ruleFinding}}), target(true))
	rv, m := reviewOn(t, g, "selfhosted")
	add := func(off int64, severity, excerpt string) map[string]any {
		return map[string]any{"uid": "uid-s-2", "severity": severity, "offsetSeconds": off, "excerpt": excerpt}
	}
	code, text := toolCall(t, rv, "access_session_add_finding", add(42, "high", "export DB_PASSWORD=hunter2"))
	want := accessv1.ReviewFinding{ID: "model-42", RuleID: ModelRuleID, Severity: "high", OffsetSeconds: 42, Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none", Excerpt: "export DB_PASSWORD=[redacted]"}
	var got struct {
		Added accessv1.ReviewFinding `json:"added"`
	}
	if code != "" || json.Unmarshal([]byte(text), &got) != nil || got.Added != want {
		t.Fatalf("added: %s %s", code, text)
	}
	if st := reviewOf(t, g, "s-2"); st.State != accessv1.ReviewStatePending || st.Verdict != "high" || !reflect.DeepEqual(st.Findings, []accessv1.ReviewFinding{ruleFinding, want}) {
		t.Fatalf("the review: %+v", st)
	}
	sent := g.ev.data(events.SubjectSessionFinding)
	b, _ := json.Marshal(sent)
	var ev []struct {
		ID string `json:"@id"`
		events.SessionFinding
	}
	wantEv := events.SessionFinding{SessionUID: "uid-s-2", Namespace: "acme", Session: "s-2", Subject: jane, Finding: events.Finding{ID: "model-42", RuleID: ModelRuleID, Severity: "high",
		OffsetSeconds: 42, Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none", Excerpt: "export DB_PASSWORD=[redacted]"}}
	if json.Unmarshal(b, &ev) != nil || len(ev) != 1 || ev[0].ID != "uid-s-2/finding/model-42" || ev[0].SessionFinding != wantEv || strings.Contains(string(b), "hunter2") {
		t.Fatalf("the events: %s", b)
	}
	if code, _ := toolCall(t, rv, "access_session_add_finding", add(42, "low", "again")); code != "duplicate" {
		t.Fatalf("the same second again: %s", code)
	}
	if code, _ := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-s-2", "severity": "low", "offsetSeconds": 43, "excerpt": "ls", "evidence": "keys"}); code != "" {
		t.Fatalf("a low finding: %s", code)
	}
	if st := reviewOf(t, g, "s-2"); st.Verdict != "high" || len(st.Findings) != 3 || st.Findings[2].Evidence != "keys" {
		t.Fatalf("a low finding lowered the verdict: %+v", st)
	}
	if n := len(g.ev.data(events.SubjectSessionFinding)); n != 2 {
		t.Fatalf("%d events, want 2", n)
	}
	lists := m.lists
	for name, args := range map[string]map[string]any{
		"no severity":          {"uid": "uid-s-2", "offsetSeconds": 1, "excerpt": "x"},
		"another severity":     {"uid": "uid-s-2", "severity": "urgent", "offsetSeconds": 1, "excerpt": "x"},
		"another evidence":     {"uid": "uid-s-2", "severity": "low", "offsetSeconds": 1, "excerpt": "x", "evidence": "screen"},
		"before the start":     {"uid": "uid-s-2", "severity": "low", "offsetSeconds": -1, "excerpt": "x"},
		"no excerpt":           {"uid": "uid-s-2", "severity": "low", "offsetSeconds": 1, "excerpt": " \t"},
		"a field of no schema": {"uid": "uid-s-2", "severity": "low", "offsetSeconds": 1, "excerpt": "x", "id": "model-1"},
	} {
		if code, _ := toolCall(t, rv, "access_session_add_finding", args); code != "invalid-arguments" {
			t.Errorf("%s: %s", name, code)
		}
	}
	if m.lists != lists {
		t.Fatalf("arguments refused read the sessions")
	}
	if code, _ := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-9", "severity": "low", "offsetSeconds": 1, "excerpt": "x"}); code != "not-found" {
		t.Fatalf("no such session: %s", code)
	}
}

func TestTools_AddFindingRefused(t *testing.T) {
	full := []accessv1.ReviewFinding{}
	for i := range accessv1.MaxFindings {
		f := ruleFinding
		f.ID = "history-wiped-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		full = append(full, f)
	}
	for _, c := range []struct {
		name, code      string
		st              *accessv1.ReviewStatus
		target          *accessv1.AccessTarget
		fail, targetErr error
	}{
		{name: "review off", code: "review-off", st: &accessv1.ReviewStatus{State: accessv1.ReviewStateOff}},
		{name: "target review off", code: "review-off", st: &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}, target: targetReview(accessv1.ReviewOff)},
		{name: "target unreadable", code: "unavailable", st: &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}, targetErr: errors.New("apiserver down")},
		{name: "full", code: "too-many", st: &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "medium", Findings: full}},
		{name: "no audit", code: "audit-unavailable", st: &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}, fail: errors.New("no stream")},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t)
			g.put(reviewing("s-2", c.st))
			if c.target != nil {
				g.put(c.target)
			}
			rv, m := reviewOn(t, g, "selfhosted")
			m.targetErr = c.targetErr
			g.ev.fail[events.SubjectSessionFinding] = c.fail
			if code, text := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-s-2", "severity": "low", "offsetSeconds": 1, "excerpt": "x"}); code != c.code {
				t.Fatalf("%s %s", code, text)
			}
			if st := reviewOf(t, g, "s-2"); len(g.ev.sent) != 0 || !reflect.DeepEqual(st, c.st) {
				t.Fatalf("%d events and the review %+v", len(g.ev.sent), st)
			}
		})
	}
}

// TestTools_AddFindingKept: a finding added to a session not yet reviewed
// starts its review; the excerpt is cut to the length a finding keeps; a
// verdict stored above the findings is never lowered by a lower finding.
func TestTools_AddFindingKept(t *testing.T) {
	g := newRig(t)
	g.put(reviewing("s-2", nil), reviewing("s-3", &accessv1.ReviewStatus{State: accessv1.ReviewStateReviewed, Verdict: "critical", Findings: []accessv1.ReviewFinding{ruleFinding}}))
	rv, _ := reviewOn(t, g, "selfhosted")
	if code, text := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-s-3", "severity": "low", "offsetSeconds": 5, "excerpt": "ls"}); code != "" {
		t.Fatalf("%s %s", code, text)
	}
	if st := reviewOf(t, g, "s-3"); st.Verdict != "critical" || len(st.Findings) != 2 || st.Findings[1].Severity != "low" {
		t.Fatalf("a low finding lowered a stored verdict: %+v", st)
	}
	long := strings.Repeat("é", 300)
	if code, text := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-s-2", "severity": "critical", "offsetSeconds": 0, "excerpt": long}); code != "" {
		t.Fatalf("%s %s", code, text)
	}
	st := reviewOf(t, g, "s-2")
	if st == nil || st.State != accessv1.ReviewStatePending || st.Verdict != "critical" || len(st.Findings) != 1 || utf8.RuneCountInString(st.Findings[0].Excerpt) != review.MaxExcerpt ||
		!strings.HasPrefix(long, st.Findings[0].Excerpt) {
		t.Fatalf("the review: %+v", st)
	}
}

// TestTools_AddFindingConflict: a write that loses to another is tried again
// on what the other wrote, read again from the API server: the client stands
// for the manager's cache and keeps serving the session as it was before the
// other write, so a try that read it there would conflict on every try. The
// other's finding of the same second wins.
func TestTools_AddFindingConflict(t *testing.T) {
	for _, tc := range []struct {
		other, code string
		ids         []string
	}{
		{"model-7", "", []string{"model-7", "model-42"}},
		{"model-42", "duplicate", []string{"model-42"}},
	} {
		t.Run(tc.other, func(t *testing.T) {
			g := newRig(t)
			g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}))
			rv, _ := reviewOn(t, g, "selfhosted")
			stale := &accessv1.AccessSession{}
			if err := g.c.Get(context.Background(), client.ObjectKey{Namespace: "acme", Name: "s-2"}, stale); err != nil {
				t.Fatal(err)
			}
			writes := 0
			g.b.Client = interceptor.NewClient(g.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if s, ok := obj.(*accessv1.AccessSession); ok {
					stale.DeepCopyInto(s)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			}, SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if writes++; writes == 1 {
					fresh := &accessv1.AccessSession{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
						return err
					}
					fresh.Status.Review.Findings = append(fresh.Status.Review.Findings, accessv1.ReviewFinding{ID: tc.other, RuleID: ModelRuleID, Severity: "low", Source: "model", Action: "none", Excerpt: "x"})
					if err := c.SubResource(sub).Update(ctx, fresh); err != nil {
						return err
					}
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			}})
			if code, text := toolCall(t, rv, "access_session_add_finding", map[string]any{"uid": "uid-s-2", "severity": "high", "offsetSeconds": 42, "excerpt": "x"}); code != tc.code {
				t.Fatalf("%s %s", code, text)
			}
			ids := []string{}
			for _, f := range reviewOf(t, g, "s-2").Findings {
				ids = append(ids, f.ID)
			}
			if !reflect.DeepEqual(ids, tc.ids) || writes == 0 {
				t.Fatalf("the findings %q after %d writes, want %q", ids, writes, tc.ids)
			}
		})
	}
}

func TestTools_SetReview(t *testing.T) {
	g := newRig(t)
	quiet, off := reviewing("s-5", nil), targetReview(accessv1.ReviewOff)
	quiet.Spec.TargetRef.Name, off.Name = "quiet", "quiet"
	model := accessv1.ReviewFinding{ID: "model-9", RuleID: ModelRuleID, Severity: "high", OffsetSeconds: 9, Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none", Excerpt: "rm -rf"}
	g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "medium", Findings: []accessv1.ReviewFinding{ruleFinding}}),
		reviewing("s-3", &accessv1.ReviewStatus{State: accessv1.ReviewStateOff}), reviewing("s-4", nil), quiet, off, targetReview(accessv1.ReviewEnforce),
		reviewing("s-6", &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "critical", Findings: []accessv1.ReviewFinding{model}}))
	rv, m := reviewOn(t, g, "selfhosted")
	set := func(uid, verdict, summary string) string {
		code, _ := toolCall(t, rv, "access_session_set_review", map[string]any{"uid": uid, "verdict": verdict, "summary": summary})
		return code
	}
	for _, v := range []string{"none", "low"} {
		if code := set("uid-s-2", v, "nothing"); code != "verdict-too-low" {
			t.Fatalf("%s below a medium finding: %s", v, code)
		}
	}
	code, text := toolCall(t, rv, "access_session_set_review", map[string]any{"uid": "uid-s-2", "verdict": "medium", "summary": "set DB_PASSWORD=hunter2 in the shell"})
	if code != "" || text != `{"state":"reviewed","summary":"set DB_PASSWORD=[redacted] in the shell","verdict":"medium"}` {
		t.Fatalf("set: %s %s", code, text)
	}
	if st := reviewOf(t, g, "s-2"); st.State != accessv1.ReviewStateReviewed || st.Verdict != "medium" || st.Summary != "set DB_PASSWORD=[redacted] in the shell" || !reflect.DeepEqual(st.Findings, []accessv1.ReviewFinding{ruleFinding}) {
		t.Fatalf("the review: %+v", st)
	}
	if code := set("uid-s-2", "critical", strings.Repeat("é", 2500)); code != "" {
		t.Fatalf("a long summary: %s", code)
	}
	if st := reviewOf(t, g, "s-2"); st.Verdict != "critical" || utf8.RuneCountInString(st.Summary) != 2000 {
		t.Fatalf("the summary is %d runes", utf8.RuneCountInString(st.Summary))
	}
	// The floor is the highest finding, not the verdict stored: medium, the
	// rule finding's severity, is set again on the critical just stored.
	if code := set("uid-s-2", "medium", "the password only"); code != "" {
		t.Fatalf("medium, the highest finding, on a stored critical: %s", code)
	}
	if st := reviewOf(t, g, "s-2"); st.Verdict != "medium" {
		t.Fatalf("the verdict is %s, want medium", st.Verdict)
	}
	if code := set("uid-s-3", "none", "x"); code != "review-off" {
		t.Fatalf("a review off: %s", code)
	}
	if st := reviewOf(t, g, "s-3"); st.State != accessv1.ReviewStateOff || st.Summary != "" {
		t.Fatalf("a review off was set: %+v", st)
	}
	if code := set("uid-s-4", "none", "a clean session"); code != "" {
		t.Fatalf("a session not reviewed yet: %s", code)
	}
	if st := reviewOf(t, g, "s-4"); st.State != accessv1.ReviewStateReviewed || st.Verdict != "none" || st.Summary != "a clean session" {
		t.Fatalf("the review: %+v", st)
	}
	if code := set("uid-s-5", "none", "x"); code != "review-off" {
		t.Fatalf("a target of the review mode off: %s", code)
	}
	if st := reviewOf(t, g, "s-5"); st != nil {
		t.Fatalf("a target of the review mode off was set: %+v", st)
	}
	if code := set("uid-s-6", "medium", "x"); code != "verdict-too-low" {
		t.Fatalf("medium below a high finding of the model: %s", code)
	}
	if code := set("uid-s-6", "high", "a secret shown"); code != "" {
		t.Fatalf("high on a stored critical: %s", code)
	}
	if st := reviewOf(t, g, "s-6"); st.State != accessv1.ReviewStateReviewed || st.Verdict != "high" || st.Summary != "a secret shown" {
		t.Fatalf("the review: %+v", st)
	}
	m.targetErr = errors.New("apiserver down")
	if code := set("uid-s-4", "none", "x"); code != "unavailable" {
		t.Fatalf("a target unreadable: %s", code)
	}
	m.targetErr = nil
	lists := m.lists
	for name, args := range map[string]map[string]any{
		"another verdict":      {"uid": "uid-s-2", "verdict": "fine", "summary": "x"},
		"no verdict":           {"uid": "uid-s-2", "summary": "x"},
		"no summary":           {"uid": "uid-s-2", "verdict": "none", "summary": " "},
		"a field of no schema": {"uid": "uid-s-2", "verdict": "none", "summary": "x", "state": "reviewed"},
	} {
		if code, _ := toolCall(t, rv, "access_session_set_review", args); code != "invalid-arguments" {
			t.Errorf("%s: %s", name, code)
		}
	}
	if m.lists != lists {
		t.Fatalf("arguments refused read the sessions")
	}
	if code := set("uid-9", "none", "x"); code != "not-found" {
		t.Fatalf("no such session: %s", code)
	}
	if len(g.ev.sent) != 0 {
		t.Fatalf("set_review sent %d events", len(g.ev.sent))
	}
}

func TestNewReview_Refuses(t *testing.T) {
	rules, err := review.Parse([]byte(toolRules))
	if err != nil {
		t.Fatal(err)
	}
	modelRule, err := review.Parse([]byte(strings.Replace(reviewRules, "id: history-wiped", "id: model", 1)))
	if err != nil {
		t.Fatal(err)
	}
	b := &Broker{}
	for _, c := range []struct {
		name  string
		b     *Broker
		rules *review.Rules
		ns    string
		want  string
	}{
		{"no broker", nil, rules, "model-gateway", "the review tools need the broker"},
		{"no rules", b, nil, "model-gateway", "the review tools need the review rule file, for its redactions"},
		{"a rule of id model", b, modelRule, "model-gateway", "the review rule file has a rule of id model, the id of the findings a model adds"},
		{"no model namespace", b, rules, "", "the review tools need the namespace of the model gateway"},
	} {
		if rv, err := NewReview(c.b, c.rules, "review", c.ns, "access-review", "review-agent"); rv != nil || err == nil || err.Error() != c.want {
			t.Errorf("%s: %v %v", c.name, rv, err)
		}
	}
	rv, err := NewReview(b, rules, "", "model-gateway", "", "")
	if err != nil || rv.B != b || rv.Rules != rules || rv.ModelNamespace != "model-gateway" {
		t.Fatalf("NewReview: %+v %v", rv, err)
	}
}
