package collections

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// decisionSchemaPath is the payload schema of catalyst.entitlement.decision.v1
// in contract C3, from this package's folder. The receiver's test reads the
// same file.
const decisionSchemaPath = "../../../../docs/contracts/C3-entitlement-decision-v1.schema.json"

// decisionSchema compiles the payload schema, with formats asserted.
func decisionSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile(decisionSchemaPath)
	if err != nil {
		t.Fatalf("the payload schema of contract C3 cannot be read: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.Draft, c.AssertFormat = jsonschema.Draft2020, true
	if err := c.AddResource("decision.json", bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("decision.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// validData fails the test unless data is a valid payload of the event.
func validData(t *testing.T, s *jsonschema.Schema, data []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("the data %s is no JSON object: %v", data, err)
	}
	if err := s.Validate(v); err != nil {
		t.Fatalf("the data %s does not validate against %s: %v", data, decisionSchemaPath, err)
	}
	return v
}

// natsServer runs a NATS server with JetStream inside the test, with the
// stream CATALYST_ORG over catalyst.>, as the platform's chart declares it.
func natsServer(t *testing.T) string {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		srv.Shutdown()
		t.Fatal("test server: not ready after 10 s")
	}
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	url := "nats://" + srv.Addr().(*net.TCPAddr).String()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "CATALYST_ORG", Subjects: []string{"catalyst.>"}, Storage: jetstream.FileStorage}); err != nil {
		t.Fatal(err)
	}
	return url
}

// streamMessages returns the subject, Nats-Msg-Id and body of every message
// of CATALYST_ORG, in stream order.
func streamMessages(t *testing.T, url string) [][3]string {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := js.Stream(ctx, "CATALYST_ORG")
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out [][3]string
	for seq := info.State.FirstSeq; seq > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, [3]string{m.Subject, m.Header.Get(jetstream.MsgIDHeader), string(m.Data)})
	}
	return out
}

// receiver is a stand-in sovereign-admin API: it records each request's
// path and body, and makes the first `slow` requests outlast the client's
// timeout after it has read them (the request arrived, the answer did not).
type receiver struct {
	mu   sync.Mutex
	got  [][2]string
	slow int
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.got = append(r.got, [2]string{req.URL.Path, string(b)})
	slow := len(r.got) <= r.slow
	r.mu.Unlock()
	if slow {
		time.Sleep(time.Second)
	}
	w.WriteHeader(http.StatusOK)
}

func (r *receiver) requests() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]string{}, r.got...)
}

// outboxRows counts the rows of event_outbox.
func outboxRows(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(context.Background(), `SELECT count(*) FROM event_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// transportOrg opens the store with the Organization customer acme.
func transportOrg(t *testing.T) (*store.Store, store.Customer) {
	t.Helper()
	st := testdb.Open(t)
	c, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "ap@acme.example", Kind: "organization", OrgSlug: "acme", Commercial: postpaid()})
	if err != nil {
		t.Fatal(err)
	}
	return st, c
}

const overdue = "Invoice INV-2026-000131 is 30 days overdue"

// ENFORCEMENT_TRANSPORT=events: a suspend writes one decision and one event,
// calls no platform API although one is configured, and the relay publishes
// one message whose id is the decision's and whose data validates against
// the schema of contract C3.
func TestIntegrationSuspendOverEventsPublishesOneDecision(t *testing.T) {
	st, c := transportOrg(t)
	schema := decisionSchema(t)
	rec := &receiver{}
	api := httptest.NewServer(rec)
	defer api.Close()
	url := natsServer(t)
	client, _ := platform.Choose(platform.Wiring{Transport: platform.TransportEvents, BusOn: true, HTTP: platform.NewHTTP(api.URL, "", ""), Decisions: st})
	enf := &Enforcer{Store: st, Platform: client}
	ctx := context.Background()
	if _, err := enf.Suspend(ctx, c.ID, overdue, store.SuspendSourceCollections, "system"); err != nil {
		t.Fatal(err)
	}
	decisions, err := st.DecisionsOf(ctx, "acme")
	if err != nil || len(decisions) != 1 || decisions[0].Decision != store.DecisionSuspend {
		t.Fatalf("decisions %+v %v; want one suspend", decisions, err)
	}
	if n := outboxRows(t, st); n != 1 {
		t.Fatalf("event_outbox holds %d rows, want 1", n)
	}
	if got, err := st.GetCustomer(ctx, store.OperatorScope, c.ID); err != nil || got.PlatformSuspendedAt == nil {
		t.Fatalf("the customer is not suspended at the platform: %+v %v", got, err)
	}

	b, err := bus.Connect(ctx, bus.Config{URL: url, Source: "chargeback/t01.omani.works"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	relayCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); (&bus.Relay{Store: st, Bus: b, Poll: 50 * time.Millisecond}).Run(relayCtx) }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		due, err := st.DueEvents(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(due) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay did not publish the decision within 15 s: %+v", due)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	<-done
	msgs := streamMessages(t, url)
	if len(msgs) != 1 || msgs[0][0] != store.EntitlementDecisionSubject || msgs[0][1] != decisions[0].ID {
		t.Fatalf("stream messages %v; want one on %s with Nats-Msg-Id %s", msgs, store.EntitlementDecisionSubject, decisions[0].ID)
	}
	ev, err := bus.Decode([]byte(msgs[0][2]))
	if err != nil {
		t.Fatal(err)
	}
	data := validData(t, schema, ev.Data)
	if ev.ID != decisions[0].ID || ev.Subject != "acme" || ev.Type != "io.openova."+store.EntitlementDecisionSubject ||
		data["decisionId"] != decisions[0].ID || data["sequence"] != float64(decisions[0].Sequence) || data["organization"] != "acme" ||
		data["decision"] != "suspend" || data["reason"] != overdue {
		t.Fatalf("the event %+v with data %v; want the decision %+v about acme", ev, data, decisions[0])
	}
	if n := len(rec.requests()); n != 0 {
		t.Fatalf("the platform API got %d requests; a published decision is never also sent", n)
	}
}

// ENFORCEMENT_TRANSPORT=http (the default): a suspend writes one decision and
// no event, also with the bus on, and makes one call whose body carries the
// decision's id and sequence. The call times out after it arrived; the next
// pass sends the same decision again, so the receiver can apply it once.
func TestIntegrationSuspendOverHTTPSendsTheDecisionAndPublishesNothing(t *testing.T) {
	st, c := transportOrg(t)
	schema := decisionSchema(t)
	rec := &receiver{slow: 1}
	api := httptest.NewServer(rec)
	defer api.Close()
	h := platform.NewHTTP(api.URL, "", "")
	h.Client = &http.Client{Timeout: 300 * time.Millisecond}
	client, _ := platform.Choose(platform.Wiring{Transport: platform.TransportHTTP, BusOn: true, HTTP: h, Decisions: st})
	enf := &Enforcer{Store: st, Platform: client}
	ctx := context.Background()
	if _, err := enf.Suspend(ctx, c.ID, overdue, store.SuspendSourceCollections, "system"); err == nil {
		t.Fatal("the first call timed out and was reported done")
	}
	if _, err := enf.Suspend(ctx, c.ID, overdue+" (31 days)", store.SuspendSourceCollections, "system"); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	decisions, err := st.DecisionsOf(ctx, "acme")
	if err != nil || len(decisions) != 1 || decisions[0].Decision != store.DecisionSuspend || decisions[0].Reason != overdue {
		t.Fatalf("decisions %+v %v; want the one suspend of the first attempt", decisions, err)
	}
	if n := outboxRows(t, st); n != 0 {
		t.Fatalf("event_outbox holds %d rows, want 0: a decision sent over HTTP is never published", n)
	}
	reqs := rec.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2 (the attempt and the retry)", len(reqs))
	}
	for i, r := range reqs {
		var body map[string]any
		if err := json.Unmarshal([]byte(r[1]), &body); err != nil {
			t.Fatal(err)
		}
		if r[0] != "/api/v1/internal/organizations/acme/suspend" || body["decisionId"] != decisions[0].ID || body["sequence"] != float64(decisions[0].Sequence) {
			t.Fatalf("request %d = %s %s; want the decision %s, sequence %d", i, r[0], r[1], decisions[0].ID, decisions[0].Sequence)
		}
		// The body plus the Organization and the decision of its path is
		// the event the decision would have been on the bus.
		body["organization"], body["decision"] = "acme", strings.TrimPrefix(r[0], "/api/v1/internal/organizations/acme/")
		event, _ := json.Marshal(body)
		validData(t, schema, event)
	}
	if got, err := st.GetCustomer(ctx, store.OperatorScope, c.ID); err != nil || got.PlatformSuspendedAt == nil {
		t.Fatalf("the customer is not suspended at the platform after the retry: %+v %v", got, err)
	}
}
