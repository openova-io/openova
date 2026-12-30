package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The engine's consumer of the model gateway's usage events (BSS-131) over a
// real NATS server and the test database: it resumes at its last
// acknowledged event after a restart, and two copies of the engine on the
// one durable consumer book every event once.

const gatewaySource = "model-gateway/t99.omani.works/r1"

type usageBus struct {
	t   *testing.T
	ctx context.Context
	srv *server.Server
	st  *store.Store
	js  jetstream.JetStream
	pub *bus.Bus
	cfg config.Config
}

func newUsageBus(t *testing.T) *usageBus {
	t.Helper()
	st := testdb.Open(t)
	ctx := context.Background()
	c, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "admin@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.UpsertSource(ctx, c.ID, store.SourceKindOrg, "", "acme"); err != nil {
		t.Fatal(err)
	}
	srv := busServer(t)
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := bus.Connect(ctx, bus.Config{URL: srv.ClientURL(), Source: gatewaySource})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	return &usageBus{t: t, ctx: ctx, srv: srv, st: st, js: js, pub: pub,
		cfg: config.Config{NATSURL: srv.ClientURL(), EventSource: "chargeback/t99.omani.works"}}
}

// usageData is the data of one call: 1000 input tokens an hour ago.
func usageData() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"organization":"acme","resource":{"kind":"llm-model","id":"agent-default"},"occurredAt":%q,"measures":[{"meter":"llm.tokens.input","quantity":1000}]}`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)))
}

// publish sends the events n0..n1-1 the way the gateway's meter does.
func (u *usageBus) publish(n0, n1 int) {
	u.t.Helper()
	for i := n0; i < n1; i++ {
		if err := u.pub.Publish(u.ctx, openova.ModelUsageSubject, usageID(i), "acme", time.Now(), usageData()); err != nil {
			u.t.Fatal(err)
		}
	}
}

func usageID(i int) string { return fmt.Sprintf("01JBUS00000000000000000%03d", i) }

// republish puts the events n0..n1-1 on the stream a second time as new
// messages (no Nats-Msg-Id, so the stream keeps them): the redelivery a
// gateway that retried its publish makes.
func (u *usageBus) republish(n0, n1 int) {
	u.t.Helper()
	for i := n0; i < n1; i++ {
		body, err := json.Marshal(bus.CloudEvent{SpecVersion: "1.0", ID: usageID(i), Type: "io.openova." + openova.ModelUsageSubject, Source: gatewaySource,
			Subject: "acme", Time: time.Now().UTC(), DataContentType: "application/json", Data: usageData()})
		if err != nil {
			u.t.Fatal(err)
		}
		if _, err := u.js.Publish(u.ctx, openova.ModelUsageSubject, body); err != nil {
			u.t.Fatal(err)
		}
	}
}

// acked waits until the durable consumer has every one of n stream
// messages acknowledged.
func (u *usageBus) acked(n uint64) *jetstream.ConsumerInfo {
	u.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var in *jetstream.ConsumerInfo
		if c, err := u.js.Consumer(u.ctx, "CATALYST_TEST", openova.ModelUsageDurable); err == nil {
			in, _ = c.Info(u.ctx)
		}
		if in != nil && in.AckFloor.Stream == n && in.NumAckPending == 0 {
			return in
		}
		if time.Now().After(deadline) {
			u.t.Fatalf("the consumer did not acknowledge %d messages in 30 s: %+v", n, in)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// booked reads the events stored and the input tokens in the ledger.
func (u *usageBus) booked() (events int, kiloTokens string) {
	u.t.Helper()
	if err := u.st.DB().QueryRowContext(u.ctx, `SELECT (SELECT count(*) FROM usage_events),
		COALESCE((SELECT trim_scale(sum(quantity))::text FROM usage_records WHERE sku = 'llm.agent-default.input'), '0')`).Scan(&events, &kiloTokens); err != nil {
		u.t.Fatal(err)
	}
	return events, kiloTokens
}

func TestModelUsageConsumer_ResumesAtItsLastAcknowledgedEvent(t *testing.T) {
	u := newUsageBus(t)
	u.publish(0, 2)
	stop := startBus(u.ctx, u.cfg, true, u.st, modelUsageConsumer(u.st))
	u.acked(2)
	stop()
	if n, k := u.booked(); n != 2 || k != "2" {
		t.Fatalf("before the restart: %d events, %s thousand tokens; want 2 and 2", n, k)
	}
	// Published while the engine is down; the restarted engine reads it and
	// nothing it acknowledged before.
	u.publish(2, 3)
	stop = startBus(u.ctx, u.cfg, true, u.st, modelUsageConsumer(u.st))
	defer stop()
	in := u.acked(3)
	if in.Delivered.Stream != 3 || in.NumRedelivered != 0 {
		t.Fatalf("after the restart: delivered up to %d, %d redelivered; want 3 and none", in.Delivered.Stream, in.NumRedelivered)
	}
	if n, k := u.booked(); n != 3 || k != "3" {
		t.Fatalf("after the restart: %d events, %s thousand tokens; want 3 and 3", n, k)
	}
}

func TestModelUsageConsumer_TwoEnginesBookEveryEventOnce(t *testing.T) {
	u := newUsageBus(t)
	// Two copies of the engine on the one durable consumer.
	stopA := startBus(u.ctx, u.cfg, true, u.st, modelUsageConsumer(u.st))
	defer stopA()
	stopB := startBus(u.ctx, u.cfg, true, u.st, modelUsageConsumer(u.st))
	defer stopB()
	// 30 events, each on the stream twice: 60 messages the two copies share.
	u.publish(0, 30)
	u.republish(0, 30)
	u.acked(60)
	if n, k := u.booked(); n != 30 || k != "30" {
		t.Fatalf("two engines: %d events, %s thousand tokens; want 30 and 30", n, k)
	}
	if u.srv.NumClients() < 4 {
		t.Fatalf("%d connections; want the two engines, the gateway and the test", u.srv.NumClients())
	}
}
