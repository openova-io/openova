package modelsim

import (
	"bytes"
	"context"
	"encoding/json"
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
	login     string // the login whose document OpenBao holds; a request for any other path is an unexpected one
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
	case authed && r.Method == http.MethodGet && r.URL.Path == "/v1/mounted/metadata/axon/sa/axon/model-credential/"+f.login:
		switch {
		case f.metaCode != 0:
			http.Error(w, `{"errors":["internal error"]}`, f.metaCode)
		case f.version == 0:
			http.Error(w, `{"errors":[]}`, http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, `{"data":{"current_version":`+itoa(f.version)+`,"updated_time":"2026-11-29T08:00:00Z"}}`)
		}
	case authed && r.Method == http.MethodPost && r.URL.Path == "/v1/mounted/data/axon/sa/axon/model-credential/"+f.login:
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
	f := &fake{login: "e1", version: 2, stats: validStats, statsCode: http.StatusOK}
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
	return serveQuery(h, method, "", claims, body)
}

func serveQuery(h http.HandlerFunc, method, query string, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/sovereign/simulation-credential", strings.NewReader(body))
	req.URL.RawQuery = query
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

// TestPutStoresAKey: a document with a key is stored as it stands, and the log does not hold the key.
func TestPutStoresAKey(t *testing.T) {
	for _, doc := range []string{
		`{"apiKey":{"key":"key-FAKE"}}`, `{"apiKey":{"key":"key-FAKE\n","platform":"anthropic","region":7}}`,
		`{"apiKey":{"key":"key-FAKE","platform":"aws","region":"eu-west-1","workspaceId":"wrkspc_01Ab"},"other":1}`,
	} {
		r, f, log := setup(t)
		answer(t, serve(r.Put, http.MethodPut, admin, " "+doc), http.StatusOK, `{"stored":{"version":3}}`)
		stored, _ := json.Marshal(doc)
		if want := `{"data":{"document":` + string(stored) + `},"options":{"cas":2}}`; strings.Join(f.writes, "|") != want {
			t.Errorf("writes %s\nwant   %s", f.writes, want)
		}
		if strings.Contains(log.String(), "key-FAKE") {
			t.Errorf("the key reached the log: %s", log.String())
		}
	}
}

// TestPutSaysWhatIsWrongWithAKey: the answer names the member and never holds a value; a login object beside it does not help.
func TestPutSaysWhatIsWrongWithAKey(t *testing.T) {
	for doc, wrong := range map[string]string{
		`"key-FAKE"`: "apiKey is no object", `null`: "apiKey is no object", `["key-FAKE"]`: "apiKey is no object",
		`{}`: "apiKey.key", `{"key":""}`: "apiKey.key", `{"key":7}`: "apiKey.key", `{"Key":"key-FAKE"}`: "apiKey.key", `{"key":"key-FAKE\nx: y"}`: "apiKey.key",
		`{"key":"key-FAKE x"}`: "apiKey.key", `{"key":"key-FAKEé"}`: "apiKey.key", `{"key":"key-FAKE\u0085"}`: "apiKey.key",
		`{"key":"key-FAKE","platform":"aws","region":"key-FAKE.example/eu-west-1","workspaceId":"w"}`: "apiKey.region",
		`{"key":"key-FAKE","platform":"aws","region":"eu-west-1.key-FAKE.example","workspaceId":"w"}`: "apiKey.region",
		`{"key":"key-FAKE","platform":"key-FAKE"}`:                                                    "apiKey.platform",
		`{"key":"key-FAKE","platform":null}`:                                                          "apiKey.platform",
		`{"key":"key-FAKE","platform":"aws","workspaceId":"w"}`:                                       "apiKey.region",
		`{"key":"key-FAKE","platform":"aws","region":"key-FAKE.example/eu-1","workspaceId":"w"}`:      "apiKey.region",
		`{"key":"key-FAKE","platform":"aws","region":"eu-west-1"}`:                                    "apiKey.workspaceId",
		`{"key":"key-FAKE","platform":"aws","region":"eu-west-1","workspaceId":"key-FAKE wrong"}`:     "apiKey.workspaceId",
	} {
		r, f, _ := setup(t)
		rec := serve(r.Put, http.MethodPut, admin, `{"apiKey":`+doc+`,"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`)
		if got := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(got, wrong+" ") || strings.Contains(got, "key-FAKE") || len(f.requests) != 0 {
			t.Errorf("%s: answered %d %s; requests to OpenBao: %q", doc, rec.Code, got, f.requests)
		}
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

// TestANamedLogin: the document of login e2 is stored at its own path and none other, and its
// status is its own state, while a request without a name gets the summary of the pool.
func TestANamedLogin(t *testing.T) {
	r, f, log := setup(t)
	f.login, f.version = "e2", 0
	f.stats = `{"credential":{"state":"valid"},"pool":{"logins":[{"name":"e1","credential":{"state":"valid"}},` +
		`{"name":"e2","credential":{"state":"rejected"}},{"name":"e4","credential":{"state":"fine"}},{"name":"e5"}]}}`
	doc := `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`
	answer(t, serveQuery(r.Put, http.MethodPut, "login=e2", admin, doc), http.StatusOK, `{"stored":{"version":1}}`)
	if len(f.writes) != 1 || !strings.Contains(log.String(), "mounted/data/axon/sa/axon/model-credential/e2") {
		t.Errorf("writes %q, log %s", f.writes, log.String())
	}
	answer(t, serveQuery(r.Status, http.MethodGet, "login=e2", admin, ""), http.StatusOK,
		`{"axon":{"state":"rejected"},"stored":{"updatedAt":"2026-11-29T08:00:00Z","version":1}}`)
	f.login = "e1"
	answer(t, serve(r.Status, http.MethodGet, admin, ""), http.StatusOK,
		`{"axon":{"state":"valid"},"stored":{"updatedAt":"2026-11-29T08:00:00Z","version":1}}`)

	answer(t, serveQuery(r.Status, http.MethodGet, "login=e1", admin, ""), http.StatusOK,
		`{"axon":{"state":"valid"},"stored":{"updatedAt":"2026-11-29T08:00:00Z","version":1}}`)

	f.login = "e3"
	answer(t, serveQuery(r.Status, http.MethodGet, "login=e3", admin, ""), http.StatusNotFound,
		`{"detail":"axon does not serve this login: list e3 in axon.logins of kit slot 82; OpenBao holds version 1 of its document","error":"login-not-served"}`)
	for _, login := range []string{"e4", "e5"} { // a state that is none of the owner's, and no credential at all
		f.login = login
		rec := serveQuery(r.Status, http.MethodGet, "login="+login, admin, "")
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"axon-unavailable"`) {
			t.Errorf("%s answered %d %s", login, rec.Code, rec.Body.String())
		}
	}
	for _, login := range []string{"e10", "e999"} { // the longer names of the chart's form
		f.login, f.version = login, 0
		answer(t, serveQuery(r.Put, http.MethodPut, "login="+login, admin, doc), http.StatusOK, `{"stored":{"version":1}}`)
	}
}

// TestAnAxonWithoutAPool serves e1 alone, and its credential object is that of e1; one with an empty pool serves none.
func TestAnAxonWithoutAPool(t *testing.T) {
	r, f, _ := setup(t)
	for _, stats := range []string{validStats, `{"credential":{"state":"valid","expiresAt":"2026-12-01T00:00:00.000Z"},"pool":null}`} {
		f.login, f.stats = "e1", stats
		answer(t, serveQuery(r.Status, http.MethodGet, "login=e1", admin, ""), http.StatusOK,
			`{"axon":{"state":"valid","expiresAt":"2026-12-01T00:00:00.000Z"},"stored":{"updatedAt":"2026-11-29T08:00:00Z","version":2}}`)
		f.login = "e2"
		answer(t, serveQuery(r.Status, http.MethodGet, "login=e2", admin, ""), http.StatusNotFound, "")
	}
	f.login, f.stats = "e1", `{"credential":{"state":"valid"},"pool":{"logins":[]}}`
	answer(t, serveQuery(r.Status, http.MethodGet, "login=e1", admin, ""), http.StatusNotFound, "")
}

// TestAQueryThatNamesNoLogin: a misspelt request is refused by both routes before anything is
// sent, so that it never replaces the document of e1, and the refusal does not repeat the query.
func TestAQueryThatNamesNoLogin(t *testing.T) {
	doc := `{"login":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`
	for _, query := range []string{"login=", "login=e0", "login=e02", "login=E2", "login=e1000", "login=2", "login=e2%0A", "login=e2%2F..%2Fe1",
		"login=e2&login=e2", "Login=e2", "logins=e2", "e2", "login=e2&force=1", "login=e2;x=1", "login=%zz", "&", "login=e2&", "&login=e2",
		"login=tok-FAKE", "tok-FAKE", "access_token=a.b.c", "access_token=a.b.c%26login=e2", "access_token==e2", "login=e2&access_token=a.b.c"} {
		r, f, _ := setup(t)
		for _, rec := range []*httptest.ResponseRecorder{
			serveQuery(r.Put, http.MethodPut, query, admin, doc), serveQuery(r.Status, http.MethodGet, query, admin, "")} {
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"invalid-login"`) ||
				strings.Contains(rec.Body.String(), "tok-FAKE") || len(f.requests) != 0 {
				t.Errorf("%q answered %d %s; requests %q", query, rec.Code, rec.Body.String(), f.requests)
			}
		}
	}

	// The address with a bare "?" at its end, as an empty shell variable leaves it.
	r, f, _ := setup(t)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereign/simulation-credential?", strings.NewReader(doc))
	rec := httptest.NewRecorder()
	r.Put(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, admin)))
	if rec.Code != http.StatusBadRequest || len(f.requests) != 0 {
		t.Errorf("a bare ? answered %d %s; requests %q", rec.Code, rec.Body.String(), f.requests)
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
