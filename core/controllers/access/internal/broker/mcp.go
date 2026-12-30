package broker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
)

// The review tools (ACC-203): six tools of the Model Context Protocol, JSON-RPC
// 2.0 over POST /mcp on a port of their own, with which a review agent reads a
// session and reports on it. Four read: the session, the text of a window of
// its terminal recording, a frame of its screen recording (ACC-205, drawn by
// the frame renderer), the findings of the rules. Two report: a finding of
// the model and the review's verdict and summary. No tool acts on a session.
//
// Only the review agent's account calls them: its bearer token is reviewed by
// the API server for the audience access-review, so a token of the default
// audience, the one every pod holds, is refused. And no tool runs unless the
// model alias the review uses keeps data inside the Sovereign
// (docs/adr/0033-access-plane.md): the alias's model in the model gateway must
// name a back end other than simulation or upstream, the two that send the
// request out (docs/contracts/model-contract.md). The alias is read again on
// each call; an alias absent, unread or of another back end refuses the call.

// ReviewAudience is the audience a review agent's token is issued for.
const ReviewAudience = "access-review"

// ModelBackendLabel names the back end of a model of the model gateway.
const ModelBackendLabel = "catalyst.openova.io/model-backend"

// ModelRuleID is the rule id of a finding a model adds; no rule of the rule
// file may have it.
const ModelRuleID = "model"

// The bounds of the review tools: a request body, the window of one text read,
// the text one read returns and a review's summary.
const (
	maxReviewBody = 1 << 20
	maxWindow     = 600
	maxText       = 64 << 10
	maxSummary    = 2000
	maxHeader     = 4096
)

// inSovereign are the back ends that keep a request inside the Sovereign.
var inSovereign = []string{"selfhosted", "stub", "embedding", "rerank", "transcription"}

var modelKind = schema.GroupVersionKind{Group: "agentgateway.dev", Version: "v1alpha1", Kind: "AgentgatewayModel"}

// mcpVersions are the protocol versions answered, latest first.
var mcpVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

var errUnauthenticated = errors.New("the token is not authenticated for the audience " + ReviewAudience)

// Review serves the review tools.
type Review struct {
	B     *Broker
	Rules *review.Rules
	// Alias is the model alias the review agent uses; ModelNamespace is the
	// namespace of the model gateway's models.
	Alias          string
	ModelNamespace string
	// AgentNamespace and AgentServiceAccount name the review agent's account.
	AgentNamespace      string
	AgentServiceAccount string
	// Authenticate gives the user name of the token's account once the token
	// is authenticated for ReviewAudience, errUnauthenticated when it is not;
	// nil: a TokenReview through B.Client.
	Authenticate func(ctx context.Context, token string) (string, error)
	// Frames draws the frames of access_session_frame; nil: the tool answers
	// renderer-unavailable.
	Frames FrameRenderer
}

// NewReview gives the review tools of the broker b, which redact with rules.
func NewReview(b *Broker, rules *review.Rules, alias, modelNamespace, agentNamespace, agentServiceAccount string) (*Review, error) {
	switch {
	case b == nil:
		return nil, errors.New("the review tools need the broker")
	case rules == nil:
		return nil, errors.New("the review tools need the review rule file, for its redactions")
	case rules.Has(ModelRuleID):
		return nil, errors.New("the review rule file has a rule of id " + ModelRuleID + ", the id of the findings a model adds")
	case modelNamespace == "":
		return nil, errors.New("the review tools need the namespace of the model gateway")
	}
	return &Review{B: b, Rules: rules, Alias: alias, ModelNamespace: modelNamespace,
		AgentNamespace: agentNamespace, AgentServiceAccount: agentServiceAccount}, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// toolResult is the result of tools/call: one text, the JSON of the answer,
// or one image, a frame of access_session_frame.
type toolResult struct {
	Content []toolText `json:"content"`
	IsError bool       `json:"isError"`
}

type toolText struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ServeHTTP answers POST /mcp: the caller is authenticated before the body is
// read, and the alias is checked before any tool runs.
func (rv *Review) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		fail(w, http.StatusNotFound, "not-found", "the review tools answer at /mcp only")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method-not-allowed", "the review tools answer POST only")
		return
	}
	agent, ok := rv.authorize(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReviewBody))
	if mb := (*http.MaxBytesError)(nil); errors.As(err, &mb) {
		fail(w, http.StatusRequestEntityTooLarge, "too-large", "a request is at most "+strconv.Itoa(maxReviewBody)+" bytes")
		return
	} else if err != nil {
		fail(w, http.StatusBadRequest, "bad-body", "the body could not be read")
		return
	}
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		rpcAnswer(w, nil, nil, &rpcError{Code: -32600, Message: "a batch is not answered; send one request"})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		rpcAnswer(w, nil, nil, &rpcError{Code: -32700, Message: "the body is not JSON"})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" || !validID(req.ID) {
		id := req.ID
		if !validID(id) {
			id = nil
		}
		rpcAnswer(w, id, nil, &rpcError{Code: -32600, Message: "a request is JSON-RPC 2.0 with a method and a string or number id"})
		return
	}
	if len(req.ID) == 0 { // a notification: nothing is answered and nothing is done
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rerr := rv.call(r.Context(), agent, req)
	rpcAnswer(w, req.ID, result, rerr)
}

func (rv *Review) call(ctx context.Context, agent string, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := mcpVersions[0]
		if slices.Contains(mcpVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{"name": "access-review", "version": "1"}}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(reviewTools))
		for _, t := range reviewTools {
			list = append(list, map[string]any{"name": t.name, "description": t.description, "inputSchema": t.schema})
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call names a tool and gives its arguments"}
		}
		if refused := rv.fence(ctx); refused != nil {
			return refused, nil
		}
		i := slices.IndexFunc(reviewTools, func(t reviewTool) bool { return t.name == p.Name })
		if i < 0 {
			return nil, &rpcError{Code: -32602, Message: "no tool " + strconv.Quote(p.Name)}
		}
		return reviewTools[i].run(rv, ctx, agent, p.Arguments), nil
	}
	return nil, &rpcError{Code: -32601, Message: "no method " + strconv.Quote(req.Method)}
}

// authorize answers the caller that is not the review agent; it gives the
// agent's user name.
func (rv *Review) authorize(w http.ResponseWriter, r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token = strings.TrimSpace(token); !ok || token == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+ReviewAudience+`"`)
		fail(w, http.StatusUnauthorized, "unauthenticated", "the review tools need the bearer token of the review agent")
		return "", false
	}
	auth := rv.Authenticate
	if auth == nil {
		auth = rv.tokenReview
	}
	user, err := auth(r.Context(), token)
	switch {
	case errors.Is(err, errUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+ReviewAudience+`", error="invalid_token"`)
		fail(w, http.StatusUnauthorized, "unauthenticated", "the token is not a token of the audience "+ReviewAudience)
	case err != nil:
		log.FromContext(r.Context()).Error(err, "the token of a review call could not be reviewed")
		fail(w, http.StatusServiceUnavailable, "unavailable", "the token could not be reviewed")
	case rv.AgentNamespace == "" || rv.AgentServiceAccount == "":
		fail(w, http.StatusForbidden, "no-agent", "no review agent is configured, so no account calls the review tools")
	case user != "system:serviceaccount:"+rv.AgentNamespace+":"+rv.AgentServiceAccount:
		fail(w, http.StatusForbidden, "not-agent", "only the review agent's account calls the review tools")
	default:
		return user, true
	}
	return "", false
}

// tokenReview has the API server review the token for ReviewAudience.
func (rv *Review) tokenReview(ctx context.Context, token string) (string, error) {
	tr := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{ReviewAudience}}}
	if err := rv.B.Client.Create(ctx, tr); err != nil {
		return "", err
	}
	if !tr.Status.Authenticated || !slices.Contains(tr.Status.Audiences, ReviewAudience) {
		return "", errUnauthenticated
	}
	return tr.Status.User.Username, nil
}

// fence gives the refusal of every tool while the alias does not keep data
// inside the Sovereign, nil when it does.
func (rv *Review) fence(ctx context.Context) *toolResult {
	var r toolResult
	q := strconv.Quote(rv.Alias)
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(modelKind)
	if rv.Alias == "" {
		r = refusal("model-not-in-sovereign", "no model alias is configured for the review, so no tool runs")
	} else if err := rv.B.Reader.Get(ctx, client.ObjectKey{Namespace: rv.ModelNamespace, Name: rv.Alias}, m); apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		r = refusal("model-not-in-sovereign", "the model gateway serves no alias "+q+", so no tool runs")
	} else if err != nil {
		r = rv.unavailable(ctx, "model-unknown", "the model alias could not be read, so no tool runs", err)
	} else if !slices.Contains(inSovereign, m.GetLabels()[ModelBackendLabel]) {
		r = refusal("model-not-in-sovereign", "the model alias "+q+" does not keep data inside the Sovereign, so no tool runs")
	} else {
		return nil
	}
	return &r
}

type reviewTool struct {
	name, description string
	schema            map[string]any
	run               func(rv *Review, ctx context.Context, agent string, args json.RawMessage) toolResult
}

func object(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

var uidProp = map[string]any{"type": "string", "description": "the UID of the session"}

var reviewTools = []reviewTool{
	{"access_session_get", "The session: its target, grant, subject, controls, phase, recording and review.",
		object([]string{"uid"}, map[string]any{"uid": uidProp}), (*Review).sessionGet},
	{"access_session_text", "The lines a terminal stream of the session's recording showed in a window of at most 600 seconds, each with its second from the start of the stream, redacted.",
		object([]string{"uid", "stream", "fromSeconds", "toSeconds"}, map[string]any{"uid": uidProp,
			"stream":      map[string]any{"type": "string", "description": "typescript-<n>, a terminal stream of the recording"},
			"fromSeconds": map[string]any{"type": "integer", "minimum": 0}, "toSeconds": map[string]any{"type": "integer", "minimum": 0}}),
		(*Review).text},
	{"access_session_frame", "The screen a screen stream of the session's sealed recording showed at a second of the recording clock, counted from the stream's first frame, as one PNG; unredacted. A recording not yet indexed answers indexing: ask again in a minute.",
		object([]string{"uid", "stream", "offsetSeconds"}, map[string]any{"uid": uidProp,
			"stream":        map[string]any{"type": "string", "description": "screen-<n>, a screen stream of the recording"},
			"offsetSeconds": map[string]any{"type": "integer", "minimum": 0}}),
		(*Review).frame},
	{"access_session_rule_matches", "The review's state and verdict and the findings the review rules made, each on the session clock: seconds from the session's start, not from the recording's first byte.",
		object([]string{"uid"}, map[string]any{"uid": uidProp}), (*Review).ruleMatches},
	{"access_session_add_finding", "Adds a finding of the model to the session's review, at a second of the recording as access_session_text counts it (the recording clock); one finding per second.",
		object([]string{"uid", "severity", "offsetSeconds", "excerpt"}, map[string]any{"uid": uidProp,
			"severity":      map[string]any{"type": "string", "enum": accessv1.Severities},
			"offsetSeconds": map[string]any{"type": "integer", "minimum": 0},
			"evidence":      map[string]any{"type": "string", "enum": []string{"keys", "terminal"}},
			"excerpt":       map[string]any{"type": "string", "description": "the text found; redacted and cut to 200 characters"}}),
		(*Review).addFinding},
	{"access_session_set_review", "Sets the review's verdict, never below the highest severity found, and its summary; the review is then reviewed.",
		object([]string{"uid", "verdict", "summary"}, map[string]any{"uid": uidProp,
			"verdict": map[string]any{"type": "string", "enum": append([]string{"none"}, accessv1.Severities...)},
			"summary": map[string]any{"type": "string", "description": "redacted and cut to 2000 characters"}}),
		(*Review).setReview},
}

func (rv *Review) sessionGet(ctx context.Context, _ string, raw json.RawMessage) toolResult {
	var a struct {
		UID string `json:"uid"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	s, refused := rv.session(ctx, a.UID)
	if refused != nil {
		return *refused
	}
	s.Spec.ClientAddress, s.Status.TokenAccessor = "", ""
	return answerTool(map[string]any{"namespace": s.Namespace, "name": s.Name, "uid": s.UID, "spec": s.Spec, "status": s.Status})
}

func (rv *Review) ruleMatches(ctx context.Context, _ string, raw json.RawMessage) toolResult {
	var a struct {
		UID string `json:"uid"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	s, refused := rv.session(ctx, a.UID)
	if refused != nil {
		return *refused
	}
	st := s.Status.Review
	if st == nil {
		st = &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: "none"}
	}
	found := []accessv1.ReviewFinding{}
	for _, f := range st.Findings {
		if f.Source == "rule" {
			found = append(found, f)
		}
	}
	return answerTool(map[string]any{"state": st.State, "verdict": cmpOr(st.Verdict, "none"), "findings": found})
}

type textLine struct {
	OffsetSeconds int64  `json:"offsetSeconds"`
	Text          string `json:"text"`
}

func (rv *Review) text(ctx context.Context, agent string, raw json.RawMessage) toolResult {
	var a struct {
		UID         string `json:"uid"`
		Stream      string `json:"stream"`
		FromSeconds int64  `json:"fromSeconds"`
		ToSeconds   *int64 `json:"toSeconds"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	n, typed := strings.CutPrefix(a.Stream, "typescript-")
	switch {
	case !recording.ValidStream(a.Stream) || !typed || strings.HasPrefix(n, "timing-"):
		return refusal("invalid-arguments", "stream is typescript-<n>, a terminal stream of the recording")
	case a.ToSeconds == nil || a.FromSeconds < 0 || *a.ToSeconds < a.FromSeconds || *a.ToSeconds-a.FromSeconds > maxWindow:
		return refusal("invalid-arguments", "the window is fromSeconds to toSeconds, 0 <= fromSeconds <= toSeconds, at most "+strconv.Itoa(maxWindow)+" seconds")
	}
	from, to, timing := a.FromSeconds, *a.ToSeconds, "typescript-timing-"+n
	s, refused := rv.session(ctx, a.UID)
	if refused != nil {
		return *refused
	}
	b, rec := rv.B, s.Status.Recording
	if refused := rv.readable(ctx, s); refused != nil {
		return *refused
	}
	prefix, sealed := rec.Prefix, rec.State == accessv1.RecordingSealed
	if !sealed && (rec.State != accessv1.RecordingStreaming || rec.SealedAt != nil) {
		return refusal("not-readable", "the recording is "+strconv.Quote(rec.State)+"; a recording is read sealed or while it records")
	}
	var want map[string]recording.Stream
	if sealed {
		m, err := recording.Verify(ctx, b.Store, b.Verifier, prefix)
		if err == nil && m.SessionUID != a.UID {
			err = &recording.IntegrityError{Detail: "the manifest is of another session"}
		}
		if err != nil {
			return rv.refuseRead(ctx, err)
		}
		want = map[string]recording.Stream{}
		for _, st := range m.Streams {
			want[st.Name] = st
		}
		if _, ok := want[a.Stream]; !ok {
			return refusal("no-stream", "the recording has no stream "+strconv.Quote(a.Stream))
		}
		if _, ok := want[timing]; !ok {
			return refusal("no-stream", "the recording has no timing of the stream "+strconv.Quote(a.Stream))
		}
	}
	objs := map[string][]recording.Object{}
	for _, name := range []string{a.Stream, timing} {
		o, err := b.Store.List(ctx, prefix+name+"/")
		if err == nil && sealed && int64(len(o)) != want[name].Chunks {
			err = &recording.IntegrityError{Detail: "stream " + name + " now holds " + strconv.Itoa(len(o)) + " chunks, the manifest says " + strconv.FormatInt(want[name].Chunks, 10)}
		}
		if err != nil {
			return rv.refuseRead(ctx, err)
		}
		objs[name] = o
	}
	if !sealed && len(objs[timing]) == 0 && len(objs[a.Stream]) > 0 {
		return refusal("not-timed", "no timing of the stream is stored yet, so its lines have no time; ask again later")
	}
	for _, name := range []string{a.Stream, timing} {
		if err := b.send(ctx, events.SubjectRecordingReplayed, "", events.RecordingReplayed{SessionUID: a.UID, Namespace: s.Namespace,
			Session: s.Name, Prefix: prefix, Stream: name, By: agent, Live: !sealed}); err != nil {
			return rv.unavailable(ctx, "audit-unavailable", "the read could not be recorded, so it is refused", err)
		}
	}
	reader := func(name string) *chunkReader {
		return &chunkReader{b: b, ctx: ctx, objs: objs[name], prefix: prefix, name: name, chain: recording.Seed(a.UID, name), sealed: sealed, want: want[name]}
	}
	lines, truncated, err := rv.lines(sealed, from, to, reader(a.Stream), reader(timing))
	if err != nil {
		return rv.refuseRead(ctx, err)
	}
	return answerTool(map[string]any{"uid": a.UID, "stream": a.Stream, "fromSeconds": from, "toSeconds": to,
		"live": !sealed, "truncated": truncated, "lines": lines})
}

// lines rebuilds the lines of the typescript ts that end in the window from
// to to, by the timing tm: each line has the second, from the start of the
// stream, of the timing segment whose bytes end it. The first line of a
// typescript is its header, which the timing does not count. A recording still
// recording is read to the end of its timing; of a sealed one, the bytes after
// the timing take its last time and the line they leave open ends the stream.
func (rv *Review) lines(sealed bool, from, to int64, ts, tm *chunkReader) ([]textLine, bool, error) {
	out, size, truncated, stop := []textLine{}, 0, false, false
	var at float64
	emit := func(line string) {
		off := int64(math.Floor(at))
		switch {
		case stop || off < from:
		case off > to:
			stop = true
		default:
			red := rv.Rules.Redact(line)
			if size+len(red) > maxText {
				truncated, stop = true, true
				return
			}
			out, size = append(out, textLine{OffsetSeconds: off, Text: red}), size+len(red)
		}
	}
	typed := bufio.NewReaderSize(ts, maxHeader)
	if _, err := typed.ReadSlice('\n'); errors.Is(err, bufio.ErrBufferFull) {
		return nil, false, &recording.IntegrityError{Detail: "the stream " + ts.name + " has no header line"}
	} else if errors.Is(err, io.EOF) {
		return out, false, nil
	} else if err != nil {
		return nil, false, err
	}
	timing := bufio.NewReaderSize(tm, maxHeader)
	var sc review.Screen
	buf := make([]byte, 32<<10)
	for line := 1; !stop; line++ {
		raw, err := timing.ReadSlice('\n')
		if errors.Is(err, io.EOF) && (len(raw) == 0 || !sealed) {
			break // a last line still being written is read once it is whole
		}
		if err != nil && !errors.Is(err, io.EOF) {
			if errors.Is(err, bufio.ErrBufferFull) {
				err = &recording.IntegrityError{Detail: "the timing line " + strconv.Itoa(line) + " is too long"}
			}
			return nil, false, err
		}
		delay, count, ok := timingLine(string(raw))
		if at += delay; !ok || math.IsInf(at, 0) {
			return nil, false, &recording.IntegrityError{Detail: "the timing line " + strconv.Itoa(line) + " is not a delay and a byte count"}
		}
		if int64(math.Floor(at)) > to {
			stop = true // every line from here on ends after the window
			break
		}
		for count > 0 && !stop {
			k, err := typed.Read(buf[:min(count, int64(len(buf)))])
			sc.Feed(buf[:k], emit)
			count -= int64(k)
			switch {
			case errors.Is(err, io.EOF) && sealed:
				return nil, false, &recording.IntegrityError{Detail: "the stream " + ts.name + " ends before its timing"}
			case errors.Is(err, io.EOF):
				return out, truncated, nil // the typescript stored so far ends here
			case err != nil:
				return nil, false, err
			}
		}
	}
	if !sealed || stop {
		return out, truncated, nil
	}
	for {
		k, err := typed.Read(buf)
		sc.Feed(buf[:k], emit)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	if p := sc.Pending(); p != "" {
		emit(p)
	}
	return out, truncated, nil
}

// timingLine reads "<delay> <bytes>": a delay of seconds, finite and not
// negative, and a count of bytes not negative.
func timingLine(s string) (float64, int64, bool) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0, 0, false
	}
	d, err := strconv.ParseFloat(f[0], 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
		return 0, 0, false
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || n < 0 {
		return 0, 0, false
	}
	return d, n, true
}

// chunkReader reads the chunks of a stream in order, each checked against the
// chain from the one before; of a sealed recording, never more bytes than its
// manifest says, and the last chunk ends on the manifest's chain.
type chunkReader struct {
	b            *Broker
	ctx          context.Context
	objs         []recording.Object
	prefix, name string
	chain        [32]byte
	sealed       bool
	want         recording.Stream
	n            int
	size         int64
	rest         []byte
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		if c.n == len(c.objs) {
			return 0, io.EOF
		}
		next, body, err := c.b.chunk(c.ctx, c.objs[c.n], recording.ChunkKey(c.prefix, c.name, c.n+1), c.chain)
		if c.size += int64(len(body)); err == nil && c.sealed && (c.size > c.want.Bytes || c.n == len(c.objs)-1 && hex.EncodeToString(next[:]) != c.want.Chain) {
			err = &recording.IntegrityError{Detail: "stream " + c.name + " no longer gives the chain and bytes of its manifest"}
		}
		if err != nil {
			return 0, err
		}
		c.chain, c.rest, c.n = next, body, c.n+1
	}
	k := copy(p, c.rest)
	c.rest = c.rest[k:]
	return k, nil
}

func (rv *Review) addFinding(ctx context.Context, _ string, raw json.RawMessage) toolResult {
	var a struct {
		UID           string `json:"uid"`
		Severity      string `json:"severity"`
		OffsetSeconds int64  `json:"offsetSeconds"`
		Evidence      string `json:"evidence"`
		Excerpt       string `json:"excerpt"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	a.Evidence = cmpOr(a.Evidence, "terminal")
	switch {
	case !slices.Contains(accessv1.Severities, a.Severity):
		return refusal("invalid-arguments", "severity is one of "+strings.Join(accessv1.Severities, ", "))
	case a.Evidence != "keys" && a.Evidence != "terminal":
		return refusal("invalid-arguments", "evidence is keys or terminal")
	case a.OffsetSeconds < 0:
		return refusal("invalid-arguments", "offsetSeconds is not negative")
	case strings.TrimSpace(a.Excerpt) == "":
		return refusal("invalid-arguments", "excerpt is the text found")
	}
	s, refused := rv.session(ctx, a.UID)
	if refused == nil {
		refused = rv.reviewOff(ctx, s)
	}
	if refused != nil {
		return *refused
	}
	f := accessv1.ReviewFinding{ID: ModelRuleID + "-" + strconv.FormatInt(a.OffsetSeconds, 10), RuleID: ModelRuleID, Severity: a.Severity,
		OffsetSeconds: a.OffsetSeconds, Clock: accessv1.ClockRecording, Evidence: a.Evidence, Source: "model", Action: "none", Excerpt: cutRunes(rv.Rules.Redact(a.Excerpt), review.MaxExcerpt)}
	if r := mayAdd(s.Status.Review, f.ID); r != nil {
		return *r // refused before the event: nothing is sent
	}
	// As the review of the rules does: the finding is an event, acknowledged,
	// before it is in the status; a retry sends it again under the same id. The
	// event names the clock of the offset, as the status does: the recording's.
	if err := rv.B.send(ctx, events.SubjectSessionFinding, string(s.UID)+"/finding/"+f.ID, events.SessionFinding{SessionUID: string(s.UID), Namespace: s.Namespace,
		Session: s.Name, Subject: s.Spec.Subject.Email, Finding: events.Finding{ID: f.ID, RuleID: f.RuleID, Severity: f.Severity, OffsetSeconds: f.OffsetSeconds,
			Clock: f.Clock, Evidence: f.Evidence, Source: f.Source, Action: f.Action, Excerpt: f.Excerpt}}); err != nil {
		return rv.unavailable(ctx, "audit-unavailable", "the finding could not be recorded as an event, so it is not added", err)
	}
	// A conflict means the try was not written, so a finding of the same id seen
	// on a later try is another call's: it is refused as a duplicate, and the
	// event sent under the same id is the other call's event.
	var refusedIn *toolResult
	err := rv.update(ctx, s, func(st *accessv1.ReviewStatus) bool {
		if refusedIn = mayAdd(st, f.ID); refusedIn != nil {
			return false
		}
		st.Findings = append(st.Findings, f)
		st.Verdict = higher(st.Verdict, accessv1.Verdict(st.Findings))
		return true
	})
	switch {
	case refusedIn != nil:
		return *refusedIn
	case err != nil:
		return rv.updateFailed(ctx, err, "the finding could not be added")
	}
	return answerTool(map[string]any{"added": f})
}

// mayAdd gives the refusal of a finding id the review st does not take.
func mayAdd(st *accessv1.ReviewStatus, id string) *toolResult {
	switch {
	case st == nil:
		return nil
	case st.State == accessv1.ReviewStateOff:
		r := refusal("review-off", "the session's review is off, so nothing is added to it")
		return &r
	case slices.ContainsFunc(st.Findings, func(f accessv1.ReviewFinding) bool { return f.ID == id }):
		r := refusal("duplicate", "the review has a finding "+id+"; one finding of the model per second")
		return &r
	case len(st.Findings) >= accessv1.MaxFindings:
		r := refusal("too-many", "the review holds "+strconv.Itoa(accessv1.MaxFindings)+" findings, the most a session keeps")
		return &r
	}
	return nil
}

func (rv *Review) setReview(ctx context.Context, _ string, raw json.RawMessage) toolResult {
	var a struct {
		UID     string `json:"uid"`
		Verdict string `json:"verdict"`
		Summary string `json:"summary"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	switch {
	case a.Verdict != "none" && !slices.Contains(accessv1.Severities, a.Verdict):
		return refusal("invalid-arguments", "verdict is none or one of "+strings.Join(accessv1.Severities, ", "))
	case strings.TrimSpace(a.Summary) == "":
		return refusal("invalid-arguments", "summary is the review's summary")
	}
	s, refused := rv.session(ctx, a.UID)
	if refused == nil {
		refused = rv.reviewOff(ctx, s)
	}
	if refused != nil {
		return *refused
	}
	summary := cutRunes(rv.Rules.Redact(a.Summary), maxSummary)
	var refusedIn *toolResult
	err := rv.update(ctx, s, func(st *accessv1.ReviewStatus) bool {
		switch found := accessv1.Verdict(st.Findings); {
		case st.State == accessv1.ReviewStateOff:
			r := refusal("review-off", "the session's review is off, so it is not set")
			refusedIn = &r
		case rank(a.Verdict) < rank(found):
			r := refusal("verdict-too-low", "the verdict is below "+found+", the highest severity among the findings")
			refusedIn = &r
		default:
			st.State, st.Verdict, st.Summary = accessv1.ReviewStateReviewed, a.Verdict, summary
			return true
		}
		return false
	})
	switch {
	case refusedIn != nil:
		return *refusedIn
	case err != nil:
		return rv.updateFailed(ctx, err, "the review could not be set")
	}
	return answerTool(map[string]any{"state": accessv1.ReviewStateReviewed, "verdict": a.Verdict, "summary": summary})
}

// reviewOff refuses the session s when the review mode of its target is off:
// the rules review such a session no more, so the model adds nothing to it and
// sets nothing on it. A target that is gone switches nothing off.
func (rv *Review) reviewOff(ctx context.Context, s *accessv1.AccessSession) *toolResult {
	var t accessv1.AccessTarget
	switch err := rv.B.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		r := rv.unavailable(ctx, "unavailable", "the session's target could not be read", err)
		return &r
	case !t.Reviewed():
		r := refusal("review-off", "the review mode of the session's target is off, so the review takes nothing")
		return &r
	}
	return nil
}

var errSessionGone = errors.New("the session is gone")

// update changes the review of the session s as it is stored, read again from
// the API server on each try (a cached copy would conflict on every try after
// a conflict); change opens a review absent pending and says whether to write.
func (rv *Review) update(ctx context.Context, s *accessv1.AccessSession, change func(*accessv1.ReviewStatus) bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur accessv1.AccessSession
		if err := rv.B.Reader.Get(ctx, client.ObjectKeyFromObject(s), &cur); apierrors.IsNotFound(err) || err == nil && cur.UID != s.UID {
			return errSessionGone
		} else if err != nil {
			return err
		}
		if cur.Status.Review == nil {
			cur.Status.Review = &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}
		}
		if !change(cur.Status.Review) {
			return nil
		}
		return rv.B.Client.Status().Update(ctx, &cur)
	})
}

func (rv *Review) updateFailed(ctx context.Context, err error, sentence string) toolResult {
	if errors.Is(err, errSessionGone) {
		return refusal("not-found", "the session is gone")
	}
	return rv.unavailable(ctx, "unavailable", sentence, err)
}

// session gives the session of the UID, read from the API server.
func (rv *Review) session(ctx context.Context, uid string) (*accessv1.AccessSession, *toolResult) {
	if uid == "" {
		r := refusal("invalid-arguments", "uid is the UID of a session")
		return nil, &r
	}
	var list accessv1.AccessSessionList
	if err := rv.B.Reader.List(ctx, &list); err != nil {
		r := rv.unavailable(ctx, "unavailable", "the sessions could not be read", err)
		return nil, &r
	}
	for i := range list.Items {
		if string(list.Items[i].UID) == uid {
			return &list.Items[i], nil
		}
	}
	r := refusal("not-found", "no session of UID "+strconv.Quote(uid))
	return nil, &r
}

// readable refuses a session without a recording and a recording whose keeping
// time has ended: every tool that reads one asks it before it judges the
// recording's state or its seal.
func (rv *Review) readable(ctx context.Context, s *accessv1.AccessSession) *toolResult {
	b, rec, r := rv.B, s.Status.Recording, toolResult{}
	switch {
	case rec == nil || !recording.ValidPrefix(rec.Prefix) || !strings.HasSuffix(rec.Prefix, "/"+string(s.UID)+"/"):
		r = refusal("not-recorded", "the session has no recording")
	case b.Store == nil || b.Verifier == nil:
		r = refusal("unavailable", "no recordings bucket is bound to the access controller")
	default:
		_, ended, err := recording.Ended(ctx, b.Store, rec.Prefix, b.Now())
		switch {
		case err != nil:
			r = rv.refuseRead(ctx, err)
		case ended != nil:
			r = refusal("retention-ended", ended.NoLongerKept())
		default:
			return nil
		}
	}
	return &r
}

// refuseRead refuses a recording that does not verify as integrity-failed and
// a bucket or key that does not answer as unavailable.
func (rv *Review) refuseRead(ctx context.Context, err error) toolResult {
	var ie *recording.IntegrityError
	if errors.As(err, &ie) {
		return refusal("integrity-failed", "the recording does not verify, so it is not read: "+ie.Detail)
	}
	return rv.unavailable(ctx, "unavailable", "the recording could not be read", err)
}

// unavailable refuses with a fixed sentence: the error goes to the log only.
func (rv *Review) unavailable(ctx context.Context, code, sentence string, err error) toolResult {
	log.FromContext(ctx).Error(err, sentence)
	return refusal(code, sentence)
}

func decodeArgs(raw json.RawMessage, v any) *toolResult {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		r := refusal("invalid-arguments", "the arguments do not match the tool's input schema")
		return &r
	}
	return nil
}

func refusal(code, sentence string) toolResult {
	b, _ := json.Marshal(map[string]string{"error": code, "message": sentence})
	return toolResult{Content: []toolText{{Type: "text", Text: string(b)}}, IsError: true}
}

func answerTool(v any) toolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return refusal("unavailable", "the answer could not be written")
	}
	return toolResult{Content: []toolText{{Type: "text", Text: string(b)}}}
}

func rpcAnswer(w http.ResponseWriter, id json.RawMessage, result any, e *rpcError) {
	resp := rpcResponse{JSONRPC: "2.0", ID: id, Error: e}
	if len(resp.ID) == 0 {
		resp.ID = json.RawMessage("null")
	}
	if e == nil {
		b, err := json.Marshal(result)
		if err != nil {
			resp.Error = &rpcError{Code: -32603, Message: "the result could not be written"}
		} else {
			resp.Result = b
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// validID: absent (a notification), a string or a number.
func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	var v any
	if json.Unmarshal(id, &v) != nil {
		return false
	}
	switch v.(type) {
	case string, float64:
		return true
	}
	return false
}

// rank orders a verdict: none below every severity.
func rank(v string) int { return slices.Index(accessv1.Severities, v) }

func higher(a, b string) string {
	if rank(a) >= rank(b) && rank(a) >= 0 {
		return a
	}
	return cmpOr(b, "none")
}

func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
