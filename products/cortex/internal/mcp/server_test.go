package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/search"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

const goodToken = "good-agent-token"

// peekable is shaped as a compact token with a kid and an agent's claims; the rig refuses it.
var peekable = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k7"}`)) + "." +
	base64.RawURLEncoding.EncodeToString([]byte(`{"org_id":"acme","agent":"helper","jti":"j-7"}`)) + ".c2ln"

var helper = auth.Caller{Subject: "agent:acme/helper", Principals: []string{"user:alice@acme.example", "org:members"}}

// fakeSearch records what it was asked and answers results or err.
type fakeSearch struct {
	calls      int
	principals []string
	req        search.Request
	results    []search.Result
	err        error
}

func (f *fakeSearch) Search(_ context.Context, principals []string, r search.Request) ([]search.Result, error) {
	f.calls++
	f.principals, f.req = principals, r
	return f.results, f.err
}

// fakeStore answers Passages and Documents and records what they were asked; every other
// method of store.Store panics.
type fakeStore struct {
	store.Store
	passages     []store.Passage
	passagesErr  error
	documents    []store.Document
	documentsErr error
	calls        []string // "passages <id>" or "documents <ids>"
	principals   [][]string
}

func (f *fakeStore) Passages(_ context.Context, principals []string, id string) ([]store.Passage, error) {
	f.calls = append(f.calls, "passages "+id)
	f.principals = append(f.principals, principals)
	return f.passages, f.passagesErr
}

func (f *fakeStore) Documents(_ context.Context, principals []string, ids []string) ([]store.Document, error) {
	f.calls = append(f.calls, "documents "+strings.Join(ids, ","))
	f.principals = append(f.principals, principals)
	return f.documents, f.documentsErr
}

// rig is a server over fakes, with the tokens its Check was given and its log.
type rig struct {
	srv    *Server
	search *fakeSearch
	store  *fakeStore
	tokens []string
	log    bytes.Buffer
}

func newRig() *rig {
	g := &rig{search: &fakeSearch{}, store: &fakeStore{}}
	g.srv = &Server{Search: g.search, Store: g.store, Version: "1.2.3", Log: slog.New(slog.NewTextHandler(&g.log, nil)),
		Check: func(_ context.Context, token string) (auth.Caller, error) {
			g.tokens = append(g.tokens, token)
			if token != goodToken {
				return auth.Caller{}, errors.New("the signature does not verify")
			}
			return helper, nil
		}}
	return g
}

func (g *rig) post(authorization, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	g.srv.ServeHTTP(w, r)
	return w
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func decodeReply(t *testing.T, w *httptest.ResponseRecorder) rpcReply {
	t.Helper()
	var r rpcReply
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("the reply %q is not JSON: %v", w.Body.String(), err)
	}
	if r.JSONRPC != "2.0" {
		t.Fatalf("the reply %q is not JSON-RPC 2.0", w.Body.String())
	}
	return r
}

const searchCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":"leave"}}}`

func TestTheCallerNeedsAnAgentToken(t *testing.T) {
	cases := []struct {
		name, authorization string
		message, challenge  string
		tokens              []string
	}{
		{"no header", "", "reason=\"no bearer token\"", "", nil},
		{"another scheme", "Basic " + goodToken, "reason=\"no bearer token\"", "", nil},
		{"an empty bearer", "Bearer   ", "reason=\"no bearer token\"", "", nil},
		{"a refused token", "Bearer forged", "reason=\"the signature does not verify\"", "", []string{"forged"}},
		{"a refused token with a kid and subject", "Bearer " + peekable, "reason=\"the signature does not verify\" kid=k7 subject=agent:acme/helper tokenId=j-7", "", []string{peekable}},
	}
	for _, c := range cases {
		c.message, c.challenge = `msg="call refused" method=POST path=/mcp `+c.message, `Bearer realm="cortex"`
		t.Run(c.name+": the log", func(t *testing.T) {
			g := newRig()
			w := g.post(c.authorization, searchCall)
			if !strings.Contains(g.log.String(), c.message) {
				t.Errorf("the log %q does not hold %q", g.log.String(), c.message)
			}
			// The token itself never reaches the log.
			for _, token := range c.tokens {
				if token != "" && strings.Contains(g.log.String(), token) {
					t.Errorf("the log %q holds the token %q", g.log.String(), token)
				}
			}
			// The caller reads the one sentence: no reason.
			if strings.Contains(w.Body.String(), "signature") || strings.Contains(w.Body.String(), "bearer token") {
				t.Errorf("the answer %s tells the reason", w.Body.String())
			}
		})
		c.message = Refused
		t.Run(c.name, func(t *testing.T) {
			g := newRig()
			w := g.post(c.authorization, searchCall)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", w.Code)
			}
			if got := w.Header().Get("WWW-Authenticate"); got != c.challenge {
				t.Errorf("WWW-Authenticate %q, want %q", got, c.challenge)
			}
			r := decodeReply(t, w)
			if r.Error == nil || r.Error.Code != -32001 || r.Error.Message != c.message {
				t.Errorf("error %+v, want -32001 %q", r.Error, c.message)
			}
			if !slices.Equal(g.tokens, c.tokens) {
				t.Errorf("Check was given %q, want %q", g.tokens, c.tokens)
			}
			if g.search.calls != 0 {
				t.Errorf("the search ran %d times without an accepted token", g.search.calls)
			}
		})
	}
	t.Run("no Check: every call is answered 503 with one sentence", func(t *testing.T) {
		g := newRig()
		g.srv.Check = nil
		w := g.post("Bearer "+goodToken, searchCall)
		r := decodeReply(t, w)
		if w.Code != http.StatusServiceUnavailable || r.Error == nil || r.Error.Code != -32002 || r.Error.Message != "agent tokens are not configured for this Application" {
			t.Errorf("status %d, error %+v, want 503 and the sentence", w.Code, r.Error)
		}
		if g.search.calls != 0 {
			t.Errorf("the search ran %d times", g.search.calls)
		}
	})
	t.Run("an accepted token runs the tool as its caller", func(t *testing.T) {
		g := newRig()
		w := g.post("bearer  "+goodToken+" ", searchCall)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d, want 200: %s", w.Code, w.Body.String())
		}
		if !slices.Equal(g.tokens, []string{goodToken}) {
			t.Errorf("Check was given %q, want the bare token", g.tokens)
		}
		if g.search.calls != 1 || !slices.Equal(g.search.principals, []string{"user:alice@acme.example", "org:members"}) {
			t.Errorf("the search ran %d times with principals %q, want once with the caller's", g.search.calls, g.search.principals)
		}
	})
}

func TestTheTransport(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		code       int    // 0: no error
		message    string // the error message, or its start when it ends with "…"
		id         string
	}{
		{"a batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 200, -32600, "one message per request; batches are not served", "null"},
		{"a batch after blanks", " \n[]", 200, -32600, "one message per request; batches are not served", "null"},
		{"not JSON", `{"jsonrpc":`, 200, -32700, "the body is not JSON-RPC: …", "null"},
		{"another version", `{"jsonrpc":"1.0","id":4,"method":"ping"}`, 200, -32600, "jsonrpc must be 2.0 and method is required", "4"},
		{"no method", `{"jsonrpc":"2.0","id":5}`, 200, -32600, "jsonrpc must be 2.0 and method is required", "5"},
		{"an unknown method", `{"jsonrpc":"2.0","id":"a","method":"resources/list"}`, 200, -32601, "unknown method resources/list", `"a"`},
		{"params that are not an object", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":"x"}`, 200, -32602, "params must hold name and arguments", "6"},
		{"an unknown tool", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"knowledge_delete"}}`, 200, -32602, "unknown tool knowledge_delete", "7"},
		{"a body over 1 MiB", `{"jsonrpc":"2.0","id":8,"method":"ping","params":{"pad":"` + strings.Repeat("x", 1<<20) + `"}}`, 413, -32600, "the body is too large", "null"},
		{"ping", `{"jsonrpc":"2.0","id":9,"method":"ping"}`, 200, 0, "", "9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newRig()
			w := g.post("Bearer "+goodToken, c.body)
			if w.Code != c.status {
				t.Fatalf("status %d, want %d: %s", w.Code, c.status, w.Body.String())
			}
			r := decodeReply(t, w)
			if string(r.ID) != c.id {
				t.Errorf("id %s, want %s", r.ID, c.id)
			}
			switch {
			case c.code == 0 && (r.Error != nil || string(r.Result) != "{}"):
				t.Errorf("reply %s, want the result {}", w.Body.String())
			case c.code == 0:
			case r.Error == nil || r.Error.Code != c.code:
				t.Errorf("reply %s, want the error code %d", w.Body.String(), c.code)
			case strings.HasSuffix(c.message, "…") && !strings.HasPrefix(r.Error.Message, strings.TrimSuffix(c.message, "…")):
				t.Errorf("message %q, want it to start %q", r.Error.Message, c.message)
			case !strings.HasSuffix(c.message, "…") && r.Error.Message != c.message:
				t.Errorf("message %q, want %q", r.Error.Message, c.message)
			}
		})
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":"x"}}}`,
	} {
		t.Run("a notification "+body, func(t *testing.T) {
			g := newRig()
			w := g.post("Bearer "+goodToken, body)
			if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
				t.Errorf("status %d body %q, want 202 and no body", w.Code, w.Body.String())
			}
			if g.search.calls != 0 {
				t.Errorf("a notification ran the search")
			}
		})
	}
	t.Run("only POST", func(t *testing.T) {
		g := newRig()
		w := httptest.NewRecorder()
		g.srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mcp", nil))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
			t.Errorf("status %d Allow %q, want 405 and POST", w.Code, w.Header().Get("Allow"))
		}
		if len(g.tokens) != 0 {
			t.Errorf("a GET reached Check")
		}
	})
}

func TestInitializeNegotiatesTheVersion(t *testing.T) {
	for _, c := range []struct{ asked, want string }{
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"2024-11-05", "2024-11-05"},
		{"2099-01-01", "2025-06-18"},
		{"", "2025-06-18"},
	} {
		g := newRig()
		w := g.post("Bearer "+goodToken, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+c.asked+`"}}`)
		var res struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools *struct {
					ListChanged bool `json:"listChanged"`
				} `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct{ Name, Version string } `json:"serverInfo"`
		}
		if err := json.Unmarshal(decodeReply(t, w).Result, &res); err != nil {
			t.Fatalf("asked %q: the result %s: %v", c.asked, w.Body.String(), err)
		}
		if res.ProtocolVersion != c.want || res.Capabilities.Tools == nil || res.ServerInfo.Name != "cortex" || res.ServerInfo.Version != "1.2.3" {
			t.Errorf("asked %q: result %s, want version %q, the tools capability and serverInfo cortex 1.2.3", c.asked, w.Body.String(), c.want)
		}
	}
}

func TestToolsList(t *testing.T) {
	g := newRig()
	w := g.post("Bearer "+goodToken, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var res struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                     `json:"type"`
				Properties           map[string]json.RawMessage `json:"properties"`
				Required             []string                   `json:"required"`
				AdditionalProperties *bool                      `json:"additionalProperties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(decodeReply(t, w).Result, &res); err != nil {
		t.Fatalf("the result %s: %v", w.Body.String(), err)
	}
	want := map[string]struct {
		properties string
		required   string
	}{
		"knowledge_search":       {"query,rerank,sources,topK", "query"},
		"knowledge_get_document": {"documentId,maxChars", "documentId"},
	}
	if len(res.Tools) != len(want) {
		t.Fatalf("%d tools, want %d: %s", len(res.Tools), len(want), w.Body.String())
	}
	for _, tl := range res.Tools {
		wt, ok := want[tl.Name]
		if !ok {
			t.Errorf("an unexpected tool %q", tl.Name)
			continue
		}
		var props []string
		for p := range tl.InputSchema.Properties {
			props = append(props, p)
		}
		slices.Sort(props)
		if tl.Description == "" || tl.InputSchema.Type != "object" || strings.Join(props, ",") != wt.properties ||
			strings.Join(tl.InputSchema.Required, ",") != wt.required || tl.InputSchema.AdditionalProperties == nil || *tl.InputSchema.AdditionalProperties {
			t.Errorf("tool %q: %+v, want a description, properties %s, required %s and no other property", tl.Name, tl, wt.properties, wt.required)
		}
	}
	// Each limit is read from its own field of its own property, never found anywhere in the body.
	type field struct{ tool, property, key string }
	limits := map[field]int{
		{"knowledge_search", "query", "minLength"}:        1,
		{"knowledge_search", "query", "maxLength"}:        2000,
		{"knowledge_search", "topK", "minimum"}:           1,
		{"knowledge_search", "topK", "maximum"}:           50,
		{"knowledge_get_document", "maxChars", "minimum"}: 1,
		{"knowledge_get_document", "maxChars", "maximum"}: 20000,
	}
	for f, want := range limits {
		var got map[string]any
		for _, tl := range res.Tools {
			if tl.Name == f.tool {
				if err := json.Unmarshal(tl.InputSchema.Properties[f.property], &got); err != nil {
					t.Fatalf("tool %q property %q: %v", f.tool, f.property, err)
				}
			}
		}
		if n, ok := got[f.key].(float64); !ok || int(n) != want {
			t.Errorf("tool %q property %q: %s is %v, want %d", f.tool, f.property, f.key, got[f.key], want)
		}
	}
}
