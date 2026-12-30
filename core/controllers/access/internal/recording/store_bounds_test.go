package recording

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestS3_BoundedWaits: a store that takes the connection and is then silent
// ends every call within storeTries waits, whether it never reads, never
// answers or stops in the middle of a list; a list that keeps moving is read
// whole, though it takes longer than a wait. The calls go through the
// transport of an S3 without one of its own, with a short wait.
func TestS3_BoundedWaits(t *testing.T) {
	const quiet, bound = 300 * time.Millisecond, 20 * time.Second
	was := shared
	t.Cleanup(func() { shared = was })
	short, err := boundTransport(quiet, quiet)
	if err != nil {
		t.Fatal(err)
	}
	shared = func() (http.RoundTripper, error) { return short, nil }

	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }() // held open, never read or answered, until the listener ends
		}
	}()
	t.Cleanup(func() { _ = silent.Close() })

	// A list of 20 keys, one every 50 ms: a second in all. It stops after the
	// first key where the prefix says so.
	const keys = 20
	ended := make(chan struct{})
	lists := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0"?><ListVersionsResult><Name>recordings</Name><IsTruncated>false</IsTruncated>`)
		for i := range keys {
			_, _ = fmt.Fprintf(w, `<Version><Key>k%02d</Key><VersionId>v</VersionId><Size>1</Size><LastModified>2026-11-20T14:00:00.000Z</LastModified></Version>`, i)
			w.(http.Flusher).Flush()
			if strings.HasPrefix(r.URL.Query().Get("prefix"), "stops") {
				<-ended
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		_, _ = io.WriteString(w, `</ListVersionsResult>`)
	}))
	t.Cleanup(func() { close(ended); lists.Close() })

	at := func(endpoint string) S3 {
		dir := t.TempDir()
		for k, v := range map[string]string{"endpoint": endpoint, "region": "us-east-1", "bucket": "recordings", "path-style": "true", "access-key-id": "AKID", "secret-access-key": "SECRET"} {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return S3{Dir: dir}
	}
	ctx, until := context.Background(), time.Now().Add(time.Hour)
	mute, moving := at("http://"+silent.Addr().String()), at(lists.URL)
	for name, call := range map[string]func(ctx context.Context) error{
		"a list":      func(ctx context.Context) error { _, err := mute.List(ctx, "p/"); return err },
		"a small put": func(ctx context.Context) error { return mute.Put(ctx, "k", []byte("x"), nil, until) },
		// One request, under the 16 MiB from which the client sends parts, and more
		// than the kernel takes: it is a write that stalls.
		"a put never read":  func(ctx context.Context) error { return mute.Put(ctx, "k", make([]byte, 15<<20), nil, until) },
		"a read":            func(ctx context.Context) error { _, _, err := mute.Get(ctx, "k", "v"); return err },
		"a delete":          func(ctx context.Context) error { return mute.Delete(ctx, "k", "v") },
		"a list that stops": func(ctx context.Context) error { _, err := moving.List(ctx, "stops/"); return err },
	} {
		began := time.Now()
		limited, cancel := context.WithTimeout(ctx, bound)
		err := call(limited)
		if cut := limited.Err(); err == nil || cut != nil || time.Since(began) < quiet {
			t.Errorf("%s of a silent store: error %v after %s, ended by the test's own deadline: %t; want its own end, after a wait", name, err, time.Since(began), cut != nil)
		}
		cancel()
	}
	// A write alone, with no read under way whose deadline could end it.
	c, err := short.(*http.Transport).DialContext(ctx, "tcp", silent.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	guard := time.AfterFunc(bound, func() { _ = c.Close() })
	if _, err := c.Write(make([]byte, 15<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a write that is never read: %v; want its deadline to end it", err)
	}
	guard.Stop()
	_ = c.Close()
	began := time.Now()
	if got, err := moving.List(ctx, "p/"); err != nil || len(got) != keys || time.Since(began) <= 2*quiet {
		t.Errorf("a list that keeps moving: %d keys after %s, %v; want %d, after more than the wait", len(got), time.Since(began), err, keys)
	}
}
