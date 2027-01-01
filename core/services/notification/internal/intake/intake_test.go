package intake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const code = "918273"

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// testCallers knows a caller by its token, which is its id here.
type testCallers struct{}

func (testCallers) Authenticate(_ context.Context, bearer string) (caller.Caller, error) {
	switch bearer {
	case "child-a", "child-b":
		return caller.Caller{ID: bearer, Kind: caller.Sovereign, DisplayName: "Example"}, nil
	case "product-a", "product-b":
		return caller.Caller{ID: "organization/acme/" + bearer, Kind: caller.Organization, Account: "uid-" + bearer, DisplayName: bearer}, nil
	case "suspended":
		return caller.Caller{ID: bearer}, caller.ErrSuspended
	case "forbidden":
		return caller.Caller{ID: bearer}, caller.ErrForbidden
	case "broken":
		return caller.Caller{}, errors.New("no answer for " + code)
	}
	return caller.Caller{}, caller.ErrUnauthenticated
}

type testQuota struct {
	mu     sync.Mutex
	asks   []quota.Ask
	answer quota.Decision
}

func (q *testQuota) Take(_ context.Context, a quota.Ask) (quota.Decision, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.asks = append(q.asks, a)
	return q.answer, nil
}

func (q *testQuota) Use(_ context.Context, callerID, _ string, credential bool) (quota.Use, error) {
	if credential {
		return quota.Use{Rate: quota.Rate{Burst: 3, Every: 10 * time.Second}, Remaining: 1}, nil
	}
	return quota.Use{Rate: quota.Rate{Burst: 60, Every: time.Second}, Remaining: 60 - len(callerID)}, nil
}

func (q *testQuota) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.asks)
}

type testVault struct{ down bool }

func turn(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = b ^ 0xff
	}
	return out
}

func (v testVault) Seal(_ string, plain []byte) (credential.Sealed, error) {
	if v.down {
		return credential.Sealed{}, fmt.Errorf("no key for %s", plain)
	}
	return credential.Sealed{KeyID: "k1", Data: turn(plain)}, nil
}

func (testVault) Open(_ string, s credential.Sealed) ([]byte, error) { return turn(s.Data), nil }

func (testVault) RequestMAC(callerID string, canonical []byte) (credential.MAC, error) {
	sum := sha256.Sum256(append([]byte(callerID+"|"), canonical...))
	return credential.MAC{KeyID: "k1", Sum: sum[:]}, nil
}

func (v testVault) SameRequest(callerID string, canonical []byte, m credential.MAC) (bool, error) {
	own, err := v.RequestMAC(callerID, canonical)
	return bytes.Equal(own.Sum, m.Sum), err
}

func (testVault) RecipientHash(to notice.Recipient) ([]byte, error) {
	sum := sha256.Sum256([]byte(to.Mail + to.Phone))
	return sum[:], nil
}

type mailOnly struct{ channel.Channel }

func (mailOnly) Name() string                     { return "mail" }
func (mailOnly) Carries(to notice.Recipient) bool { return to.Mail != "" }

type noSignals struct{}

func (noSignals) WorkDue() <-chan struct{}                 { return nil }
func (noSignals) Changed(string) (<-chan struct{}, func()) { return nil, func() {} }

type fixture struct {
	db    *sql.DB
	dsn   string
	clock *testClock
	quota *testQuota
	deps  Deps
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("intake_%d", time.Now().UnixNano())
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`CREATE SCHEMA ` + name); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + name + ` CASCADE`)
		_ = db.Close()
	})
	if err := migrations.Up(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	cat, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		db: db, dsn: u.String(),
		clock: &testClock{at: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)},
		quota: &testQuota{answer: quota.Decision{Allowed: true}},
	}
	f.deps = Deps{
		Callers: testCallers{}, Quota: f.quota, Catalogue: cat, Channels: []channel.Channel{mailOnly{}},
		Products: product.NewPostgres(db, f.clock),
		Vault:    testVault{}, Store: store.NewPostgres(db, f.clock), Signals: noSignals{}, Clock: f.clock,
	}
	return f
}

func (f *fixture) key(t *testing.T) string {
	t.Helper()
	id, err := store.NewID(f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) body(change func(map[string]any)) string {
	b := map[string]any{
		"notice": "sign-in-code", "to": map[string]any{"mail": "owner@example.org"}, "language": "en",
		"values":    map[string]any{"code": code, "validMinutes": 10},
		"expiresAt": f.clock.Now().Add(10 * time.Minute).Format(time.RFC3339),
	}
	if change != nil {
		change(b)
	}
	out, _ := json.Marshal(b)
	return string(out)
}

type reply struct {
	status  int
	header  http.Header
	body    string
	notice  notice.Status
	problem Problem
}

func call(t *testing.T, d Deps, method, path, token, body string, headers ...string) reply {
	t.Helper()
	mux := http.NewServeMux()
	Routes(mux, d)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	got := reply{status: w.Code, header: w.Header(), body: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &got.notice)
	_ = json.Unmarshal(w.Body.Bytes(), &got.problem)
	return got
}

func (f *fixture) post(t *testing.T, token, key, body string) reply {
	t.Helper()
	return call(t, f.deps, "POST", "/v1/notices", token, body, "Idempotency-Key", key)
}

func (f *fixture) notices(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM notices`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAcceptedAndRead(t *testing.T) {
	f := newFixture(t)
	got := f.post(t, "child-a", f.key(t), f.body(nil))
	if got.status != http.StatusAccepted || got.notice.State != notice.Queued || got.notice.ID == "" {
		t.Fatalf("POST = %d %+v", got.status, got.problem)
	}
	if ask := f.quota.asks[0]; ask.CallerID != "child-a" || ask.Channel != "mail" || !ask.Credential || len(ask.RecipientHash) == 0 {
		t.Errorf("quota was asked %+v", ask)
	}
	read := call(t, f.deps, "GET", "/v1/notices/"+got.notice.ID, "child-a", "")
	if read.status != http.StatusOK || read.notice != got.notice {
		t.Errorf("GET = %d %+v, want %+v", read.status, read.notice, got.notice)
	}
}

// The header names a share of the caller's limit, from a closed set: a name the
// service does not know must not give a caller one more bucket.
func TestTheAllowanceIsOfAClosedSet(t *testing.T) {
	f := newFixture(t)
	for i, c := range []struct{ header, want string }{
		{"", ""}, {"storefront", "storefront"}, {"made-up-1", ""}, {"Storefront", ""}, {"storefront,console", ""},
	} {
		headers := []string{"Idempotency-Key", f.key(t)}
		if c.header != "" {
			headers = append(headers, "Notice-Allowance", c.header)
		}
		if got := call(t, f.deps, "POST", "/v1/notices", "child-a", f.body(nil), headers...); got.status != http.StatusAccepted {
			t.Fatalf("header %q: POST = %d %+v", c.header, got.status, got.problem)
		}
		if ask := f.quota.asks[i]; ask.Allowance != c.want || ask.CallerID != "child-a" {
			t.Errorf("header %q: quota was asked %+v, want the allowance %q", c.header, ask, c.want)
		}
	}
}

func TestSameKeySameRequest(t *testing.T) {
	f := newFixture(t)
	key, body := f.key(t), f.body(nil)
	first := f.post(t, "child-a", key, body)
	// The same request in another spelling, and after its expiry: the child
	// repeats it until then.
	f.clock.add(11 * time.Minute)
	var fields map[string]any
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatal(err)
	}
	spaced, _ := json.MarshalIndent(fields, "", "   ")
	again := f.post(t, "child-a", strings.ToLower(key), string(spaced))
	if again.status != http.StatusAccepted || again.notice.ID != first.notice.ID || first.notice.ID == "" {
		t.Errorf("repeat = %d %q, first %q", again.status, again.notice.ID, first.notice.ID)
	}
	if n := f.quota.count(); n != 1 {
		t.Errorf("quota taken %d times, want once", n)
	}
	// The key belongs to its caller only.
	f.clock.add(-11 * time.Minute)
	if other := f.post(t, "child-b", key, body); other.status != http.StatusAccepted || other.notice.ID == first.notice.ID {
		t.Errorf("the key of another caller = %d, same notice %v", other.status, other.notice.ID == first.notice.ID)
	}
}

func TestSameKeyOtherRequest(t *testing.T) {
	f := newFixture(t)
	key := f.key(t)
	f.post(t, "child-a", key, f.body(nil))
	other := f.body(func(b map[string]any) { b["to"] = map[string]any{"mail": "other@example.org"} })
	got := f.post(t, "child-a", key, other)
	if got.status != http.StatusConflict || got.problem.Error != "idempotency-conflict" {
		t.Errorf("= %d %q", got.status, got.problem.Error)
	}
}

// bothMiss makes both calls miss in Find, so that the database decides.
type bothMiss struct {
	*store.Postgres
	gate *sync.WaitGroup
}

func (b bothMiss) Find(ctx context.Context, callerID, key string) (store.Accepted, error) {
	a, err := b.Postgres.Find(ctx, callerID, key)
	b.gate.Done()
	b.gate.Wait()
	return a, err
}

func TestSameKeyAtTheSameMoment(t *testing.T) {
	for name, tc := range map[string]struct {
		second string
		want   int
	}{
		"same request":  {second: "owner@example.org", want: http.StatusAccepted},
		"other request": {second: "other@example.org", want: http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var gate sync.WaitGroup
			gate.Add(2)
			d := f.deps
			d.Store = bothMiss{store.NewPostgres(f.db, f.clock), &gate}
			key := f.key(t)
			bodies := []string{f.body(nil), f.body(func(b map[string]any) { b["to"] = map[string]any{"mail": tc.second} })}
			replies := make([]reply, 2)
			var wg sync.WaitGroup
			for i := range bodies {
				wg.Add(1)
				go func() {
					defer wg.Done()
					replies[i] = call(t, d, "POST", "/v1/notices", "child-a", bodies[i], "Idempotency-Key", key)
				}()
			}
			wg.Wait()
			if low, high := min(replies[0].status, replies[1].status), max(replies[0].status, replies[1].status); low != http.StatusAccepted || high != tc.want {
				t.Errorf("answers %d and %d, want 202 and %d", low, high, tc.want)
			}
			if tc.want == http.StatusAccepted && replies[0].notice.ID != replies[1].notice.ID {
				t.Error("two notices for one key")
			}
			if n := f.notices(t); n != 1 {
				t.Errorf("%d notices, want 1", n)
			}
		})
	}
}

// The other replica is a second connection with its own store and listener.
func TestWaitSeesTheOtherReplica(t *testing.T) {
	f := newFixture(t)
	listener, err := store.Listen(func() (string, error) { return f.dsn, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	d := f.deps
	d.Signals = listener

	otherDB, err := sql.Open("postgres", f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherDB.Close() })
	other := store.NewPostgres(otherDB, f.clock)
	settled := make(chan time.Time, 1)
	go func() {
		defer close(settled)
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			work, err := other.Claim(context.Background(), store.Delivery, 1, time.Minute)
			if err != nil || len(work) == 0 {
				continue
			}
			time.Sleep(200 * time.Millisecond)
			if other.Settle(context.Background(), work[0].Lease, store.Outcome{State: notice.Sent, Channel: "mail"}) == nil {
				settled <- time.Now()
			}
			return
		}
	}()
	got := call(t, d, "POST", "/v1/notices", "child-a", f.body(nil), "Idempotency-Key", f.key(t), "Prefer", "wait=10")
	end := time.Now()
	at, ok := <-settled
	if !ok {
		t.Fatal("the other replica settled nothing")
	}
	if got.status != http.StatusAccepted || got.notice.State != notice.Sent {
		t.Fatalf("= %d %+v", got.status, got.notice)
	}
	// Well below the second after which it would read again without a signal.
	if late := end.Sub(at); late > 600*time.Millisecond {
		t.Errorf("the answer came %v after the change: the signal was not used", late)
	}
	if got.header.Get("Preference-Applied") != "wait=10" {
		t.Errorf("Preference-Applied = %q", got.header.Get("Preference-Applied"))
	}
}

func TestWaitEndsWithTheNoticeStillQueued(t *testing.T) {
	f := newFixture(t)
	started := time.Now()
	got := call(t, f.deps, "POST", "/v1/notices", "child-a", f.body(nil), "Idempotency-Key", f.key(t), "Prefer", "wait=1")
	if took := time.Since(started); took < time.Second || took > 3*time.Second {
		t.Errorf("took %v, want about one second", took)
	}
	if got.status != http.StatusAccepted || got.notice.State != notice.Queued {
		t.Errorf("= %d %+v", got.status, got.notice)
	}
}

func TestForeignNoticeIsNotFound(t *testing.T) {
	f := newFixture(t)
	id := f.post(t, "child-a", f.key(t), f.body(nil)).notice.ID
	foreign := call(t, f.deps, "GET", "/v1/notices/"+id, "child-b", "")
	none := call(t, f.deps, "GET", "/v1/notices/00000000000000000000000000", "child-b", "")
	noID := call(t, f.deps, "GET", "/v1/notices/x", "child-b", "")
	for _, got := range []reply{foreign, none, noID} {
		if got.status != http.StatusNotFound || got.body != none.body || got.problem.Error != "not-found" {
			t.Errorf("= %d %q, want the same 404 for all", got.status, got.problem.Error)
		}
	}
}

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	good := f.body(nil)
	to := func(to map[string]any) string { return f.body(func(b map[string]any) { b["to"] = to }) }
	expires := func(at any) string { return f.body(func(b map[string]any) { b["expiresAt"] = at }) }
	in := func(d time.Duration) string { return f.clock.Now().Add(d).Format(time.RFC3339) }
	for name, tc := range map[string]struct {
		token, key, body string
		status           int
		code             string
	}{
		"no token":         {"", f.key(t), good, 401, "unauthenticated"},
		"unknown token":    {"x", f.key(t), good, 401, "unauthenticated"},
		"suspended":        {"suspended", f.key(t), good, 403, "caller-suspended"},
		"forbidden":        {"forbidden", f.key(t), good, 403, "forbidden"},
		"callers broken":   {"broken", f.key(t), good, 503, "unavailable"},
		"no key":           {"child-a", "", good, 422, "invalid-values"},
		"key is no ULID":   {"child-a", "8" + f.key(t)[1:], good, 422, "invalid-values"},
		"no JSON":          {"child-a", f.key(t), "{" + code, 422, "invalid-values"},
		"two bodies":       {"child-a", f.key(t), good + good, 422, "invalid-values"},
		"unknown field":    {"child-a", f.key(t), f.body(func(b map[string]any) { b["subject"] = code }), 422, "invalid-values"},
		"too long":         {"child-a", f.key(t), f.body(func(b map[string]any) { b["language"] = strings.Repeat("e", maxBody) }), 422, "invalid-values"},
		"unknown notice":   {"child-a", f.key(t), f.body(func(b map[string]any) { b["notice"] = code }), 422, "unknown-notice"},
		"wrong values":     {"child-a", f.key(t), f.body(func(b map[string]any) { b["values"] = map[string]any{"code": code + "1", "validMinutes": 10} }), 422, "invalid-values"},
		"bad language":     {"child-a", f.key(t), f.body(func(b map[string]any) { b["language"] = "e\r\nn" }), 422, "invalid-values"},
		"no recipient":     {"child-a", f.key(t), to(map[string]any{}), 422, "invalid-recipient"},
		"display name":     {"child-a", f.key(t), to(map[string]any{"mail": "A <owner@example.org>"}), 422, "invalid-recipient"},
		"line break":       {"child-a", f.key(t), to(map[string]any{"mail": "owner@example.org\r\nBcc: x@example.org"}), 422, "invalid-recipient"},
		"bad phone":        {"child-a", f.key(t), to(map[string]any{"phone": "0123"}), 422, "invalid-recipient"},
		"no channel":       {"child-a", f.key(t), to(map[string]any{"phone": "+15550100000"}), 422, "no-channel"},
		"no expiry":        {"child-a", f.key(t), expires(nil), 422, "invalid-values"},
		"past":             {"child-a", f.key(t), expires(in(0)), 422, "invalid-values"},
		"a code for long":  {"child-a", f.key(t), expires(in(16 * time.Minute)), 422, "invalid-values"},
		"expiry is a text": {"child-a", f.key(t), expires(code), 422, "invalid-values"},
	} {
		t.Run(name, func(t *testing.T) {
			got := f.post(t, tc.token, tc.key, tc.body)
			if got.status != tc.status || got.problem.Error != tc.code || got.problem.Message == "" {
				t.Errorf("= %d %+v, want %d %s", got.status, got.problem, tc.status, tc.code)
			}
			if strings.Contains(got.body, code) || strings.Contains(got.body, "example.org") {
				t.Error("the answer repeats a value or the recipient")
			}
			if tc.status == 503 && got.header.Get("Retry-After") == "" {
				t.Error("503 without Retry-After")
			}
		})
	}
	if n := f.notices(t); n != 0 {
		t.Errorf("%d notices written", n)
	}
	if n := f.quota.count(); n != 0 {
		t.Errorf("a refused request took quota %d times", n)
	}
}

func TestQuotaExceeded(t *testing.T) {
	f := newFixture(t)
	f.quota.answer = quota.Decision{RetryAfter: 1500 * time.Millisecond}
	got := f.post(t, "child-a", f.key(t), f.body(nil))
	if got.status != http.StatusTooManyRequests || got.problem.Error != "quota-exceeded" || got.header.Get("Retry-After") != "2" {
		t.Errorf("= %d %q, Retry-After %q", got.status, got.problem.Error, got.header.Get("Retry-After"))
	}
	if n := f.notices(t); n != 0 {
		t.Errorf("%d notices written", n)
	}
}

func TestNoCodeInLogErrorEvent(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })

	f := newFixture(t)
	key := f.key(t)
	replies := []reply{
		f.post(t, "child-a", key, f.body(nil)),
		f.post(t, "child-a", key, f.body(func(b map[string]any) { b["values"] = map[string]any{"code": code, "validMinutes": 9} })),
		f.post(t, "broken", f.key(t), f.body(nil)),
		f.post(t, "child-a", f.key(t), f.body(func(b map[string]any) { b["values"] = map[string]any{"code": code, "more": code} })),
	}
	f.deps.Vault = testVault{down: true}
	replies = append(replies, f.post(t, "child-a", f.key(t), f.body(nil)))
	f.deps.Vault = testVault{}
	_ = f.db.Close()
	replies = append(replies, f.post(t, "child-a", f.key(t), f.body(nil)))

	want := []int{202, 409, 503, 422, 503, 503}
	for i, got := range replies {
		if got.status != want[i] {
			t.Errorf("answer %d = %d, want %d", i, got.status, want[i])
		}
		if strings.Contains(got.body, code) {
			t.Errorf("answer %d holds the code", i)
		}
	}
	if !strings.Contains(log.String(), "notice accepted") || !strings.Contains(log.String(), "could not be served") {
		t.Error("the log was not captured")
	}
	if strings.Contains(log.String(), code) || strings.Contains(log.String(), "example.org") {
		t.Error("the log holds the code or the recipient")
	}

	again, err := sql.Open("postgres", f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		u, _ := url.Parse(f.dsn)
		_, _ = again.Exec(`DROP SCHEMA ` + u.Query().Get("search_path") + ` CASCADE`)
		_ = again.Close()
	})
	var rows, leaks int
	if err := again.QueryRow(`SELECT (SELECT count(*) FROM outbox WHERE kind = 'event'),
		(SELECT count(*) FROM outbox o WHERE o::text LIKE $1) + (SELECT count(*) FROM notices n WHERE n::text LIKE $1)`,
		"%"+code+"%").Scan(&rows, &leaks); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || leaks != 0 {
		t.Errorf("%d event rows, %d rows with the code in the clear", rows, leaks)
	}
}

func TestPreferredWait(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"":                             0,
		"wait=8":                       8 * time.Second,
		"respond-async, wait=3; foo=1": 3 * time.Second,
		`Wait="4"`:                     4 * time.Second,
		"wait=600":                     MaxWait,
		"wait=-1":                      0,
		"wait=x":                       0,
		"wait=99999999999999999999":    0,
		"return=minimal, handling=lax": 0,
	} {
		if got := preferredWait([]string{header}); got != want {
			t.Errorf("%q = %v, want %v", header, got, want)
		}
	}
}

func TestULID(t *testing.T) {
	for in, want := range map[string]string{
		"01hzy3j8g0k9m2n4p6q8r0s2t4": "01HZY3J8G0K9M2N4P6Q8R0S2T4",
		"7ZZZZZZZZZZZZZZZZZZZZZZZZZ": "7ZZZZZZZZZZZZZZZZZZZZZZZZZ",
		"8ZZZZZZZZZZZZZZZZZZZZZZZZZ": "",
		"01HZY3J8G0K9M2N4P6Q8R0S2TU": "",
		"01HZY3J8G0K9U2N4P6Q8R0S2T4": "",
		"01HZY3J8G0K9M2N4P6Q8R0S2T":  "",
		"":                           "",
	} {
		got, ok := ulid(in)
		if ok != (want != "") || (ok && got != want) {
			t.Errorf("%q = %q, %v", in, got, ok)
		}
	}
}
