package natstest

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestVersionOf(t *testing.T) {
	digest := "@sha256:" + fmt.Sprintf("%064d", 0)
	for tag, want := range map[string]string{
		"2.15.4-alpine" + digest: "2.15.4",
		"2.15.4-alpine":          "",
		"alpine" + digest:        "",
		"":                       "",
	} {
		got, err := versionOf([]byte("nats: {container: {image: {tag: \"" + tag + "\"}}}"))
		if got != want || (err == nil) != (want != "") {
			t.Errorf("tag %q: version %q, error %v; want %q", tag, got, err, want)
		}
	}
}

// TestNewEventsReachAConsumerThatIsAheadOfItsStream: the files of a stream come
// back from a copy that is older than the stored position of a consumer, as
// after a restore of a volume or an unclean stop. Every event published from
// then on must reach the consumer. Server 2.10.16 keeps the old position and
// skips each event up to it for good, without an error; from 2.14.0 the server
// sets the position back to the stream at its start.
func TestNewEventsReachAConsumerThatIsAheadOfItsStream(t *testing.T) {
	bin, store := Binary(t), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	run := func(body func(js jetstream.JetStream)) {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0") // a free port
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		srv := exec.Command(bin, "-js", "-a", "127.0.0.1", "-p", fmt.Sprint(port), "-sd", store) // #nosec G204 -- the server the test built
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		stop := func() { _ = srv.Process.Signal(syscall.SIGTERM); _ = srv.Wait() }
		defer stop() // a clean stop writes the state of the stream and the consumer
		var nc *nats.Conn
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if nc, err = nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", port)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no connection to the server: %v", err)
			}
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		body(js)
	}
	publish := func(js jetstream.JetStream, n int) (seqs []uint64) {
		t.Helper()
		for range n {
			ack, err := js.Publish(ctx, "events.x", []byte("event"))
			if err != nil {
				t.Fatal(err)
			}
			seqs = append(seqs, ack.Sequence)
		}
		return seqs
	}
	read := func(js jetstream.JetStream, n int) (seqs []uint64) {
		t.Helper()
		cons, err := js.Consumer(ctx, "EVENTS", "reader")
		if err != nil {
			t.Fatal(err)
		}
		batch, err := cons.Fetch(n, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		for m := range batch.Messages() {
			md, err := m.Metadata()
			if err != nil {
				t.Fatal(err)
			}
			if err := m.DoubleAck(ctx); err != nil {
				t.Fatal(err)
			}
			seqs = append(seqs, md.Sequence.Stream)
		}
		return seqs
	}

	run(func(js jetstream.JetStream) {
		if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "EVENTS", Subjects: []string{"events.>"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{Durable: "reader", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
			t.Fatal(err)
		}
		if sent, got := publish(js, 5), read(js, 5); !slices.Equal(sent, got) {
			t.Fatalf("published %v, read %v", sent, got)
		}
	})
	files := filepath.Join(store, "jetstream", "$G", "streams", "EVENTS", "msgs")
	older := filepath.Join(t.TempDir(), "msgs")
	if err := os.CopyFS(older, os.DirFS(files)); err != nil {
		t.Fatal(err)
	}
	run(func(js jetstream.JetStream) {
		if sent, got := publish(js, 5), read(js, 5); !slices.Equal(sent, got) {
			t.Fatalf("published %v, read %v", sent, got)
		}
	})
	if err := os.RemoveAll(files); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(files, os.DirFS(older)); err != nil {
		t.Fatal(err)
	}
	run(func(js jetstream.JetStream) {
		s, err := js.Stream(ctx, "EVENTS")
		if err != nil {
			t.Fatal(err)
		}
		if last := s.CachedInfo().State.LastSeq; last != 5 {
			t.Fatalf("the stream came back with last event %d, not 5: the test did not build its case", last)
		}
		if sent, got := publish(js, 4), read(js, 4); !slices.Equal(sent, got) {
			t.Fatalf("server %s skips events for a consumer ahead of its stream: published %v, the consumer read %v", Version(t), sent, got)
		}
	})
}
