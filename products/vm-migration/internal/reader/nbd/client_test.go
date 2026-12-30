package nbd_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd/nbdtest"
)

func pattern(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- test data, not a secret
	for i := range b {
		b[i] = byte(r.UintN(256))
	}
	return b
}

func TestParseURI(t *testing.T) {
	for _, tc := range []struct {
		uri  string
		want nbd.Address
		err  string
	}{
		{uri: "nbd+unix:///?socket=/run/s.sock", want: nbd.Address{Network: "unix", Addr: "/run/s.sock", Export: ""}},
		{uri: "nbd+unix:///disk1?socket=/run/s.sock", want: nbd.Address{Network: "unix", Addr: "/run/s.sock", Export: "disk1"}},
		{uri: "nbd://10.0.0.5:10810/data", want: nbd.Address{Network: "tcp", Addr: "10.0.0.5:10810", Export: "data"}},
		{uri: "nbd://example.org/", want: nbd.Address{Network: "tcp", Addr: "example.org:10809", Export: ""}},
		{uri: "nbd+unix:///", err: "socket parameter"},
		{uri: "nbd+unix://host/?socket=/s", err: "socket parameter"},
		{uri: "nbd:///x", err: "no host"},
		{uri: "http://example.org/", err: `scheme "http"`},
		{uri: "nbd://[::1", err: "uri"},
	} {
		got, err := nbd.ParseURI(tc.uri)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("ParseURI(%q) error = %v, want one containing %q", tc.uri, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseURI(%q) = %+v, %v, want %+v", tc.uri, got, err, tc.want)
		}
	}
}

func dial(t *testing.T, uri string, inflight int) *nbd.Client {
	t.Helper()
	c, err := nbd.Dial(context.Background(), uri, inflight)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestReadAt(t *testing.T) {
	data := pattern(9<<20 + 123) // longer than two MaxRead requests
	srv := nbdtest.Start(t, data, nbdtest.Options{Export: "disk"})
	c := dial(t, srv.URI, 2)
	if c.Size() != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", c.Size(), len(data))
	}
	for _, r := range []struct{ off, n int }{{0, 1}, {0, 4096}, {511, 3}, {4<<20 - 7, 14}, {1 << 20, 8<<20 + 123}} {
		p := make([]byte, r.n)
		n, err := c.ReadAt(p, int64(r.off))
		if err != nil || n != r.n {
			t.Fatalf("ReadAt(%d bytes at %d) = %d, %v", r.n, r.off, n, err)
		}
		if !bytes.Equal(p, data[r.off:r.off+r.n]) {
			t.Fatalf("ReadAt(%d bytes at %d) returned other bytes than the export", r.n, r.off)
		}
	}
	if got := srv.Reads(); got != 1+1+1+1+3 {
		t.Errorf("server saw %d read requests, want 7 (the 9 MiB read split at %d bytes)", got, nbd.MaxRead)
	}
}

func TestReadAtEnd(t *testing.T) {
	data := pattern(1000)
	srv := nbdtest.Start(t, data, nbdtest.Options{})
	c := dial(t, srv.URI, 1)
	p := make([]byte, 100)
	n, err := c.ReadAt(p, 950)
	if n != 50 || !errors.Is(err, io.EOF) || !bytes.Equal(p[:50], data[950:]) {
		t.Fatalf("ReadAt across the end = %d, %v", n, err)
	}
	// One byte past the end must not reach the server either.
	if n, err := c.ReadAt(p[:51], 950); n != 50 || !errors.Is(err, io.EOF) || !bytes.Equal(p[:50], data[950:]) {
		t.Fatalf("ReadAt one byte across the end = %d, %v, want 50, EOF", n, err)
	}
	if n, err := c.ReadAt(p, 1000); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at the end = %d, %v, want 0, EOF", n, err)
	}
	if _, err := c.ReadAt(p, -1); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at -1 = %v, want an error other than EOF", err)
	}
}

func TestConcurrentReads(t *testing.T) {
	data := pattern(2 << 20)
	srv := nbdtest.Start(t, data, nbdtest.Options{HoldUntil: 4})
	c := dial(t, srv.URI, 4)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			off := i * (128 << 10)
			p := make([]byte, 128<<10)
			if _, err := c.ReadAt(p, int64(off)); err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(p, data[off:off+len(p)]) {
				errs <- errors.New("bytes differ")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := srv.MaxInFlight(); got != 4 {
		t.Errorf("server held %d reads at once, want the limit 4", got)
	}
}

func TestServerReadError(t *testing.T) {
	srv := nbdtest.Start(t, pattern(4096), nbdtest.Options{FailReads: true})
	c := dial(t, srv.URI, 1)
	_, err := c.ReadAt(make([]byte, 512), 0)
	if err == nil || !strings.Contains(err.Error(), "error 5") {
		t.Fatalf("ReadAt on a failing server = %v, want the server's EIO", err)
	}
	// The connection stays usable after a failed read.
	if _, err := c.ReadAt(make([]byte, 512), 512); err == nil || !strings.Contains(err.Error(), "error 5") {
		t.Fatalf("second ReadAt on a failing server = %v, want the server's EIO again", err)
	}
}

func TestHandshakeRefusals(t *testing.T) {
	srv := nbdtest.Start(t, pattern(4096), nbdtest.Options{Export: "disk"})
	wrong := strings.Replace(srv.URI, "/disk?", "/other?", 1)
	if wrong == srv.URI {
		t.Fatalf("test URI %q has no export to replace", srv.URI)
	}
	if _, err := nbd.Dial(context.Background(), wrong, 1); err == nil || !strings.Contains(err.Error(), "unknown export") {
		t.Fatalf("Dial with a wrong export = %v, want the server's refusal", err)
	}
	nosize := nbdtest.Start(t, pattern(4096), nbdtest.Options{NoSize: true})
	if _, err := nbd.Dial(context.Background(), nosize.URI, 1); err == nil || !strings.Contains(err.Error(), "without the export size") {
		t.Fatalf("Dial to a server that sends no size = %v", err)
	}
	if _, err := nbd.Dial(context.Background(), "nbd+unix:///?socket=/nonexistent/s", 1); err == nil {
		t.Fatal("Dial to a missing socket returned no error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := nbd.Dial(ctx, srv.URI, 1); err == nil {
		t.Fatal("Dial with a canceled context returned no error")
	}
}

func TestClose(t *testing.T) {
	srv := nbdtest.Start(t, pattern(4096), nbdtest.Options{})
	c, err := nbd.Dial(context.Background(), srv.URI, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if _, err := c.ReadAt(make([]byte, 16), 0); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("ReadAt after Close = %v, want a closed error", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.Disconnects() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.Disconnects(); got != 1 {
		t.Fatalf("server received %d disconnect requests, want 1", got)
	}
}
