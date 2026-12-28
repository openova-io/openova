package natspub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

// The break-glass uses of route R18 (CMP-152), end to end on a real
// JetStream: the console's break-glass write publishes its intent and its
// result with this publisher, and the read model of the uses reads them back
// from CATALYST_ORG. The write and its result are one use, in the cluster
// written to; the same intent on another subject of the stream is not read;
// two readers each count it once; a reader started again, as the API after a
// restart, rebuilds the same count from the stream. No reader ever answers a
// count the stream does not hold: each answer it reports a change of is
// either not known or a count the stream held.
func TestBreakGlassUsesAreCountedFromTheStream(t *testing.T) {
	if adapters.BreakGlassSubject != AuditSubject {
		t.Fatalf("the uses are read from %q, the audit events are published on %q", adapters.BreakGlassSubject, AuditSubject)
	}
	srv := natstest.StartServer(t, true)
	bus := audit.NewBus(audit.BusConfig{Publisher: newTestAuditPublisher(t, srv.URL)})
	write := func(cluster string) {
		t.Helper()
		rec := httptest.NewRecorder()
		finish, ok := clusterwrite.BreakGlass(rec, httptest.NewRequest(http.MethodPut, "/", nil), bus, clusterwrite.Write{
			Cluster: cluster, Verb: "scale", Resource: "deployments", Namespace: "shop", Name: "web", Reason: "the web tier is down",
		})
		if !ok {
			t.Fatalf("the break-glass write was refused: %d %s", rec.Code, rec.Body.String())
		}
		finish(context.Background(), nil)
	}
	answer := func(bg *adapters.BreakGlass) string {
		if r := bg.Unknown(); r != "" {
			return "not known"
		}
		uses, _ := bg.Uses()
		return fmt.Sprint(uses)
	}
	var mu sync.Mutex
	// answered is the known answers of every change a reader reported.
	var answered []string
	start := func() *adapters.BreakGlass { // one API reading the stream
		var bg *adapters.BreakGlass
		bg = adapters.NewBreakGlass(func([]string) {
			if a := answer(bg); a != "not known" {
				mu.Lock()
				answered = append(answered, a)
				mu.Unlock()
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { bg.Run(ctx, srv.URL, nil); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		return bg
	}
	until := func(want string, readers ...*adapters.BreakGlass) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			same := true
			for _, bg := range readers {
				same = same && answer(bg) == want
			}
			if same {
				return
			}
			if time.Now().After(deadline) {
				for i, bg := range readers {
					t.Errorf("reader %d: %s", i, answer(bg))
				}
				t.Fatalf("want %s", want)
			}
		}
	}
	bus.Publish(context.Background(), audit.Event{AuditType: audit.AuditTypeRBACGrantCreated, SovereignID: "c1", TargetUser: "u1"})
	write("c1")
	copyIntent(t, srv.URL, "catalyst.org.copied.v1", "c9")
	a, b := start(), start()
	until("map[c1:1]", a, b)
	write("c2") // read live by both
	until("map[c1:1 c2:1]", a, b)
	if _, bodies := rawMessages(t, srv.URL, AuditSubject); len(bodies) != 5 {
		t.Fatalf("the stream holds %d audit events, want the other event and two of each write", len(bodies))
	}
	until("map[c1:1 c2:1]", start()) // the API started again
	mu.Lock()
	defer mu.Unlock()
	for _, a := range answered {
		if a != "map[c1:1]" && a != "map[c1:1 c2:1]" {
			t.Fatalf("a reader answered %s; the stream held map[c1:1], then map[c1:1 c2:1] (all answers: %v)", a, slices.Compact(answered))
		}
	}
}

// copyIntent publishes on subject of the stream the first break-glass
// intent of the audit subject again, with another id and naming cluster.
func copyIntent(t *testing.T, url, subject, cluster string) {
	t.Helper()
	_, bodies := rawMessages(t, url, AuditSubject)
	for _, body := range bodies {
		ce, err := natsbus.DecodeCloudEvent(body)
		if err != nil {
			t.Fatal(err)
		}
		var ev audit.Event
		if err := json.Unmarshal(ce.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.AuditType != clusterwrite.AuditTypeBreakGlass || ev.Phase != audit.PhaseIntent {
			continue
		}
		ev.ID, ev.SovereignID = "copy-"+ev.ID, cluster
		if ce.Data, err = json.Marshal(ev); err != nil {
			t.Fatal(err)
		}
		ce.ID, ce.Type = ev.ID, "io.openova."+subject
		if body, err = json.Marshal(ce); err != nil {
			t.Fatal(err)
		}
		nc, err := nats.Connect(url)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(context.Background(), subject, body); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("the stream holds no break-glass intent")
}
