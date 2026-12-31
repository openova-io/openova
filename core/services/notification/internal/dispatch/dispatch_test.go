package dispatch

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/textproto"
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

// testVault turns each byte round, so that sealed is not plain.
type testVault struct{ credential.Vault }

func turn(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = b ^ 0xff
	}
	return out
}

func (testVault) Open(_ string, s credential.Sealed) ([]byte, error) { return turn(s.Data), nil }

type testChannel struct {
	name string
	send func(ctx context.Context, m channel.Message) (channel.Result, error)

	mu   sync.Mutex
	seen []channel.Message
}

func (c *testChannel) Name() string                     { return c.name }
func (c *testChannel) Carries(to notice.Recipient) bool { return to.Mail != "" }
func (c *testChannel) Render(context.Context, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{Subject: "x"}, nil
}

func (c *testChannel) Send(ctx context.Context, m channel.Message, _ channel.Rendered) (channel.Result, error) {
	c.mu.Lock()
	c.seen = append(c.seen, m)
	c.mu.Unlock()
	return c.send(ctx, m)
}

func (c *testChannel) sent() []channel.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]channel.Message(nil), c.seen...)
}

func always(r channel.Result, err error) func(context.Context, channel.Message) (channel.Result, error) {
	return func(context.Context, channel.Message) (channel.Result, error) { return r, err }
}

type testStream struct {
	mu     sync.Mutex
	down   bool
	bodies []string
}

func (s *testStream) PublishRaw(_ context.Context, subject, msgID string, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return errors.New("no broker")
	}
	s.bodies = append(s.bodies, subject+" "+msgID+" "+string(body))
	return nil
}

func (s *testStream) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

func (s *testStream) setDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

type noSignals struct{}

func (noSignals) WorkDue() <-chan struct{}                 { return nil }
func (noSignals) Changed(string) (<-chan struct{}, func()) { return nil, func() {} }

type fixture struct {
	db     *sql.DB
	store  *store.Postgres
	clock  *testClock
	stream *testStream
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
	name := fmt.Sprintf("dispatch_%d", time.Now().UnixNano())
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
	c := &testClock{at: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
	return &fixture{db: db, store: store.NewPostgres(db, c), clock: c, stream: &testStream{}}
}

func (f *fixture) id(t *testing.T) string {
	t.Helper()
	id, err := store.NewID(f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) accept(t *testing.T, name string) string {
	t.Helper()
	expires := f.clock.Now().Add(10 * time.Minute)
	n := store.New{
		ID:     f.id(t),
		Caller: caller.Caller{ID: "child-a", Kind: caller.Sovereign, DisplayName: "Example"},
		Request: notice.Request{
			Notice: name, To: notice.Recipient{Mail: "owner@example.org"}, Language: "en", ExpiresAt: &expires,
		},
		Credential:     true,
		Sealed:         &credential.Sealed{KeyID: "k1", Data: turn([]byte(`{"code":"` + code + `","validMinutes":10}`))},
		RecipientHash:  []byte{9},
		IdempotencyKey: f.id(t),
		RequestMAC:     credential.MAC{KeyID: "k1", Sum: []byte{7}},
	}
	if _, err := f.store.Accept(context.Background(), n); err != nil {
		t.Fatalf("accept: %v", err)
	}
	return n.ID
}

func (f *fixture) dispatcher(t *testing.T, set Settings, channels ...channel.Channel) *Dispatcher {
	t.Helper()
	cat, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{
		Store: f.store, Signals: noSignals{}, Channels: channels, Catalogue: cat,
		Vault: testVault{}, Events: f.stream, Clock: f.clock,
	}, set)
}

// run starts the dispatcher; stop ends it and waits.
func run(t *testing.T, d *Dispatcher) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("run: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func fast() Settings {
	return Settings{Workers: 4, Lease: 5 * time.Second, Attempt: time.Second, Sweep: 10 * time.Millisecond}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func (f *fixture) status(t *testing.T, id string) notice.Status {
	t.Helper()
	s, err := f.store.Get(context.Background(), "child-a", id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return s
}

func (f *fixture) becomes(t *testing.T, id string, state notice.State) notice.Status {
	t.Helper()
	eventually(t, "state "+string(state), func() bool { return f.status(t, id).State == state })
	return f.status(t, id)
}

func (f *fixture) deliveryWait(t *testing.T, id string) (attempts int, wait time.Duration, leased bool) {
	t.Helper()
	var next time.Time
	if err := f.db.QueryRow(`SELECT attempts, next_attempt_at, lease_token IS NOT NULL FROM outbox
		WHERE notice_id = $1 AND kind = 'delivery'`, id).Scan(&attempts, &next, &leased); err != nil {
		t.Fatal(err)
	}
	return attempts, next.Sub(f.clock.Now()), leased
}

// captureLog gives the log of the test; it holds a lock, as slog's handler does.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &buf
}

func TestDeliveredAndPublishedInOrder(t *testing.T) {
	f := newFixture(t)
	mail := &testChannel{name: "mail", send: always(channel.Result{State: notice.Sent, ProviderRef: "r1"}, nil)}
	id := f.accept(t, "sign-in-code")
	stop := run(t, f.dispatcher(t, fast(), mail))
	if s := f.becomes(t, id, notice.Sent); s.Channel != "mail" {
		t.Errorf("channel = %q", s.Channel)
	}
	eventually(t, "two events", func() bool { return len(f.stream.all()) == 2 })
	stop()
	got := mail.sent()
	if len(got) != 1 {
		t.Fatalf("sent %d times, want once", len(got))
	}
	if string(got[0].Request.Values["code"]) != `"`+code+`"` || got[0].CallerName != "Example" || got[0].NoticeID != id {
		t.Error("the channel did not get the notice as it was accepted")
	}
	events := f.stream.all()
	if !strings.Contains(events[0], "accepted") || !strings.Contains(events[1], "delivery_changed") {
		t.Error("events are not in the order accepted, delivery_changed")
	}
}

func TestBrokerDownDoesNotStopDeliveries(t *testing.T) {
	f := newFixture(t)
	f.stream.setDown(true)
	mail := &testChannel{name: "mail", send: always(channel.Result{State: notice.Sent}, nil)}
	id := f.accept(t, "sign-in-code")
	run(t, f.dispatcher(t, fast(), mail))
	f.becomes(t, id, notice.Sent)
	f.stream.setDown(false)
	eventually(t, "both events after the broker is back", func() bool {
		f.clock.add(time.Second)
		return len(f.stream.all()) == 2
	})
}

func TestRefusalGoesToTheNextChannel(t *testing.T) {
	f := newFixture(t)
	mail := &testChannel{name: "mail", send: always(channel.Result{}, &channel.Refusal{Reason: notice.RecipientRefused})}
	parent := &testChannel{name: catalogue.Parent, send: always(channel.Result{State: notice.Sent}, nil)}
	id := f.accept(t, "sign-in-code")
	stop := run(t, f.dispatcher(t, fast(), mail, parent))
	if s := f.becomes(t, id, notice.Sent); s.Channel != catalogue.Parent {
		t.Errorf("channel = %q, want the second one", s.Channel)
	}
	stop()

	id = f.accept(t, "sign-in-code")
	run(t, f.dispatcher(t, fast(), mail))
	if s := f.becomes(t, id, notice.Failed); s.Reason != notice.RecipientRefused || s.Channel != "mail" {
		t.Errorf("status = %+v", s)
	}
}

func TestTemporaryFaultComesBackLater(t *testing.T) {
	for name, tc := range map[string]struct {
		result   channel.Result
		err      error
		from, to time.Duration
	}{
		"other error":      {err: errors.New("broken line"), from: 500 * time.Millisecond, to: time.Second},
		"asked to wait":    {err: fmt.Errorf("busy: %w", &channel.Later{After: 42 * time.Second}), from: 42 * time.Second, to: 42 * time.Second},
		"still under way":  {result: channel.Result{State: notice.Queued}, from: 500 * time.Millisecond, to: time.Second},
		"no state and nil": {from: 500 * time.Millisecond, to: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			mail := &testChannel{name: "mail", send: always(tc.result, tc.err)}
			id := f.accept(t, "sign-in-code")
			stop := run(t, f.dispatcher(t, fast(), mail))
			eventually(t, "one attempt", func() bool { return len(mail.sent()) == 1 })
			stop() // waits for the attempt
			attempts, wait, leased := f.deliveryWait(t, id)
			if attempts != 1 || leased || wait < tc.from || wait > tc.to {
				t.Errorf("attempts %d, leased %v, next in %v, want %v to %v", attempts, leased, wait, tc.from, tc.to)
			}
			if s := f.status(t, id); s.State != notice.Queued {
				t.Errorf("state = %s", s.State)
			}
		})
	}
}

func TestNothingIsSentAfterTheExpiry(t *testing.T) {
	f := newFixture(t)
	mail := &testChannel{name: "mail", send: always(channel.Result{State: notice.Sent}, nil)}
	id := f.accept(t, "sign-in-code")
	f.clock.add(10 * time.Minute)
	run(t, f.dispatcher(t, fast(), mail))
	if s := f.becomes(t, id, notice.Failed); s.Reason != notice.Expired {
		t.Errorf("reason = %q", s.Reason)
	}
	if n := len(mail.sent()); n != 0 {
		t.Errorf("sent %d times", n)
	}
}

func TestNoChannelFailsAndUnknownNoticeWaits(t *testing.T) {
	f := newFixture(t)
	known, unknown := f.accept(t, "sign-in-code"), f.accept(t, "of-a-newer-release")
	stop := run(t, f.dispatcher(t, fast()))
	if s := f.becomes(t, known, notice.Failed); s.Reason != notice.ChannelUnavailable {
		t.Errorf("reason = %q", s.Reason)
	}
	eventually(t, "one attempt", func() bool { n, _, leased := f.deliveryWait(t, unknown); return n == 1 && !leased })
	stop()
	if s := f.status(t, unknown); s.State != notice.Queued {
		t.Errorf("a notice this replica does not know is %s, want queued", s.State)
	}
}

func TestShutdownWaitsForTheAttempt(t *testing.T) {
	f := newFixture(t)
	started, finish := make(chan struct{}), make(chan struct{})
	mail := &testChannel{name: "mail", send: func(ctx context.Context, _ channel.Message) (channel.Result, error) {
		close(started)
		select {
		case <-finish:
			return channel.Result{State: notice.Sent}, nil
		case <-ctx.Done():
			return channel.Result{}, ctx.Err()
		}
	}}
	id := f.accept(t, "sign-in-code")
	set := fast()
	set.Lease, set.Attempt = 20*time.Second, 10*time.Second
	stop := run(t, f.dispatcher(t, set, mail))
	<-started
	time.AfterFunc(100*time.Millisecond, func() { close(finish) })
	stop()
	if s := f.status(t, id); s.State != notice.Sent {
		t.Errorf("state after the shutdown = %s, want sent", s.State)
	}
}

func TestNoMoreThanTheWorkers(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	now, most := 0, 0
	mail := &testChannel{name: "mail", send: func(context.Context, channel.Message) (channel.Result, error) {
		mu.Lock()
		now++
		most = max(most, now)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		now--
		mu.Unlock()
		return channel.Result{State: notice.Sent}, nil
	}}
	ids := make([]string, 0, 12)
	for range 12 {
		ids = append(ids, f.accept(t, "sign-in-code"))
	}
	set := fast()
	set.Workers = 3
	run(t, f.dispatcher(t, set, mail))
	for _, id := range ids {
		f.becomes(t, id, notice.Sent)
	}
	mu.Lock()
	defer mu.Unlock()
	if most > 3 {
		t.Errorf("%d attempts at once, want 3 at most", most)
	}
	if n := len(mail.sent()); n != 12 {
		t.Errorf("sent %d times, want 12", n)
	}
}

// A mail server that quotes the message in its answer is the way a code could
// reach a log.
func TestNoCodeInLogOrEvent(t *testing.T) {
	log := captureLog(t)
	f := newFixture(t)
	answers := []error{
		fmt.Errorf("data: %w", &textproto.Error{Code: 451, Msg: "try later: code " + code}),
		fmt.Errorf("line broke after %s", code),
		&channel.Refusal{Reason: notice.RecipientRefused},
	}
	var mu sync.Mutex
	mail := &testChannel{name: "mail", send: func(context.Context, channel.Message) (channel.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		err := answers[0]
		answers = answers[1:]
		return channel.Result{}, err
	}}
	id := f.accept(t, "sign-in-code")
	stop := run(t, f.dispatcher(t, fast(), mail))
	eventually(t, "the last answer", func() bool {
		f.clock.add(time.Second)
		return f.status(t, id).State == notice.Failed
	})
	eventually(t, "two events", func() bool { return len(f.stream.all()) == 2 })
	stop()
	if !strings.Contains(log.String(), "answer 451") {
		t.Error("the log does not show the answer's number: nothing was captured")
	}
	if strings.Contains(log.String(), code) {
		t.Error("the code is in the log")
	}
	if strings.Contains(strings.Join(f.stream.all(), "\n"), code) {
		t.Error("the code is in an event")
	}
}

func TestBackoff(t *testing.T) {
	low := func(int64) int64 { return 0 }
	high := func(n int64) int64 { return n - 1 }
	for _, tc := range []struct {
		attempt   int
		low, high time.Duration
	}{
		{0, 500 * time.Millisecond, time.Second},
		{1, 500 * time.Millisecond, time.Second},
		{2, time.Second, 2 * time.Second},
		{4, 4 * time.Second, 8 * time.Second},
		{7, 30 * time.Second, time.Minute},
		{1 << 30, 30 * time.Second, time.Minute},
	} {
		if got := backoff(time.Second, time.Minute, tc.attempt, low); got != tc.low {
			t.Errorf("attempt %d: at least %v, want %v", tc.attempt, got, tc.low)
		}
		if got := backoff(time.Second, time.Minute, tc.attempt, high); got != tc.high {
			t.Errorf("attempt %d: at most %v, want %v", tc.attempt, got, tc.high)
		}
	}
	for range 100 {
		if n := randomBelow(3); n < 0 || n > 2 {
			t.Fatalf("random %d is not below 3", n)
		}
	}
}

func TestDefaultsKeepTheLeaseLongerThanAnAttempt(t *testing.T) {
	d := New(Deps{}, Settings{Lease: time.Second, Attempt: 2 * time.Second})
	if d.set.Lease <= d.set.Attempt {
		t.Errorf("lease %v, attempt %v", d.set.Lease, d.set.Attempt)
	}
	d = New(Deps{}, Settings{})
	if d.set.Workers == 0 || d.set.Sweep == 0 || d.set.BackoffBase == 0 || d.set.BackoffMax < d.set.BackoffBase {
		t.Errorf("settings without a default: %+v", d.set)
	}
}

// A notice of a product goes out in the version of the type that was accepted.
func TestProductNoticeKeepsItsVersion(t *testing.T) {
	f := newFixture(t)
	ctx, products := context.Background(), product.NewPostgres(f.db, f.clock)
	who := caller.Caller{ID: "organization/acme/web", Kind: caller.Organization, DisplayName: "acme"}
	put := func(subject string) {
		t.Helper()
		if err := products.Put(ctx, who, "welcome", []byte(`{"defaultLanguage":"en","texts":{"en":{"subject":"`+subject+`","text":"Hello"}}}`)); err != nil {
			t.Fatal(err)
		}
	}
	put("first")
	accepted, err := products.Get(ctx, who, "welcome")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Accept(ctx, store.New{
		ID: f.id(t), Caller: who, TypeID: accepted.ID, RecipientHash: []byte{9}, IdempotencyKey: f.id(t),
		Request:    notice.Request{Notice: "welcome", To: notice.Recipient{Mail: "owner@example.org"}, Language: "en"},
		RequestMAC: credential.MAC{KeyID: "k1", Sum: []byte{7}},
	}); err != nil {
		t.Fatal(err)
	}
	put("second")
	if err := products.Remove(ctx, who, "welcome"); err != nil {
		t.Fatal(err)
	}
	parent := &testChannel{name: catalogue.Parent, send: always(channel.Result{State: notice.Sent}, nil)}
	mail := &testChannel{name: "mail", send: always(channel.Result{State: notice.Sent}, nil)}
	run(t, f.dispatcher(t, fast(), parent, mail))
	eventually(t, "the notice is sent", func() bool { return len(mail.sent()) == 1 })
	m := mail.sent()[0]
	if m.Texts == nil {
		t.Fatal("the message has no texts of the product")
	}
	if page, err := m.Texts.Render("mail", m); err != nil || page.Subject != "first" {
		t.Errorf("sent %q, %v", page.Subject, err)
	}
	if len(parent.sent()) != 0 {
		t.Error("the text of a product went to the parent")
	}
}
