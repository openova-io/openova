// Package mcp serves cortex's tool endpoint for agents.
//
// Transport: MCP streamable HTTP, POST /mcp, one JSON-RPC 2.0 message per request, stateless.
// A notification (a message without id) is answered 202 with no body. Methods: initialize,
// ping, tools/list and tools/call.
//
// The rules:
//
//   - Caller. Every request carries "Authorization: Bearer <agent token>", accepted by Check
//     (auth.AgentChecker: catalyst-api's agent token for the Organization cortex serves).
//     Without one, or with a token Check refuses, the answer is HTTP 401 with the one sentence
//     Refused and no tool runs; the reason is logged with the token's kid, subject and
//     identifier. An agent acting for a person is refused at the first call after that person
//     lost his role: Check asks catalyst-api at every call. A realm token of a person is not an
//     agent token and is refused. A server without Check (the
//     Application names no Organization) answers every call HTTP 503 with NotConfigured.
//   - Reading. The tools read through the caller's principals only, so row-level security
//     trims every answer as it trims the search of a person: knowledge_search searches the
//     sources the agent may read, knowledge_get_document reads a document the agent may read.
//     A document the agent may not read is "not found", exactly as one that does not exist.
//     No tool writes.
//   - Answers. Every answer is JSON in one text part with at most MaxAnswer characters. Text
//     that comes from a document (title, address, passage) is made inert by Inert. A search
//     that is too long drops its last, least relevant results and says in "dropped" how many;
//     a document that is too long is cut and says "truncated".
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/search"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// ProtocolVersions are the MCP versions the server speaks, newest first.
var ProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// maxBody is the largest request body.
const maxBody = 1 << 20

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeInvalidParams  = -32602
	codeUnauthorized   = -32001
	codeUnconfigured   = -32002
)

// Refused is the one sentence a caller without an admitted agent token reads: no reason, no
// Organization, no address and no error of the key set.
const Refused = "an agent token of this Organization is required"

// NotConfigured is the answer of a server without a Check: the Application names no
// Organization, so no agent token can be admitted.
const NotConfigured = "agent tokens are not configured for this Application"

// Searcher runs a search for a caller's principals; search.Service is one.
type Searcher interface {
	Search(ctx context.Context, principals []string, r search.Request) ([]search.Result, error)
}

// Server is the tool endpoint.
type Server struct {
	Search  Searcher
	Store   store.Store
	Check   func(ctx context.Context, token string) (auth.Caller, error)
	Version string
	Log     *slog.Logger // nil: slog.Default()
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

func reply(w http.ResponseWriter, status int, id json.RawMessage, result any, e *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	body := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		body["error"] = e
	} else {
		body["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// ServeHTTP answers POST /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST one JSON-RPC message", http.StatusMethodNotAllowed)
		return
	}
	if s.Check == nil {
		reply(w, http.StatusServiceUnavailable, nil, nil, &rpcError{codeUnconfigured, NotConfigured})
		return
	}
	bearer := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(bearer) > 7 && strings.EqualFold(bearer[:7], "bearer ") {
		bearer = strings.TrimSpace(bearer[7:])
	} else {
		bearer = ""
	}
	err := errors.New("no bearer token")
	var caller auth.Caller
	if bearer != "" {
		caller, err = s.Check(r.Context(), bearer)
	}
	if err != nil {
		// The caller learns one fixed sentence; the reason, with the token's kid, subject and
		// identifier where they parse, is logged for us.
		kid, subject, id := auth.Peek(bearer)
		s.log().Info("call refused", "method", r.Method, "path", r.URL.Path, "reason", err.Error(), "kid", kid, "subject", subject, "tokenId", id)
		w.Header().Set("WWW-Authenticate", `Bearer realm="cortex"`)
		reply(w, http.StatusUnauthorized, nil, nil, &rpcError{codeUnauthorized, Refused})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		reply(w, http.StatusRequestEntityTooLarge, nil, nil, &rpcError{codeInvalidRequest, "the body is too large"})
		return
	}
	var req rpcRequest
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		reply(w, http.StatusOK, nil, nil, &rpcError{codeInvalidRequest, "one message per request; batches are not served"})
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		reply(w, http.StatusOK, nil, nil, &rpcError{codeParse, "the body is not JSON-RPC: " + err.Error()})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		reply(w, http.StatusOK, req.ID, nil, &rpcError{codeInvalidRequest, "jsonrpc must be 2.0 and method is required"})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, e := s.dispatch(r.Context(), caller, req)
	reply(w, http.StatusOK, req.ID, result, e)
}

func (s *Server) dispatch(ctx context.Context, caller auth.Caller, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := ProtocolVersions[0]
		for _, v := range ProtocolVersions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		return map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo": map[string]any{"name": "cortex", "version": s.Version}}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := []map[string]any{}
		for _, t := range tools {
			list = append(list, map[string]any{"name": t.name, "description": t.description, "inputSchema": json.RawMessage(t.schema)})
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{codeInvalidParams, "params must hold name and arguments"}
		}
		for _, t := range tools {
			if t.name == p.Name {
				return s.call(ctx, caller, t, p.Arguments), nil
			}
		}
		return nil, &rpcError{codeInvalidParams, "unknown tool " + p.Name}
	}
	return nil, &rpcError{codeNoMethod, "unknown method " + req.Method}
}

// call runs one tool and returns its MCP result.
func (s *Server) call(ctx context.Context, caller auth.Caller, t tool, args json.RawMessage) map[string]any {
	if a := bytes.TrimSpace(args); len(a) == 0 || string(a) == "null" {
		args = json.RawMessage("{}")
	}
	text, err := t.run(ctx, s, caller, args)
	if err != nil {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": err.Error()}}, "isError": true}
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
}

func (s *Server) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

func marshal(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
