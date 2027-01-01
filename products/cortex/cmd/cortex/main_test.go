package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/mcp"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

type fakeDB struct {
	store.Store
	closed bool
	readAs []string // the principals of the last Sources call
}

func (f *fakeDB) Ping(context.Context) error { return nil }
func (f *fakeDB) Close()                     { f.closed = true }
func (f *fakeDB) Listen(ctx context.Context, fn func(string)) error {
	fn("")
	<-ctx.Done()
	return nil
}
func (f *fakeDB) Sources(_ context.Context, p []string) ([]store.SourceStatus, error) {
	f.readAs = p
	return nil, nil
}

func dbFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// dbDir is a folder of the db binding, contract postgres v1, without the keys of drop.
func dbDir(t *testing.T, drop ...string) string {
	t.Helper()
	dir := t.TempDir()
	keys := map[string]string{"type": "postgresql", "provider": "cnpg", "host": "db", "port": "5432", "database": "cortex",
		"username": "cortex", "password": "pw\n", "sslmode": "require"}
	for _, k := range drop {
		delete(keys, k)
	}
	for k, v := range keys {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// dbURL is the address ConnString builds from dbDir for the process name.
func dbURL(name string) string {
	return "postgres://cortex:pw@db:5432/cortex?application_name=" + name + "&sslmode=require"
}

// signersURL is the address the chart gives --agent-keys-url; a test that starts serving replaces it.
const signersURL = "http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/auth/signers.jwks"

func flags(t *testing.T, more ...string) []string {
	return append([]string{"query", "--database-dir", dbDir(t), "--issuer", "https://auth.acme.example/realms/acme",
		"--embed-alias", "embed-default", "--embed-dimensions", "1024", "--originals-dir", t.TempDir(), "--listen", "127.0.0.1:0", "--health-listen", "127.0.0.1:0",
		"--definitions-file", dbFile(t, "models: {chat: {alias: agent-fast}}\nsources: []\n"),
		"--agent-issuer", "https://console.acme.example", "--organization", "acme", "--agent-keys-url", signersURL}, more...)
}

// without drops the flag name and the value after it from args.
func without(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == name {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func TestItRefusesToStart(t *testing.T) {
	noDB := func(context.Context, string, int) (database, error) { return nil, errors.New("the database is away") }
	required := "--database-dir, --embed-alias, --originals-dir and --definitions-file are required"
	indexRequired := "--database-dir, --embed-alias and --originals-dir are required"
	for _, c := range []struct {
		what string
		args []string
		want string // the sentence the log holds
	}{
		{"no command", nil, "usage: cortex query|index|function-test"},
		{"another command", []string{"serve"}, "usage: cortex query|index|function-test"},
		{"no originals folder", flags(t, "--originals-dir", ""), required},
		{"no definitions file", flags(t, "--definitions-file", ""), required},
		{"no chat alias", flags(t, "--definitions-file", dbFile(t, "sources: []\n")), "assistants: models.chat.alias is missing"},
		{"a limit of 2 GB", flags(t, "--max-upload-mb", "2048"), "--max-upload-mb 2048 is not between 1 and 1024"},
		{"a bucket that fails", flags(t, "--originals-dir", "fails"), "the endpoint is not https"},
		{"index, a query flag", indexFlags(t, "--issuer", "https://auth.acme.example/realms/acme"), "flag provided but not defined: -issuer"},
		{"index, no originals", indexFlags(t, "--originals-dir", ""), indexRequired},
		{"index, no namespace", indexFlags(t, "--namespace", ""), "--namespace is empty and the service account's namespace cannot be read"},
		{"index, a short vector", indexFlags(t, "--embed-dimensions", "32"), "--embed-dimensions 32 is not between 64 and 4096"},
		{"index, no bucket", indexFlags(t, "--originals-dir", "fails"), "the endpoint is not https"},
		{"index, no cluster", indexFlags(t), "the cluster cannot be reached"},
		{"an unknown flag", flags(t, "--verbose"), "flag provided but not defined: -verbose"},
		{"an argument", flags(t, "extra"), `unexpected arguments ["extra"]`},
		{"no embed alias", flags(t, "--embed-alias", ""), required},
		{"a short vector", flags(t, "--embed-dimensions", "32"), "--embed-dimensions 32 is not between 64 and 4096"},
		{"no database folder", flags(t, "--database-dir", ""), required},
		{"an absent folder", flags(t, "--database-dir", filepath.Join(t.TempDir(), "absent")), "store: the database binding has no readable key"},
		{"a binding, no password", flags(t, "--database-dir", dbDir(t, "password")), "store: the database binding has no readable key password"},
		{"index, no db folder", indexFlags(t, "--database-dir", ""), indexRequired},
		{"index, no db password", indexFlags(t, "--database-dir", dbDir(t, "password")), "store: the database binding has no readable key password"},
		{"an http issuer", flags(t, "--issuer", "http://auth.acme.example/realms/acme"), `auth: issuer "http://auth.acme.example/realms/acme" is not an https address`},
		{"a gateway of no scheme", flags(t, "--model-gateway-url", "model-gateway:8080/v1"), `"model-gateway:8080/v1" is not an http or https address`},
		{"a database that fails", flags(t, "--rerank-alias", "rerank-default"), "the database is away"},
		{"a member group without a name", flags(t, "--member-groups", "operations,"), "auth: a member group has no name"},
		{"an address in use", flags(t, "--listen", "256.0.0.1:1"), "cortex query cannot listen"},
		{"no agent issuer", flags(t, "--agent-issuer", ""), `agent tokens: auth: issuer "" is not an https address`},
		{"no agent issuer, no organization", flags(t, "--agent-issuer", "", "--organization", ""), `agent tokens: auth: issuer "" is not an https address`},
		{"an http agent issuer", flags(t, "--agent-issuer", "http://console.acme.example"), `agent tokens: auth: issuer "http://console.acme.example" is not an https address`},
		{"an organization of caps", flags(t, "--organization", "Acme"), `agent tokens: auth: Organization "Acme" is not a slug`},
		{"no key set", flags(t, "--agent-keys-url", ""), `--agent-keys-url "" is not an http or https address`},
		{"no key set flag: it has no default", without(flags(t), "--agent-keys-url"), `--agent-keys-url "" is not an http or https address`},
		{"a key set of no scheme", flags(t, "--agent-keys-url", "catalyst-api:8080/api/v1/auth/signers.jwks"),
			`--agent-keys-url "catalyst-api:8080/api/v1/auth/signers.jwks" is not an http or https address`},
		{"a key set over ftp", flags(t, "--agent-keys-url", "ftp://catalyst-api/signers.jwks"), `--agent-keys-url "ftp://catalyst-api/signers.jwks" is not an http or https address`},
		{"a key set of no host", flags(t, "--agent-keys-url", "https:///signers.jwks"), `--agent-keys-url "https:///signers.jwks" is not an http or https address`},
	} {
		var out bytes.Buffer
		open := func(context.Context, string, int) (database, error) { return &fakeDB{}, nil }
		if c.what == "a database that fails" {
			open = noDB
		}
		// A deadline ends a run that wrongly starts serving, so the case fails with its sentence.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		code := run(ctx, c.args, &out, deps{openStore: open, openBucket: bucket})
		cancel()
		text := strings.ReplaceAll(out.String(), `\"`, `"`)
		if code != 2 || !strings.Contains(text, c.want) {
			t.Errorf("%s: exit code %d, want 2 and %q:\n%s", c.what, code, c.want, text)
		}
		if strings.Contains(text, "postgres://") {
			t.Errorf("%s: the log holds the database address:\n%s", c.what, text)
		}
	}
}

// keySet is the JWKS document of key, its kid the key's RFC 7638 thumbprint as catalyst-api writes it.
func keySet(key *rsa.PrivateKey) []byte {
	b64 := base64.RawURLEncoding.EncodeToString
	doc, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "use": "sig", "alg": "RS256",
		"kid": auth.KeyID(&key.PublicKey), "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	return doc
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// agentKeys serves the key set of a fresh RSA key at its own address, the one --agent-keys-url
// names, and nowhere else: no discovery document leads to it.
func agentKeys(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	return catalystAPI(t, nil)
}

// catalystAPI is agentKeys with the route that says whether a token stands; nil: no such route.
func catalystAPI(t *testing.T, standing http.HandlerFunc) (*rsa.PrivateKey, string) {
	t.Helper()
	key := newKey(t)
	doc := keySet(key)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == auth.StandingPath && standing != nil {
			standing(w, r)
			return
		}
		if r.URL.Path != "/api/v1/auth/signers.jwks" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(doc)
	}))
	t.Cleanup(srv.Close)
	return key, srv.URL + "/api/v1/auth/signers.jwks"
}

// realm serves an https realm of a fresh key, its discovery document and its key set, and returns
// the key, the issuer and the server.
func realm(t *testing.T) (*rsa.PrivateKey, string, *httptest.Server) {
	t.Helper()
	key := newKey(t)
	doc := keySet(key)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/acme/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL + "/realms/acme", "jwks_uri": srv.URL + "/realms/acme/certs"})
		case "/realms/acme/certs":
			_, _ = w.Write(doc)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return key, srv.URL + "/realms/acme", srv
}

// sign signs claims with key, its kid the key's thumbprint.
func sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": auth.KeyID(&key.PublicKey), "typ": "JWT"})
	c, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(c)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + b64(sig)
}

// agentToken signs an agent token of agent helper with key, its audience the three-entry list
// catalyst-api writes; more replaces or adds claims.
func agentToken(t *testing.T, key *rsa.PrivateKey, more map[string]any) string {
	t.Helper()
	claims := map[string]any{"iss": "https://console.acme.example", "aud": []string{"model-gateway", auth.AgentAudience, "catalyst-api"},
		"typ": "agent", "org_id": "acme", "agent": "helper", "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}
	for k, v := range more {
		claims[k] = v
	}
	return sign(t, key, claims)
}

// serve runs the query process with args and returns its two addresses, its log and a stop
// function that returns the exit code.
func start(t *testing.T, args []string, client *http.Client, db *fakeDB, url *string) (api, health string, out *bytes.Buffer, stop func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan int, 1)
	out = &bytes.Buffer{}
	go func() {
		done <- run(ctx, args, out, deps{
			openStore:  func(_ context.Context, u string, dims int) (database, error) { *url = u; return db, nil },
			openBucket: bucket,
			listening:  func(api, health net.Addr) { addrs <- [2]net.Addr{api, health} },
			client:     client,
		})
	}()
	select {
	case a := <-addrs:
		return "http://" + a[0].String(), "http://" + a[1].String(), out, func() int { cancel(); return <-done }
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("it did not listen:\n%s", out)
	}
	return "", "", nil, nil
}

// call sends a ping, or a GET, with token and returns the status and the body.
func call(t *testing.T, method, addr, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, addr, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(body)
}

// TestItServesAndStops proves the wiring of main: the realm's check guards the /v1 routes, the
// agent check guards POST /mcp, and the agent check reads its keys at --agent-keys-url only.
func TestItServesAndStops(t *testing.T) {
	db := &fakeDB{}
	var url string
	key, keys := agentKeys(t)
	realmKey, issuer, realmSrv := realm(t)
	api, health, out, stop := start(t, flags(t, "--agent-keys-url", keys, "--issuer", issuer), realmSrv.Client(), db, &url)
	person := sign(t, realmKey, map[string]any{"iss": issuer, "aud": auth.Audience, "sub": "alice", "exp": time.Now().Add(5 * time.Minute).Unix()})
	refused := `"message":"` + mcp.Refused + `"`
	for _, c := range []struct {
		method, addr string
		want         int
		body         string // what the answer holds; "": not read
		token        string // the bearer token; "": none
	}{
		{http.MethodGet, health + "/readyz", 200, "", ""},
		{http.MethodGet, api + "/v1/sources", 401, "", ""},
		{http.MethodGet, api + "/healthz", 401, "", ""},
		{http.MethodGet, health + "/v1/sources", 404, "", ""},
		// The realm's check guards the /v1 routes: a person's token is admitted there.
		{http.MethodGet, api + "/v1/sources", 200, `"items":[]`, person},
		// /mcp answers itself: an agent token is required, the realm's check is not asked.
		{http.MethodPost, api + "/mcp", 401, refused, ""},
		{http.MethodPost, api + "/mcp", 401, refused, person},
		{http.MethodGet, api + "/mcp", 405, "", ""},
		{http.MethodPost, health + "/mcp", 404, "", ""},
		// The agent check is the one of --agent-issuer, --organization and --agent-keys-url: their
		// token is admitted; a token of another issuer, Organization or type is refused.
		{http.MethodPost, api + "/mcp", 200, `"result":{}`, agentToken(t, key, nil)},
		{http.MethodPost, api + "/mcp", 401, refused, agentToken(t, key, map[string]any{"iss": "https://console.other.example"})},
		{http.MethodPost, api + "/mcp", 401, refused, agentToken(t, key, map[string]any{"org_id": "other"})},
		{http.MethodPost, api + "/mcp", 401, refused, agentToken(t, key, map[string]any{"typ": "Bearer", "aud": "cortex"})},
		{http.MethodPost, api + "/mcp", 401, refused, agentToken(t, realmKey, nil)},
	} {
		if code, body := call(t, c.method, c.addr, c.token); code != c.want || !strings.Contains(body, c.body) {
			t.Errorf("%s %s: %d %q, want %d with %q", c.method, c.addr, code, body, c.want, c.body)
		}
	}
	// POST /mcp passes the counter of every route.
	if _, metrics := call(t, http.MethodGet, health+"/metrics", ""); !strings.Contains(metrics, `cortex_http_requests_total{route="/mcp",code="401"}`) ||
		!strings.Contains(metrics, `cortex_http_requests_total{route="/mcp",code="200"}`) {
		t.Errorf("the counter lacks POST /mcp:\n%s", metrics)
	}
	if code := stop(); code != 0 || !db.closed || url != dbURL("cortex-query") {
		t.Fatalf("exit code %d, closed %v, address %q", code, db.closed, url)
	}
	text := strings.ReplaceAll(out.String(), `\"`, `"`)
	for _, want := range []string{"call refused", `auth: organization: org_id "other"`, "auth: type:"} {
		if !strings.Contains(text, want) {
			t.Errorf("the log lacks %q:\n%s", want, text)
		}
	}
}

// TestItServesWithoutAnOrganization: a release without an Organization serves as before and
// POST /mcp answers every call 503 with one sentence, said once in the log at start.
func TestItServesWithoutAnOrganization(t *testing.T) {
	db := &fakeDB{}
	var url string
	key, keys := agentKeys(t)
	api, health, out, stop := start(t, flags(t, "--agent-keys-url", keys, "--organization", ""), nil, db, &url)
	for _, token := range []string{"", agentToken(t, key, nil)} {
		if code, body := call(t, http.MethodPost, api+"/mcp", token); code != http.StatusServiceUnavailable || !strings.Contains(body, mcp.NotConfigured) {
			t.Errorf("POST /mcp: %d %q, want 503 with %q", code, body, mcp.NotConfigured)
		}
	}
	if code, _ := call(t, http.MethodGet, health+"/readyz", ""); code != 200 {
		t.Errorf("/readyz: %d, want 200", code)
	}
	if code := stop(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if n := strings.Count(out.String(), mcp.NotConfigured); n != 1 {
		t.Errorf("the log says %q %d times, want once:\n%s", mcp.NotConfigured, n, out)
	}
}

// TestItReadsTheMemberGroups: --member-groups decides who reads as org:members. Without the flag it
// is the groups of a realm of the Organization's own; with it those groups alone; empty, nobody,
// and the log says so once.
func TestItReadsTheMemberGroups(t *testing.T) {
	const nobody = "nobody reads what is shared with the Organization's members"
	for _, tc := range []struct {
		what   string
		flags  []string
		group  string
		member bool
		warned int
	}{
		{"by default a group of the realm's", nil, "org-viewers", true, 0},
		{"by default no other group", nil, "operations", false, 0},
		{"the group that is named", []string{"--member-groups=operations"}, "operations", true, 0},
		{"named, the default ones no longer", []string{"--member-groups=operations"}, "org-viewers", false, 0},
		{"empty: nobody", []string{"--member-groups="}, "org-viewers", false, 1},
	} {
		t.Run(tc.what, func(t *testing.T) {
			db := &fakeDB{}
			var url string
			_, keys := agentKeys(t)
			realmKey, issuer, realmSrv := realm(t)
			api, _, out, stop := start(t, flags(t, append([]string{"--agent-keys-url", keys, "--issuer", issuer}, tc.flags...)...), realmSrv.Client(), db, &url)
			person := sign(t, realmKey, map[string]any{"iss": issuer, "aud": auth.Audience, "sub": "alice", "groups": []string{tc.group}, "exp": time.Now().Add(5 * time.Minute).Unix()})
			if code, body := call(t, http.MethodGet, api+"/v1/sources", person); code != 200 {
				t.Errorf("GET /v1/sources: %d %s", code, body)
			}
			if code := stop(); code != 0 {
				t.Fatalf("exit code %d", code)
			}
			if got := slices.Contains(db.readAs, "org:members"); got != tc.member {
				t.Errorf("a person of the group %s read as %v, want a member: %t", tc.group, db.readAs, tc.member)
			}
			if n := strings.Count(out.String(), nobody); n != tc.warned {
				t.Errorf("the log says %q %d times, want %d:\n%s", nobody, n, tc.warned, out)
			}
		})
	}
}

// bucket stands for the originals binding; the folder "fails" cannot be opened.
func bucket(dir string) (ingest.Objects, error) {
	if dir == "fails" {
		return nil, errors.New("the endpoint is not https")
	}
	return nil, nil
}

// TestAnAgentIsAskedForItsPersonAtEveryCall: one token, valid for its whole life, over POST /mcp.
// The answer of catalyst-api at each call decides, and every refusal is one line in the log with
// the token's identifier. An agent without a person is not asked about.
func TestAnAgentIsAskedForItsPersonAtEveryCall(t *testing.T) {
	var answer atomic.Pointer[http.HandlerFunc]
	set := func(h http.HandlerFunc) { answer.Store(&h) }
	var asked atomic.Int32
	var token string
	key, keys := catalystAPI(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("asked with %s and another bearer than the caller's", r.Method)
		}
		(*answer.Load())(w, r)
	})
	token = agentToken(t, key, map[string]any{"jti": "j-person", "acting_person": map[string]any{"email": "boss@acme.example", "tier": "admin"}})
	says := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = io.WriteString(w, body) }
	}
	_, issuer, realmSrv := realm(t)
	var url string
	api, _, out, stop := start(t, flags(t, "--agent-keys-url", keys, "--issuer", issuer), realmSrv.Client(), &fakeDB{}, &url)
	refusals := 0
	for _, step := range []struct {
		name   string
		answer http.HandlerFunc
		want   int
	}{
		{"an admin", says(200, `{"stands":true}`), 200},
		{"lowered to viewer", says(403, `{"error":"acting-person-not-admin"}`), 401},
		{"an admin again", says(200, `{"stands":true}`), 200},
		{"the role cannot be read", says(503, `{"error":"organization-read-failed"}`), 401},
		{"no such route", says(404, ""), 401},
		{"a page in place of the answer", says(200, "<html></html>"), 401},
		{"another place that says yes", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" {
				_, _ = io.WriteString(w, `{"stands":true}`)
				return
			}
			http.Redirect(w, r, auth.StandingPath+"?elsewhere", http.StatusFound)
		}, 401},
		{"the connection breaks", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 401},
	} {
		set(step.answer)
		if code, body := call(t, http.MethodPost, api+"/mcp", token); code != step.want {
			t.Errorf("%s: %d %s, want %d", step.name, code, body, step.want)
		}
		if step.want != 200 {
			refusals++
		}
	}
	before := asked.Load()
	if code, body := call(t, http.MethodPost, api+"/mcp", agentToken(t, key, nil)); code != 200 || asked.Load() != before {
		t.Errorf("an agent without a person: %d %s, asked %d times", code, body, asked.Load()-before)
	}
	stop()
	if got := strings.Count(out.String(), "tokenId=j-person") + strings.Count(out.String(), `"tokenId":"j-person"`); got != refusals {
		t.Errorf("%d lines name the token, want %d:\n%s", got, refusals, out)
	}
	if strings.Contains(out.String(), token) {
		t.Error("the log holds the token")
	}
}
