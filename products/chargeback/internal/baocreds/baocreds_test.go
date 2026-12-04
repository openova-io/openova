package baocreds

import (
	"context"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
)

const testRole = "chargeback.chargeback.chargeback.rw"

// fakeBao is an OpenBao with the Kubernetes login, db/creds/<testRole> and
// auth/token/revoke-self. User n has the name v-user-n and the password pw-n,
// read with token tok-n.
type fakeBao struct {
	mu       sync.Mutex
	tokenTTL int64    // seconds of a login token
	lease    int64    // seconds of a user's lease
	down     bool     // every call answers 503
	login    int      // status of a login; 0 is 200
	read     int      // status of a read; 0 is 200
	empty    bool     // a read returns no password
	logins   []string // "role jwt" of every login
	reads    []string // the token of every read
	revoked  []string // the token of every revoke-self
	requests int
}

func (f *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"errors":[%q]}`, msg)
	}
	if f.down {
		fail(http.StatusServiceUnavailable, "Vault is sealed")
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login":
		var b struct{ Role, JWT string }
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			fail(http.StatusBadRequest, "bad body")
			return
		}
		f.logins = append(f.logins, b.Role+" "+b.JWT)
		if f.login != 0 {
			fail(f.login, "permission denied")
			return
		}
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":"tok-%d","lease_duration":%d,"renewable":true}}`, len(f.logins), f.tokenTTL)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/db/creds/"+testRole:
		tok := r.Header.Get("X-Vault-Token")
		f.reads = append(f.reads, tok)
		if f.read != 0 {
			fail(f.read, "permission denied")
			return
		}
		n := strings.TrimPrefix(tok, "tok-")
		pw := "pw-" + n
		if f.empty {
			pw = ""
		}
		_, _ = fmt.Fprintf(w, `{"lease_id":"db/creds/%s/%s","lease_duration":%d,"renewable":true,"data":{"username":"v-user-%s","password":%q}}`, testRole, n, f.lease, n, pw)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/revoke-self":
		f.revoked = append(f.revoked, r.Header.Get("X-Vault-Token"))
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(http.StatusNotFound, "no handler for "+r.Method+" "+r.URL.Path)
	}
}

func (f *fakeBao) count() (logins, reads, requests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.logins), len(f.reads), f.requests
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

var t0 = time.Unix(1_700_000_000, 0)

// jwtFor is a token whose claims name the audiences.
func jwtFor(t *testing.T, sig string, aud any) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{"aud": aud, "sub": "system:serviceaccount:chargeback:chargeback"})
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(claims) + "." + sig
}

type env struct {
	bao   *fakeBao
	srv   *httptest.Server
	clk   *clock
	token string // the token file
	cfg   Config
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{bao: &fakeBao{tokenTTL: 900, lease: 3600}, clk: &clock{t: t0}}
	e.srv = httptest.NewServer(e.bao)
	t.Cleanup(e.srv.Close)
	e.token = filepath.Join(t.TempDir(), "token")
	e.write(t, jwtFor(t, "first", []string{"openbao"}))
	e.cfg = Config{Address: e.srv.URL + "/", TokenPath: e.token, DBRole: testRole, now: e.clk.now}
	return e
}

func (e *env) write(t *testing.T, jwt string) {
	t.Helper()
	if err := os.WriteFile(e.token, []byte(jwt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *env) at(d time.Duration) { e.clk.t = t0.Add(d) }

func (e *env) current(t *testing.T, s *Source) Credentials {
	t.Helper()
	c, err := s.Current(context.Background())
	if err != nil {
		t.Fatalf("Current at %v: %v", e.clk.t.Sub(t0), err)
	}
	return c
}

func TestNewLogsInAndReadsTheRole(t *testing.T) {
	e := newEnv(t)
	jwt, _ := os.ReadFile(e.token)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := e.current(t, s)
	if c.Username != "v-user-1" || c.Password != "pw-1" || !c.Expires.Equal(t0.Add(3600*time.Second)) {
		t.Errorf("credentials %s/%s until %v; want v-user-1/pw-1 until %v", c.Username, c.Password, c.Expires, t0.Add(time.Hour))
	}
	if got, want := strings.Join(e.bao.logins, ","), "workload "+strings.TrimSpace(string(jwt)); got != want {
		t.Errorf("logins %q, want %q", got, want)
	}
	if got := strings.Join(e.bao.reads, ","); got != "tok-1" {
		t.Errorf("reads with tokens %q, want tok-1", got)
	}
	// The login token (900 s) is shorter than the lease (3600 s): its user
	// is replaced at 450 s and dropped at 900 s, so a connection lives 450 s.
	if got := s.ConnLifetime(); got != 450*time.Second {
		t.Errorf("ConnLifetime %v, want 7m30s", got)
	}
}

func TestCurrentRenewsAtHalfOfTheLoginToken(t *testing.T) {
	e := newEnv(t)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.at(449 * time.Second)
	if c := e.current(t, s); c.Username != "v-user-1" {
		t.Errorf("at 449 s the user is %s, want v-user-1", c.Username)
	}
	// The kubelet rotated the projected token: the next login sends the new one.
	second := jwtFor(t, "second", "openbao")
	e.write(t, second)
	e.at(450 * time.Second)
	if c := e.current(t, s); c.Username != "v-user-2" || c.Password != "pw-2" || !c.Expires.Equal(t0.Add(450*time.Second+time.Hour)) {
		t.Errorf("at 450 s the user is %s/%s until %v, want v-user-2/pw-2 until %v", c.Username, c.Password, c.Expires, t0.Add(450*time.Second+time.Hour))
	}
	if n := len(e.bao.logins); n != 2 || e.bao.logins[1] != "workload "+second {
		t.Errorf("logins %q, want the second with the rotated token", e.bao.logins)
	}
}

func TestCurrentRenewsAtHalfOfTheLease(t *testing.T) {
	e := newEnv(t)
	e.bao.lease = 120
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.at(59 * time.Second)
	if c := e.current(t, s); c.Username != "v-user-1" {
		t.Errorf("at 59 s the user is %s, want v-user-1", c.Username)
	}
	e.at(60 * time.Second)
	if c := e.current(t, s); c.Username != "v-user-2" {
		t.Errorf("at 60 s the user is %s, want v-user-2", c.Username)
	}
	if got := s.ConnLifetime(); got != time.Minute {
		t.Errorf("ConnLifetime %v, want 1m0s", got)
	}
}

// TestCurrentKeepsTheUserWhileOpenBaoIsDown: OpenBao cannot drop a user while
// it is down, so the user serves until a minute before its lease ends.
func TestCurrentKeepsTheUserWhileOpenBaoIsDown(t *testing.T) {
	e := newEnv(t)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.bao.down = true
	_, _, before := e.bao.count()
	e.at(450 * time.Second)
	if c := e.current(t, s); c.Username != "v-user-1" {
		t.Errorf("OpenBao down at 450 s: user %s, want v-user-1", c.Username)
	}
	_, _, after := e.bao.count()
	if after != before+1 {
		t.Errorf("%d requests at 450 s, want 1", after-before)
	}
	e.at(454 * time.Second)
	e.current(t, s)
	if _, _, n := e.bao.count(); n != after {
		t.Errorf("%d requests within 5 s of a failed fetch, want none", n-after)
	}
	e.at(455 * time.Second)
	e.current(t, s)
	if _, _, n := e.bao.count(); n != after+1 {
		t.Errorf("%d requests 5 s after a failed fetch, want 1", n-after)
	}
	e.at(time.Hour - 61*time.Second)
	if c := e.current(t, s); c.Username != "v-user-1" {
		t.Errorf("61 s before the lease ends: user %s, want v-user-1", c.Username)
	}
	e.at(time.Hour - 60*time.Second)
	_, err = s.Current(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no credentials valid for one more minute") || !strings.Contains(err.Error(), "HTTP 503 Vault is sealed") {
		t.Errorf("60 s before the lease ends: %v; want no credentials valid for one more minute, HTTP 503", err)
	}
	e.bao.down = false
	e.at(time.Hour - 50*time.Second)
	if c := e.current(t, s); c.Username != "v-user-2" {
		t.Errorf("OpenBao back: user %s, want v-user-2", c.Username)
	}
}

func TestNewFails(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, e *env)
		want   string
		calls  int // requests OpenBao saw
	}{
		{"no address", func(t *testing.T, e *env) { e.cfg.Address = ""; t.Setenv("OPENBAO_ADDR", "") }, "no OpenBao address", 0},
		{"a database role of three parts", func(_ *testing.T, e *env) { e.cfg.DBRole = "chargeback.chargeback.rw" }, "is not <namespace>.<service account>.<database>.<mode>", 0},
		{"a path in the database role", func(_ *testing.T, e *env) { e.cfg.DBRole = "a.b.c/../d.rw" }, "is not <namespace>.<service account>.<database>.<mode>", 0},
		{"RenewAt 1", func(_ *testing.T, e *env) { e.cfg.RenewAt = 1 }, "RenewAt 1 is not between 0 and 1", 0},
		{"no token file", func(_ *testing.T, e *env) { e.cfg.TokenPath = e.token + ".missing" }, "the service-account token", 0},
		{"a token of another audience", func(t *testing.T, e *env) { e.write(t, jwtFor(t, "x", []string{"https://kubernetes.default.svc"})) },
			`is for audience [https://kubernetes.default.svc], not "openbao"`, 0},
		{"a token with no audience", func(t *testing.T, e *env) { e.write(t, jwtFor(t, "x", nil)) }, `is for audience [], not "openbao"`, 0},
		{"not a token", func(t *testing.T, e *env) { e.write(t, "not-a-token") }, "does not hold a JSON web token", 0},
		{"the login refused", func(_ *testing.T, e *env) { e.bao.login = http.StatusForbidden }, "POST auth/kubernetes/login: HTTP 403 permission denied", 1},
		{"the read refused", func(_ *testing.T, e *env) { e.bao.read = http.StatusForbidden }, "GET db/creds/" + testRole + ": HTTP 403 permission denied", 3},
		{"a read with no password", func(_ *testing.T, e *env) { e.bao.empty = true }, "returned no user, no password or no lease", 3},
		{"OpenBao unreachable", func(_ *testing.T, e *env) { e.srv.Close() }, "POST auth/kubernetes/login: ", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			jwt, _ := os.ReadFile(e.token)
			tc.change(t, e)
			s, err := New(context.Background(), e.cfg)
			if err == nil || s != nil {
				t.Fatalf("New passed")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %q", err, tc.want)
			}
			if strings.Contains(err.Error(), strings.TrimSpace(string(jwt))) || strings.Contains(err.Error(), "pw-") {
				t.Errorf("error %q holds the token or a password", err)
			}
			if _, _, n := e.bao.count(); n != tc.calls {
				t.Errorf("%d requests, want %d", n, tc.calls)
			}
		})
	}
	// A failed read revokes the token of its login.
	e := newEnv(t)
	e.bao.read = http.StatusForbidden
	if _, err := New(context.Background(), e.cfg); err == nil {
		t.Fatal("New passed")
	}
	if got := strings.Join(e.bao.revoked, ","); got != "tok-1" {
		t.Errorf("revoked %q after a failed read, want tok-1", got)
	}
}

// fakeConn is an open connection.
type fakeConn struct{ dsn string }

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }

const dsn = "postgres://chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback?sslmode=require"

const base = "dbname='chargeback' host='chargeback-pg-rw.chargeback.svc.cluster.local' port='5432' sslmode='require'"

func TestConnectorRefusesCredentialsInTheAddress(t *testing.T) {
	e := newEnv(t)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"postgres://chargeback:chargeback@pg:5432/chargeback":  "carries a user or a password",
		"postgres://chargeback@pg:5432/chargeback":             "carries a user or a password",
		"postgres://pg:5432/chargeback?user=chargeback":        "sets user",
		"postgres://pg:5432/chargeback?password=x":             "sets password",
		"postgres://pg:5432/chargeback?passfile=/tmp/x":        "sets passfile",
		"host=pg dbname=chargeback user=chargeback password=x": "is not a postgres:// URL with a host",
		"mysql://pg:3306/chargeback":                           "is not a postgres:// URL with a host",
	} {
		if _, err := s.Connector(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Connector(%q): %v; want %q", in, err, want)
		}
	}
}

// opener records what the connector opens; refuse names the users the
// database refuses, other the error it returns for any other open.
type opener struct {
	dsns   []string
	refuse map[string]bool
	other  error
}

func (o *opener) open(_ context.Context, dsn string) (driver.Conn, error) {
	o.dsns = append(o.dsns, dsn)
	if o.other != nil {
		return nil, o.other
	}
	for u := range o.refuse {
		if strings.Contains(dsn, " user='"+u+"' ") {
			return nil, &pq.Error{Code: "28P01", Message: "password authentication failed for user \"" + u + "\""}
		}
	}
	return fakeConn{dsn: dsn}, nil
}

func connectorFor(t *testing.T, e *env) (*Source, *connector, *opener) {
	t.Helper()
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	dc, err := s.Connector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	o := &opener{refuse: map[string]bool{}}
	c := dc.(*connector)
	c.open = o.open
	return s, c, o
}

func TestConnectorOpensAsTheCurrentUser(t *testing.T) {
	e := newEnv(t)
	_, c, o := connectorFor(t, e)
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := base + " user='v-user-1' password='pw-1'"; conn.(fakeConn).dsn != want {
		t.Errorf("opened %q, want %q", conn.(fakeConn).dsn, want)
	}
	e.at(450 * time.Second)
	if _, err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := base + " user='v-user-2' password='pw-2'"; o.dsns[1] != want {
		t.Errorf("opened %q after the renewal, want %q", o.dsns[1], want)
	}
	if _, ok := c.Driver().(*pq.Driver); !ok {
		t.Errorf("driver %T, want *pq.Driver", c.Driver())
	}
}

func TestConnectorFetchesAgainWhenTheLoginIsRefused(t *testing.T) {
	e := newEnv(t)
	_, c, o := connectorFor(t, e)
	o.refuse["v-user-1"] = true
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatalf("refused once: %v", err)
	}
	if want := base + " user='v-user-2' password='pw-2'"; conn.(fakeConn).dsn != want || len(o.dsns) != 2 {
		t.Errorf("opened %q, want two opens, the second %q", o.dsns, want)
	}
	if logins, _, _ := e.bao.count(); logins != 2 {
		t.Errorf("%d logins, want 2", logins)
	}

	// Refused again with the new user: the error, no third open.
	e2 := newEnv(t)
	_, c2, o2 := connectorFor(t, e2)
	o2.refuse["v-user-1"], o2.refuse["v-user-2"] = true, true
	if _, err := c2.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), `password authentication failed for user "v-user-2"`) {
		t.Errorf("refused twice: %v", err)
	}
	if len(o2.dsns) != 2 {
		t.Errorf("%d opens, want 2", len(o2.dsns))
	}

	// Another error is returned as it is, with no new fetch.
	e3 := newEnv(t)
	_, c3, o3 := connectorFor(t, e3)
	o3.other = &pq.Error{Code: "57P03", Message: "the database system is starting up"}
	if _, err := c3.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "starting up") {
		t.Errorf("other error: %v", err)
	}
	if logins, _, _ := e3.bao.count(); logins != 1 || len(o3.dsns) != 1 {
		t.Errorf("%d logins and %d opens on another error, want 1 and 1", logins, len(o3.dsns))
	}

	// OpenBao down: the refused login is the error, with the failed fetch.
	e4 := newEnv(t)
	_, c4, o4 := connectorFor(t, e4)
	o4.refuse["v-user-1"] = true
	e4.bao.down = true
	if _, err := c4.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "v-user-1") {
		t.Errorf("refused while OpenBao is down: %v", err)
	}
}

func TestCloseRevokesEveryLiveToken(t *testing.T) {
	e := newEnv(t)
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.at(450 * time.Second)
	e.current(t, s) // tok-2 reads v-user-2; tok-1 lives until 900 s
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.bao.revoked, ","); got != "tok-1,tok-2" {
		t.Errorf("revoked %q, want tok-1,tok-2", got)
	}
	if _, err := s.Current(context.Background()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("Current after Close: %v", err)
	}
	if err := s.Close(context.Background()); err != nil || len(e.bao.revoked) != 2 {
		t.Errorf("a second Close: %v, revoked %q", err, e.bao.revoked)
	}

	// A token that has ended is not revoked.
	e2 := newEnv(t)
	s2, err := New(context.Background(), e2.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e2.at(450 * time.Second)
	e2.current(t, s2)
	e2.at(900 * time.Second)
	if err := s2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e2.bao.revoked, ","); got != "tok-2" {
		t.Errorf("revoked %q after tok-1 ended, want tok-2", got)
	}
}

// TestQuote: a quoted value is one lib/pq reads: the address with a user and
// a password of quotes and backslashes gets as far as the dial.
func TestQuote(t *testing.T) {
	if got, want := quote(`a'b\c`), `'a\'b\\c'`; got != want {
		t.Errorf("quote %s, want %s", got, want)
	}
	base, err := pq.ParseURL("postgres://127.0.0.1:1/chargeback?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	c := &connector{base: base}
	_, err = openPQ(context.Background(), c.dsn(Credentials{Username: `v-a'b`, Password: `p\'w x`}))
	var oe *net.OpError
	if !errors.As(err, &oe) || oe.Op != "dial" {
		t.Errorf("open: %v, want the dial's refusal (the address was read)", err)
	}
}
