package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/store"
)

// The settings of a good start. Every value differs from the flag's default, so a flag whose name
// or wiring is wrong shows in what the relay does.
const (
	testRole     = "relay-test-role"
	testKeyName  = "events-key"
	testKid      = "kid-7"
	testIssuer   = "https://bank.example/issuer"
	testFinID    = "fin-1"
	testAPIBase  = "https://api.bank.example/ob"
	testDBURL    = "postgres://relay@db.example/fingate"
	testSAJWT    = "sa-jwt"
	testSession  = "bao-session"
	testCallback = "https://tpp.example/cb"
)

// now is the relay's clock in every test; no test waits on real time.
var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// lines is the program's error output, split into lines that a test can wait for.
type lines struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	all  strings.Builder
	next chan string
}

func newLines() *lines { return &lines{next: make(chan string, 256)} }

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all.Write(p)
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			l.buf.WriteString(line)
			return len(p), nil
		}
		select {
		case l.next <- strings.TrimSuffix(line, "\n"):
		default:
		}
	}
}

func (l *lines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.String()
}

// waitFor returns the first line that starts with prefix, and fails after ten seconds.
func (l *lines) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line := <-l.next:
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-deadline:
			t.Fatalf("no line %q within ten seconds; output:\n%s", prefix, l.text())
			return ""
		}
	}
}

// until fails the test when cond is not true within ten seconds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within ten seconds", what)
		}
	}
}

func get(t *testing.T, address string) int {
	t.Helper()
	resp, err := http.DefaultClient.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// fakeBao is OpenBao: the Kubernetes sign-in and the transit signature of version 3 of the key.
type fakeBao struct {
	srv    *httptest.Server
	mu     sync.Mutex
	logins []map[string]string
	signs  []map[string]any
}

// signature is the fake's signature of a signing input sent in base64.
func signature(input string) []byte { return []byte("signed:" + input) }

func newBao(t *testing.T) *fakeBao {
	b := &fakeBao{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/kubernetes/login", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.logins = append(b.logins, in)
		b.mu.Unlock()
		if in["role"] != testRole || in["jwt"] != testSAJWT {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"auth":{"client_token":"`+testSession+`","lease_duration":600}}`)
	})
	mux.HandleFunc("POST /v1/transit/sign/"+testKeyName+"/sha2-256", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != testSession {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.signs = append(b.signs, in)
		b.mu.Unlock()
		input, _ := in["input"].(string)
		if in["key_version"] != float64(3) || in["signature_algorithm"] != "pss" || input == "" {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		out, _ := json.Marshal(map[string]any{"data": map[string]string{
			"signature": "vault:v3:" + base64.RawURLEncoding.EncodeToString(signature(input)),
		}})
		_, _ = w.Write(out)
	})
	b.srv = httptest.NewTLSServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

// fakeDB is the outbox of the database: Claim hands out the queue once.
type fakeDB struct {
	mu        sync.Mutex
	queue     []store.Delivery
	claims    []claim
	delivered []int64
	failed    []int64
	closed    bool
}

type claim struct {
	lease time.Duration
	max   int
}

var errUnused = errors.New("not used by the relay")

func (f *fakeDB) Subscribe(context.Context, store.Subscription) (store.Subscription, error) {
	return store.Subscription{}, errUnused
}
func (f *fakeDB) Subscriptions(context.Context, string) ([]store.Subscription, error) {
	return nil, errUnused
}
func (f *fakeDB) ChangeSubscription(context.Context, store.Subscription) (store.Subscription, error) {
	return store.Subscription{}, errUnused
}
func (f *fakeDB) Unsubscribe(context.Context, string, string) error { return errUnused }
func (f *fakeDB) Poll(context.Context, string, []string, map[string]string, int) ([]store.Event, bool, error) {
	return nil, false, errUnused
}

func (f *fakeDB) Claim(_ context.Context, lease time.Duration, max int) ([]store.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, claim{lease, max})
	ds := f.queue
	f.queue = nil
	return ds, nil
}

func (f *fakeDB) Delivered(_ context.Context, d store.Delivery, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, d.ID)
	return nil
}

func (f *fakeDB) Failed(_ context.Context, d store.Delivery, _ int, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = append(f.failed, d.ID)
	return nil
}

func (f *fakeDB) Ping(context.Context) error { return nil }

// Close dereferences its receiver, as a real store does: a nil store closed panics.
func (f *fakeDB) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakeDB) state() (claims []claim, delivered, failed []int64, closed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]claim(nil), f.claims...), append([]int64(nil), f.delivered...), append([]int64(nil), f.failed...), f.closed
}

func delivery(id int64, rid string) store.Delivery {
	return store.Delivery{ID: id, CallbackURL: testCallback, Lease: "lease-" + rid, Event: store.Event{
		JTI: "jti-" + rid, Type: store.EventResourceUpdate, ClientID: "client-a", RID: rid,
		RTY: store.RTYAccountAccessConsent, CreatedAt: now.Add(-time.Minute),
	}}
}

// pushed is one request the relay sent to a partner.
type pushed struct {
	url    string
	header http.Header
	body   string
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// partner is the injected client: it records every push and answers 204, after release when one
// is given.
func partner(pushes chan<- pushed, release <-chan struct{}) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		pushes <- pushed{url: req.URL.String(), header: req.Header.Clone(), body: string(body)}
		if release != nil {
			select {
			case <-release:
			case <-req.Context().Done():
			}
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	})}
}

// files writes the token, the database address and the authority of bao, and returns the flags of
// a good start.
func files(t *testing.T, bao *fakeBao) map[string]string {
	t.Helper()
	dir := t.TempDir()
	return map[string]string{
		"database-url-file":   write(t, dir, "database-url", []byte(testDBURL+"\n")),
		"openbao-url":         bao.srv.URL + "/",
		"openbao-ca-file":     write(t, dir, "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bao.srv.Certificate().Raw})),
		"openbao-role":        testRole,
		"openbao-token-file":  write(t, dir, "token", []byte(testSAJWT+"\n")),
		"signing-key":         testKeyName,
		"signing-key-version": "3",
		"signing-kid":         testKid,
		"signing-issuer":      testIssuer,
		"financial-id":        testFinID,
		"api-base":            testAPIBase,
		"interval":            "7s",
		"batch":               "3",
		"lease":               "5m",
		"health-listen":       "127.0.0.1:0",
	}
}

func flags(set map[string]string) []string {
	var args []string
	for name, value := range set {
		args = append(args, "--"+name, value)
	}
	return args
}

// relayRun is a run of the program in the background.
type relayRun struct {
	out      *lines
	health   string
	cancel   context.CancelFunc
	finished chan struct{}
	code     int
}

func start(t *testing.T, args []string, d deps) *relayRun {
	t.Helper()
	r := &relayRun{out: newLines(), finished: make(chan struct{})}
	addr := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	d.listening = func(h net.Addr) { addr <- h.String() }
	go func() {
		r.code = run(ctx, args, r.out, d)
		close(r.finished)
	}()
	select {
	case a := <-addr:
		r.health = "http://" + a
	case <-r.finished:
		cancel()
		t.Fatalf("run returned %d before it listened:\n%s", r.code, r.out.text())
	}
	t.Cleanup(func() { r.stop(t) })
	return r
}

// stop sends the signal and returns the exit code.
func (r *relayRun) stop(t *testing.T) int {
	t.Helper()
	r.cancel()
	select {
	case <-r.finished:
	case <-time.After(10 * time.Second):
		t.Fatalf("run did not stop within ten seconds:\n%s", r.out.text())
	}
	return r.code
}

// next returns the next value of ch, and fails when the program ended first or after ten seconds.
func next[T any](t *testing.T, r *relayRun, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-r.finished:
		t.Fatalf("run returned %d before %s:\n%s", r.code, what, r.out.text())
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s within ten seconds:\n%s", what, r.out.text())
	}
	var zero T
	return zero
}

func decodeJSON(t *testing.T, part string) map[string]any {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatalf("not base64url: %q", part)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	return out
}

// TestRunWiresEverySetting starts the program as a Deployment would and follows one delivery from
// the claim to the partner: each flag reaches the part of the relay it names.
func TestRunWiresEverySetting(t *testing.T) {
	bao := newBao(t)
	db := &fakeDB{queue: []store.Delivery{delivery(1, "consent-1")}}
	pushes := make(chan pushed, 8)
	waits := make(chan time.Duration, 8)
	var opened atomic.Value
	r := start(t, flags(files(t, bao)), deps{
		openStore: func(_ context.Context, url string) (database, error) { opened.Store(url); return db, nil },
		client:    partner(pushes, nil),
		now:       func() time.Time { return now },
		wait: func(ctx context.Context, d time.Duration) error {
			waits <- d
			<-ctx.Done()
			return ctx.Err()
		},
	})

	p := next(t, r, "push", pushes)
	if d := next(t, r, "wait after the batch", waits); d != 7*time.Second {
		t.Errorf("the relay waits %s after a batch that was not full, want the --interval 7s", d)
	}
	if got, _ := opened.Load().(string); got != testDBURL {
		t.Errorf("the database opened is %q, want the address of --database-url-file %q", got, testDBURL)
	}
	if p.url != testCallback+"/event-notifications" {
		t.Errorf("pushed to %s, want %s/event-notifications", p.url, testCallback)
	}
	if ct, fid := p.header.Get("Content-Type"), p.header.Get("x-fapi-financial-id"); ct != "application/jwt" || fid != testFinID {
		t.Errorf("the push has Content-Type %q and x-fapi-financial-id %q, want application/jwt and %q", ct, fid, testFinID)
	}
	parts := strings.Split(p.body, ".")
	if len(parts) != 3 {
		t.Fatalf("the push is not a compact token: %q", p.body)
	}
	head, claims := decodeJSON(t, parts[0]), decodeJSON(t, parts[1])
	if head["kid"] != testKid || head["alg"] != "PS256" {
		t.Errorf("the token's header is %v, want kid %s (--signing-kid) and alg PS256", head, testKid)
	}
	wantSub := testAPIBase + "/aisp/account-access-consents/consent-1"
	if claims["iss"] != testIssuer || claims["sub"] != wantSub || claims["aud"] != "client-a" ||
		claims["jti"] != "jti-consent-1" || claims["iat"] != float64(now.Unix()) {
		t.Errorf("the token's claims are %v, want iss %s (--signing-issuer), sub %s (--api-base), aud client-a, jti jti-consent-1, iat %d (the clock)",
			claims, testIssuer, wantSub, now.Unix())
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	input := base64.StdEncoding.EncodeToString([]byte(parts[0] + "." + parts[1]))
	if err != nil || string(sig) != string(signature(input)) {
		t.Errorf("the token's signature is not OpenBao's of its signing input by --signing-key version 3")
	}
	bao.mu.Lock()
	logins, signs := bao.logins, len(bao.signs)
	bao.mu.Unlock()
	if len(logins) != 1 || logins[0]["role"] != testRole || logins[0]["jwt"] != testSAJWT || signs != 1 {
		t.Errorf("OpenBao saw the sign-ins %v and %d signatures, want one sign-in as %s with the token of --openbao-token-file and one signature", logins, signs, testRole)
	}
	cl, delivered, failed, _ := db.state()
	if len(cl) != 1 || cl[0] != (claim{lease: 5 * time.Minute, max: 3}) {
		t.Errorf("the relay claimed %v, want one claim of at most 3 (--batch) for 5m (--lease)", cl)
	}
	if len(delivered) != 1 || delivered[0] != 1 || len(failed) != 0 {
		t.Errorf("delivered %v and failed %v, want delivery 1 delivered", delivered, failed)
	}
	if c := get(t, r.health+"/healthz"); c != http.StatusOK {
		t.Errorf("/healthz answered %d", c)
	}
	until(t, "ready relay", func() bool { return get(t, r.health+"/readyz") == http.StatusOK })

	if code := r.stop(t); code != 0 {
		t.Errorf("a signal ended the run with %d, want 0:\n%s", code, r.out.text())
	}
	if !strings.Contains(r.out.text(), "fingate-relay: stopped\n") {
		t.Errorf("no stop line in:\n%s", r.out.text())
	}
	if _, _, _, closed := db.state(); !closed {
		t.Error("the database was not closed at the stop")
	}
}

// TestRunFinishesTheDeliveryInHandOnASignal sends the signal while the first of two claimed
// deliveries is being pushed: that push is finished and its outcome written, and the second is
// never started.
func TestRunFinishesTheDeliveryInHandOnASignal(t *testing.T) {
	bao := newBao(t)
	db := &fakeDB{queue: []store.Delivery{delivery(1, "consent-1"), delivery(2, "consent-2")}}
	set := files(t, bao)
	set["batch"], set["lease"] = "10", "15m"
	pushes := make(chan pushed, 8)
	release := make(chan struct{})
	r := start(t, flags(set), deps{
		openStore: func(context.Context, string) (database, error) { return db, nil },
		client:    partner(pushes, release),
		now:       func() time.Time { return now },
		wait: func(ctx context.Context, _ time.Duration) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})

	if p := next(t, r, "push", pushes); !strings.HasPrefix(p.url, testCallback) {
		t.Fatalf("pushed to %s", p.url)
	}
	r.cancel()
	r.out.waitFor(t, "fingate-relay: stopping after the delivery in hand")
	close(release)
	if code := r.stop(t); code != 0 {
		t.Errorf("a signal ended the run with %d, want 0:\n%s", code, r.out.text())
	}
	_, delivered, failed, closed := db.state()
	if len(delivered) != 1 || delivered[0] != 1 || len(failed) != 0 {
		t.Errorf("delivered %v and failed %v, want the delivery in hand, 1, delivered", delivered, failed)
	}
	if n := len(pushes); n != 0 {
		t.Errorf("%d more pushes after the signal, want none", n)
	}
	if !closed {
		t.Error("the database was not closed at the stop")
	}
}

// TestRunRefusesABadStart: every missing or wrong setting and every missing dependency stops the
// program with exit 2 and a message naming it, before it touches the database unless the
// database is the cause.
func TestRunRefusesABadStart(t *testing.T) {
	bao := newBao(t)
	good := files(t, bao)
	dir := t.TempDir()
	notPEM := write(t, dir, "not-pem.crt", []byte("not a certificate"))
	failStore := func(context.Context, string) (database, error) {
		t.Error("the program opened the database")
		return &fakeDB{}, nil
	}
	cases := []struct {
		name   string
		change map[string]string
		extra  []string
		want   string
	}{
		{"unknown flag", nil, []string{"--signing-algorithm", "x"}, "flag provided but not defined: -signing-algorithm"},
		{"argument", nil, []string{"extra"}, `fingate-relay: unexpected argument "extra"`},
		{"empty role", map[string]string{"openbao-role": ""}, nil, "fingate-relay: --openbao-role is empty"},
		{"version 0", map[string]string{"signing-key-version": "0"}, nil, "fingate-relay: required: --signing-key-version\n"},
		{"negative version", map[string]string{"signing-key-version": "-1"}, nil, "fingate-relay: --signing-key-version -1 is not a positive version"},
		{"version not a number", map[string]string{"signing-key-version": "three"}, nil, `invalid value "three" for flag -signing-key-version`},
		{"no interval", map[string]string{"interval": "0s"}, nil, "fingate-relay: --interval 0s is not a positive time"},
		{"no batch", map[string]string{"batch": "0"}, nil, "fingate-relay: --batch 0 is not a positive number"},
		{"no lease", map[string]string{"lease": "-1m"}, nil, "fingate-relay: --lease -1m0s is not a positive time"},
		{"lease shorter than a batch", map[string]string{"batch": "13", "lease": "15m"}, nil,
			"fingate-relay: --lease 15m0s is not longer than a batch of 13 deliveries of at most 1m10s each"},
		{"lease as long as a batch", map[string]string{"batch": "12", "lease": "14m"}, nil,
			"fingate-relay: --lease 14m0s is not longer than a batch of 12 deliveries"},
		{"plain http outside the cluster", map[string]string{"openbao-url": "http://bao.example:8200"}, nil, "is plain http to bao.example"},
		{"openbao path", map[string]string{"openbao-url": "https://bao.example/v1"}, nil, "has a path; give the address of OpenBao alone"},
		{"api base not https", map[string]string{"api-base": "http://api.bank.example/ob"}, nil,
			`fingate-relay: --api-base "http://api.bank.example/ob" is not an https address`},
		{"no token file", map[string]string{"openbao-token-file": filepath.Join(dir, "absent")}, nil, "no such file or directory"},
		{"not an authority", map[string]string{"openbao-ca-file": notPEM}, nil, "holds no PEM certificate"},
		{"two databases", map[string]string{"database-dir": dir}, nil, "exactly one of --database-url-file and --database-dir is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			set := map[string]string{}
			for k, v := range good {
				set[k] = v
			}
			for k, v := range c.change {
				set[k] = v
			}
			args := append(flags(set), c.extra...)
			out := newLines()
			if code := run(context.Background(), args, out, deps{openStore: failStore}); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if !strings.Contains(out.text(), c.want) {
				t.Errorf("the output lacks %q:\n%s", c.want, out.text())
			}
		})
	}

	t.Run("no flags", func(t *testing.T) {
		out := newLines()
		if code := run(context.Background(), nil, out, deps{openStore: failStore}); code != 2 {
			t.Errorf("exit %d, want 2", code)
		}
		want := "fingate-relay: required: --database-url-file or --database-dir, --openbao-url, --openbao-token-file, " +
			"--signing-key, --signing-key-version, --signing-kid, --signing-issuer, --financial-id, --api-base\n"
		if out.text() != want {
			t.Errorf("the output is %q, want %q", out.text(), want)
		}
	})

	for _, c := range []struct {
		name string
		open func(context.Context, string) (database, error)
		want string
	}{
		{"database refuses", func(context.Context, string) (database, error) {
			return nil, errors.New("password authentication failed")
		}, "fingate-relay: the database: password authentication failed\n"},
		{"nil database", func(context.Context, string) (database, error) { return nil, nil },
			"fingate-relay: the database: the store opened is nil\n"},
		{"typed nil database", func(context.Context, string) (database, error) { return (*fakeDB)(nil), nil },
			"fingate-relay: the database: the store opened is nil\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := map[string]string{}
			for k, v := range good {
				set[k] = v
			}
			out := newLines()
			if code := run(context.Background(), flags(set), out, deps{openStore: c.open}); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if out.text() != c.want {
				t.Errorf("the output is %q, want %q", out.text(), c.want)
			}
		})
	}
}
