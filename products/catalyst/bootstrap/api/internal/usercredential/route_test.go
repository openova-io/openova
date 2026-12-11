package usercredential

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
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const (
	routePattern = "/api/v1/organizations/{org}/applications/{app}/credentials/{name}"
	secret       = "s3cret-Value-42"
	saJWT        = "sa-jwt-of-catalyst-api"
	baoToken     = "bao-client-token"
)

// fakeBao answers the Kubernetes login and the KV version 2 write; a refusal
// echoes the request body, as a server error may echo what it was sent.
type fakeBao struct {
	mu          sync.Mutex
	loginStatus int // 0: 200 with baoToken
	writeStatus int // 0: 204
	logins      []string
	writes      []write
}

type write struct{ path, token, body string }

func (f *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login":
		f.logins = append(f.logins, string(body))
		if f.loginStatus != 0 {
			w.WriteHeader(f.loginStatus)
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte(`{"auth":{"client_token":"` + baoToken + `","lease_duration":60}}`))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/mounted/data/"):
		f.writes = append(f.writes, write{path: r.URL.Path, token: r.Header.Get("X-Vault-Token"), body: string(body)})
		if f.writeStatus != 0 {
			w.WriteHeader(f.writeStatus)
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type harness struct {
	bao  *fakeBao
	log  *bytes.Buffer
	srv  http.Handler
	read int // the bytes of the body the last put read
}

// newHarness serves the route with an OpenBao that mode makes: "" answers, "unset" has
// no address, "login-refused" refuses the login, "write-fails" fails the write.
func newHarness(t *testing.T, mode string) *harness {
	t.Helper()
	h := &harness{bao: &fakeBao{}, log: &bytes.Buffer{}}
	switch mode {
	case "login-refused":
		h.bao.loginStatus = http.StatusForbidden
	case "write-fails":
		h.bao.writeStatus = http.StatusInternalServerError
	}
	bao := httptest.NewServer(h.bao)
	t.Cleanup(bao.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(saJWT+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vault := &Bao{Addr: bao.URL, TokenFile: tokenFile, HTTP: bao.Client()}
	if mode == "unset" {
		vault = NewBao("  ")
	}
	route := &Route{Log: slog.New(slog.NewTextHandler(h.log, nil)), Vault: vault}
	r := chi.NewRouter()
	r.Put(routePattern, route.Put)
	h.srv = r
	return h
}

func (h *harness) put(claims *auth.Claims, org, app, name, body string) *httptest.ResponseRecorder {
	sr := strings.NewReader(body)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/organizations/"+org+"/applications/"+app+"/credentials/"+name, sr)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	h.read = len(body) - sr.Len()
	return rec
}

func valueBody(v string) string {
	b, _ := json.Marshal(map[string]string{"value": v})
	return string(b)
}

// forms are the ways s can appear in an answer or a log: raw, JSON-escaped, slog-quoted, both.
func forms(s string) []string {
	j, _ := json.Marshal(s)
	q, jq := strconv.Quote(s), strconv.Quote(string(j[1:len(j)-1]))
	return []string{s, string(j[1 : len(j)-1]), q[1 : len(q)-1], jq[1 : len(jq)-1]}
}

func TestPut(t *testing.T) {
	owner := &auth.Claims{Email: "owner@example.test", Tier: "owner"}
	realmAdmin := &auth.Claims{Email: "ops@example.test", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
	orgAdmin := &auth.Claims{Email: "manager@acme.test", Tier: auth.OrgScopedTier, Org: "acme"}
	long63 := strings.Repeat("o", 63)
	name40 := strings.Repeat("n", 40)
	atLimit := strings.Repeat("a", 65536-12) // a body of exactly the limit: {"value":" is 10 bytes, "} is 2
	// special has the characters JSON escapes; long is longer than the 16 KiB of an answer body an error once quoted.
	special, long := `p&ss"w<rd>\`+secret, strings.Repeat(secret, 1200)
	details := map[string]string{
		"invalid-organization":   "the Organization is a slug of 1 to 63 lower-case letters, digits and dashes",
		"invalid-application":    "the Application is a name of 1 to 63 lower-case letters, digits and dashes",
		"invalid-name":           "the credential name is 1 to 40 lower-case letters, digits and dashes, starting and ending with a letter or digit",
		"forbidden":              "only a sovereign-admin or a manager of Organization acme stores its credentials",
		"invalid-body":           `the body is exactly {"value": "<credential>"}`,
		"empty-value":            "the value is empty; send the credential",
		"body-too-large":         "the body is larger than 65536 bytes",
		"openbao-not-configured": "this catalyst-api has no OpenBao address, so it stores no credential",
		"openbao-unavailable":    "OpenBao did not store the credential; send the request again",
	}
	rows := []struct {
		name           string
		claims         *auth.Claims
		org, app, cred string
		body           string
		bao            string // newHarness mode
		status         int
		code           string // the error code; "" for 200
		path           string // the path written below mounted/data/; "" when nothing is written
		value          string // the value written
		logins, writes int
		log            []string // in the log, besides the value never being there
	}{
		{name: "sovereign-admin by tier stores", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret),
			status: 200, path: "acme/shared/user-db/e1", value: secret, logins: 1, writes: 1,
			log: []string{`msg="user credential stored"`, "path=mounted/data/acme/shared/user-db/e1", "by=owner@example.test", "application=wordpress"}},
		{name: "sovereign-admin by realm role stores", claims: realmAdmin, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret),
			status: 200, path: "acme/shared/user-db/e1", value: secret, logins: 1, writes: 1},
		// The route's own rule admits a manager of the Organization; deployed, OrgScopeGuard refuses one first (found/PRD-308.md).
		{name: "route's own rule: manager of the Organization stores", claims: orgAdmin, org: "acme", app: "gitea", cred: "git-token", body: valueBody(secret),
			status: 200, path: "acme/shared/user-git-token/e1", value: secret, logins: 1, writes: 1},
		{name: "route's own rule: manager claim in another case and with blanks stores", claims: &auth.Claims{Tier: " ORG-ADMIN ", Org: " Acme "}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret),
			status: 200, path: "acme/shared/user-db/e1", value: secret, logins: 1, writes: 1},
		{name: "longest Organization, Application and name store", claims: owner, org: long63, app: long63, cred: name40, body: valueBody(secret),
			status: 200, path: long63 + "/shared/user-" + name40 + "/e1", value: secret, logins: 1, writes: 1},
		{name: "value is stored as sent, blanks kept", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody("  pass word  "),
			status: 200, path: "acme/shared/user-db/e1", value: "  pass word  ", logins: 1, writes: 1},
		{name: "body of exactly the limit stores", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(atLimit),
			status: 200, path: "acme/shared/user-db/e1", value: atLimit, logins: 1, writes: 1},
		{name: "blanks after the object store", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret) + " \n",
			status: 200, path: "acme/shared/user-db/e1", value: secret, logins: 1, writes: 1},

		{name: "no session", claims: nil, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "viewer", claims: &auth.Claims{Tier: "viewer"}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "manager of another Organization", claims: &auth.Claims{Tier: auth.OrgScopedTier, Org: "globex"}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "manager with no Organization", claims: &auth.Claims{Tier: auth.OrgScopedTier}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "Organization-scoped session with an admin realm role, another Organization", claims: &auth.Claims{Tier: auth.OrgScopedTier, Org: "globex", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}},
			org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "agent token of the Organization", claims: &auth.Claims{Typ: "agent", Tier: "admin", Org: "acme"}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},
		{name: "agent token with an owner realm role", claims: &auth.Claims{Typ: "Agent", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 403, code: "forbidden"},

		{name: "Organization in capitals", claims: owner, org: "Acme", app: "wordpress", cred: "db", body: valueBody(secret), status: 400, code: "invalid-organization"},
		{name: "Organization of 64 characters", claims: owner, org: long63 + "o", app: "wordpress", cred: "db", body: valueBody(secret), status: 400, code: "invalid-organization"},
		{name: "Organization ending in a dash", claims: owner, org: "acme-", app: "wordpress", cred: "db", body: valueBody(secret), status: 400, code: "invalid-organization"},
		{name: "Application with an underscore", claims: owner, org: "acme", app: "word_press", cred: "db", body: valueBody(secret), status: 400, code: "invalid-application"},
		{name: "Application of 64 characters", claims: owner, org: "acme", app: long63 + "a", cred: "db", body: valueBody(secret), status: 400, code: "invalid-application"},
		{name: "name of 41 characters", claims: owner, org: "acme", app: "wordpress", cred: name40 + "n", body: valueBody(secret), status: 400, code: "invalid-name"},
		{name: "name starting with a dash", claims: owner, org: "acme", app: "wordpress", cred: "-db", body: valueBody(secret), status: 400, code: "invalid-name"},
		{name: "name with a dot", claims: owner, org: "acme", app: "wordpress", cred: "db.x", body: valueBody(secret), status: 400, code: "invalid-name"},
		{name: "invalid name refused before the session is judged", claims: nil, org: "acme", app: "wordpress", cred: "DB", body: valueBody(secret), status: 400, code: "invalid-name"},
		{name: "invalid Organization, Application and name: the Organization is refused", claims: nil, org: "Acme", app: "word_press", cred: "DB", body: secret, status: 400, code: "invalid-organization"},
		{name: "invalid Application and name: the Application is refused", claims: nil, org: "acme", app: "word_press", cred: "DB", body: secret, status: 400, code: "invalid-application"},
		{name: "viewer with a body over the limit: forbidden", claims: &auth.Claims{Tier: "viewer"}, org: "acme", app: "wordpress", cred: "db", body: valueBody(atLimit + "a"), status: 403, code: "forbidden"},
		{name: "no session with a body that is not JSON: forbidden", claims: nil, org: "acme", app: "wordpress", cred: "db", body: secret, status: 403, code: "forbidden"},

		{name: "empty value", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(""), status: 400, code: "empty-value"},
		{name: "no value", claims: owner, org: "acme", app: "wordpress", cred: "db", body: `{}`, status: 400, code: "invalid-body"},
		{name: "null value", claims: owner, org: "acme", app: "wordpress", cred: "db", body: `{"value":null}`, status: 400, code: "invalid-body"},
		{name: "value not a string", claims: owner, org: "acme", app: "wordpress", cred: "db", body: `{"value":42}`, status: 400, code: "invalid-body"},
		{name: "unknown field", claims: owner, org: "acme", app: "wordpress", cred: "db", body: `{"value":"` + secret + `","path":"x"}`, status: 400, code: "invalid-body"},
		{name: "second object after the first", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret) + valueBody("x"), status: 400, code: "invalid-body"},
		{name: "empty object after the first", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret) + " {}", status: 400, code: "invalid-body"},
		{name: "text after the object", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret) + "x", status: 400, code: "invalid-body"},
		{name: "not JSON", claims: owner, org: "acme", app: "wordpress", cred: "db", body: secret, status: 400, code: "invalid-body"},
		{name: "empty body", claims: owner, org: "acme", app: "wordpress", cred: "db", body: "", status: 400, code: "invalid-body"},
		{name: "body one byte over the limit", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(atLimit + "a"), status: 413, code: "body-too-large"},
		{name: "body of the limit followed by more", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(atLimit) + strings.Repeat(" ", 10) + "{}", status: 413, code: "body-too-large"},

		{name: "OpenBao address unset", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), bao: "unset",
			status: 503, code: "openbao-not-configured", log: []string{"openbao-not-configured", "CATALYST_OPENBAO_ADDR is not set"}},
		{name: "OpenBao refuses the login", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), bao: "login-refused",
			status: 503, code: "openbao-unavailable", logins: 1, log: []string{"openbao-unavailable", "status 403"}},
		{name: "OpenBao fails the write and echoes the value", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(secret), bao: "write-fails",
			status: 503, code: "openbao-unavailable", path: "acme/shared/user-db/e1", value: secret, logins: 1, writes: 1, log: []string{"openbao-unavailable", "status 500", "path=mounted/data/acme/shared/user-db/e1"}},
		{name: "OpenBao fails the write and echoes a value of characters JSON escapes", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(special), bao: "write-fails",
			status: 503, code: "openbao-unavailable", path: "acme/shared/user-db/e1", value: special, logins: 1, writes: 1, log: []string{"status 500"}},
		{name: "OpenBao fails the write and echoes a value longer than 16 KiB", claims: owner, org: "acme", app: "wordpress", cred: "db", body: valueBody(long), bao: "write-fails",
			status: 503, code: "openbao-unavailable", path: "acme/shared/user-db/e1", value: long, logins: 1, writes: 1, log: []string{"status 500"}},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.bao)
			rec := h.put(tc.claims, tc.org, tc.app, tc.cred, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d; body %s", rec.Code, tc.status, rec.Body.String())
			}
			for _, s := range []string{secret, saJWT, baoToken, tc.value} {
				for _, f := range forms(s) {
					if s != "" && (strings.Contains(rec.Body.String(), f) || strings.Contains(h.log.String(), f)) {
						t.Fatalf("a secret of %d bytes reached the answer or the log:\nanswer %s\nlog %s", len(s), rec.Body.String(), h.log.String())
					}
				}
			}
			if unread := tc.code == "forbidden" || tc.code == "invalid-organization" || tc.code == "invalid-application" || tc.code == "invalid-name"; unread && h.read != 0 {
				t.Fatalf("refused %s after reading %d bytes of the body, want none", tc.code, h.read)
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("answer is not a JSON object of strings: %v: %s", err, rec.Body.String())
			}
			if tc.code == "" {
				if want := map[string]string{"organization": tc.org, "application": tc.app, "name": tc.cred, "path": "mounted/data/" + tc.path}; !reflect.DeepEqual(got, want) {
					t.Fatalf("answer %v, want %v", got, want)
				}
			} else if got["error"] != tc.code || got["detail"] != details[tc.code] || len(got) != 2 {
				t.Fatalf("answer %v, want error %q and detail %q", got, tc.code, details[tc.code])
			}
			if len(h.bao.logins) != tc.logins || len(h.bao.writes) != tc.writes {
				t.Fatalf("OpenBao saw %d logins and %d writes, want %d and %d", len(h.bao.logins), len(h.bao.writes), tc.logins, tc.writes)
			}
			for _, l := range h.bao.logins {
				if l != `{"jwt":"`+saJWT+`","role":"producer-catalyst-api"}` {
					t.Fatalf("login body %s", l)
				}
			}
			if tc.writes == 1 {
				w := h.bao.writes[0]
				if w.path != "/v1/mounted/data/"+tc.path || w.token != baoToken || w.body != `{"data":`+valueBody(tc.value)+`}` {
					t.Fatalf("write %s with token %q and body of %d bytes, want %s with %q and the value %d bytes", w.path, w.token, len(w.body), "/v1/mounted/data/"+tc.path, baoToken, len(tc.value))
				}
			}
			for _, s := range tc.log {
				if !strings.Contains(h.log.String(), s) {
					t.Fatalf("log has no %q:\n%s", s, h.log.String())
				}
			}
		})
	}
}

// TestPutReplaces: a second PUT of a name writes the new value at the same path, without check-and-set.
func TestPutReplaces(t *testing.T) {
	h := newHarness(t, "")
	owner := &auth.Claims{Tier: "owner"}
	for _, v := range []string{"first-value", "second-value"} {
		if rec := h.put(owner, "acme", "wordpress", "db", valueBody(v)); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: status %d: %s", v, rec.Code, rec.Body.String())
		}
	}
	want := []write{
		{path: "/v1/mounted/data/acme/shared/user-db/e1", token: baoToken, body: `{"data":{"value":"first-value"}}`},
		{path: "/v1/mounted/data/acme/shared/user-db/e1", token: baoToken, body: `{"data":{"value":"second-value"}}`},
	}
	if !reflect.DeepEqual(h.bao.writes, want) {
		t.Fatalf("writes %v, want %v", h.bao.writes, want)
	}
}
