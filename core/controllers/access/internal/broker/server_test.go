package broker

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/web"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

const (
	jane, omar, admins = "jane.roe@example.org", "omar.said@example.org", "sovereign-admins"
	origin             = "https://guacamole.t1.omani.works"
	tunnelQ            = "/tunnel?width=1024&height=768&dpi=96&timezone=Asia/Muscat"
)

var t0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// signer is the realm's key, stranger another; the rig's key document holds signer under its kid.
var signer, stranger = newKey(), newKey()

const realmIss, gateAud = "https://auth.t1.omani.works/realms/sovereign", "guacamole-gate"

func newKey() *rsa.PrivateKey { k, _ := rsa.GenerateKey(rand.Reader, 2048); return k }

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// mint is the ID token the gate passes for who, with the fault bad names ("" none).
func (g *rig) mint(who, groups, bad string) string {
	key, now := signer, g.clk.Now()
	c := map[string]any{"iss": realmIss, "aud": []string{gateAud, "account"}, "exp": now.Add(g.exp).Unix(), "email": who, "email_verified": true, "groups": strings.Split(groups, ",")}
	switch bad {
	case "another key":
		key = stranger
	case "another issuer":
		c["iss"] = "https://auth.evil.example/realms/sovereign"
	case "another audience":
		c["aud"] = "account"
	case "the region's audience":
		c["aud"] = []string{gateAud + "-region-a", "account"}
	case "expired":
		c["exp"] = now.Unix()
	case "an unverified e-mail":
		c["email_verified"] = false
	case "no email_verified":
		delete(c, "email_verified")
	case "not valid yet":
		c["nbf"] = now.Add(time.Minute).Unix()
	}
	g.mu.Lock()
	kid := g.kid
	g.mu.Unlock()
	enc := func(v any) string { b, _ := json.Marshal(v); return b64(b) }
	signed := enc(map[string]string{"alg": "RS256", "kid": kid}) + "." + enc(c)
	sum := sha256.Sum256([]byte(signed))
	sig, _ := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	return signed + "." + b64(sig)
}

// clock is a fake clock: Advance runs each timer After armed, in time order.
type clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
}

type timer struct {
	at   time.Time
	f    func()
	done bool
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *clock) After(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &timer{at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return func() bool { c.mu.Lock(); defer c.mu.Unlock(); was := !t.done; t.done = true; return was }
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	end := c.now.Add(d)
	for {
		var next *timer
		for _, t := range c.timers {
			if !t.done && !t.at.After(end) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			c.now = end
			c.mu.Unlock()
			return
		}
		next.done, c.now = true, next.at
		c.mu.Unlock()
		next.f()
		c.mu.Lock()
	}
}

// waitFor waits until the code under test armed a timer due d from now.
func (c *clock) waitFor(t *testing.T, d time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		armed := slices.ContainsFunc(c.timers, func(x *timer) bool { return !x.done && x.at.Equal(c.now.Add(d)) })
		if c.mu.Unlock(); armed {
			return
		}
	}
	t.Fatalf("no timer of %s was armed", d)
}

// sender records the events sent, in the rig's log with the creates.
type sender struct {
	g    *rig
	sent []natsbus.CloudEvent
	fail map[string]error // by subject
	hold chan struct{}    // each send waits for it when set
}

func (s *sender) SendCloudEvent(_ context.Context, ce natsbus.CloudEvent) error {
	if s.hold != nil {
		<-s.hold
	}
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	subject := strings.TrimPrefix(ce.Type, "io.openova.")
	if err := s.fail[subject]; err != nil {
		return err
	}
	s.sent, s.g.log = append(s.sent, ce), append(s.g.log, "send "+subject)
	return nil
}

// data is the data of each event sent on subject, with its envelope id as @id.
func (s *sender) data(subject string) []map[string]any {
	out := []map[string]any{}
	for _, ce := range s.sent {
		if m := map[string]any{"@id": ce.ID}; ce.Type == "io.openova."+subject && json.Unmarshal(ce.Data, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// rig is the broker on fakes; the stand-in agent's tunnels arrive on conns.
type rig struct {
	b                *Broker
	c                client.WithWatch
	clk              *clock
	ev               *sender
	srv, agent, keys *httptest.Server
	conns            chan *websocket.Conn
	asked            chan string
	mu               sync.Mutex
	log              []string
	fail, agentFails error
	written          error                          // the create's answer after it was written
	kid, said        string                         // the realm key's id; the message of the last answer
	exp              time.Duration                  // a minted token's life
	fetches          atomic.Int32                   // reads of the key document
	keysWith         func(http.ResponseWriter) bool // answers a read of the key document in its place when it returns true
}

func (g *rig) set(f func()) { g.mu.Lock(); defer g.mu.Unlock(); f() }

func failing(w http.ResponseWriter) bool { w.WriteHeader(http.StatusInternalServerError); return true }

// connect is the status of GET /connect with a token of the key kid, which the key document then serves.
func (g *rig) connect(t *testing.T, kid string) int {
	g.set(func() { g.kid = kid })
	status, _, _ := g.do(t, req{method: "GET", path: "/connect", who: jane})
	return status
}

func newRig(t *testing.T, objs ...client.Object) *rig {
	t.Helper()
	g := &rig{clk: &clock{now: t0}, conns: make(chan *websocket.Conn, 4), asked: make(chan string, 4), kid: "k1", exp: time.Minute}
	g.ev = &sender{g: g, fail: map[string]error{}}
	g.keys = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		g.fetches.Add(1)
		g.mu.Lock()
		kid, with := g.kid, g.keysWith
		if g.mu.Unlock(); with != nil && with(w) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": kid, "kty": "RSA", "use": "sig", "n": b64(signer.N.Bytes()),
			"e": b64(big.NewInt(int64(signer.E)).Bytes())}}})
	}))
	g.agent = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.agentFails != nil {
			http.Error(w, "busy", http.StatusConflict)
			return
		}
		g.asked <- r.Header.Get("X-Access-Session-UID") + " " + r.URL.RawQuery
		if c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
			g.conns <- c
		}
	}))
	s := runtime.NewScheme()
	_ = accessv1.AddToScheme(s)
	g.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&accessv1.AccessSession{}, &accessv1.AccessGrant{}, &accessv1.AccessTarget{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.fail != nil {
				return g.fail
			}
			if o.GetUID() == "" {
				o.SetUID(types.UID("5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"))
			}
			g.log = append(g.log, "create")
			if err := c.Create(ctx, o, opts...); err != nil {
				return err
			}
			return g.written
		}}).Build()
	g.b = &Broker{Reader: g.c, Client: g.c, Events: g.ev, Source: "access-controller/t1.omani.works/region-a", Signals: NewSignals(), Origin: origin,
		Tokens:          &Tokens{Issuer: realmIss, Audience: gateAud, KeysURL: g.keys.URL, Client: http.DefaultClient, Now: g.clk.Now},
		BreakGlassGroup: admins, MaxPerGrant: 2, Idle: 15 * time.Minute, Now: g.clk.Now, After: g.clk.After, Page: Page(web.Files),
		DialAgent: func(ctx context.Context, s *accessv1.AccessSession, q url.Values) (*websocket.Conn, error) {
			c, resp, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(g.agent.URL, "http")+"/tunnel?"+q.Encode(),
				http.Header{"X-Access-Session-UID": {string(s.UID)}})
			if resp != nil {
				_ = resp.Body.Close()
			}
			return c, err
		}}
	g.srv = httptest.NewServer(g.b)
	t.Cleanup(func() { g.srv.Close(); g.agent.Close(); g.keys.Close() })
	return g
}

// target, grant and session build the objects of a test.
func target(ready bool) *accessv1.AccessTarget {
	t := &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "shell", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindPod, Pod: &accessv1.PodTarget{Selector: map[string]string{"app": "api"}}, Policy: accessv1.TargetPolicy{MaxDuration: "1h"}}}
	if ready {
		t.Status.Conditions = []metav1.Condition{{Type: accessv1.ConditionReady, Status: metav1.ConditionTrue}}
	}
	return t
}

func grant(name, who, phase string) *accessv1.AccessGrant {
	return &accessv1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "acme"}, Status: accessv1.AccessGrantStatus{Phase: phase},
		Spec: accessv1.AccessGrantSpec{TargetRef: accessv1.LocalRef{Name: "shell"}, Subject: accessv1.Subject{Email: who}, Reason: "Investigate batch 4417",
			Window: accessv1.Window{NotBefore: metav1.NewTime(t0.Add(-time.Hour)), NotAfter: metav1.NewTime(t0.Add(30 * time.Minute))}}}
}

func session(name, who, phase string) *accessv1.AccessSession {
	return &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "acme", UID: types.UID("uid-" + name)},
		Spec: accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: "shell"}, GrantRef: &accessv1.LocalRef{Name: "g"},
			Subject: accessv1.Subject{Email: who}, NotAfter: metav1.NewTime(t0.Add(30 * time.Minute))},
		Status: accessv1.AccessSessionStatus{Phase: phase, PodIP: "10.0.0.7"}}
}

// put stores objects with their status, in place of those of the same name.
func (g *rig) put(objs ...client.Object) {
	for _, o := range objs {
		keep := o.DeepCopyObject().(client.Object)
		_ = g.c.Delete(context.Background(), o.DeepCopyObject().(client.Object))
		_ = g.c.Create(context.Background(), o)
		keep.SetResourceVersion(o.GetResourceVersion())
		_ = g.c.Status().Update(context.Background(), keep)
	}
	g.log = nil
}

// req is one request; who "" is not through the gate (no token), bad a
// fault of the token; a tunnel is an upgrade.
type req struct {
	method, path, who, groups, origin, body, bad string
	notice                                       bool
}

// do sends r: the status, the error code of the body, and the tunnel. Each
// request also carries the identity headers the gate once set, forged: jane, a
// member of the break-glass group; they must count for nothing.
func (g *rig) do(t *testing.T, r req) (int, string, *websocket.Conn) {
	t.Helper()
	h := http.Header{HeaderFor: {"203.0.113.24, 10.0.0.1"}, "X-Forwarded-Email": {jane}, "X-Forwarded-Groups": {admins}}
	for k, v := range map[string]string{"Origin": r.origin, HeaderNotice: map[bool]string{true: "true"}[r.notice]} {
		if v != "" {
			h.Set(k, v)
		}
	}
	if r.who != "" {
		h.Set("Authorization", "Bearer "+g.mint(r.who, r.groups, r.bad))
	}
	var resp *http.Response
	var ws *websocket.Conn
	var err error
	if strings.Contains(r.path, "/tunnel") {
		ws, resp, err = (&websocket.Dialer{Subprotocols: []string{"guacamole"}}).Dial("ws"+strings.TrimPrefix(g.srv.URL, "http")+r.path, h)
	} else {
		hr, _ := http.NewRequest(r.method, g.srv.URL+r.path, strings.NewReader(r.body))
		hr.Header = h
		resp, err = (&http.Client{Timeout: 5 * time.Second}).Do(hr) // a stream served to a forged caller fails the row, not the package
	}
	if resp == nil {
		t.Fatalf("%s: %v", r.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var e struct{ Error, Message string }
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &e)
	g.mu.Lock()
	g.said = e.Message
	g.mu.Unlock()
	return resp.StatusCode, e.Error, ws
}

// TestRoutes_EveryCaller: a row per cell of the table of the public routes,
// through the real handler; only a 201 creates a session, only a 101 dials.
func TestRoutes_EveryCaller(t *testing.T) {
	open := func(body string, edit ...func(*req)) req {
		r := req{method: "POST", path: "/api/v1/sessions", who: jane, origin: origin, notice: true, body: body}
		for _, e := range edit {
			e(&r)
		}
		return r
	}
	on := func(route, who string, edit ...func(*req)) req {
		r := req{method: map[bool]string{true: "POST", false: "GET"}[route == "end"], path: "/api/v1/sessions/acme/s-1/" + route, who: who, origin: origin}
		if route == "tunnel" {
			r.path = "/api/v1/sessions/acme/s-1" + tunnelQ
		}
		for _, e := range edit {
			e(&r)
		}
		return r
	}
	noGate, member := func(r *req) { r.who = "" }, func(r *req) { r.groups = "viewers," + admins }
	from := func(o string) func(*req) { return func(r *req) { r.origin = o } }
	withGrant, glass := `{"namespace":"acme","grant":"g"}`, `{"namespace":"acme","target":"shell","breakGlassReason":"the database is down"}`
	put := func(objs ...client.Object) func(*rig) { return func(g *rig) { g.put(objs...) } }
	glassSession := func() client.Object {
		s := session("s-1", jane, accessv1.PhaseActive)
		s.Spec.GrantRef, s.Spec.BreakGlass = nil, &accessv1.BreakGlass{Reason: "the database is down"}
		return s
	}
	forbidden := func() client.Object {
		tg, no := target(true), false
		tg.Spec.Policy.BreakGlass.Allowed = &no
		return tg
	}
	bad := func(fault string) func(*req) { return func(r *req) { r.bad = fault } }
	// says is the sentence of a 401 for each fault of the token.
	says := map[string]string{"": "carries no token", "another key": "signature is not the realm's", "another issuer": "was issued by",
		"another audience": "is not for", "expired": "the sign-in expired at", "not valid yet": "is valid only from",
		"an unverified e-mail": "e-mail is not verified", "no email_verified": "e-mail is not verified"}
	rows := []struct {
		name   string
		r      req
		setup  func(*rig)
		status int
		code   string
	}{
		{"the page", req{method: "GET", path: "/connect?namespace=acme&grant=g", who: jane}, nil, 200, ""},
		{"the page, not through the gate", req{method: "GET", path: "/connect"}, nil, 401, "not-signed-in"},
		{"the page, from another site", req{method: "GET", path: "/connect", who: jane, origin: "https://evil.example"}, nil, 403, "origin-not-allowed"},
		{"open, not through the gate", open(withGrant, noGate), nil, 401, "not-signed-in"},
		{"open, a token signed by another key", open(withGrant, bad("another key")), nil, 401, "not-signed-in"},
		{"open, a token of another issuer", open(withGrant, bad("another issuer")), nil, 401, "not-signed-in"},
		{"open, a token for another audience", open(withGrant, bad("another audience")), nil, 401, "not-signed-in"},
		{"open, an expired token", open(withGrant, bad("expired")), nil, 401, "not-signed-in"},
		{"open, a token not valid yet", open(withGrant, bad("not valid yet")), nil, 401, "not-signed-in"},
		{"open, a token whose e-mail is not verified", open(withGrant, bad("an unverified e-mail")), nil, 401, "not-signed-in"},
		{"open, a token without email_verified", open(withGrant, bad("no email_verified")), nil, 401, "not-signed-in"},
		{"open, the realm's keys unreadable", open(withGrant), func(g *rig) { g.keys.Close() }, 503, "keys-unavailable"},
		{"open, from another site", open(withGrant, from("https://evil.example")), nil, 403, "origin-not-allowed"},
		{"open, no Origin", open(withGrant, from("")), nil, 403, "origin-not-allowed"},
		{"open, a grant and a break-glass reason", open(`{"namespace":"acme","grant":"g","breakGlassReason":"the database is down"}`), nil, 400, "bad-body"},
		{"open, neither grant nor target", open(`{"namespace":"acme"}`), nil, 400, "bad-body"},
		{"open, an unknown field", open(`{"namespace":"acme","grant":"g","subject":"omar.said@example.org"}`), nil, 400, "bad-body"},
		{"open, one session open and one ended", open(withGrant), put(session("s-1", jane, accessv1.PhaseActive), session("s-2", jane, accessv1.PhaseClosed)), 201, ""},
		{"break-glass, not through the gate", open(glass, member, noGate), nil, 401, "not-signed-in"},
		{"break-glass, not a member", open(glass), nil, 403, "break-glass-not-allowed"},
		{"break-glass, a reason of 9 characters", open(`{"namespace":"acme","target":"shell","breakGlassReason":" 123456789 "}`, member), nil, 400, "break-glass-reason"},
		{"break-glass, the target forbids it", open(glass, member), put(forbidden()), 403, "break-glass-not-allowed"},
		{"break-glass", open(glass, member), nil, 201, ""},
		{"events, not through the gate", on("events", ""), nil, 401, "not-signed-in"},
		{"events, another person's session", on("events", omar), nil, 403, "not-subject"},
		{"events, no such session", on("events", jane, func(r *req) { r.path = strings.Replace(r.path, "s-1", "s-9", 1) }), nil, 404, "not-found"},
		{"events, an ended session", on("events", jane), put(session("s-1", jane, accessv1.PhaseClosed)), 200, ""},
		{"tunnel, not through the gate", on("tunnel", ""), nil, 401, "not-signed-in"},
		{"tunnel, an expired token", on("tunnel", jane, bad("expired")), nil, 401, "not-signed-in"},
		{"tunnel, the target deleted", on("tunnel", jane), func(g *rig) { _ = g.c.Delete(context.Background(), target(true)) }, 403, "target-deleted"},
		{"tunnel, a break-glass session, its target no longer allows it", on("tunnel", jane, member), put(forbidden(), glassSession()), 403, "break-glass-not-allowed"},
		{"tunnel, from another site", on("tunnel", jane, from("https://evil.example")), nil, 403, "origin-not-allowed"},
		{"tunnel, from a site whose name starts with the broker's", on("tunnel", jane, from(origin+".evil.example")), nil, 403, "origin-not-allowed"},
		{"tunnel, from the broker's host over http", on("tunnel", jane, from("http://guacamole.t1.omani.works")), nil, 403, "origin-not-allowed"},
		{"tunnel, no Origin", on("tunnel", jane, from("")), nil, 403, "origin-not-allowed"},
		{"tunnel, another person's session, a member of the break-glass group", on("tunnel", omar, member), nil, 403, "not-subject"},
		{"tunnel, no such session", on("tunnel", jane, func(r *req) { r.path = strings.Replace(r.path, "s-1", "s-9", 1) }), nil, 404, "not-found"},
		{"tunnel, a reconnect after the end", on("tunnel", jane), put(session("s-1", jane, accessv1.PhaseClosed)), 410, "closed"},
		{"tunnel, the session Closing", on("tunnel", jane), put(session("s-1", jane, accessv1.PhaseClosing)), 410, "closed"},
		{"tunnel, a break-glass session, the caller no longer a member", on("tunnel", jane), put(glassSession()), 403, "break-glass-not-allowed"},
		{"tunnel, the agent refuses", on("tunnel", jane), func(g *rig) { g.agentFails = errors.New("busy") }, 502, "agent-unavailable"},
		{"end, not through the gate", on("end", ""), nil, 401, "not-signed-in"},
		{"end, no Origin", on("end", jane, from("")), nil, 403, "origin-not-allowed"},
		{"end, another person's session", on("end", omar), nil, 403, "not-subject"},
		{"end, another person's session, a member of the break-glass group", on("end", omar, member), nil, 202, ""},
		{"end, an ended session", on("end", jane), put(session("s-1", jane, accessv1.PhaseClosed)), 202, ""},
		{"end", on("end", jane), nil, 202, ""},
	}
	for _, row := range rows {
		g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
		if row.setup != nil {
			row.setup(g)
		}
		status, code, ws := g.do(t, row.r)
		if ws != nil {
			_ = ws.Close()
		}
		if status != row.status || code != row.code || status == 401 && !strings.HasPrefix(g.said, "the request did not come through the sign-on gate: ") ||
			status == 401 && !strings.Contains(g.said, says[row.r.bad]) {
			t.Errorf("%s: %d %q %q, want %d %q", row.name, status, code, g.said, row.status, row.code)
		}
		if created := slices.Contains(g.log, "create"); created != (row.status == 201) || (len(g.asked) > 0) != (row.status == 101) {
			t.Errorf("%s: a session was created: %v; the agent was dialed: %d", row.name, created, len(g.asked))
		}
	}
}

// TestTokens_KeysReadAgain: a token of a key the cache lacks reads the key
// document again, at most once each keysEvery.
func TestTokens_KeysReadAgain(t *testing.T) {
	g := newRig(t)
	got := []int{g.connect(t, "k1"), g.connect(t, "k2")}
	g.clk.Advance(keysEvery)
	if got = append(got, g.connect(t, "k2")); fmt.Sprint(got, g.fetches.Load()) != "[200 401 200] 2" {
		t.Fatalf("the answers %v, the key document read %d times", got, g.fetches.Load())
	}
}

// TestTokens_KeysTooLarge (a): a key document of 64 MiB is refused, 503 with the reason, its reading
// stopped past 1 MiB: the issuer cannot write it all.
func TestTokens_KeysTooLarge(t *testing.T) {
	g, sent, doc := newRig(t), atomic.Int64{}, io.LimitReader(rand.Reader, 64<<20)
	pad := func(w http.ResponseWriter) bool { n, _ := io.Copy(w, doc); sent.Store(n); return true }
	g.set(func() { g.keysWith = pad })
	if status := g.connect(t, "k1"); status != 503 || !strings.Contains(g.said, "larger than 1048576 bytes, so it is refused") || sent.Load() == 64<<20 {
		t.Fatalf("%d %q, %d bytes sent", status, g.said, sent.Load())
	}
}

// TestTokens_KeysFailing (b): with the issuer answering 500, fifty tokens of unknown keys read the key
// document once, fifty more once again after keysEvery; each is answered 503.
func TestTokens_KeysFailing(t *testing.T) {
	g, got := newRig(t), map[int]int{}
	g.set(func() { g.keysWith = failing })
	for i := range 100 {
		if i == 50 {
			g.clk.Advance(keysEvery)
		}
		got[g.connect(t, fmt.Sprint("unknown-", i))]++
	}
	if fmt.Sprint(got, g.fetches.Load()) != "map[503:100] 2" {
		t.Fatalf("the answers %v, the key document read %d times", got, g.fetches.Load())
	}
}

// TestTokens_KeysReadShared (c): a read in flight holds no token whose key is cached; the eleven tokens
// that need it share its one result.
func TestTokens_KeysReadShared(t *testing.T) {
	g, in, out, errs := newRig(t), make(chan bool, 11), make(chan bool), make(chan error, 11)
	token := func() func() error {
		r := httptest.NewRequest("GET", "/connect", nil)
		r.Header.Set("Authorization", "Bearer "+g.mint(jane, "", ""))
		return func() error { _, err := g.b.Tokens.Verify(r); return err }
	}
	k1 := token()
	warm := k1() // the cache holds k1
	g.set(func() { g.kid = "k2" })
	k2 := token()
	g.clk.Advance(keysEvery)
	hold := func(http.ResponseWriter) bool { in <- true; <-out; return false }
	g.set(func() { g.keysWith = hold })
	for range 11 {
		go func() { errs <- k2() }()
	}
	<-in
	held := time.AfterFunc(2*time.Second, func() { close(out) })
	if err := errors.Join(warm, k1()); err != nil || !held.Stop() {
		t.Fatalf("a token of a cached key waited for the read in flight: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // the other ten reach the read in flight
	close(out)
	var err error
	for range 11 {
		err = errors.Join(err, <-errs)
	}
	if err != nil || g.fetches.Load() != 2 {
		t.Fatalf("%v; the key document read %d times", err, g.fetches.Load())
	}
}

// TestTokens_KeysStale (d): while the issuer answers 500, a cached key verifies until keysStale after the
// last good read and an unknown one is 503; from keysStale every token is 503.
func TestTokens_KeysStale(t *testing.T) {
	g := newRig(t)
	got := []int{g.connect(t, "k1")}
	g.set(func() { g.keysWith = failing })
	g.clk.Advance(keysFor)
	got = append(got, g.connect(t, "k1"), g.connect(t, "k2"))
	g.clk.Advance(keysStale - keysFor - time.Second)
	got = append(got, g.connect(t, "k1"))
	g.clk.Advance(time.Second)
	if got = append(got, g.connect(t, "k1")); fmt.Sprint(got) != "[200 200 503 200 503]" {
		t.Fatalf("the answers %v", got)
	}
}

// TestVendoredLibrary: each vendored file has the SHA-256 the sums file holds.
func TestVendoredLibrary(t *testing.T) {
	sums, _ := web.Files.ReadFile("guacamole-common-js.sha256")
	for i, name := range []string{"all.min.js", "LICENSE", "NOTICE"} {
		b, err := web.Files.ReadFile("guacamole-common-js/" + name)
		if line := fmt.Sprintf("%x  guacamole-common-js/%s", sha256.Sum256(b), name); err != nil || strings.Split(string(sums), "\n")[i] != line {
			t.Errorf("%s: %v, not the line %q of the sums", name, err, line)
		}
	}
}
