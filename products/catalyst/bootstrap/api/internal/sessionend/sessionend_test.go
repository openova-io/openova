package sessionend

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func served(key context.Context, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { Serve(h, w, r, key) })
}

func get(t *testing.T, url string) (int, string, error) {
	t.Helper()
	resp, err := http.Get(url) // #nosec G107 -- the server of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// TestAnAnswerIsLeftAsItIs: a request that ends by itself, before or without a
// renewal, is not changed; the connection carries the next request.
func TestAnAnswerIsLeftAsItIs(t *testing.T) {
	key, renew := context.WithCancel(context.Background())
	defer renew()
	for name, k := range map[string]context.Context{"no signer": nil, "a key in use": key} {
		srv := httptest.NewServer(served(k, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: 1\n\n")
		}))
		for range 2 {
			if code, body, err := get(t, srv.URL); code != http.StatusOK || body != "data: 1\n\n" || err != nil {
				t.Errorf("%s: %d %q %v", name, code, body, err)
			}
		}
		srv.Close()
	}
}

// TestOnlyAStreamGetsTheEvent: an answer that is no event stream ends as its
// handler ends it, and the panic of a handler is passed on.
func TestOnlyAStreamGetsTheEvent(t *testing.T) {
	key, renew := context.WithCancel(context.Background())
	started := make(chan struct{})
	srv := httptest.NewServer(served(key, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		if !errors.Is(context.Cause(r.Context()), ErrKeyRenewed) {
			t.Errorf("the cause is %v", context.Cause(r.Context()))
		}
		http.Error(w, "stopped", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	go func() { <-started; renew() }()
	if code, body, err := get(t, srv.URL); code != http.StatusServiceUnavailable || body != "stopped\n" || err != nil {
		t.Errorf("%d %q %v", code, body, err)
	}

	for name, c := range map[string]struct {
		contentType string
		value       any
		event       bool
	}{
		"a proxied stream":    {"text/event-stream", http.ErrAbortHandler, true},
		"a proxied document":  {"application/json", http.ErrAbortHandler, false},
		"a fault in a stream": {"text/event-stream", "fault", false},
	} {
		w := httptest.NewRecorder()
		got := func() (p any) {
			defer func() { p = recover() }()
			Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.contentType)
				<-r.Context().Done()
				panic(c.value)
			}), w, httptest.NewRequest(http.MethodGet, "/", nil), key)
			return nil
		}()
		if event := strings.Contains(w.Body.String(), Event); event != c.event || (got == nil) != c.event {
			t.Errorf("%s: event %v, panic %v", name, event, got)
		}
	}
}

// TestAReaderThatTakesNothingCannotHoldTheRequest: a handler that waits in a
// write is released as well.
func TestAReaderThatTakesNothingCannotHoldTheRequest(t *testing.T) {
	key, renew := context.WithCancel(context.Background())
	stuck, returned := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(served(key, func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := make([]byte, 1<<20)
		for n := 0; ; n++ {
			if n == 1 {
				close(stuck)
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	<-stuck
	renew()
	select {
	case <-returned:
	case <-time.After(2 * lastWrite):
		t.Fatal("the handler still writes to a reader that takes nothing")
	}
}

func TestCloseFrame(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	if got := string(CloseFrame(ctx, websocket.CloseNormalClosure, "over")); got != "\x03\xe8over" {
		t.Errorf("an open session: %q", got)
	}
	cancel(ErrKeyRenewed)
	if got := string(CloseFrame(ctx, websocket.CloseNormalClosure, "over")); got != "\x03\xf0"+ErrKeyRenewed.Error() {
		t.Errorf("an ended session: %q", got)
	}
}
