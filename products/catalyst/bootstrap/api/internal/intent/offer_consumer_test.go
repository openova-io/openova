package intent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// engineOffer is a document the billing engine publishes, written by its own
// builder (products/chargeback/internal/offerpub, TestPublishedDocument_Sample).
const engineOffer = "../../../../../chargeback/internal/offerpub/testdata/published-offer.json"

// downWriter is the commit library while Git cannot be reached: down calls of
// Commit fail with gitwrite.ErrUnavailable, then it commits.
type downWriter struct {
	*fake.Writer
	mu   sync.Mutex
	down int
}

// left is how many calls of Commit still fail.
func (w *downWriter) left() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.down
}

func (w *downWriter) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down > 0 {
		w.down--
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return w.Writer.Commit(ctx, c)
}

// offerCE is the CloudEvent of OfferSubject that carries doc as version n.
func offerCE(t *testing.T, id string, n int64, doc []byte) []byte {
	t.Helper()
	var head struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(doc, &head); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(offerEvent{Version: n, ContentHash: head.ContentHash, Document: doc})
	b, _ := json.Marshal(natsbus.CloudEvent{SpecVersion: "1.0", ID: id, Type: "io.openova." + OfferSubject, Source: "chargeback/" + offerFQDN,
		Time: time.Now().UTC(), DataContentType: "application/json", Data: data})
	return b
}

// offerTrailers are the Offer-Version trailers of the commits, in order.
func offerTrailers(w *fake.Writer) []string {
	var out []string
	for _, c := range w.Commits() {
		if i := strings.Index(c.Message, "Offer-Version: "); i >= 0 {
			out = append(out, strings.TrimSpace(c.Message[i+len("Offer-Version: "):]))
		}
	}
	return out
}

// TestHandleOfferEvent: the engine's document is committed once with its
// trailer; the same event again and an older version after a newer one are
// acknowledged without a commit (the consumer reads the committed file, not
// the cluster, which has not applied it yet); while Git cannot be reached the
// event is not acknowledged; an event no delivery can change is acknowledged
// and refused.
func TestHandleOfferEvent(t *testing.T) {
	ctx, log := context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &downWriter{Writer: fake.New()}
	defer w.Close()
	d := Deps{Git: w, FQDN: offerFQDN} // no informer cache: nothing is read of the cluster
	var refusals []string
	refused := func(_ context.Context, id, reason string) { refusals = append(refusals, id+": "+reason) }
	engine, err := os.ReadFile(engineOffer)
	if err != nil {
		t.Fatal(err)
	}
	step := func(name string, body []byte, wantAck bool, wantTrailers string, wantRefusals int) {
		t.Helper()
		if ack := HandleOfferEvent(ctx, d, body, log, refused); ack != wantAck {
			t.Fatalf("%s: acknowledged %v, want %v", name, ack, wantAck)
		}
		if got := strings.Join(offerTrailers(w.Writer), ","); got != wantTrailers || len(refusals) != wantRefusals {
			t.Fatalf("%s: commits with Offer-Version %q, refusals %q; want %q and %d", name, got, refusals, wantTrailers, wantRefusals)
		}
	}
	step("the engine's version 1", offerCE(t, "E1", 1, engine), true, "1", 0)
	step("version 1 delivered again", offerCE(t, "E1", 1, engine), true, "1", 0)
	w.down = 2
	step("version 3 while Git is down", offerCE(t, "E3", 3, publishedOffer(t, 3, "2.500")), false, "1", 0)
	step("version 3 while Git is down, again", offerCE(t, "E3", 3, publishedOffer(t, 3, "2.500")), false, "1", 0)
	step("version 3 when Git is back", offerCE(t, "E3", 3, publishedOffer(t, 3, "2.500")), true, "1,3", 0)
	step("version 2 after version 3", offerCE(t, "E2", 2, publishedOffer(t, 2, "2.400")), true, "1,3", 0)
	ce := offerCE(t, "E4", 4, publishedOffer(t, 4, "2.600"))
	step("an event of another type", []byte(strings.Replace(string(ce), "io.openova."+OfferSubject, "io.openova.catalyst.offer.other.v1", 1)), true, "1,3", 1)
	step("a contentHash that is not the document's", []byte(strings.Replace(string(ce), `"contentHash":"sha256:`, `"contentHash":"sha256:0`, 1)), true, "1,3", 2)
	step("a document whose version is not the event's", offerCE(t, "E5", 5, publishedOffer(t, 4, "2.600")), true, "1,3", 3)
	step("not a CloudEvent", []byte(`{"id":"E6"}`), true, "1,3", 4)
	step("version 4", ce, true, "1,3,4", 4)
}

// startJetStream runs the server of the chart (nats-server v2.10.16, built
// once with go install) with the stream CATALYST_ORG, and returns its URL.
func startJetStream(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(os.TempDir(), "offer-consumer-nats-server-2.10.16", "nats-server")
	if _, err := os.Stat(bin); err != nil {
		cmd := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v2.10.16")
		cmd.Dir, cmd.Env = os.TempDir(), append(os.Environ(), "GOBIN="+filepath.Dir(bin), "GOFLAGS=", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go install nats-server: %v\n%s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("nats://%s", l.Addr())
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	srv := &exec.Cmd{Path: bin, Args: []string{bin, "-js", "-a", "127.0.0.1", "-p", port, "-sd", t.TempDir()}}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _ = srv.Wait() })
	nc, err := nats.Connect(url, nats.RetryOnFailedConnect(true), nats.Timeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		if _, err = js.CreateStream(ctx, jetstream.StreamConfig{Name: natsbus.StreamCatalystOrg, Subjects: []string{"catalyst.>"}}); err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("the stream %s: %v", natsbus.StreamCatalystOrg, err)
	}
	return url
}

// TestConsumeOffers_WaitsForGit: on the stream, an offer event stays
// unacknowledged and is delivered again while Git cannot be reached, and is
// acknowledged once its commit is on the branch.
func TestConsumeOffers_WaitsForGit(t *testing.T) {
	url := startJetStream(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	engine, err := os.ReadFile(engineOffer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, OfferSubject, offerCE(t, "E1", 1, engine), jetstream.WithMsgID("E1")); err != nil {
		t.Fatal(err)
	}
	w := &downWriter{Writer: fake.New(), down: 3}
	defer w.Close()
	done := make(chan error, 1)
	go func() {
		done <- ConsumeOffers(ctx, js, Deps{Git: w, FQDN: offerFQDN}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, 100*time.Millisecond)
	}()
	for {
		info, err := js.Consumer(ctx, natsbus.StreamCatalystOrg, OfferDurable)
		if err == nil && info.CachedInfo().AckFloor.Stream == 1 {
			// Acknowledged: after three deliveries that Git refused, and with
			// its one commit on the branch.
			if got, left := strings.Join(offerTrailers(w.Writer), ","), w.left(); got != "1" || left != 0 || info.CachedInfo().NumAckPending != 0 {
				t.Fatalf("acknowledged with commits %q and %d refusals of Git left", got, left)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the event was not acknowledged: %v; commits %q, %d refusals of Git left", err, offerTrailers(w.Writer), w.left())
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("ConsumeOffers ended with %v, want context.Canceled", err)
	}
}
