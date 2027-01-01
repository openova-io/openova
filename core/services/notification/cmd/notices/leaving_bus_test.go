package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

const natsValues = "../../../../../platform/nats-jetstream/chart/values.yaml"

// bus is the NATS server the platform runs, in the version of its chart, on a
// port and a store of the test that outlive a stop.
type bus struct {
	bin, dir, url string
	cmd           *exec.Cmd
}

func newBus(t *testing.T) *bus {
	t.Helper()
	values, err := os.ReadFile(natsValues)
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`tag: "?(\d+\.\d+\.\d+)-alpine@sha256:`).FindSubmatch(values)
	if version == nil {
		t.Fatalf("%s names no server", natsValues)
	}
	b := &bus{dir: t.TempDir()}
	b.bin = filepath.Join(b.dir, "nats-server")
	build := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v"+string(version[1])) // #nosec G204 -- digits and dots
	build.Dir = b.dir
	build.Env = append(os.Environ(), "GOBIN="+b.dir, "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=auto")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the NATS server: %v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b.url = "nats://" + free.Addr().String()
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.stop)
	return b
}

func (b *bus) start(t *testing.T) *nats.Conn {
	t.Helper()
	var log bytes.Buffer
	_, port, err := net.SplitHostPort(b.url[len("nats://"):])
	if err != nil {
		t.Fatal(err)
	}
	b.cmd = exec.Command(b.bin, "-a", "127.0.0.1", "-p", port, "-js", "-sd", filepath.Join(b.dir, "store")) // #nosec G204 -- of this test
	b.cmd.Stdout, b.cmd.Stderr = &log, &log
	if err := b.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if conn, err := nats.Connect(b.url); err == nil {
			t.Cleanup(conn.Close)
			return conn
		} else if time.Now().After(end) {
			b.stop()
			t.Fatalf("the NATS server does not answer: %v\n%s", err, log.String())
		}
	}
}

func (b *bus) stop() {
	if b.cmd != nil {
		_ = b.cmd.Process.Kill()
		_ = b.cmd.Wait()
		b.cmd = nil
	}
}

// The bus is away while an Organization is removed and while this service
// starts. A product of the Organization registers a type once more after the
// removal began. When the bus is back the service reads both events, however
// often they come: a new Organization of the name finds nothing, and keeps what
// it registers itself. The erasure of a person arrives the same way.
func TestLeavingIsDoneWhenTheBusComesBack(t *testing.T) {
	database, _ := testDatabase(t)
	b := newBus(t)
	conn := b.start(t)
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: events.StreamCatalystOrg, Subjects: []string{"catalyst.>"}, Storage: jetstream.FileStorage}); err != nil {
		t.Fatal(err)
	}
	b.stop()

	away := &broker{url: b.url}
	defer away.Close()
	gone := newLeaving(database, clock.System{}, "", &forgetful{}, nil)
	following, end := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		gone.follow(following, away)
	}()
	defer func() {
		end()
		<-ended
	}()

	shop := caller.Caller{ID: "organization/acme/shop", Kind: caller.Organization, DisplayName: "acme"}
	put := func(name string) {
		t.Helper()
		if err := gone.products.Put(ctx, shop, name, []byte(`{"defaultLanguage":"en","texts":{"en":{"subject":"Welcome","text":"Hello"}}}`)); err != nil {
			t.Fatal(err)
		}
	}
	put("before")
	began := time.Now().UTC()
	put("meanwhile")
	const phone = "+15550100200"
	id, err := store.NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gone.notices.Accept(ctx, store.New{
		ID: id, Caller: caller.Caller{ID: "service/x", Kind: caller.Service, DisplayName: "x"},
		Request:       notice.Request{Notice: "welcome", To: notice.Recipient{Phone: phone}},
		RecipientHash: []byte{9}, IdempotencyKey: id, RequestMAC: credential.MAC{KeyID: "k1", Sum: []byte{7}},
	}); err != nil {
		t.Fatal(err)
	}
	over := time.Now().UTC()
	put("of-the-new-one")

	publish := func(msgID, subject string, e events.Event) {
		t.Helper()
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(ctx, subject, body, jetstream.WithMsgID(msgID)); err != nil {
			t.Fatal(err)
		}
	}
	conn = b.start(t)
	if js, err = jetstream.New(conn); err != nil {
		t.Fatal(err)
	}
	const erasure = "0b9f8a52-6a0e-4c43-9d53-0f6c2f4e7a10"
	digest := func(value string) string {
		sum := sha256.Sum256([]byte(erasure + ":" + value))
		return hex.EncodeToString(sum[:])
	}
	asked, err := json.Marshal(map[string]any{"erasureId": erasure, "userId": "u1", "keepMonths": 12,
		"addressDigest": digest("owner@example.org"), "phoneDigests": []string{digest(phone)}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 { // each twice, as other messages: the broker does not hold the second back
		n := strconv.Itoa(i)
		for name, at := range map[string]time.Time{"uid-1-start": began, "uid-1-end": over} {
			publish(name+n, "catalyst.tenant.deleted", events.Event{ID: name, Type: "tenant.deleted", Source: organizations, TenantID: "acme",
				Timestamp: at, Data: json.RawMessage(`{"id":"acme","slug":"acme"}`)})
		}
		publish("erasure"+n, "catalyst.erasure.requested.v1", events.Event{ID: "erasure" + n, Type: "catalyst.erasure.requested.v1",
			Source: "billing", Timestamp: time.Now().UTC(), Data: asked})
	}

	count := func(query string) (n int) {
		t.Helper()
		if err := database.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// All messages of both durables are done once nothing is left unacknowledged.
	for deadline := time.Now().Add(80 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		done := 0
		for durable, want := range map[string]uint64{"notices-tenant-events-catalyst-tenant-deleted": 4, "notices-erasure-requests-catalyst-erasure-requested-v1": 2} {
			if c, err := js.Consumer(ctx, events.StreamCatalystOrg, durable); err == nil {
				if info, err := c.Info(ctx); err == nil && info.AckFloor.Consumer >= want && info.NumAckPending == 0 {
					done++
				}
			}
		}
		if done == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the bus is back and the events are not read")
		}
	}
	if n := count(`SELECT count(*) FROM notice_types WHERE name IN ('before', 'meanwhile')`); n != 0 {
		t.Errorf("a new Organization of the name finds %d types of the older one", n)
	}
	if n := count(`SELECT count(*) FROM notice_types WHERE name = 'of-the-new-one' AND retired_at IS NULL`); n != 1 {
		t.Error("the new Organization lost its own type")
	}
	if n := count(`SELECT count(*) FROM notices`); n != 0 {
		t.Error("the notice sent to the number alone is still there")
	}
	if n := count(`SELECT count(*) FROM outbox WHERE subject = 'catalyst.erasure.answered.v1' AND payload->'data'->'removed'->0->>'count' = '1'`); n != 2 {
		t.Errorf("%d answers that count the notice, want one for each request", n)
	}
}
