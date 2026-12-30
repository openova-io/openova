package outbox

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

var t0 = time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)

const (
	clientA = "acme-pay.wallet"
	// callback is the partner's callback address; the certificate of the test server names
	// example.com, and the fixture's client reaches the test server whatever the host.
	callback = "https://example.com/open-banking/v4.0"
	base     = "https://api.bank.example/open-banking/v4.0"
	issuer   = "https://bank.example"
	finID    = "0015800001041RHAAY"
	kid      = "bank-key-1"
	lease    = 30 * time.Second
)

// clock is the injected time of a test; set moves it to t0 + d.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *clock) set(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = t0.Add(d) }

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// signer signs with the test key as the bank's transit key does, or fails with err.
type signer struct {
	kid string
	err error
}

func (s signer) KeyID() string { return s.kid }

func (s signer) Sign(_ context.Context, input []byte) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	h := sha256.Sum256(input)
	return rsa.SignPSS(rand.Reader, testKey(), crypto.SHA256, h[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pushed is one request the partner's test server received.
type pushed struct {
	method, path string
	header       http.Header
	body         string
}

type fixture struct {
	t     *testing.T
	clock *clock
	store *store.Memory
	relay *Relay
	tr    *http.Transport // reaches the test server whatever the host

	mu     sync.Mutex
	pushes []pushed
	logs   []string
}

// newFixture returns a store in which clientA has a subscription with the callback address, the
// partner's test server, which records every request and answers with answer, and a relay with
// every dependency that pushes to it.
func newFixture(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *fixture {
	t.Helper()
	f := &fixture{t: t, clock: &clock{now: t0}}
	f.store = store.NewMemory(f.clock.Now)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.pushes = append(f.pushes, pushed{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
		f.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	f.tr = srv.Client().Transport.(*http.Transport).Clone()
	addr := srv.Listener.Addr().String()
	f.tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	f.relay = &Relay{
		Store: f.store, Signer: signer{kid: kid}, Client: &http.Client{Transport: f.tr}, Now: f.clock.Now,
		Wait: func(context.Context, time.Duration) error { return errors.New("the test expects no wait") },
		Log: func(err error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.logs = append(f.logs, err.Error())
		},
		// the lease is shorter than the first wait, so a written failure and a lost outcome differ
		Issuer: issuer, FinancialID: finID, Base: base, Interval: 5 * time.Second, Batch: 20, Lease: lease,
	}
	f.subscribe(callback)
	return f
}

func answerWith(status int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

// subscribe gives clientA's subscription the callback address cb.
func (f *fixture) subscribe(cb string) {
	f.t.Helper()
	s := store.Subscription{ID: "sub-1", ClientID: clientA, CallbackURL: cb, Version: "4.0"}
	if _, err := f.store.Subscribe(context.Background(), s); errors.Is(err, store.ErrSubscribed) {
		_, err = f.store.ChangeSubscription(context.Background(), s)
		if err != nil {
			f.t.Fatal(err)
		}
	} else if err != nil {
		f.t.Fatal(err)
	}
}

// authorise authorises one account-access consent of clientA per id: one event each.
func (f *fixture) authorise(ids ...string) {
	f.t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if _, err := f.store.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: clientA, Request: []byte(`{}`)}); err != nil {
			f.t.Fatal(err)
		}
		if _, err := f.store.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
			f.t.Fatal(err)
		}
	}
}

// unpublished returns the events of clientA that are not published yet.
func (f *fixture) unpublished() []store.Event {
	f.t.Helper()
	events, _, err := f.store.Poll(context.Background(), clientA, nil, nil, store.PollLimit)
	if err != nil {
		f.t.Fatal(err)
	}
	return events
}

// runOnce runs the relay once and fails the test unless it claimed want deliveries without error.
func (f *fixture) runOnce(want int) {
	f.t.Helper()
	n, err := f.relay.RunOnce(context.Background())
	if err != nil || n != want {
		f.t.Fatalf("RunOnce = %d, %v; want %d, nil", n, err, want)
	}
}

// claim claims the due deliveries as a second relay would.
func (f *fixture) claim() []store.Delivery {
	f.t.Helper()
	ds, err := f.store.Claim(context.Background(), time.Minute, 10)
	if err != nil {
		f.t.Fatal(err)
	}
	return ds
}

func (f *fixture) received() []pushed {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushed(nil), f.pushes...)
}

func (f *fixture) logged() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.logs...)
}

var uuid4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// verifyToken checks the header and the signature of the compact token and returns its claims.
func verifyToken(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts, want 3: %q", len(parts), token)
	}
	decode := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatalf("a part of the token is not base64url: %v", err)
		}
		return b
	}
	var head map[string]any
	if err := json.Unmarshal(decode(parts[0]), &head); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"alg": "PS256", "kid": kid, "typ": "JWT"}; !reflect.DeepEqual(head, want) {
		t.Errorf("header = %v, want %v", head, want)
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPSS(&testKey().PublicKey, crypto.SHA256, h[:], decode(parts[2]), &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(decode(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

// A 2xx answer marks the delivery delivered and the event published; the request is the
// event-notifications request, and the token carries every claim of the document, signed.
func TestRelayDeliversAndMarks(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newFixture(t, answerWith(status))
			f.authorise("aac-1")
			events := f.unpublished()
			if len(events) != 1 {
				t.Fatalf("events = %v, want one", events)
			}
			e := events[0]
			f.clock.set(30 * time.Second)
			f.runOnce(1)

			got := f.received()
			if len(got) != 1 {
				t.Fatalf("the partner received %d requests, want 1", len(got))
			}
			p := got[0]
			if p.method != http.MethodPost || p.path != "/open-banking/v4.0/event-notifications" {
				t.Errorf("request = %s %s, want POST /open-banking/v4.0/event-notifications", p.method, p.path)
			}
			if ct := p.header.Get("Content-Type"); ct != "application/jwt" {
				t.Errorf("Content-Type = %q", ct)
			}
			if id := p.header.Get("x-fapi-financial-id"); id != finID {
				t.Errorf("x-fapi-financial-id = %q, want %q", id, finID)
			}
			if id := p.header.Get("x-fapi-interaction-id"); !uuid4.MatchString(id) {
				t.Errorf("x-fapi-interaction-id = %q, want a random UUID", id)
			}
			link := "https://api.bank.example/open-banking/v4.0/aisp/account-access-consents/aac-1"
			want := map[string]any{
				"iss": issuer, "iat": float64(t0.Add(30 * time.Second).Unix()), "jti": e.JTI, "aud": clientA,
				"sub": link, "txn": e.JTI, "toe": float64(t0.Unix()),
				"events": map[string]any{"urn:uk:org:openbanking:events:resource-update": map[string]any{"subject": map[string]any{
					"subject_type":                  "http://openbanking.org.uk/rid_http://openbanking.org.uk/rty",
					"http://openbanking.org.uk/rid": "aac-1",
					"http://openbanking.org.uk/rty": "account-access-consent",
					"http://openbanking.org.uk/rlk": []any{map[string]any{"version": "v4.0", "link": link}},
				}}},
			}
			if claims := verifyToken(t, p.body); !reflect.DeepEqual(claims, want) {
				t.Errorf("claims =\n%v\nwant\n%v", claims, want)
			}
			if events := f.unpublished(); len(events) != 0 {
				t.Errorf("the event is not published: %v", events)
			}
			f.clock.set(1000 * time.Hour)
			f.runOnce(0)
			if logs := f.logged(); len(logs) != 0 {
				t.Errorf("logged %v", logs)
			}
		})
	}
}

// expectBackoff checks that the failed delivery is due again a minute after the failure at t0 + at,
// not a second earlier, and that the event is not published.
func (f *fixture) expectBackoff(at time.Duration) {
	f.t.Helper()
	if events := f.unpublished(); len(events) != 1 {
		f.t.Errorf("unpublished events = %v, want the failed one", events)
	}
	f.clock.set(at + time.Minute - time.Second)
	if ds := f.claim(); len(ds) != 0 {
		f.t.Errorf("the delivery is due before its wait ended: %v", ds)
	}
	f.clock.set(at + time.Minute)
	ds := f.claim()
	if len(ds) != 1 || ds[0].Attempt != 1 {
		f.t.Errorf("after the wait the claim = %+v, want the delivery at attempt 1", ds)
	}
}

// A non-2xx answer is a failure: the delivery waits a minute and the failure is logged.
func TestRelayNon2xxBacksOff(t *testing.T) {
	for _, status := range []int{300, 400, 401, 404, 409, 429, 500, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newFixture(t, answerWith(status))
			f.authorise("aac-1")
			f.runOnce(1)
			if logs := f.logged(); len(logs) != 1 || !strings.Contains(logs[0], fmt.Sprintf("the partner answered %d", status)) {
				t.Errorf("logged %v, want the failure with status %d", logs, status)
			}
			f.expectBackoff(0)
		})
	}
}

// A redirect is the partner's final answer, a failure; the relay follows none, even when the
// caller's client would.
func TestRelayRedirectIsAFailure(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ok" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				http.Redirect(w, r, "/ok", status)
			})
			f.authorise("aac-1")
			f.runOnce(1)
			if got := f.received(); len(got) != 1 || got[0].path != "/open-banking/v4.0/event-notifications" {
				t.Errorf("the partner received %+v, want the push only", got)
			}
			if f.relay.Client.CheckRedirect != nil {
				t.Error("the relay changed the caller's client")
			}
			if logs := f.logged(); len(logs) != 1 || !strings.Contains(logs[0], fmt.Sprintf("answered %d", status)) {
				t.Errorf("logged %v, want the redirect as a failure", logs)
			}
			f.expectBackoff(0)
		})
	}
}

// A transport error is a failure without a status.
func TestRelayTransportErrorBacksOff(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.relay.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset by the partner")
	})}
	f.authorise("aac-1")
	f.runOnce(1)
	if logs := f.logged(); len(logs) != 1 || !strings.Contains(logs[0], "connection reset by the partner") {
		t.Errorf("logged %v, want the transport error", logs)
	}
	f.expectBackoff(0)
}

// The waits after the first to the fifth failure are 1, 5, 25, 120 and 600 minutes; the sixth
// failure is final: the delivery is dead and never claimed again, and the event stays unpublished.
func TestRelaySixthFailureIsDead(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusInternalServerError))
	f.authorise("aac-1")
	f.runOnce(1)
	at := time.Duration(0)
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 25 * time.Minute, 2 * time.Hour, 10 * time.Hour} {
		at += wait
		f.clock.set(at - time.Second)
		f.runOnce(0)
		f.clock.set(at)
		f.runOnce(1)
		if got := len(f.received()); got != i+2 {
			t.Fatalf("after failure %d the partner received %d pushes, want %d", i+2, got, i+2)
		}
	}
	f.clock.set(at + 10000*time.Hour)
	f.runOnce(0)
	if events := f.unpublished(); len(events) != 1 {
		t.Errorf("unpublished events = %v, want the dead one", events)
	}
	logs := f.logged()
	if len(logs) != 6 {
		t.Fatalf("logged %d failures, want 6: %v", len(logs), logs)
	}
	for i, wait := range []string{"1m0s", "5m0s", "25m0s", "2h0m0s", "10h0m0s", "0s"} {
		if want := fmt.Sprintf("attempt %d, failed (next in %s,", i+1, wait); !strings.Contains(logs[i], want) {
			t.Errorf("failure %d logged %q, want %q", i+1, logs[i], want)
		}
	}
}

func TestAfter(t *testing.T) {
	for attempt, want := range map[int]time.Duration{
		-1: 0, 0: time.Minute, 1: 5 * time.Minute, 2: 25 * time.Minute, 3: 2 * time.Hour, 4: 10 * time.Hour, 5: 0, 6: 0,
	} {
		if got := after(attempt); got != want {
			t.Errorf("after(%d) = %s, want %s", attempt, got, want)
		}
	}
}

// When the lease ends during the push and a second relay claims the delivery, the outcome of the
// first is not written: the second relay owns it. The run reports no error.
func TestRelayStaleLease(t *testing.T) {
	var (
		mu     sync.Mutex
		stolen []store.Delivery
		f      *fixture
	)
	f = newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		f.clock.set(2 * time.Minute)
		ds, _ := f.store.Claim(context.Background(), time.Minute, 10)
		mu.Lock()
		stolen = append(stolen, ds...)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	})
	f.authorise("aac-1")
	f.runOnce(1)
	mu.Lock()
	defer mu.Unlock()
	if len(stolen) != 1 {
		t.Fatalf("the second relay claimed %v, want the delivery", stolen)
	}
	if events := f.unpublished(); len(events) != 1 {
		t.Errorf("the stale outcome was written: unpublished events = %v", events)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
	if err := f.store.Delivered(context.Background(), stolen[0], http.StatusAccepted); err != nil {
		t.Errorf("the second relay could not write its outcome: %v", err)
	}
	if events := f.unpublished(); len(events) != 0 {
		t.Errorf("the event is not published: %v", events)
	}
}

// expectUntouched checks that the claimed delivery's outcome was not written: it is due again at
// the end of its lease, at its first attempt, and the event is unpublished.
func (f *fixture) expectUntouched() {
	f.t.Helper()
	if events := f.unpublished(); len(events) != 1 {
		f.t.Errorf("unpublished events = %v, want the event", events)
	}
	f.clock.set(lease - time.Second)
	if ds := f.claim(); len(ds) != 0 {
		f.t.Errorf("the delivery is due before its lease ended: %v", ds)
	}
	f.clock.set(lease)
	if ds := f.claim(); len(ds) != 1 || ds[0].Attempt != 0 {
		f.t.Errorf("at the end of the lease the claim = %+v, want the delivery at attempt 0", ds)
	}
}

// When the bank cannot sign, nothing is pushed and nothing is written; the run returns the error.
func TestRelaySigningErrorWritesNothing(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.relay.Signer = signer{kid: kid, err: errors.New("transit unavailable")}
	f.authorise("aac-1")
	n, err := f.relay.RunOnce(context.Background())
	if n != 1 || err == nil || !strings.Contains(err.Error(), "transit unavailable") {
		t.Errorf("RunOnce = %d, %v; want 1 and the signing error", n, err)
	}
	if got := f.received(); len(got) != 0 {
		t.Errorf("the partner received %v", got)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
	f.expectUntouched()
}

// When the run is stopped during the push, the outcome is unknown and nothing is written.
func TestRelayCancelledWritesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFixture(t, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	f.authorise("aac-1")
	n, err := f.relay.RunOnce(ctx)
	if n != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("RunOnce = %d, %v; want 1, context.Canceled", n, err)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
	f.expectUntouched()
}

// A callback address the relay does not push to is a failure of the delivery, and nothing reaches
// the address.
func TestRelayRefusesABadCallback(t *testing.T) {
	for _, tc := range []struct{ callback, why string }{
		{"https://127.0.0.1/open-banking/v4.0", "names an address, not a host name"},
		{"http://example.com/open-banking/v4.0", "is not an https address"},
		{"https://example.com/open-banking/v4.0?x=1", "carries a query"},
		{"https://localhost/open-banking/v4.0", "names a host of a cluster"},
		{"https://catalyst-api.catalyst.svc.cluster.local/open-banking/v4.0", "names a host of a cluster"},
	} {
		t.Run(tc.callback, func(t *testing.T) {
			f := newFixture(t, answerWith(http.StatusAccepted))
			f.subscribe(tc.callback)
			f.authorise("aac-1")
			f.runOnce(1)
			if got := f.received(); len(got) != 0 {
				t.Errorf("the address received %v", got)
			}
			if logs := f.logged(); len(logs) != 1 || !strings.Contains(logs[0], tc.why) {
				t.Errorf("logged %v, want %q", logs, tc.why)
			}
			f.expectBackoff(0)
		})
	}
}

// A relay that lacks a dependency names it and claims nothing, in RunOnce and in Run.
func TestRelayNeedsEveryDependency(t *testing.T) {
	for _, tc := range []struct {
		name  string
		unset func(*Relay)
	}{
		{"Store", func(r *Relay) { r.Store = nil }},
		{"Store", func(r *Relay) { r.Store = (*store.Memory)(nil) }},
		{"Signer", func(r *Relay) { r.Signer = nil }},
		{"Signer", func(r *Relay) { r.Signer = (*jws.Transit)(nil) }},
		{"Client", func(r *Relay) { r.Client = nil }},
		{"Now", func(r *Relay) { r.Now = nil }},
		{"Wait", func(r *Relay) { r.Wait = nil }},
		{"Log", func(r *Relay) { r.Log = nil }},
		{"Issuer", func(r *Relay) { r.Issuer = "" }},
		{"FinancialID", func(r *Relay) { r.FinancialID = "" }},
		{"Base", func(r *Relay) { r.Base = "" }},
		{"Interval", func(r *Relay) { r.Interval = 0 }},
		{"Interval", func(r *Relay) { r.Interval = -time.Second }},
		{"Batch", func(r *Relay) { r.Batch = 0 }},
		{"Batch", func(r *Relay) { r.Batch = -1 }},
		{"Lease", func(r *Relay) { r.Lease = 0 }},
		{"Lease", func(r *Relay) { r.Lease = -time.Minute }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, answerWith(http.StatusAccepted))
			f.authorise("aac-1")
			tc.unset(f.relay)
			want := "outbox: the relay lacks " + tc.name
			if n, err := f.relay.RunOnce(context.Background()); n != 0 || err == nil || err.Error() != want {
				t.Errorf("RunOnce = %d, %v; want 0, %q", n, err, want)
			}
			if err := f.relay.Run(context.Background()); err == nil || err.Error() != want {
				t.Errorf("Run = %v, want %q", err, want)
			}
			if ds := f.claim(); len(ds) != 1 {
				t.Errorf("the relay claimed the delivery: %v", ds)
			}
			if got := f.received(); len(got) != 0 {
				t.Errorf("the partner received %v", got)
			}
		})
	}
	var none Relay
	want := "outbox: the relay lacks Store, Signer, Client, Now, Wait, Log, Issuer, FinancialID, Base, Interval, Batch, Lease"
	if _, err := none.RunOnce(context.Background()); err == nil || err.Error() != want {
		t.Errorf("RunOnce of an empty relay = %v, want %q", err, want)
	}
}

// countingStore counts the claims of the relay.
type countingStore struct {
	store.Outbox
	mu     sync.Mutex
	claims int
}

func (c *countingStore) Claim(ctx context.Context, lease time.Duration, max int) ([]store.Delivery, error) {
	c.mu.Lock()
	c.claims++
	c.mu.Unlock()
	return c.Outbox.Claim(ctx, lease, max)
}

func (c *countingStore) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.claims }

// Run claims again at once after a whole batch, waits Interval after a smaller one, and stops
// when the wait ends with ctx.
func TestRelayRunWaitsBetweenRuns(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1", "aac-2", "aac-3")
	cs := &countingStore{Outbox: f.store}
	f.relay.Store, f.relay.Batch = cs, 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []string
	f.relay.Wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, fmt.Sprintf("%s after %d pushes and %d claims", d, len(f.received()), cs.count()))
		if len(waits) == 2 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	if err := f.relay.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	want := []string{"5s after 3 pushes and 2 claims", "5s after 3 pushes and 3 claims"}
	if !reflect.DeepEqual(waits, want) {
		t.Errorf("waits = %q, want %q", waits, want)
	}
	if n := cs.count(); n != 3 {
		t.Errorf("claims = %d, want 3: Run went on after its wait ended", n)
	}
	if events := f.unpublished(); len(events) != 0 {
		t.Errorf("unpublished events = %v", events)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
}

// A run that ends with an error is logged and followed by a wait, even when it claimed a whole batch.
func TestRelayRunLogsAndWaitsAfterAnError(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1")
	cs := &countingStore{Outbox: f.store}
	f.relay.Store, f.relay.Batch = cs, 1
	f.relay.Signer = signer{kid: kid, err: errors.New("transit unavailable")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []string
	f.relay.Wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, fmt.Sprintf("%s after %d claims", d, cs.count()))
		cancel()
		return ctx.Err()
	}
	if err := f.relay.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if want := []string{"5s after 1 claims"}; !reflect.DeepEqual(waits, want) {
		t.Errorf("waits = %q, want %q", waits, want)
	}
	if logs := f.logged(); len(logs) != 1 || !strings.Contains(logs[0], "transit unavailable") {
		t.Errorf("logged %v, want the run's error", logs)
	}
}

// Run returns at once, logging nothing, when ctx ends during a run.
func TestRelayRunStopsWhenCancelled(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waited := 0
	f.relay.Wait = func(ctx context.Context, _ time.Duration) error { waited++; return ctx.Err() }
	if err := f.relay.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if waited != 0 {
		t.Errorf("Run waited %d times after ctx ended", waited)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
}

// When stop ends during a push, Serve finishes that push on work and writes its outcome, starts
// no further delivery and no wait, logs nothing and returns nil; the delivery claimed but not
// started is claimed again when its lease ends.
func TestRelayServeFinishesTheDeliveryInHand(t *testing.T) {
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusAccepted)
	})
	f.authorise("aac-1", "aac-2")
	waited := 0
	f.relay.Wait = func(ctx context.Context, _ time.Duration) error { waited++; return ctx.Err() }
	if err := f.relay.Serve(context.Background(), stop); err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if got := f.received(); len(got) != 1 {
		t.Errorf("the partner received %d pushes, want 1: a delivery started after stop ended", len(got))
	}
	if events := f.unpublished(); len(events) != 1 {
		t.Errorf("unpublished events = %v, want the one not pushed: the outcome of the push in hand was not written", events)
	}
	if waited != 0 {
		t.Errorf("Serve waited %d times after stop ended", waited)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
	if ds := f.claim(); len(ds) != 0 {
		t.Errorf("claimed %v before the lease ended", ds)
	}
	f.clock.set(lease + time.Second)
	if ds := f.claim(); len(ds) != 1 {
		t.Errorf("claimed %v after the lease ended, want the delivery not started", ds)
	}
}

// Serve does not claim when stop ended before it starts.
func TestRelayServeStoppedClaimsNothing(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1")
	cs := &countingStore{Outbox: f.store}
	f.relay.Store = cs
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.relay.Serve(context.Background(), stop); err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if n := cs.count(); n != 0 {
		t.Errorf("claims = %d, want 0", n)
	}
}

// hangingStore is a store whose claim hangs until its context ends.
type hangingStore struct {
	store.Outbox
	entered chan struct{}
}

func (h *hangingStore) Claim(ctx context.Context, _ time.Duration, _ int) ([]store.Delivery, error) {
	close(h.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

// When stop ends during a claim that hangs, Serve gives the claim up and returns nil, pushing,
// waiting and logging nothing: the claim runs on stop, not on work.
func TestRelayServeStopEndsAHangingClaim(t *testing.T) {
	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1")
	hs := &hangingStore{Outbox: f.store, entered: make(chan struct{})}
	f.relay.Store = hs
	waited := 0
	f.relay.Wait = func(ctx context.Context, _ time.Duration) error { waited++; return ctx.Err() }
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.relay.Serve(context.Background(), stop) }()
	failSafe := time.NewTimer(10 * time.Second)
	defer failSafe.Stop()
	select {
	case <-hs.entered:
	case err := <-done:
		t.Fatalf("Serve = %v before it claimed", err)
	case <-failSafe.C:
		t.Fatal("Serve did not claim")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-failSafe.C:
		t.Fatal("Serve did not return when stop ended during a claim that hangs: the claim did not run on stop")
	}
	if got := f.received(); len(got) != 0 {
		t.Errorf("the partner received %d pushes, want 0", len(got))
	}
	if waited != 0 {
		t.Errorf("Serve waited %d times after stop ended", waited)
	}
	if logs := f.logged(); len(logs) != 0 {
		t.Errorf("logged %v", logs)
	}
}

func TestLink(t *testing.T) {
	for _, tc := range []struct{ rty, rid, base, want string }{
		{store.RTYAccountAccessConsent, "aac-1", base, base + "/aisp/account-access-consents/aac-1"},
		{store.RTYPaymentConsent, "pdc-1", base, base + "/pisp/domestic-payment-consents/pdc-1"},
		{store.RTYPayment, "pay-1", base, base + "/pisp/domestic-payments/pay-1"},
		{store.RTYFundsConfirmationConsent, "fcc-1", base, base + "/cbpii/funds-confirmation-consents/fcc-1"},
		{store.RTYVRPConsent, "vrp-1", base, base + "/pisp/domestic-vrp-consents/vrp-1"},
		{store.RTYVRPPayment, "vrpp-1", base, base + "/pisp/domestic-vrps/vrpp-1"},
		{store.RTYAccountAccessConsent, "a/b c", base + "/", base + "/aisp/account-access-consents/a%2Fb%20c"},
	} {
		if got, err := Link(tc.base, store.Event{JTI: "j", RTY: tc.rty, RID: tc.rid}); err != nil || got != tc.want {
			t.Errorf("Link(%q, %s %q) = %q, %v; want %q", tc.base, tc.rty, tc.rid, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ rty, rid, base, why string }{
		{"standing-order", "so-1", base, `the resource type "standing-order"`},
		{store.RTYPayment, "", base, "names no resource"},
		{store.RTYPayment, "pay-1", "", "no api base address"},
	} {
		if got, err := Link(tc.base, store.Event{JTI: "j", RTY: tc.rty, RID: tc.rid}); err == nil || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("Link(%q, %s %q) = %q, %v; want an error naming %q", tc.base, tc.rty, tc.rid, got, err, tc.why)
		}
	}
}

func TestSETRefuses(t *testing.T) {
	good := store.Event{JTI: "jti-1", Type: store.EventResourceUpdate, ClientID: clientA, RID: "aac-1", RTY: store.RTYAccountAccessConsent, CreatedAt: t0}
	if _, err := SET(context.Background(), signer{kid: kid}, issuer, base, good, t0); err != nil {
		t.Fatalf("SET of a good event: %v", err)
	}
	type args struct {
		s            jws.Signer
		issuer, base string
		e            store.Event
	}
	for _, tc := range []struct {
		name    string
		change  func(*args)
		wantErr string
	}{
		{"type", func(a *args) { a.e.Type = "urn:uk:org:openbanking:events:consent-authorization-revoked" }, "not a resource update"},
		{"jti", func(a *args) { a.e.JTI = "" }, "lacks its identifier or client"},
		{"client", func(a *args) { a.e.ClientID = "" }, "lacks its identifier or client"},
		{"issuer", func(a *args) { a.issuer = "" }, "no issuer"},
		{"no signer", func(a *args) { a.s = nil }, "no signing key"},
		{"no kid", func(a *args) { a.s = signer{} }, "no signing key"},
		{"rty", func(a *args) { a.e.RTY = "file-payment" }, `the resource type "file-payment"`},
		{"base", func(a *args) { a.base = "" }, "no api base address"},
		{"sign", func(a *args) { a.s = signer{kid: kid, err: errors.New("transit down")} }, "could not be signed: transit down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := args{s: signer{kid: kid}, issuer: issuer, base: base, e: good}
			tc.change(&a)
			got, err := SET(context.Background(), a.s, a.issuer, a.base, a.e, t0)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != "" {
				t.Errorf("SET = %q, %v; want an error naming %q", got, err, tc.wantErr)
			}
		})
	}
}

func TestCheckCallback(t *testing.T) {
	for _, ok := range []string{
		"https://tpp.example/cb", "https://tpp.example:8443/open-banking/v4.0/", "https://tpp.example",
		"https://tpp.example./cb", "https://api.localbank.example/cb", "https://svc.tpp.example/cb",
		"https://catalyst-api.catalyst/cb",
	} {
		if err := CheckCallback(ok); err != nil {
			t.Errorf("CheckCallback(%q) = %v", ok, err)
		}
	}
	for raw, why := range map[string]string{
		"https://tpp.example/%zz":           "does not parse",
		"http://tpp.example/cb":             "not an https address",
		"ftp://tpp.example/cb":              "not an https address",
		"https://user:pw@tpp.example/cb":    "carries user information",
		"https://user@tpp.example/cb":       "carries user information",
		"https://tpp.example/cb?x=1":        "carries a query",
		"https://tpp.example/cb?":           "carries a query",
		"https://tpp.example/cb#part":       "carries a fragment",
		"https://tpp.example/cb#":           "carries a fragment",
		"https:///cb":                       "names no host",
		"https://:443/cb":                   "names no host",
		"https://10.0.0.1/cb":               "names an address, not a host name",
		"https://[::1]:8443/cb":             "names an address, not a host name",
		"https://[fe80::1%25eth0]/cb":       "names an address, not a host name",
		"https://8.8.8.8/open-banking/v4.0": "names an address, not a host name",
		"https://localhost/cb":              "names a host of a cluster",
		"https://LocalHost./cb":             "names a host of a cluster",
		"https://api.localhost/cb":          "names a host of a cluster",
		"https://catalyst-api/cb":           "names a host of a cluster",
		"https://catalyst-api.:8443/cb":     "names a host of a cluster",
		"https://./cb":                      "names a host of a cluster",
		"https://api.catalyst.svc/cb":       "names a host of a cluster",
		"https://api.ns.svc.cluster.local/": "names a host of a cluster",
		"https://printer.local/cb":          "names a host of a cluster",
		"https://metadata.google.internal/": "names a host of a cluster",
		"https://router.home.arpa/cb":       "names a host of a cluster",
		"https://box.localdomain/cb":        "names a host of a cluster",
		"https://BOX.LOCALDOMAIN./cb":       "names a host of a cluster",
	} {
		if err := CheckCallback(raw); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("CheckCallback(%q) = %v, want %q", raw, err, why)
		}
	}
}

func TestRefusedAddresses(t *testing.T) {
	for addr, want := range map[string]string{
		"0.0.0.0":            "an unspecified address",
		"::":                 "an unspecified address",
		"127.0.0.1":          "a loopback address",
		"127.1.2.3":          "a loopback address",
		"::1":                "a loopback address",
		"::ffff:127.0.0.1":   "a loopback address",
		"10.0.0.1":           "a private address",
		"172.16.0.1":         "a private address",
		"192.168.1.1":        "a private address",
		"fd00::1":            "a private address",
		"::ffff:10.0.0.1":    "a private address",
		"169.254.169.254":    "a link-local address",
		"fe80::1":            "a link-local address",
		"224.0.0.1":          "a link-local address",
		"ff02::1":            "a link-local address",
		"239.1.1.1":          "a multicast address",
		"ff0e::1":            "a multicast address",
		"100.64.0.1":         "a shared address",
		"100.127.255.254":    "a shared address",
		"::ffff:100.64.0.1":  "a shared address",
		"0.1.2.3":            "an address of this network",
		"::ffff:0.1.2.3":     "an address of this network",
		"255.255.255.255":    "an address that is not global",
		"8.8.8.8":            "",
		"100.128.0.1":        "",
		"2001:4860:4860::88": "",
	} {
		if got := refused(netip.MustParseAddr(addr)); got != want {
			t.Errorf("refused(%s) = %q, want %q", addr, got, want)
		}
	}
}

// An address that carries an IPv4 address is judged by the address it carries: one row per
// prefix, for a public and a private address carried.
func TestRefusedWrappedAddresses(t *testing.T) {
	for _, c := range []struct{ prefix, addr, want string }{
		{"64:ff9b::/96", "64:ff9b::808:808", ""},
		{"64:ff9b::/96", "64:ff9b::a00:1", "a private address in a NAT64 address"},
		{"64:ff9b::/96", "64:ff9b::7f00:1", "a loopback address in a NAT64 address"},
		{"64:ff9b::/96", "64:ff9b::a9fe:a9fe%eth0", "a link-local address in a NAT64 address"},
		{"64:ff9b:1::/48", "64:ff9b:1:808:8:800::", "a local-use NAT64 address"},
		{"64:ff9b:1::/48", "64:ff9b:1:a00:0:100::", "a local-use NAT64 address"},
		{"2002::/16", "2002:808:808::1", ""},
		{"2002::/16", "2002:c0a8:101::1", "a private address in a 6to4 address"},
		{"2002::/16", "2002:6440:1::1", "a shared address in a 6to4 address"},
	} {
		if got := refused(netip.MustParseAddr(c.addr)); got != c.want {
			t.Errorf("%s: refused(%s) = %q, want %q", c.prefix, c.addr, got, c.want)
		}
	}
	if err := control("tcp", "[64:ff9b::a00:1]:443", nil); err == nil || !strings.Contains(err.Error(), "a private address in a NAT64 address") {
		t.Errorf("control(NAT64 of 10.0.0.1) = %v", err)
	}
}

func TestControl(t *testing.T) {
	for address, why := range map[string]string{
		"127.0.0.1:443":   "a loopback address",
		"[::1]:443":       "a loopback address",
		"10.1.2.3:443":    "a private address",
		"tpp.example:443": "ParseAddr",
		"127.0.0.1":       "missing port",
	} {
		if err := control("tcp", address, nil); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("control(%q) = %v, want %q", address, err, why)
		}
	}
	if err := control("tcp", "8.8.8.8:443", nil); err != nil {
		t.Errorf("control(8.8.8.8:443) = %v", err)
	}
}

func TestNewClient(t *testing.T) {
	c := NewClient()
	if c.Timeout != 10*time.Second {
		t.Errorf("Timeout = %s", c.Timeout)
	}
	if c.CheckRedirect == nil || !errors.Is(c.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Error("the client follows redirects")
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T", c.Transport)
	}
	if tr.Proxy != nil {
		t.Error("the client uses a proxy")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("TLS = %+v, want TLS 1.2 at least", tr.TLSClientConfig)
	}
	conn, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:1")
	if err == nil {
		_ = conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "a loopback address") {
		t.Errorf("a dial to 127.0.0.1:1 = %v, want the loopback refusal", err)
	}
	// A host name that resolves to a loopback address is refused after it was resolved.
	conn, err = tr.DialContext(context.Background(), "tcp", "localhost:1")
	if err == nil {
		_ = conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "a loopback address") {
		t.Errorf("a dial to localhost:1 = %v, want the loopback refusal", err)
	}
	// The dial resolves the rooted name: an ended ctx stops the lookup, which names it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn, err = tr.DialContext(ctx, "tcp", "tpp.example:443")
	if err == nil {
		_ = conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "lookup tpp.example.:") {
		t.Errorf("a dial to tpp.example:443 = %v, want a lookup of tpp.example.", err)
	}
}

func TestRooted(t *testing.T) {
	for addr, want := range map[string]string{
		"tpp.example:443":    "tpp.example.:443",
		"svc.ns:443":         "svc.ns.:443",
		"catalyst-api:8080":  "catalyst-api.:8080",
		"tpp.example.:443":   "tpp.example.:443",
		"8.8.8.8:443":        "8.8.8.8:443",
		"[::1]:443":          "[::1]:443",
		"[fe80::1%eth0]:443": "[fe80::1%eth0]:443",
		":443":               ":443",
		"tpp.example":        "tpp.example",
	} {
		if got := rooted(addr); got != want {
			t.Errorf("rooted(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestInteractionID(t *testing.T) {
	seen := map[string]bool{}
	for range 64 {
		id := interactionID()
		if !uuid4.MatchString(id) || seen[id] {
			t.Fatalf("interactionID = %q, want a new random UUID", id)
		}
		seen[id] = true
	}
}
