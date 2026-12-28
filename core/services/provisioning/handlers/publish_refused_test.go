// publish_refused_test.go — what happens to an event of this service when the
// broker does not accept it. The broker is a real NATS server in the test
// process; it refuses a publish because its stream is full.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/services/shared/events"
)

// testBroker is a NATS server with the Organization stream.
type testBroker struct {
	t    *testing.T
	url  string
	js   jetstream.JetStream
	pub  *events.MultiPublisher
	conf jetstream.StreamConfig
}

func startBroker(t *testing.T) *testBroker {
	t.Helper()
	s, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("the NATS server did not start")
	}
	b := &testBroker{t: t, url: (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.Addr().(*net.TCPAddr).Port}).String()}
	nc, err := nats.Connect(b.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	if b.js, err = jetstream.New(nc); err != nil {
		t.Fatal(err)
	}
	b.conf = jetstream.StreamConfig{
		Name: events.StreamCatalystOrg, Subjects: []string{"catalyst.>"},
		Storage: jetstream.MemoryStorage, Discard: jetstream.DiscardNew, MaxMsgs: -1,
	}
	if _, err = b.js.CreateStream(context.Background(), b.conf); err != nil {
		t.Fatal(err)
	}
	if b.pub, err = events.NewMultiPublisher(b.connect()); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *testBroker) connect() *events.NATSConn {
	b.t.Helper()
	c, err := events.ConnectNATS(b.url)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(c.Close)
	return c
}

// refuse makes the broker refuse every further publish: the stream is full with
// what it holds. accept ends that.
func (b *testBroker) refuse() {
	b.t.Helper()
	held := 0
	for _, n := range b.stored() {
		held += n
	}
	b.limit(int64(held))
}
func (b *testBroker) accept() { b.limit(-1) }

func (b *testBroker) limit(n int64) {
	b.t.Helper()
	b.conf.MaxMsgs = n
	if _, err := b.js.UpdateStream(context.Background(), b.conf); err != nil {
		b.t.Fatal(err)
	}
}

func (b *testBroker) send(id, eventType, tenantID string, data any) {
	b.t.Helper()
	e, err := events.NewEvent(eventType, "test", tenantID, data)
	if err != nil {
		b.t.Fatal(err)
	}
	e.ID = id
	if err := b.pub.Publish(context.Background(), "", e); err != nil {
		b.t.Fatal(err)
	}
}

// stored counts the events the stream holds, by "type tenant".
func (b *testBroker) stored() map[string]int {
	b.t.Helper()
	s, err := b.js.Stream(context.Background(), events.StreamCatalystOrg)
	if err != nil {
		b.t.Fatal(err)
	}
	out := map[string]int{}
	for seq := uint64(1); seq <= s.CachedInfo().State.LastSeq; seq++ {
		msg, err := s.GetMsg(context.Background(), seq)
		if err != nil {
			b.t.Fatal(err)
		}
		var e events.Event
		if err := json.Unmarshal(msg.Data, &e); err != nil {
			b.t.Fatal(err)
		}
		out[e.Type+" "+e.TenantID]++
	}
	return out
}

func (b *testBroker) subscriber(group string, types ...string) *events.MultiSubscriber {
	b.t.Helper()
	s, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{
		NATS: b.connect(), Group: group, EventTypes: types,
		StreamName: events.StreamCatalystOrg, StreamSubjects: []string{"catalyst.>"},
	})
	if err != nil {
		b.t.Fatal(err)
	}
	return s
}

// watchedSubscriber notes what the consumer returned for each delivery: nil
// acknowledges the event, an error does not.
type watchedSubscriber struct {
	events.BrokerSubscriber
	mu       sync.Mutex
	returned map[string][]error
}

func (w *watchedSubscriber) Subscribe(ctx context.Context, handle func(*events.Event) error) error {
	return w.BrokerSubscriber.Subscribe(ctx, func(e *events.Event) error {
		err := handle(e)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.returned[e.ID] = append(w.returned[e.ID], err)
		return err
	})
}

func (w *watchedSubscriber) of(id string) []error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]error(nil), w.returned[id]...)
}

// consume runs the service's consumer on the broker until the test ends.
func (b *testBroker) consume(h *Handler) *watchedSubscriber {
	b.t.Helper()
	w := &watchedSubscriber{
		BrokerSubscriber: b.subscriber("provisioning", "tenant.created", "tenant.deleted", "order.placed"),
		returned:         map[string][]error{},
	}
	b.run(func(ctx context.Context) { _ = h.StartConsumer(ctx, w) })
	return w
}

func (b *testBroker) run(f func(context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f(ctx) }()
	b.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			b.t.Error("a consumer did not end")
		}
	})
}

// organizationRecords is the tenant service's side: it holds the record of an
// Organization until provision.tenant_removed arrives.
type organizationRecords struct {
	mu   sync.Mutex
	held map[string]bool
}

func (b *testBroker) tenantService(ids ...string) *organizationRecords {
	r := &organizationRecords{held: map[string]bool{}}
	for _, id := range ids {
		r.held[id] = true
	}
	sub := b.subscriber("tenant", "provision.tenant_removed")
	b.run(func(ctx context.Context) {
		_ = sub.Subscribe(ctx, func(e *events.Event) error {
			var d struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return err
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.held, d.ID)
			return nil
		})
	})
	return r
}

func (r *organizationRecords) has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held[id]
}

// organizationsFake is catalyst-api with a memory: what exists is not created
// twice, what is gone is not removed twice, and a removal that names another
// tenant than the one that holds the slug removes nothing. The slug "refused"
// is refused.
type organizationsFake struct {
	mu       sync.Mutex
	exists   map[string]string // the tenant that holds each slug
	created  int
	removed  int
	requests int
}

func (f *organizationsFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Method == http.MethodDelete {
		slug := strings.TrimPrefix(r.URL.Path, internalOrganizationsPath+"/")
		holder, held := f.exists[slug]
		if q := r.URL.Query(); !held || q.Has("tenant") && q.Get("tenant") != holder {
			_, _ = io.WriteString(w, `{"status":"absent"}`)
			return
		}
		delete(f.exists, slug)
		f.removed++
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var body struct {
		Slug     string `json:"slug"`
		TenantID string `json:"tenantID"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case body.Slug == "refused":
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":"plan-unknown"}`)
	case f.exists[body.Slug] != "":
		_, _ = io.WriteString(w, `{"status":"already-accepted"}`)
	default:
		f.exists[body.Slug] = body.TenantID
		f.created++
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"status":"committed","complete":true}`)
	}
}

func (f *organizationsFake) counts() (created, removed, requests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created, f.removed, f.requests
}

// organizationsRig: existing holds the tenant of each slug that is taken.
func organizationsRig(t *testing.T, b *testBroker, existing map[string]string) (*Handler, *organizationsFake) {
	t.Helper()
	clearK8sEnv(t)
	api := &organizationsFake{exists: map[string]string{}}
	for slug, tenant := range existing {
		api.exists[slug] = tenant
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err := events.NewMultiPublisher(b.connect())
	if err != nil {
		t.Fatal(err)
	}
	return withOutbox(&Handler{
		Producer: pub, AppsParentDomain: "example.test", SovereignFQDN: "sovereign.example.test",
		OrganizationAPI: &OrganizationAPI{URL: srv.URL, TokenFile: token}, Jobs: newMemJobs(),
	}), api
}

// eventually waits for ok and says whether it came.
func eventually(limit time.Duration, ok func() bool) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); <-time.After(20 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}

// TestPublishRefused_TheAnswerIsKeptAndLeavesOnce — every event that is
// answered with an event: while the broker refuses the answer it is stored
// under the incoming event's id, the incoming event does its work once and is
// acknowledged, and when the broker accepts again the answer leaves once. The
// removed Organization's record in the tenant service is then gone.
func TestPublishRefused_TheAnswerIsKeptAndLeavesOnce(t *testing.T) {
	b := startBroker(t)
	h, api := organizationsRig(t, b, map[string]string{"acme": "org-removed"})
	records := b.tenantService("org-removed")

	accepted, refused := orderPayload, orderPayload
	accepted.ID, accepted.Slug = "org-new", "globex"
	refused.ID, refused.Slug = "org-refused", "refused"
	b.send("e-removed", "tenant.deleted", "org-removed", map[string]string{"id": "org-removed", "slug": "acme"})
	b.send("e-subdomain", "order.placed", "org-subdomain", map[string]string{
		"tenant_id": "org-subdomain", "order_id": "o-1", "subdomain": "Not a name",
	})
	b.send("e-malformed", "tenant.created", "org-malformed", "not an object")
	b.send("e-new", "tenant.created", "org-new", accepted)
	b.send("e-refused", "tenant.created", "org-refused", refused)
	answers := map[string]string{
		"e-removed":   "provision.tenant_removed org-removed",
		"e-subdomain": "provision.tenant_failed org-subdomain",
		"e-malformed": "provision.org_create_failed org-malformed",
		"e-new":       "provision.org_created org-new",
		"e-refused":   "provision.org_create_failed org-refused",
	}

	b.refuse()
	seen := b.consume(h)
	for id := range answers {
		if !eventually(15*time.Second, func() bool { return len(seen.of(id)) > 0 }) {
			t.Fatalf("%s was never delivered", id)
		}
		if err := seen.of(id)[0]; err != nil {
			t.Errorf("%s: %v, want it done with its answer stored", id, err)
		}
	}
	if left, err := h.Outbox.ListOutgoing(context.Background(), ""); err != nil || len(left) != len(answers) {
		t.Errorf("%d answers are stored (%v), want %d", len(left), err, len(answers))
	}
	if !records.has("org-removed") {
		t.Fatal("the record went before the removal was announced")
	}

	b.run(h.RunSender)
	b.accept()
	for id, answer := range answers {
		if !eventually(12*time.Second, func() bool { return b.stored()[answer] > 0 }) {
			t.Errorf("%s: %q never left", id, answer)
		}
	}
	if !eventually(5*time.Second, func() bool { return !records.has("org-removed") }) {
		t.Error("the removed Organization's record is still in the tenant service")
	}
	stored := b.stored()
	for id, answer := range answers {
		if stored[answer] != 1 {
			t.Errorf("%s: %q is in the stream %d times, want 1", id, answer, stored[answer])
		}
	}
	if created, removed, requests := api.counts(); created != 1 || removed != 1 || requests != 3 {
		t.Errorf("created %d, removed %d Organizations in %d requests, want 1 and 1 in 3", created, removed, requests)
	}
}

// logLines collects what the service logs.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// with returns the first ERROR line that holds every one of parts.
func (l *logLines) with(parts ...string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
next:
	for _, line := range strings.Split(l.buf.String(), "\n") {
		if !strings.Contains(line, `"level":"ERROR"`) {
			continue
		}
		for _, part := range parts {
			if !strings.Contains(line, part) {
				continue next
			}
		}
		return line
	}
	return ""
}

func captureLog(t *testing.T) *logLines {
	t.Helper()
	l, old := &logLines{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

// TestPublishRefused_PastTheLastDelivery — the broker refuses for longer than
// the redeliveries of an event last, and nothing but the service's own store
// brings the answer back: it still leaves, and the ERROR line meanwhile names
// the event, its type and its Organization.
func TestPublishRefused_PastTheLastDelivery(t *testing.T) {
	t.Setenv("EVENTS_NATS_MAX_DELIVER", "2")
	lines := captureLog(t)
	b := startBroker(t)
	h, api := organizationsRig(t, b, map[string]string{"acme": "org-removed"})
	records := b.tenantService("org-removed")
	b.send("e-first", "tenant.deleted", "org-removed", map[string]string{"id": "org-removed", "slug": "acme"})

	b.refuse()
	b.run(h.RunSender)
	b.consume(h)
	refused := func() bool {
		return lines.with("an outgoing event is not delivered yet", "provision.tenant_removed", "org-removed", `"event_id":`) != ""
	}
	if !eventually(15*time.Second, refused) {
		t.Error("no ERROR line names the answer that waits")
	}
	<-time.After(12 * time.Second) // longer than both deliveries
	if !records.has("org-removed") || b.stored()["provision.tenant_removed org-removed"] != 0 {
		t.Fatal("the removal was announced although the broker refused it")
	}
	b.accept()
	if !eventually(30*time.Second, func() bool { return !records.has("org-removed") }) {
		t.Error("the record is still in the tenant service: the answer never left")
	}
	if _, removed, _ := api.counts(); removed != 1 {
		t.Errorf("the Organization was removed %d times, want 1", removed)
	}
}

// refusingPublisher refuses the next `refusals` events, then records.
type refusingPublisher struct {
	recordingPublisher
	left     sync.Mutex
	refusals int
}

func (p *refusingPublisher) Publish(ctx context.Context, topic string, e *events.Event) error {
	p.left.Lock()
	refuse := p.refusals > 0
	if refuse {
		p.refusals--
	}
	p.left.Unlock()
	if refuse {
		return errors.New("the broker refuses")
	}
	return p.recordingPublisher.Publish(ctx, topic, e)
}

// arrivesOnce waits for the event and checks that it came exactly once.
func (p *refusingPublisher) arrivesOnce(t *testing.T, eventType string) {
	t.Helper()
	eventually(8*time.Second, func() bool { return p.byType(eventType) != nil })
	n := 0
	for _, e := range p.events() {
		if e.Type == eventType {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%s arrived %d times, want 1", eventType, n)
	}
}

// TestPublishRefused_ARefusedChangeIsStillReported — a day-2 change that
// catalyst-api refuses ends its Job; the failure is still announced when the
// broker refused it at first, and a second delivery announces nothing more.
func TestPublishRefused_ARefusedChangeIsStillReported(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusUnprocessableEntity, `{"error":"blueprint-schema"}`})
	pub := &refusingPublisher{refusals: 1}
	r.h.Producer = pub
	if err := r.deliver("k-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.deliver("k-1"); err != nil {
		t.Fatal(err)
	}
	runSender(t, r.h)
	pub.arrivesOnce(t, "provision.app_failed")
	if j := r.jobs.get("k-1"); j == nil || j.Status != "failed" {
		t.Errorf("the Job is %+v, want failed", j)
	}
}

// TestPublishRefused_ARefusedApplicationIsStillReported — the same for an
// Application that catalyst-api refuses while it creates the Organization.
func TestPublishRefused_ARefusedApplicationIsStillReported(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusCreated, refusedAnswer)
	h.Jobs = newMemJobs()
	pub := &refusingPublisher{refusals: 1}
	h.Producer = pub
	event := tenantCreatedEvent(t, orderPayload)
	for range 2 {
		if err := h.handleTenantCreated(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	runSender(t, h)
	pub.arrivesOnce(t, "provision.app_failed")
}
