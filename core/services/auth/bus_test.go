package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/services/auth/handlers"
	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/events"
)

const natsValues = "../../../platform/nats-jetstream/chart/values.yaml"

// natsServer is the server the platform runs, in the version of its chart. It
// returns the address and the start, which the test puts after its own begin.
func natsServer(t *testing.T) (url string, start func() *nats.Conn) {
	t.Helper()
	values, err := os.ReadFile(natsValues)
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`tag: "?(\d+\.\d+\.\d+)-alpine@sha256:`).FindSubmatch(values)
	if version == nil {
		t.Fatalf("%s names no server", natsValues)
	}
	dir := t.TempDir()
	build := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v"+string(version[1])) // #nosec G204 -- digits and dots
	build.Dir = dir
	build.Env = append(os.Environ(), "GOBIN="+dir, "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=auto")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the NATS server: %v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	return "nats://" + addr, func() *nats.Conn {
		t.Helper()
		var log bytes.Buffer
		_, port, _ := net.SplitHostPort(addr)
		cmd := exec.Command(filepath.Join(dir, "nats-server"), "-a", "127.0.0.1", "-p", port, "-js", "-sd", filepath.Join(dir, "store")) // #nosec G204 -- of this test
		cmd.Stdout, cmd.Stderr = &log, &log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if conn, err := nats.Connect("nats://" + addr); err == nil {
				t.Cleanup(func() {
					conn.Close()
					stop()
				})
				return conn
			}
			if time.Now().After(end) {
				stop()
				t.Fatalf("the NATS server does not answer\n%s", log.String())
			}
		}
	}
}

func testStore(t *testing.T) *store.Store {
	t.Helper()
	base := os.Getenv("AUTH_TEST_PG_URL")
	if base == "" {
		t.Skip("AUTH_TEST_PG_URL names no PostgreSQL (with-postgres)")
	}
	server, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "auth_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := server.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", base+sep+"options=-c%20search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = server.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = server.Close()
	})
	return store.New(db)
}

// The service starts while the bus is away, and is served its requests when
// the bus is there: a request is answered on the bus, under this service's
// name, and the person is gone.
func TestErasuresAreTakenWhenTheBusComesBack(t *testing.T) {
	s := testStore(t)
	url, start := natsServer(t)
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	user, err := s.CreateUser(ctx, "lin@example.com", "Lin", "", "member")
	if err != nil {
		t.Fatal(err)
	}

	b := &bus{url: url}
	defer b.Close()
	following, end := context.WithCancel(ctx)
	over := make(chan struct{})
	go func() {
		defer close(over)
		takePartInErasures(following, b, eventSource(" sovereign.example "), s,
			&handlers.ErasureRequestConsumer{Store: s, Ended: endedsessions.New(endedsessionstest.NewMemory())})
	}()
	defer func() {
		end()
		<-over
	}()
	time.Sleep(1500 * time.Millisecond) // the first try has failed

	js, err := jetstream.New(start())
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: events.StreamCatalystOrg, Subjects: []string{"catalyst.>"}, Storage: jetstream.FileStorage})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	body := fmt.Sprintf(`{"specversion":"1.0","id":"01JGFJJZ00ABCDEFGHJKMNPQR6","type":"io.openova.%s","source":"billing","time":"2027-01-02T03:04:05Z",
		"datacontenttype":"application/json","data":{"erasureId":%q,"userId":%q,"addressDigest":"%064d","keepMonths":12}}`, store.ErasureRequestedSubject, id, user.ID, 0)
	if _, err := js.Publish(ctx, store.ErasureRequestedSubject, []byte(body)); err != nil {
		t.Fatal(err)
	}

	var msg *jetstream.RawStreamMsg
	for msg == nil {
		if msg, err = stream.GetLastMsgForSubject(ctx, store.ErasureAnsweredSubject); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("the bus is back and no answer comes: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	var got struct {
		Source string `json:"source"`
		Data   struct {
			ErasureID string `json:"erasureId"`
			Service   string `json:"service"`
			Removed   []struct{ Count int }
		} `json:"data"`
	}
	if err := json.Unmarshal(msg.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Source != "auth/sovereign.example" || got.Data.ErasureID != id || got.Data.Service != "auth" || len(got.Data.Removed) != 1 {
		t.Errorf("the answer is %s", msg.Data)
	}
	if left, err := s.GetUserByID(ctx, user.ID); err != nil || left != nil {
		t.Errorf("the account is still there: %v, %v", left, err)
	}
}
