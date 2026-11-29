package modelsim

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// fake is OpenBao and Axon's admin port in one server. Each fault field makes one answer wrong.
type fake struct {
	mu        sync.Mutex
	version   int    // current_version; 0: the metadata read answers 404
	stats     string // Axon's /stats body
	statsCode int
	loginCode int
	metaCode  int
	casMoved  bool
	requests  []string // method and path of every request
	logins    []string // login bodies
	writes    []string // write bodies
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	authed := r.Header.Get("X-Vault-Token") == "bao-token"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login":
		f.logins = append(f.logins, string(body))
		if f.loginCode != 0 {
			http.Error(w, `{"errors":["permission denied"]}`, f.loginCode)
			return
		}
		_, _ = io.WriteString(w, `{"auth":{"client_token":"bao-token","lease_duration":900}}`)
	case authed && r.Method == http.MethodGet && r.URL.Path == "/v1/mounted/metadata/"+KVPath:
		switch {
		case f.metaCode != 0:
			http.Error(w, `{"errors":["internal error"]}`, f.metaCode)
		case f.version == 0:
			http.Error(w, `{"errors":[]}`, http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, `{"data":{"current_version":`+itoa(f.version)+`,"updated_time":"2026-11-29T08:00:00Z"}}`)
		}
	case authed && r.Method == http.MethodPost && r.URL.Path == "/v1/mounted/data/"+KVPath:
		f.writes = append(f.writes, string(body))
		if f.casMoved {
			http.Error(w, `{"errors":["check-and-set parameter did not match the current version"]}`, http.StatusBadRequest)
			return
		}
		f.version++
		_, _ = io.WriteString(w, `{"data":{"version":`+itoa(f.version)+`}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/stats":
		w.WriteHeader(f.statsCode)
		_, _ = io.WriteString(w, f.stats)
	default:
		http.Error(w, "unexpected", http.StatusTeapot)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

const validStats = `{"credential":{"state":"valid","expiresAt":"2026-12-01T00:00:00.000Z"},"turns":{"active":0}}`

// setup returns a Route on the fake, the fake and the log the Route writes.
func setup(t *testing.T) (*Route, *fake, *bytes.Buffer) {
	t.Helper()
	f := &fake{version: 2, stats: validStats, statsCode: http.StatusOK}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	r := New(slog.New(slog.NewTextHandler(&log, nil)), srv.URL)
	r.TokenFile, r.StatsURL, r.HTTP = token, srv.URL+"/stats", srv.Client()
	return r, f, &log
}

var admin = &auth.Claims{Email: "admin@example.test", Tier: "admin"}

func serve(h http.HandlerFunc, method string, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/sovereign/simulation-credential", strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func answer(t *testing.T, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != code || (body != "" && got != body) {
		t.Fatalf("answered %d %s, want %d %s", rec.Code, got, code, body)
	}
}

// TestPutStoresTheDocumentInOpenBao: the document, compacted, is written to key document of the
// path with check-and-set on the version just read, after a login as the producer role with the
// projected token; the answer is the new version, and no log line holds a token.
func TestPutStoresTheDocumentInOpenBao(t *testing.T) {
	r, f, log := setup(t)
	doc := `{ "other": {"x": 1},
	  "login": {"accessToken": "acc-FAKE", "refreshToken": "ref-FAKE", "expiresAt": 1764400000000, "scopes": ["a"]} }`
	answer(t, serve(r.Put, http.MethodPut, admin, doc), http.StatusOK, `{"stored":{"version":3}}`)
	if got := strings.Join(f.logins, "|"); got != `{"jwt":"sa-jwt","role":"producer-catalyst-api"}` {
		t.Errorf("login %s", got)
	}
	want := `{"data":{"document":"{\"other\":{\"x\":1},\"login\":{\"accessToken\":\"acc-FAKE\",\"refreshToken\":\"ref-FAKE\",\"expiresAt\":1764400000000,\"scopes\":[\"a\"]}}"},"options":{"cas":2}}`
	if got := strings.Join(f.writes, "|"); got != want {
		t.Errorf("writes %s\nwant   %s", got, want)
	}
	if strings.Contains(log.String(), "acc-FAKE") || strings.Contains(log.String(), "ref-FAKE") {
		t.Errorf("a token reached the log: %s", log.String())
	}
}

// TestPutRefusesWhatIsNotADocument: nothing is sent to OpenBao for a body that is not a credential document.
func TestPutRefusesWhatIsNotADocument(t *testing.T) {
	for name, body := range map[string]string{
		"empty": ``, "not JSON": `acc-FAKE`, "null": `null`, "a list": `[]`, "an empty object": `{}`,
		"a bare token":            `{"login":"acc-FAKE"}`,
		"no access token":         `{"login":{"refreshToken":"r","expiresAt":1}}`,
		"an empty refresh token":  `{"login":{"accessToken":"a","refreshToken":"","expiresAt":1}}`,
		"a token that is no text": `{"login":{"accessToken":1,"refreshToken":"r","expiresAt":1}}`,
		"another letter case":     `{"login":{"AccessToken":"a","RefreshToken":"r","ExpiresAt":1}}`,
		"no expiry":               `{"login":{"accessToken":"a","refreshToken":"r"}}`,
		"an expiry as text":       `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":"1"}}`,
		"an expiry with fraction": `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1.5}}`,
		"an expiry of zero":       `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":0}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, f, _ := setup(t)
			rec := serve(r.Put, http.MethodPut, admin, body)
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"error":"not-a-credential-document"`) || len(f.requests) != 0 {
				t.Fatalf("answered %d %s; requests to OpenBao: %q", rec.Code, rec.Body.String(), f.requests)
			}
		})
	}
	r, f, _ := setup(t)
	answer(t, serve(r.Put, http.MethodPut, admin, `{"x":"`+strings.Repeat("a", maxBody)+`"}`), http.StatusBadRequest, "")
	if len(f.requests) != 0 {
		t.Fatalf("requests to OpenBao: %q", f.requests)
	}
}

// TestOnlyASovereignAdmin: no session, an Organization tier and a viewer are refused by both routes before any request.
func TestOnlyASovereignAdmin(t *testing.T) {
	doc := `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`
	for _, c := range []*auth.Claims{nil, {Tier: "viewer"}, {Tier: "org-admin"}, {Email: "x@example.test"}} {
		r, f, _ := setup(t)
		answer(t, serve(r.Put, http.MethodPut, c, doc), http.StatusForbidden, "")
		answer(t, serve(r.Status, http.MethodGet, c, ""), http.StatusForbidden, "")
		if len(f.requests) != 0 {
			t.Fatalf("claims %+v: requests %q", c, f.requests)
		}
	}
	r, _, _ := setup(t)
	answer(t, serve(r.Put, http.MethodPut, &auth.Claims{Tier: "owner"}, doc), http.StatusOK, `{"stored":{"version":3}}`)
}

// TestPutConflict: a write-back of Axon between the read and the write is answered 409, not overwritten.
func TestPutConflict(t *testing.T) {
	r, f, _ := setup(t)
	f.casMoved = true
	answer(t, serve(r.Put, http.MethodPut, admin, `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`), http.StatusConflict,
		`{"detail":"version 2 of the document is no longer the current one; send the request again","error":"version-moved"}`)
}

// TestStatusReportsTheStoredVersionAndAxonsState, also with no document at the path (version 0).
func TestStatusReportsTheStoredVersionAndAxonsState(t *testing.T) {
	r, f, _ := setup(t)
	answer(t, serve(r.Status, http.MethodGet, admin, ""), http.StatusOK,
		`{"axon":{"state":"valid","expiresAt":"2026-12-01T00:00:00.000Z"},"stored":{"updatedAt":"2026-11-29T08:00:00Z","version":2}}`)
	f.version, f.stats = 0, `{"credential":{"state":"absent"}}`
	answer(t, serve(r.Status, http.MethodGet, admin, ""), http.StatusOK, `{"axon":{"state":"absent"},"stored":{"updatedAt":"","version":0}}`)
	if len(f.writes) != 0 {
		t.Fatalf("the status wrote %q", f.writes)
	}
}

// TestUnavailable: a source that cannot be read is a 503 that names it, never a partial answer.
func TestUnavailable(t *testing.T) {
	doc := `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`
	for _, tc := range []struct {
		name, code string
		put        bool
		fault      func(r *Route, f *fake)
	}{
		{"no OpenBao address", "openbao-not-configured", true, func(r *Route, f *fake) { r.OpenBao = "" }},
		{"no OpenBao address", "openbao-not-configured", false, func(r *Route, f *fake) { r.OpenBao = "" }},
		{"no projected token", "openbao-unavailable", true, func(r *Route, f *fake) { r.TokenFile += ".missing" }},
		{"the login is refused", "openbao-unavailable", false, func(r *Route, f *fake) { f.loginCode = http.StatusForbidden }},
		{"the metadata cannot be read", "openbao-unavailable", true, func(r *Route, f *fake) { f.metaCode = http.StatusInternalServerError }},
		{"the metadata cannot be read", "openbao-unavailable", false, func(r *Route, f *fake) { f.metaCode = http.StatusInternalServerError }},
		{"Axon answers 500", "axon-unavailable", false, func(r *Route, f *fake) { f.statsCode = http.StatusInternalServerError }},
		{"Axon reports no credential", "axon-unavailable", false, func(r *Route, f *fake) { f.stats = `{"turns":{}}` }},
		{"Axon reports an unknown state", "axon-unavailable", false, func(r *Route, f *fake) { f.stats = `{"credential":{"state":"fine"}}` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, f, _ := setup(t)
			tc.fault(r, f)
			rec := serve(r.Status, http.MethodGet, admin, "")
			if tc.put {
				rec = serve(r.Put, http.MethodPut, admin, doc)
			}
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("answered %d %s, want 503 %s", rec.Code, rec.Body.String(), tc.code)
			}
			if len(f.writes) != 0 {
				t.Fatalf("wrote %q", f.writes)
			}
		})
	}
}
